// Command radb lends a locally attached Android device to a remote machine, so
// that stock adb and fastboot running there drive it as if it were plugged in.
//
// adb needs no protocol work: its client already talks to a remote server over
// TCP, so tunnelling port 5037 and pointing ADB_SERVER_SOCKET at it is enough.
// fastboot has no client/server split, but it does know how to reach a
// bootloader over TCP, so radb speaks that protocol and relays it to USB.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/306bobby-android/radb/internal/adbproxy"
	"github.com/306bobby-android/radb/internal/fastboot"
	"github.com/306bobby-android/radb/internal/remote"
)

const usage = `radb lends a USB-attached Android device to a remote machine, so that stock
adb and fastboot running there drive it as if it were plugged in.

Run on the machine with the device plugged in:
  radb ssh USER@HOST         log in to HOST with the device lent to that session
  radb link USER@HOST        lend the device without a shell, until stopped
  radb serve                 only the local half, for tunnelling some other way
  radb devices               list the devices visible here, in either mode
  radb doctor                check each part of the setup and say what is wrong

Run anywhere:
  radb remote-env            print the shell setup for the remote machine

The everyday way in is radb ssh me@build-box, in place of ssh: adb and fastboot
in that shell drive the device here, and logging out takes the link down.
radb link is the same link with no shell attached, for an agent or a build to
use. Use "radb COMMAND -h" for the flags of a command.
`

func main() {
	log := newLogger(false)

	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "ssh":
		err = sshSession(ctx, os.Args[2:], os.Stdin, os.Stdout, os.Stderr)
	case "link":
		err = link(ctx, os.Args[2:], log)
	case "serve":
		err = serve(ctx, os.Args[2:], log)
	case "devices":
		err = devices()
	case "doctor":
		err = doctor(os.Args[2:])
	case "remote-env":
		err = remoteEnv(os.Args[2:])
	case "-h", "--help", "help":
		fmt.Print(usage)
		return
	default:
		fmt.Fprintf(os.Stderr, "radb: unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
	var code exitCode
	if errors.As(err, &code) {
		// The session already said whatever there was to say.
		os.Exit(int(code))
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "radb: %v\n", err)
		os.Exit(1)
	}
}

// localOpts configures the half of radb that runs on the machine holding the
// device: the fastboot bridge, the adb proxy, and the adb server behind it.
type localOpts struct {
	fastbootAddr string
	proxyAddr    string
	upstream     string
	serial       string
	timeout      time.Duration
	idle         time.Duration
	startADB     bool
	adbBin       string
	inject       bool
	remoteStop   bool
}

// bindLocalFlags registers the options that serve and link share.
func bindLocalFlags(fs *flag.FlagSet, o *localOpts) {
	fs.StringVar(&o.fastbootAddr, "addr", fmt.Sprintf("127.0.0.1:%d", remote.DefaultFastbootPort),
		"address for the fastboot bridge; loopback is right when a tunnel carries it")
	fs.StringVar(&o.proxyAddr, "adb-proxy", fmt.Sprintf("127.0.0.1:%d", remote.DefaultProxyPort),
		"address for the adb proxy the tunnel points at; empty to skip it")
	fs.StringVar(&o.upstream, "adb-upstream", fmt.Sprintf("127.0.0.1:%d", remote.DefaultADBPort),
		"the real adb server the proxy forwards to")
	fs.StringVar(&o.serial, "s", "", "USB serial of the bootloader to bridge, when several are attached")
	fs.DurationVar(&o.timeout, "timeout", 10*time.Minute, "bound on a single USB transfer")
	fs.DurationVar(&o.idle, "idle", 20*time.Minute,
		"exit after this long with nothing using it, or with no device attached; 0 never gives up")
	fs.BoolVar(&o.remoteStop, "remote-shutdown", true,
		"let the remote side stop radb with \"adb connect "+adbproxy.ShutdownHost+"\"")
	fs.BoolVar(&o.startADB, "adb", true, "also make sure the local adb server is running")
	fs.StringVar(&o.adbBin, "adb-bin", "",
		"program to start the local adb server with (default: adb if installed, else adbgo)")
	fs.BoolVar(&o.inject, "inject", true,
		"let the proxy explain states that would otherwise be an empty \"adb devices\"")
}

