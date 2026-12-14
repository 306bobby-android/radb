// Package remote sets up the link between the machine holding the device and
// the machine running the tools.
package remote

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Default ports. 5037 is adb's own server port; 5554 is the port stock fastboot
// assumes when you write `-s tcp:host` without one.
const (
	DefaultADBPort      = 5037
	DefaultFastbootPort = 5554
	// DefaultProxyPort is where radb's adb proxy listens on the device host.
	// The real adb server keeps 5037 to itself, so anything local is
	// unaffected; only the tunnel is pointed at the proxy.
	DefaultProxyPort = 5038
)

// A Forward maps a port on the remote server's loopback to one on this machine.
type Forward struct {
	// Name says what the port carries, for messages: "adb", "fastboot".
	Name   string
	Remote int
	Local  int

	// Evict is tried when the remote port turns out to be taken already. It is
	// handed a way to talk to whatever holds the port, and returns nil once the
	// port should be free, after which the tunnel is retried straight away.
	// Nil means nothing may be evicted and the conflict is simply reported.
	Evict func(ctx context.Context, holder *Probe) error

	// Advice is appended to the report of a conflict that was not resolved.
	Advice string
}

func (f Forward) String() string { return fmt.Sprintf("%s:%d->%d", f.Name, f.Remote, f.Local) }

// Tunnel keeps an ssh reverse forward alive, so that connecting to a port on
// the remote server's loopback reaches the matching port on this machine.
type Tunnel struct {
	// Target is the ssh destination, e.g. "bobby@build-box".
	Target string
	// Forwards are the reverse forwards to keep open. The first is the one the
	// link is verified through.
	Forwards []Forward
	// Args are extra options handed to ssh, e.g. []string{"-p", "2222"}.
	Args []string
	Log  *slog.Logger

	// ControlPath, when set, makes the tunnel's ssh a connection-sharing
	// master on that socket, so that a further ssh to the same host -- an
	// interactive session, say -- can ride the connection already made instead
	// of authenticating again.
	ControlPath string

	// Check is run each time ssh comes up, with a way to connect to the first
	// forward's port as the remote machine sees it. It is the difference
	// between "ssh is running" and "a tool over there would reach us".
	Check func(ctx context.Context, link *Probe) error

	// Up is called once the link is established; first is true the first time
	// and false for every reconnection after it.
	Up func(first bool)

	// WhileUp is an sh script run on the remote machine each time the link
	// comes up. Its stdin reaches end of file when the link goes, however it
	// goes, so a script that ends with "cat >/dev/null" and then tidies up
	// undoes its own work even if radb is killed. It rides the tunnel's
	// connection and so needs ControlPath. It must hold no single quote.
	WhileUp string
	// WhileUpFor says what the script is for, should it fail.
	WhileUpFor string
}

// attend runs WhileUp for as long as master, the tunnel's ssh, lasts.
func (t *Tunnel) attend(ctx context.Context, master *proc) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-master.done:
			cancel()
		case <-ctx.Done():
		}
	}()

	args := []string{"-o", "ControlMaster=no", "-o", "ControlPath=" + t.ControlPath}
	args = append(args, t.Args...)
	// The account's login shell runs this, so it is kept to what bash, zsh,
	// fish and csh all read the same way.
	args = append(args, "-T", t.Target, "exec sh -c '"+t.WhileUp+"'")
	cmd := exec.CommandContext(ctx, "ssh", args...)
	r, w, err := os.Pipe()
	if err != nil {
		t.Log.Warn("could not start the remote helper", "for", t.WhileUpFor, "err", err)
		return
	}
	defer w.Close()
	var out strings.Builder
	cmd.Stdin, cmd.Stdout, cmd.Stderr = r, &out, &out
	err = cmd.Start()
	r.Close()
	if err == nil {
		err = cmd.Wait()
	}
	// The script is meant to outlast everything but the link. If the link is
	// on its way down, give that a moment to show before calling this a fault.
	select {
	case <-ctx.Done():
		return
	case <-time.After(time.Second):
	}
	t.Log.Warn("a helper on the remote machine stopped early; the link itself is unaffected",
		"for", t.WhileUpFor, "err", err, "said", strings.TrimSpace(out.String()))
}

// A Probe reaches one port on the remote machine's loopback, through ssh.
type Probe struct {
	sock string
	ssh  *proc
}

// Dial opens a connection to the probed port. A port nothing is listening on
// does not fail here: ssh accepts the connection and closes it once the far
// end refuses, so that case shows up as EOF and Refused reporting true.
func (p *Probe) Dial() (net.Conn, error) {
	return net.DialTimeout("unix", p.sock, 5*time.Second)
}

// Refused reports whether the remote end turned a connection away because
// nothing is listening on the port.
func (p *Probe) Refused() bool { return p.said("open failed", "refused") }

// Prohibited reports whether the remote sshd declined to forward at all.
func (p *Probe) Prohibited() bool { return p.said("open failed", "prohibited") }

