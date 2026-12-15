package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/306bobby-android/radb/internal/adbproxy"
)

// These tests run radb link against a real sshd, because the thing under test
// is what OpenSSH does when a remote port is already taken. Both ends are this
// machine: "remote" ports are simply other ports on its loopback.

// syncBuffer collects a log that several goroutines write to.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// startSSHD runs a throwaway sshd as the current user and returns the ssh
// arguments that reach it.
func startSSHD(t *testing.T) []string {
	t.Helper()
	for _, tool := range []string{"sshd", "ssh", "ssh-keygen"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	sshd, _ := exec.LookPath("sshd")
	dir := t.TempDir()
	keygen := func(path string) {
		if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", path).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v\n%s", err, out)
		}
	}
	hostKey, userKey := filepath.Join(dir, "host"), filepath.Join(dir, "user")
	keygen(hostKey)
	keygen(userKey)
	pub, err := os.ReadFile(userKey + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	authorized := filepath.Join(dir, "authorized_keys")
	if err := os.WriteFile(authorized, pub, 0o600); err != nil {
		t.Fatal(err)
	}
	port := freePort(t)
	// Forwarding is left at sshd's defaults on purpose: radb claims to need
	// nothing special from the server.
	config := filepath.Join(dir, "sshd_config")
	if err := os.WriteFile(config, []byte(fmt.Sprintf(
		"Port %d\nListenAddress 127.0.0.1\nHostKey %s\nAuthorizedKeysFile %s\n"+
			"PidFile none\nStrictModes no\nUsePAM no\nPasswordAuthentication no\n",
		port, hostKey, authorized)), 0o600); err != nil {
		t.Fatal(err)
	}

	var out syncBuffer
	cmd := exec.Command(sshd, "-D", "-e", "-f", config)
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot run sshd here: %v", err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	for deadline := time.Now().Add(5 * time.Second); ; {
		if c, err := net.Dial("tcp", addr); err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Skipf("sshd did not come up here:\n%s", out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	return []string{"-F", "none", "-i", userKey, "-o", "IdentitiesOnly=yes",
		"-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-p", strconv.Itoa(port)}
}

// fakeADB is an adb server that knows its version and how to die.
type fakeADB struct {
	port   int
	killed chan struct{}
}

func startFakeADB(t *testing.T, port, version int) *fakeADB {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	f := &fakeADB{port: port, killed: make(chan struct{})}
	var once sync.Once
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				var hdr [4]byte
				if _, err := io.ReadFull(conn, hdr[:]); err != nil {
					return
				}
				n, err := strconv.ParseUint(string(hdr[:]), 16, 32)
				if err != nil {
					return
				}
				svc := make([]byte, n)
				if _, err := io.ReadFull(conn, svc); err != nil {
					return
				}
				switch string(svc) {
				case "host:version":
					fmt.Fprintf(conn, "OKAY0004%04x", version)
				case "host:kill":
					// A real server answers and exits, taking its port with it.
					io.WriteString(conn, "OKAY")
					once.Do(func() {
						ln.Close()
						close(f.killed)
					})
				case "host:track-devices":
					io.WriteString(conn, "OKAY0000")
					io.Copy(io.Discard, conn)
				default:
					msg := "unknown host service"
					fmt.Fprintf(conn, "FAIL%04x%s", len(msg), msg)
				}
			}()
		}
	}()
	return f
}

// linkUnderTest runs radb link with every port moved out of the way of a real
// installation, and returns the remote adb port, the log, and how it ended.
type linkRun struct {
	remoteADB int
	log       *syncBuffer
	done      chan error
	cancel    context.CancelFunc
	start     func()
}

func runLink(t *testing.T, extra ...string) *linkRun {
	t.Helper()
	upstream := freePort(t)
	startFakeADB(t, upstream, 41)
	return runLinkTo(t, upstream, extra...)
}

// runLinkTo is runLink in front of an adb server the caller has already put on
// the upstream port.
func runLinkTo(t *testing.T, upstream int, extra ...string) *linkRun {
	t.Helper()
	ssh := startSSHD(t)

	r := &linkRun{remoteADB: freePort(t), log: &syncBuffer{}, done: make(chan error, 2)}
	args := []string{
		"-adb=false", "-idle=0", "-fastboot-list=false",
		"-addr", fmt.Sprintf("127.0.0.1:%d", freePort(t)),
		"-adb-proxy", fmt.Sprintf("127.0.0.1:%d", freePort(t)),
		"-adb-upstream", fmt.Sprintf("127.0.0.1:%d", upstream),
		"-adb-port", strconv.Itoa(r.remoteADB),
		"-fastboot-port", strconv.Itoa(freePort(t)),
	}
	args = append(args, extra...)
	args = append(args, "127.0.0.1")
	args = append(args, ssh...)

	log := slog.New(&lineHandler{mu: &sync.Mutex{}, w: r.log, level: slog.LevelDebug})
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	started := false
	t.Cleanup(func() {
		cancel()
		if !started {
			return
		}
		select {
		case <-r.done:
		case <-time.After(10 * time.Second):
			t.Error("link did not stop when cancelled")
		}
		if t.Failed() || testing.Verbose() {
			t.Logf("radb log:\n%s", r.log.String())
		}
	})
	r.start = func() {
		started = true
		go func() {
			err := link(ctx, args, log)
			r.done <- err
			r.done <- err // once for the test, once for cleanup
		}()
	}
	return r
}