// startLocal brings up the bridge and the proxy. The ports are bound before it
// returns, so a port already in use is reported straight away rather than after
// a tunnel has been built around it. The returned channel carries the first
// failure from either component.
//
// stop is how anything here asks the whole of radb to come down: an idle
// timeout, or a remote client that asked.
func startLocal(ctx context.Context, o localOpts, log *slog.Logger, stop func(string)) (*localHalf, error) {
	if o.startADB {
		// adb listens on 127.0.0.1:5037 by default, which is what the proxy
		// forwards to, so there is nothing to configure -- just make sure it is
		// up before a remote client comes looking.
		tool, err := findADBTool(o.adbBin)
		if err != nil {
			return nil, err
		}
		port := strconv.Itoa(remote.DefaultADBPort)
		if _, p, err := net.SplitHostPort(o.upstream); err == nil {
			port = p
		}
		log.Info("making sure the local adb server is running", "addr", o.upstream, "with", tool.Name())
		if out, err := tool.startServer(port).CombinedOutput(); err != nil {
			log.Warn(tool.startHint()+" failed; carrying on in case a server is up anyway",
				"err", err, "output", strings.TrimSpace(string(out)))
		}
	}

	fbLn, err := net.Listen("tcp", o.fastbootAddr)
	if err != nil {
		return nil, listenError("fastboot bridge", "-addr", o.fastbootAddr, err)
	}

	b := &fastboot.Bridge{Serial: o.serial, Timeout: o.timeout, Log: log}
	errs := make(chan error, 2)

	// A device sitting in the bootloader is invisible to adb, which is why a
	// remote `adb devices` goes quiet at exactly the moment you most want to
	// know what happened to it. The watcher is also the only notice this end
	// gets that a device went into fastboot mode at all.
	usb := &fastboot.Watcher{Log: log, Skip: b.InUse}
	go usb.Run(ctx)

	p := &adbproxy.Proxy{
		Upstream:    o.upstream,
		Log:         log,
		Inject:      o.inject,
		Bootloaders: usb.Present,
		Idle:        o.idle,
	}
	if o.remoteStop {
		p.Shutdown = stop
	}
	// Tracking runs whether or not the proxy is serving: it is an ordinary
	// client of the adb server, and it is what turns a device being plugged in
	// or unplugged into a line in this log.
	go p.Track(ctx)

	if o.proxyAddr != "" {
		pLn, err := net.Listen("tcp", o.proxyAddr)
		if err != nil {
			fbLn.Close()
			return nil, listenError("adb proxy", "-adb-proxy", o.proxyAddr, err)
		}
		log.Info("adb proxy listening", "addr", pLn.Addr().String(), "upstream", o.upstream)
		go func() { errs <- p.Serve(ctx, pLn) }()
	}

	log.Info("fastboot bridge listening", "addr", fbLn.Addr().String())
	go func() { errs <- b.Serve(ctx, fbLn) }()

	if o.idle > 0 {
		log.Info("idle timeout armed", "after", o.idle)
	}
	w := &idleWatch{
		After: o.idle,
		Parts: []component{p, b},
		Devices: func() []string {
			return append(p.Devices(), usb.Present()...)
		},
		Log:  log,
		Stop: stop,
	}
	go w.Run(ctx)

	// Both device lists arrive on their own moments after starting. If they
	// come back empty, say so once: radb waiting silently for a phone looks
	// the same as radb working.
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
		if len(w.Devices()) == 0 {
			log.Warn("no device is visible yet, in Android or in the bootloader; waiting for one. " +
				"Check the cable and that USB debugging is switched on")
		}
	}()

	return &localHalf{errs: errs, devices: w.Devices}, nil
}

// localHalf is the running bridge and proxy, as their caller sees them.
type localHalf struct {
	// errs carries the first failure from either component.
	errs <-chan error
	// devices lists what is attached right now, in either mode.
	devices func() []string
}

// listenError explains a port that could not be bound, which nearly always
// means a second radb.
func listenError(what, flagName, addr string, err error) error {
	if errors.Is(err, syscall.EADDRINUSE) {
		return fmt.Errorf("the %s cannot listen on %s: the port is in use, most likely by another radb "+
			"already running here (radb doctor will say). Stop that one, or move this one with %s",
			what, addr, flagName)
	}
	return fmt.Errorf("the %s cannot listen on %s: %w", what, addr, err)
}

