package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/306bobby-android/radb/internal/adbproxy"
	"github.com/306bobby-android/radb/internal/remote"
)

// link is the whole thing in one command: the local half plus the ssh reverse
// tunnel that carries it to the remote machine.
func link(ctx context.Context, args []string, log *slog.Logger) error {
	fs := flag.NewFlagSet("link", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), "usage: radb link [flags] USER@HOST [ssh options]\n\n"+
			"Lends the device attached here to HOST. Anything after the destination is\n"+
			"handed to ssh, e.g. radb link me@build-box -p 2222\n\n")
		fs.PrintDefaults()
	}
	var o localOpts
	bindLocalFlags(fs, &o)
	adbPort := fs.Int("adb-port", remote.DefaultADBPort, "port the remote side should use for adb")
	fbPort := fs.Int("fastboot-port", remote.DefaultFastbootPort, "port the remote side should use for fastboot")
	withServe := fs.Bool("serve", true, "also run the bridge and proxy here; -serve=false if they already run")
	takeover := fs.Bool("takeover", true,
		"stop an adb server already running on the remote machine when it holds the adb port")
	list := fs.Bool("fastboot-list", true, fastbootListUsage)
	verbose := fs.Bool("v", false, "also log bootloader progress lines, adb bookkeeping and ssh probing")
	fs.Parse(args)
	if *verbose {
		log = newLogger(true)
	}

	rest := fs.Args()
	if len(rest) == 0 {
		return errors.New("link needs an ssh destination, e.g. radb link me@build-box")
	}
	target := rest[0]
	host := hostOf(target)

	adbLocal, fbLocal, err := localPorts(o)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	errs := make(chan error, 2)
	if *withServe {
		local, err := startLocal(ctx, o, log, stopper(log, cancel))
		if err != nil {
			return err
		}
		go func() { errs <- <-local.errs }()
	}

	t := newTunnel(log, target, rest[1:], *adbPort, adbLocal, *fbPort, fbLocal, *takeover)
	if *list {
		dir, err := os.MkdirTemp("", "radb-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		t.ControlPath = filepath.Join(dir, "mux")
		t.WhileUp, t.WhileUpFor = fastbootListing(*fbPort), "fastboot devices"
	}
	t.Up = func(first bool) {
		if !first {
			log.Info("link re-established", "to", target)
			return
		}
		log.Info("link is up", "to", target)
		fmt.Fprint(os.Stderr, banner(host, *adbPort, *fbPort, o))
	}
	tunnel := make(chan error, 1)
	go func() { tunnel <- t.Run(ctx) }()

	select {
	case err := <-errs:
		return err
	case err := <-tunnel:
		return err
	case <-ctx.Done():
	}

	// Shutting down: give ssh time to go away first. Exiting ahead of it
	// orphans it still holding the forwards, and the next link cannot bind
	// them until the server notices and lets go.
	select {
	case <-tunnel:
	case <-time.After(5 * time.Second):
		log.Warn("ssh has not exited; a forward may linger on the remote briefly")
	}
	return nil
}

// hostOf drops the user from an ssh destination, for messages.
func hostOf(target string) string { return target[strings.LastIndex(target, "@")+1:] }

// localPorts works out which ports on this machine the tunnel should lead to.
func localPorts(o localOpts) (adb, fastboot int, err error) {
	// The remote keeps the ports its tools expect; locally they land on
	// whatever this process is actually listening on.
	adb, err = portOf(o.proxyAddr)
	if err != nil {
		// With the proxy off, the tunnel has to reach the adb server itself.
		if adb, err = portOf(o.upstream); err != nil {
			return 0, 0, fmt.Errorf("cannot tell which local port carries adb: %w", err)
		}
	}
	if fastboot, err = portOf(o.fastbootAddr); err != nil {
		return 0, 0, fmt.Errorf("cannot tell which local port carries fastboot: %w", err)
	}
	return adb, fastboot, nil
}

