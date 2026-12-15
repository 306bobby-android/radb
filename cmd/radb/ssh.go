package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/306bobby-android/radb/internal/remote"
)

// exitCode carries a child's exit status out through the error path, so that
// radb ssh ends the way the session it wrapped did.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// gate is a writer that can be shut. radb's log shares the terminal with the
// remote shell, so it is shown while the link is being made -- which is when
// there is something to read and nothing to interrupt -- and held back for as
// long as the shell has the screen.
type gate struct {
	mu   sync.Mutex
	w    io.Writer
	shut bool
}

func (g *gate) Write(p []byte) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.shut {
		g.w.Write(p)
	}
	return len(p), nil
}

func (g *gate) set(shut bool) {
	g.mu.Lock()
	g.shut = shut
	g.mu.Unlock()
}

// isTTY reports whether r is a terminal.
func isTTY(r any) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// sshSession is `radb ssh`: an ordinary interactive ssh, with the device
// attached here lent to the far end for exactly as long as the session lasts.
//
// It is the everyday way in. link is for lending the device to something that
// is not a person at a prompt; this is for the person.
func sshSession(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("ssh", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), "usage: radb ssh [flags] USER@HOST [ssh options]\n\n"+
			"Opens a shell on HOST in which adb and fastboot drive the device attached\n"+
			"here, and takes the link down again when you log out. Anything after the\n"+
			"destination is handed to ssh, e.g. radb ssh me@build-box -p 2222\n\n")
		fs.PrintDefaults()
	}
	var o localOpts
	bindLocalFlags(fs, &o)
	// The session is the lifetime here. A shell someone is thinking in is not
	// idle, and losing the device from under it would be a surprise.
	fs.Set("idle", "0")
	fs.Lookup("idle").DefValue = "0s"
	adbPort := fs.Int("adb-port", remote.DefaultADBPort, "port the remote side should use for adb")
	fbPort := fs.Int("fastboot-port", remote.DefaultFastbootPort, "port the remote side should use for fastboot")
	takeover := fs.Bool("takeover", true,
		"stop an adb server already running on the remote machine when it holds the adb port")
	list := fs.Bool("fastboot-list", true, fastbootListUsage)
	logPath := fs.String("log", "", "file for radb's log during the session (default: under the user cache directory)")
	verbose := fs.Bool("v", false, "also log bootloader progress lines, adb bookkeeping and ssh probing")
	fs.Parse(args)

	rest := fs.Args()
	if len(rest) == 0 {
		return errors.New("ssh needs a destination, e.g. radb ssh me@build-box")
	}
	target, sshArgs := rest[0], rest[1:]
	host := hostOf(target)

	adbLocal, fbLocal, err := localPorts(o)
	if err != nil {
		return err
	}

	if *logPath == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			cache = os.TempDir()
		}
		name := strings.Map(func(r rune) rune {
			if r == '/' || r == ':' || r == '\\' {
				return '_'
			}
			return r
		}, host)
		*logPath = filepath.Join(cache, "radb", "ssh-"+name+".log")
	}
	if err := os.MkdirAll(filepath.Dir(*logPath), 0o700); err != nil {
		return fmt.Errorf("cannot create the log directory: %w", err)
	}
	logFile, err := os.OpenFile(*logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("cannot open the log file: %w", err)
	}
	defer logFile.Close()
	term := &gate{w: stderr}
	log := newLoggerTo(io.MultiWriter(logFile, term), *verbose)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	local, err := startLocal(ctx, o, log, stopper(log, cancel))
	if err != nil {
		return err
	}

	dir, err := os.MkdirTemp("", "radb-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	mux := filepath.Join(dir, "mux")

	t := newTunnel(log, target, sshArgs, *adbPort, adbLocal, *fbPort, fbLocal, *takeover)
	// The shell rides the tunnel's connection, so there is one login, not two.
	t.ControlPath = mux
	if *list {
		t.WhileUp, t.WhileUpFor = fastbootListing(*fbPort), "fastboot devices"
	}
	up := make(chan struct{})
	t.Up = func(first bool) {
		if first {
			log.Info("link is up", "to", target)
			close(up)
		} else {
			log.Info("link re-established", "to", target)
		}
	}
	tunnel := make(chan error, 1)
	go func() { tunnel <- t.Run(ctx) }()

	select {
	case <-up:
	case err := <-tunnel:
		return err
	case err := <-local.errs:
		return err
	case <-ctx.Done():
		<-tunnel
		return nil
	}

	fmt.Fprintf(stderr, "\nradb: adb and fastboot on %s now drive the device attached here, until you log out.\n"+
		"radb: what crosses the link is logged to %s\n", host, *logPath)
	// Said here because, once the shell has the screen, the log's own remark
	// about it goes only to the file.
	if len(local.devices()) == 0 {
		fmt.Fprintf(stderr, "radb: no device is attached here yet, in Android or in the bootloader. "+
			"The link is up regardless and will carry one as soon as it appears.\n")
	}
	fmt.Fprintln(stderr)
	term.set(true)

	// adb takes its server from the environment, and so does fastboot: with
	// FASTBOOT_DEVICE set, the stock binary needs no -s. RADB_FASTBOOT is the
	// same address under the name the rfastboot shim reads, for a fastboot too
	// old to know the variable.
	//
	// The command is run by whatever the account's login shell is, so it is
	// kept to what bash, zsh, fish and csh all read the same way: exec, env,
	// and a single-quoted script handed to sh. That script then becomes the
	// login shell proper, so the session has the PATH a normal login would.
	command := fmt.Sprintf("exec env ADB_SERVER_SOCKET=tcp:127.0.0.1:%[1]d ANDROID_ADB_SERVER_PORT=%[1]d "+
		"FASTBOOT_DEVICE=tcp:127.0.0.1:%[2]d "+
		"RADB_FASTBOOT=tcp:127.0.0.1:%[2]d sh -c 'exec \"${SHELL:-/bin/sh}\" -l'", *adbPort, *fbPort)

	var shellArgs []string
	if _, err := os.Stat(mux); err == nil {
		shellArgs = append(shellArgs, "-o", "ControlMaster=no", "-o", "ControlPath="+mux)
	} else {
		// No shared connection to ride (an ssh without the feature), so this
		// is a second connection of its own.
		log.Warn("the tunnel's ssh offers no shared connection; the shell will log in separately")
	}
	shellArgs = append(shellArgs, sshArgs...)
	if isTTY(stdin) {
		shellArgs = append(shellArgs, "-t")
	}
	shellArgs = append(shellArgs, target, command)

	cmd := exec.CommandContext(ctx, "ssh", shellArgs...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	// If the link goes first, ask the shell's ssh to leave rather than killing
	// it: killed outright, it would not put the terminal back out of raw mode.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 3 * time.Second
	runErr := cmd.Run()
	linkWentFirst := ctx.Err() != nil

	term.set(false)
	cancel()
	select {
	case <-tunnel:
	case <-time.After(5 * time.Second):
		log.Warn("ssh has not exited; a forward may linger on the remote briefly")
	}

	if linkWentFirst {
		fmt.Fprintf(stderr, "\nradb: the link to %s went down and took the session with it; see %s\n", host, *logPath)
		return exitCode(1)
	}
	fmt.Fprintf(stderr, "radb: session over; %s can no longer reach the device.\n", host)
	var ee *exec.ExitError
	if errors.As(runErr, &ee) {
		return exitCode(ee.ExitCode())
	}
	return runErr
}