// serve runs only the local half. Use it when something other than radb -- a
// VPN, a hand-rolled tunnel, a systemd unit -- carries the ports.
func serve(ctx context.Context, args []string, log *slog.Logger) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	var o localOpts
	bindLocalFlags(fs, &o)
	verbose := fs.Bool("v", false, "also log bootloader progress lines and adb bookkeeping")
	fs.Parse(args)
	if *verbose {
		log = newLogger(true)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	local, err := startLocal(ctx, o, log, stopper(log, cancel))
	if err != nil {
		return err
	}
	errs := local.errs
	log.Info("serving; nothing carries these ports to another machine until you tunnel them " +
		"(radb link USER@HOST -serve=false does it over ssh)")
	select {
	case <-ctx.Done():
		return nil
	case err := <-errs:
		return err
	}
}

// stopper turns a request to stop -- an idle timeout, a remote client -- into
// the cancellation that unwinds everything radb is holding open, the ssh tunnel
// included.
func stopper(log *slog.Logger, cancel context.CancelFunc) func(string) {
	return func(reason string) {
		log.Warn("radb is shutting down", "reason", reason)
		cancel()
	}
}

// portOf pulls the port number out of a host:port address.
func portOf(addr string) (int, error) {
	if addr == "" {
		return 0, errors.New("no address given")
	}
	_, p, err := net.SplitHostPort(addr)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(p)
}

// devices lists what is attached here in either mode, which is two questions:
// adb's server knows the devices running Android, and only USB knows the ones
// sitting in a bootloader.
func devices() error {
	addr := fmt.Sprintf("127.0.0.1:%d", remote.DefaultADBPort)
	fmt.Println("In Android (adb):")
	if conn, err := net.DialTimeout("tcp", addr, 2*time.Second); err != nil {
		fmt.Printf("  no adb server is running on %s to ask; adb start-server (or adbgo server start) brings one up\n", addr)
	} else {
		ok, body, err := adbproxy.Ask(conn, "host:devices-l")
		conn.Close()
		switch lines := strings.Fields(body); {
		case err != nil:
			fmt.Printf("  the adb server on %s did not answer: %v\n", addr, err)
		case !ok:
			fmt.Printf("  the adb server on %s refused: %s\n", addr, body)
		case len(lines) == 0:
			fmt.Println("  none")
		default:
			for _, l := range strings.Split(strings.TrimSpace(body), "\n") {
				fmt.Printf("  %s\n", l)
			}
		}
	}

	fmt.Println("In the bootloader (fastboot):")
	list, err := fastboot.List()
	if err != nil {
		return fmt.Errorf("could not enumerate USB: %w", err)
	}
	if len(list) == 0 {
		fmt.Println("  none")
	}
	for _, d := range list {
		fmt.Printf("  %-24s usb:%s\n", d.Serial, d.Path)
	}
	return nil
}

func remoteEnv(args []string) error {
	fs := flag.NewFlagSet("remote-env", flag.ExitOnError)
	adbPort := fs.Int("adb-port", remote.DefaultADBPort, "adb server port on the remote side")
	fbPort := fs.Int("fastboot-port", remote.DefaultFastbootPort, "fastboot bridge port on the remote side")
	fs.Parse(args)

	fmt.Printf(`# radb: source this on the remote machine.

# adb's client speaks to a server over TCP, so this is all adb needs.
export ADB_SERVER_SOCKET=tcp:127.0.0.1:%d
# adbgo reads the port from here instead (stock adb understands it too).
export ANDROID_ADB_SERVER_PORT=%d

# fastboot and fastbootgo read their device from the environment too.
export FASTBOOT_DEVICE=tcp:127.0.0.1:%d

# A fastboot too old to know FASTBOOT_DEVICE takes the device on the command
# line instead. Either pass it yourself:
#     fastboot -s "$RADB_FASTBOOT" getvar product
# or copy radb/shim/rfastboot onto your PATH and use that:
#     rfastboot getvar product
export RADB_FASTBOOT=tcp:127.0.0.1:%d

# When you are done, this stops radb on the device host -- the tunnel and both
# bridges with it. It is an ordinary adb command; radb answers it instead of
# the adb server. adbgo connect does the same.
#     adb connect %s
`, *adbPort, *adbPort, *fbPort, *fbPort, adbproxy.ShutdownHost)
	return nil
}