// newTunnel describes the ssh tunnel that carries both ports to target.
func newTunnel(log *slog.Logger, target string, sshArgs []string,
	adbPort, adbLocal, fbPort, fbLocal int, takeover bool) *remote.Tunnel {
	host := hostOf(target)
	adb := remote.Forward{Name: "adb", Remote: adbPort, Local: adbLocal}
	if takeover {
		adb.Evict = evictADB(log, host, adbPort)
		adb.Advice = "-adb-port N gives this link a port of its own instead"
	} else {
		adb.Advice = fmt.Sprintf("If it is an adb server, `adb kill-server` on %s frees the port, "+
			"and leaving -takeover on does that for you", host)
	}
	fb := remote.Forward{Name: "fastboot", Remote: fbPort, Local: fbLocal,
		Advice: "-fastboot-port N moves the bridge to a free one"}
	if fbPort == remote.DefaultFastbootPort {
		fb.Advice += fmt.Sprintf(" (%d is also the Android emulator's console port, so an emulator on %s would hold it)",
			fbPort, host)
	}
	return &remote.Tunnel{
		Target:   target,
		Forwards: []remote.Forward{adb, fb},
		Args:     sshArgs, // anything further goes straight to ssh
		Log:      log,
		Check:    checkLink,
	}
}

const fastbootListUsage = "list the device in \"fastboot devices\" on the remote machine, " +
	"by an entry in its ~/.fastboot/devices for as long as the link is up"

// fastbootListing is the script, for Tunnel.WhileUp, that makes the bridge show
// up in `fastboot devices` on the remote machine.
//
// fastboot lists USB devices plus the addresses in ~/.fastboot/devices, which
// is where `fastboot connect` records them. FASTBOOT_DEVICE is not consulted
// for the list, so without an entry there the device takes commands but is
// never shown.
//
// Each link leaves a marker named for its pid, and the entry goes only when
// the last live one does: a link that has reconnected must not have the entry
// pulled from under it when the remote end finally notices the old one died.
func fastbootListing(port int) string {
	return fmt.Sprintf(`d=$HOME/.fastboot; f=$d/devices; a=tcp:127.0.0.1:%[1]d; m=$d/.radb-%[1]d; `+
		`mkdir -p "$d" && : > "$m.$$" || exit 1; `+
		`grep -qxF "$a" "$f" 2>/dev/null || echo "$a" >> "$f" || exit 1; `+
		`cat > /dev/null; `+
		`rm -f "$m.$$"; `+
		`for x in "$m".*; do [ -e "$x" ] || continue; kill -0 "${x##*.}" 2>/dev/null && exit 0; rm -f "$x"; done; `+
		`grep -vxF "$a" "$f" > "$f.radb"; cat "$f.radb" > "$f"; rm -f "$f.radb"`, port)
}

// banner tells the operator what to type on the other machine, at the one
// moment they are looking and it is certain to work.
func banner(host string, adbPort, fbPort int, o localOpts) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\nThe device attached here can now be driven from %s:\n\n", host)
	fmt.Fprintf(&b, "    export ADB_SERVER_SOCKET=tcp:127.0.0.1:%d\n", adbPort)
	fmt.Fprintf(&b, "    export ANDROID_ADB_SERVER_PORT=%d     # the same, for adbgo\n", adbPort)
	fmt.Fprintf(&b, "    export FASTBOOT_DEVICE=tcp:127.0.0.1:%d\n", fbPort)
	fmt.Fprintf(&b, "    adb devices\n")
	fmt.Fprintf(&b, "    fastboot getvar product\n")
	if o.remoteStop {
		fmt.Fprintf(&b, "    adb connect %s        # ends this link from there\n", adbproxy.ShutdownHost)
	}
	b.WriteString("\nradb ssh USER@HOST does all of this and opens the shell for you.")
	b.WriteString("\nCtrl-C here ends it too")
	if o.idle > 0 {
		fmt.Fprintf(&b, ", as does %s with nothing using it or no device attached", short(o.idle))
	}
	b.WriteString(".\nEvery command that crosses the link is logged below.\n\n")
	return b.String()
}