// versionThrough asks whatever answers on the remote adb port for its version.
func (r *linkRun) versionThrough() (int, error) {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", r.remoteADB), time.Second)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	return adbproxy.Version(conn)
}

func TestLinkStopsAnADBServerHoldingTheRemotePort(t *testing.T) {
	r := runLink(t)
	// The situation that used to stop a link dead: someone has run adb on the
	// remote machine, and its server is sitting on the port.
	squatter := startFakeADB(t, r.remoteADB, 39)
	r.start()

	select {
	case <-squatter.killed:
	case err := <-r.done:
		t.Fatalf("link gave up instead of freeing the port: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the remote adb server was never stopped")
	}

	// The port now has to lead to the device host's server, not the old one.
	deadline := time.Now().Add(30 * time.Second)
	for {
		v, err := r.versionThrough()
		if err == nil && v == 41 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("remote port never reached the device host's adb server: version %d, err %v", v, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, want := range []string{"stopping it", "remote adb server stopped", "link is up"} {
		// The port answers a moment before radb has finished checking it and
		// said so.
		for deadline := time.Now().Add(10 * time.Second); !strings.Contains(r.log.String(), want) &&
			time.Now().Before(deadline); {
			time.Sleep(20 * time.Millisecond)
		}
		if !strings.Contains(r.log.String(), want) {
			t.Errorf("log does not mention %q", want)
		}
	}
}

func TestLinkComesUpOnAFreePort(t *testing.T) {
	r := runLink(t)
	r.start()
	deadline := time.Now().Add(30 * time.Second)
	for !strings.Contains(r.log.String(), "link is up") {
		select {
		case err := <-r.done:
			t.Fatalf("link ended: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("link never reported being up")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if v, err := r.versionThrough(); err != nil || v != 41 {
		t.Fatalf("version through the link = %d, %v; want 41", v, err)
	}
	if strings.Contains(r.log.String(), "stopping it") {
		t.Error("something was evicted from a port that was free")
	}
}

func TestLinkLeavesARemoteADBServerAloneWhenToldTo(t *testing.T) {
	r := runLink(t, "-takeover=false")
	squatter := startFakeADB(t, r.remoteADB, 39)
	r.start()

	select {
	case err := <-r.done:
		if err == nil || !strings.Contains(err.Error(), "adb kill-server") {
			t.Fatalf("want an error saying how to free the port, got: %v", err)
		}
	case <-squatter.killed:
		t.Fatal("the remote adb server was stopped despite -takeover=false")
	case <-time.After(30 * time.Second):
		t.Fatal("link neither came up nor gave up")
	}
}

func TestLinkLeavesAlonePortsHeldBySomethingElse(t *testing.T) {
	r := runLink(t)
	// Not adb: it takes the request and says nothing an adb server would.
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", r.remoteADB))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			io.WriteString(conn, "HTTP/1.0 400 Bad Request\r\n\r\n")
			conn.Close()
		}
	}()
	r.start()

	select {
	case err := <-r.done:
		if err == nil || !strings.Contains(err.Error(), "other than an adb server") {
			t.Fatalf("want an error naming the port's holder as not adb, got: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("link neither came up nor gave up")
	}
	if c, err := net.Dial("tcp", ln.Addr().String()); err != nil {
		t.Fatalf("the other service was disturbed: %v", err)
	} else {
		c.Close()
	}
}

func TestLinkRefusesToEvictAnotherRadb(t *testing.T) {
	r := runLink(t)
	upstream := freePort(t)
	startFakeADB(t, upstream, 41)
	other := &adbproxy.Proxy{
		Upstream: fmt.Sprintf("127.0.0.1:%d", upstream),
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", r.remoteADB))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go other.Serve(ctx, ln)
	r.start()

	select {
	case err := <-r.done:
		if err == nil || !strings.Contains(err.Error(), "another radb link") {
			t.Fatalf("want an error naming the other radb link, got: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("link neither came up nor gave up")
	}
	if strings.Contains(other.Status(), "refused kill") {
		t.Error("the other radb was sent a kill")
	}
}

func TestSSHSessionLendsTheDeviceForAsLongAsItLasts(t *testing.T) {
	ssh := startSSHD(t)
	upstream := freePort(t)
	startFakeADB(t, upstream, 41)
	remoteADB, remoteFB := freePort(t), freePort(t)
	// An adb server left on the remote port, as there usually is.
	squatter := startFakeADB(t, remoteADB, 39)

	logPath := filepath.Join(t.TempDir(), "radb.log")
	args := []string{
		"-adb=false", "-fastboot-list=false", "-log", logPath, "-v",
		"-addr", fmt.Sprintf("127.0.0.1:%d", freePort(t)),
		"-adb-proxy", fmt.Sprintf("127.0.0.1:%d", freePort(t)),
		"-adb-upstream", fmt.Sprintf("127.0.0.1:%d", upstream),
		"-adb-port", strconv.Itoa(remoteADB),
		"-fastboot-port", strconv.Itoa(remoteFB),
		"127.0.0.1",
	}
	args = append(args, ssh...)

	// The "person at the prompt": what they type, and what they get back. The
	// whole script is handed over at once and holds the session open itself,
	// because a shell reading a pipe may not run a line until the pipe closes.
	stdinR, stdinW := io.Pipe()
	var stdout, stderr syncBuffer
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	go func() { done <- sshSession(ctx, args, stdinR, &stdout, &stderr) }()

	go func() {
		fmt.Fprintln(stdinW, "echo env=$ADB_SERVER_SOCKET,$ANDROID_ADB_SERVER_PORT,$FASTBOOT_DEVICE.")
		fmt.Fprintln(stdinW, "sleep 3")
		fmt.Fprintln(stdinW, "exit 7")
		stdinW.Close()
	}()
	want := fmt.Sprintf("env=tcp:127.0.0.1:%[1]d,%[1]d,tcp:127.0.0.1:%[2]d.", remoteADB, remoteFB)
	deadline := time.Now().Add(30 * time.Second)
	for !strings.Contains(stdout.String(), want) {
		select {
		case err := <-done:
			t.Fatalf("session ended early: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the remote shell never showed the environment\nstdout: %s\nstderr: %s",
				stdout.String(), stderr.String())
		}
		time.Sleep(50 * time.Millisecond)
	}

	select {
	case <-squatter.killed:
	default:
		t.Error("the adb server squatting on the remote port was not stopped")
	}
	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", remoteADB))
	if err != nil {
		t.Fatalf("remote adb port is not forwarded during the session: %v", err)
	}
	v, err := adbproxy.Version(conn)
	conn.Close()
	if err != nil || v != 41 {
		t.Fatalf("version through the session's link = %d, %v; want 41", v, err)
	}

	// Logging out is all it takes to end it.
	select {
	case err := <-done:
		var code exitCode
		if !errors.As(err, &code) || code != 7 {
			t.Errorf("session ended with %v; want the shell's exit status 7", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("session did not end when the shell exited")
	}
	if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", remoteADB), time.Second); err == nil {
		c.Close()
		t.Error("the remote port is still forwarded after the session ended")
	}
	// The link being checked is logged before the shell opens, and shown; the
	// request made above crossed it during the session, and must be in the
	// file only.
	logged, _ := os.ReadFile(logPath)
	onTerminal := strings.Count(stderr.String(), "service=host:version")
	inFile := strings.Count(string(logged), "service=host:version")
	if inFile < 2 {
		t.Errorf("the log file does not record what crossed the link:\n%s", logged)
	}
	if onTerminal >= inFile {
		t.Errorf("radb's log reached the terminal during the session:\n%s", stderr.String())
	}
	if testing.Verbose() {
		t.Logf("terminal:\n%s\nlog file:\n%s", stderr.String(), logged)
	}
}

// The entry is what makes `fastboot devices` on the remote machine show the
// bridge, and it has to go again when the link does -- but not while another
// link to the same port is still up.
func TestFastbootListingComesAndGoesWithTheLink(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, ".fastboot", "devices")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("tcp:192.0.2.1:5554\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const entry = "tcp:127.0.0.1:5554\n"

	hold := func() (stop func()) {
		cmd := exec.Command("sh", "-c", fastbootListing(5554))
		cmd.Env = append(os.Environ(), "HOME="+home)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return func() {
			stdin.Close()
			if err := cmd.Wait(); err != nil {
				t.Errorf("listing script: %v", err)
			}
		}
	}
	listed := func() string {
		b, _ := os.ReadFile(file)
		return string(b)
	}
	waitFor := func(want string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); listed() != want; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("devices file is %q; want %q", listed(), want)
			}
		}
	}

	first := hold()
	waitFor("tcp:192.0.2.1:5554\n" + entry)
	second := hold()
	time.Sleep(200 * time.Millisecond)
	first()
	if got := listed(); got != "tcp:192.0.2.1:5554\n"+entry {
		t.Fatalf("entry went while a second link held it: %q", got)
	}
	second()
	if got := listed(); got != "tcp:192.0.2.1:5554\n" {
		t.Fatalf("after the last link: %q", got)
	}
	if left, _ := filepath.Glob(filepath.Join(home, ".fastboot", ".radb-*")); len(left) != 0 {
		t.Errorf("markers left behind: %v", left)
	}
}