// said looks for a line of ssh's stderr holding every one of words. ssh reports
// a failed channel a moment after it closes the connection, so the line is
// given a little time to arrive.
func (p *Probe) said(words ...string) bool {
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		for _, line := range p.ssh.output() {
			found := true
			for _, w := range words {
				if !strings.Contains(strings.ToLower(line), w) {
					found = false
				}
			}
			if found {
				return true
			}
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// proc is one running ssh, with what it has printed so far.
type proc struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error

	mu    sync.Mutex
	lines []string
}

func (p *proc) output() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.lines...)
}

// waitFor blocks until path exists, which for a forwarded socket means ssh has
// authenticated and is forwarding. It reports false if ssh exits first.
func (p *proc) waitFor(ctx context.Context, path string) bool {
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-p.done:
			return false
		case <-t.C:
		}
	}
}

// start runs ssh with the given forwarding options. What ssh prints is relayed
// to the log at level, line by line, and kept for inspection.
func (t *Tunnel) start(ctx context.Context, forwarding []string, level slog.Level, controlPath string) (*proc, error) {
	// ssh keeps the first value it is given for an option, so the caller's own
	// arguments go first and win over the defaults below.
	//
	// The exception is the log level, which leads. What ssh prints is how a
	// refused port is told from a rejected key, so a quiet setting in the
	// caller's ssh config cannot be allowed to hide it.
	args := []string{"-o", "LogLevel=INFO"}
	// So does connection sharing. Left to the caller's config, this ssh could
	// become a client of a master that is already running, and a forward asked
	// for through a master belongs to the master: it would outlive radb and
	// hold the remote port against the next link.
	if controlPath != "" {
		args = append(args, "-o", "ControlMaster=yes", "-o", "ControlPath="+controlPath)
	} else {
		args = append(args, "-o", "ControlPath=none")
	}
	args = append(args, t.Args...)
	args = append(args,
		"-N", // no remote command, just the forwards
		// Fail if a remote port cannot be bound, rather than sitting there
		// looking connected but forwarding nothing.
		"-o", "ExitOnForwardFailure=yes",
		"-o", "ConnectTimeout=20",
		// Notice a dead link within about a minute instead of hanging on a
		// half-open TCP connection.
		"-o", "ServerAliveInterval=20",
		"-o", "ServerAliveCountMax=3",
	)
	args = append(args, forwarding...)
	args = append(args, t.Target)

	cmd := exec.CommandContext(ctx, "ssh", args...)
	// Ask ssh to close the connection rather than killing it outright, so the
	// server drops the forwards straight away instead of waiting to notice a
	// dead peer. WaitDelay is the backstop if it ignores that.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 3 * time.Second
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil, errors.New("ssh is not on PATH; radb uses the OpenSSH client to carry the link")
		}
		return nil, fmt.Errorf("start ssh: %w", err)
	}

	p := &proc{cmd: cmd, done: make(chan struct{})}
	go func() {
		// Prompts for a password or a host key go to the terminal directly, so
		// reading stderr by the line holds nothing back that needs answering.
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			p.mu.Lock()
			p.lines = append(p.lines, line)
			p.mu.Unlock()
			t.Log.Log(ctx, level, "ssh: "+line)
		}
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