// checkLink goes out through ssh and back in through the forwarded adb port, to
// confirm that an adb client on the remote machine would be answered.
func checkLink(_ context.Context, link *remote.Probe) error {
	conn, err := link.Dial()
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := adbproxy.Version(conn); err != nil {
		return fmt.Errorf("no adb server answered on this end of the tunnel "+
			"(with -serve=false, is radb serve running?): %w", err)
	}
	return nil
}

// What can turn out to be holding the remote adb port.
type holder int

const (
	holderNone  holder = iota // nothing; the port is free
	holderADB                 // an adb server
	holderRadb                // another radb link
	holderOther               // something that is not adb at all
)

// identify works out what is listening on the probed port.
func identify(p *remote.Probe) (holder, string, error) {
	// radb's proxy passes host:version on to the server behind it, so asking
	// for a version cannot tell a proxy from a server. Its own status service
	// can: a real adb server has never heard of it and says so.
	conn, err := p.Dial()
	if err != nil {
		return holderOther, "", err
	}
	ok, body, err := adbproxy.Ask(conn, adbproxy.StatusService)
	conn.Close()
	switch {
	case err != nil && p.Prohibited():
		return holderOther, "", errors.New("its sshd refuses to forward TCP connections (AllowTcpForwarding)")
	case err != nil && p.Refused():
		return holderNone, "", nil
	case err != nil:
		return holderOther, "it accepts connections but does not speak adb", nil
	case ok:
		return holderRadb, strings.SplitN(body, "\n", 2)[0], nil
	}

	conn, err = p.Dial()
	if err != nil {
		return holderOther, "", err
	}
	defer conn.Close()
	v, err := adbproxy.Version(conn)
	if err != nil {
		return holderOther, "it answers like adb but will not give a version", nil
	}
	return holderADB, fmt.Sprint(v), nil
}

// evictADB frees the remote adb port when what holds it is an adb server.
//
// This is the ordinary way for a link to fail: anyone who has run adb on the
// remote machine has left a server behind on 5037, which is exactly the port
// the tunnel needs to put there. That server can see no device worth keeping it
// for -- the device is here -- so it is stopped, the same way `adb kill-server`
// would. Anything else found on the port is left alone and reported.
func evictADB(log *slog.Logger, host string, port int) func(context.Context, *remote.Probe) error {
	return func(ctx context.Context, p *remote.Probe) error {
		what, detail, err := identify(p)
		if err != nil {
			return fmt.Errorf("could not look at port %d on %s: %w", port, host, err)
		}
		switch what {
		case holderNone:
			log.Info("the remote adb port was busy but has come free", "host", host, "port", port)
			return nil
		case holderRadb:
			return fmt.Errorf("port %d on %s already carries another radb link (%s); end that one with "+
				"`adb connect %s` there", port, host, detail, adbproxy.ShutdownHost)
		case holderOther:
			return fmt.Errorf("port %d on %s is held by something other than an adb server (%s), "+
				"so radb has left it alone", port, host, detail)
		}

		log.Warn("an adb server is already running on the remote machine and holds the port the link needs; stopping it",
			"host", host, "port", port, "version", detail)
		conn, err := p.Dial()
		if err != nil {
			return fmt.Errorf("could not reach the adb server on %s to stop it: %w", host, err)
		}
		err = adbproxy.Kill(conn)
		conn.Close()
		if err != nil {
			return fmt.Errorf("could not tell the adb server on %s to stop: %w", host, err)
		}

		// The server exits a moment after it is asked, and the port is not
		// free until it has.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && ctx.Err() == nil {
			if what, _, _ := identify(p); what == holderNone {
				log.Info("remote adb server stopped; the port is free", "host", host, "port", port)
				return nil
			}
			time.Sleep(100 * time.Millisecond)
		}
		return fmt.Errorf("the adb server on %s was told to stop but port %d is still held; "+
			"something there may be restarting it", host, port)
	}
}