// probe opens a short-lived ssh session forwarding to port on the remote
// loopback, and runs fn with it.
func (t *Tunnel) probe(ctx context.Context, port int, fn func(context.Context, *Probe) error) error {
	dir, err := os.MkdirTemp("", "radb-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "probe")

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The refusals this session provokes are the answer being looked for, not
	// news, so its chatter is kept out of the normal log.
	p, err := t.start(ctx, []string{"-L", fmt.Sprintf("%s:127.0.0.1:%d", sock, port)}, slog.LevelDebug, "")
	if err != nil {
		return err
	}
	defer func() {
		cancel()
		<-p.done
	}()
	if !p.waitFor(ctx, sock) {
		return fmt.Errorf("could not open a second ssh session to %s to look at port %d", t.Target, port)
	}
	return fn(ctx, &Probe{sock: sock, ssh: p})
}

// outcome is how one ssh session ended.
type outcome struct {
	up     bool          // the link was established before it ended
	lasted time.Duration // how long ssh ran
	taken  []int         // remote ports ssh could not bind
	err    error         // why ssh could not be run at all
	code   int           // ssh's exit code
}

var forwardFailed = regexp.MustCompile(`remote port forwarding failed for listen port (\d+)`)

// session runs ssh once, from connecting to exiting.
func (t *Tunnel) session(ctx context.Context, first bool) outcome {
	dir, err := os.MkdirTemp("", "radb-")
	if err != nil {
		return outcome{err: err}
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "probe")

	var fwd []string
	for _, f := range t.Forwards {
		fwd = append(fwd, "-R", fmt.Sprintf("127.0.0.1:%d:127.0.0.1:%d", f.Remote, f.Local))
	}
	// A forward in the other direction, onto the port just handed to the remote
	// side. Going out and back in through it is the only way to see the link
	// the way a tool on the remote machine will.
	fwd = append(fwd, "-L", fmt.Sprintf("%s:127.0.0.1:%d", sock, t.Forwards[0].Remote))

	start := time.Now()
	if t.ControlPath != "" {
		os.Remove(t.ControlPath) // a socket left by a session that died would stop ssh binding it
	}
	p, err := t.start(ctx, fwd, slog.LevelInfo, t.ControlPath)
	if err != nil {
		return outcome{err: err}
	}

	var up atomic.Bool
	go func() {
		if !p.waitFor(ctx, sock) {
			return
		}
		if t.Check != nil {
			if err := t.Check(ctx, &Probe{sock: sock, ssh: p}); err != nil {
				// ssh sets its own listeners up before it hears whether the
				// remote ones were granted, so a check can fail simply because
				// ssh is about to exit over a port it could not have. That
				// exit explains itself; only a failure that outlives it is ours.
				select {
				case <-p.done:
					return
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
				t.Log.Warn("ssh is connected, but going through it did not reach this radb", "problem", err)
			}
		}
		up.Store(true)
		if t.WhileUp != "" && t.ControlPath != "" {
			go t.attend(ctx, p)
		}
		if t.Up != nil {
			t.Up(first)
		}
	}()

	<-p.done
	out := outcome{up: up.Load(), lasted: time.Since(start)}
	var ee *exec.ExitError
	if errors.As(p.err, &ee) {
		out.code = ee.ExitCode()
	}
	for _, line := range p.output() {
		if m := forwardFailed.FindStringSubmatch(line); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				out.taken = append(out.taken, n)
			}
		}
	}
	return out
}

// Run holds the tunnel open until ctx is cancelled.
//
// A link that has worked is rebuilt, with backoff, for as long as it keeps
// dropping. One that has never worked is given up on at the first failure: a
// mistyped host or a rejected key will not get better by being retried, and the
// operator is still sitting at the terminal to be told.
func (t *Tunnel) Run(ctx context.Context) error {
	const (
		minWait = time.Second
		maxWait = 30 * time.Second
		// A session that lasted this long counts as healthy, so the next
		// failure starts backing off from scratch.
		stable = time.Minute
	)
	if len(t.Forwards) == 0 {
		return errors.New("no ports to forward")
	}
	wait := minWait
	everUp := false
	// evicted is set once an eviction has been tried and cleared when a link
	// comes up, so that a port which will not stay free is reported rather
	// than fought over in a loop.
	evicted := false

	for ctx.Err() == nil {
		t.Log.Info("connecting", "to", t.Target, "forwards", fmt.Sprint(t.Forwards))
		out := t.session(ctx, !everUp)
		if ctx.Err() != nil {
			return nil
		}
		if out.err != nil {
			return out.err
		}
		if out.up {
			everUp, evicted = true, false
			if out.lasted >= stable {
				wait = minWait
			}
		}

		var problem error
		switch {
		case len(out.taken) > 0:
			f := t.forward(out.taken[0])
			if f.Evict != nil && !evicted {
				evicted = true
				err := t.probe(ctx, f.Remote, f.Evict)
				if ctx.Err() != nil {
					return nil
				}
				if err == nil {
					continue // the port should be free now; go straight back in
				}
				problem = err
			} else if f.Evict != nil {
				problem = fmt.Errorf("port %d on %s was taken again as soon as it had been freed; "+
					"something there keeps restarting whatever holds it (an IDE with adb integration does this)",
					f.Remote, t.Target)
			} else {
				problem = fmt.Errorf("ssh could not bind port %d on %s for %s: something there already holds it, "+
					"or its sshd does not allow remote forwarding (AllowTcpForwarding)", f.Remote, t.Target, f.Name)
			}
			if f.Advice != "" {
				problem = fmt.Errorf("%w. %s", problem, f.Advice)
			}
		case out.up:
			t.Log.Warn("the link dropped", "to", t.Target, "after", out.lasted.Round(time.Second))
		default:
			problem = fmt.Errorf("ssh to %s exited with status %d before the link came up", t.Target, out.code)
		}

		if !everUp {
			if problem == nil {
				problem = fmt.Errorf("ssh to %s ended before the link came up", t.Target)
			}
			return fmt.Errorf("%w (what ssh itself said is above)", problem)
		}
		if problem != nil {
			t.Log.Warn("could not re-establish the link", "problem", problem)
		}

		t.Log.Info("reconnecting", "in", wait)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
		if wait *= 2; wait > maxWait {
			wait = maxWait
		}
	}
	return nil
}

// forward finds the forward for a remote port ssh complained about.
func (t *Tunnel) forward(remotePort int) Forward {
	for _, f := range t.Forwards {
		if f.Remote == remotePort {
			return f
		}
	}
	return Forward{Name: "port", Remote: remotePort}
}
