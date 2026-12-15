package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// adbgo is platform-tools-go's adb: its own client and its own server, written
// against the same protocol as Google's. These tests run the real binary on
// both ends of a link, because sharing a protocol on paper is not the same as
// two implementations agreeing about it.

// startAdbgoServer runs a real adbgo server on port, with USB left alone so
// that a phone plugged into the machine running the tests is not claimed.
func startAdbgoServer(t *testing.T, tool string, port int) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(tool, "-P", strconv.Itoa(port), "server", "run",
		"--no-usb", "--key", filepath.Join(t.TempDir(), "adbkey"))
	var out syncBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if out, err := exec.Command(tool, "-P", strconv.Itoa(port), "server", "status").CombinedOutput(); err == nil {
			_ = out
			return cmd
		}
		if time.Now().After(deadline) {
			t.Fatalf("adbgo server did not come up on %d:\n%s", port, out.String())
		}
	}
}

func TestLinkWorksWithAdbgoOnBothEnds(t *testing.T) {
	tool, err := exec.LookPath("adbgo")
	if err != nil {
		t.Skip("adbgo is not installed")
	}
	// adbgo keeps a server log under the runtime directory; keep it out of the
	// real one.
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	upstream := freePort(t)
	startAdbgoServer(t, tool, upstream)
	r := runLinkTo(t, upstream)

	// An adbgo server left on the remote port, where a stock one usually is.
	squatter := startAdbgoServer(t, tool, r.remoteADB)
	gone := make(chan struct{})
	go func() {
		squatter.Wait()
		close(gone)
	}()
	r.start()

	select {
	case <-gone:
	case err := <-r.done:
		t.Fatalf("link gave up instead of stopping the remote adbgo server: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the remote adbgo server was never stopped")
	}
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

	// The remote side, as radb ssh sets it up: adbgo finds the link by port.
	adbgo := func(args ...string) (string, error) {
		cmd := exec.Command(tool, args...)
		cmd.Env = append(os.Environ(), "ANDROID_ADB_SERVER_PORT="+strconv.Itoa(r.remoteADB))
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := adbgo("devices"); err != nil {
		t.Errorf("adbgo devices through the link: %v\n%s", err, out)
	}
	if out, err := adbgo("server", "status"); err != nil || !strings.Contains(out, "protocol version") {
		t.Errorf("adbgo server status through the link: %v\n%s", err, out)
	}
	// Stopping "the server" from the remote side must not reach the real one,
	// and must say how to do what was probably meant.
	if out, err := adbgo("server", "stop"); err == nil || !strings.Contains(out, "radb-shutdown") {
		t.Errorf("adbgo server stop was not refused with a pointer to the shutdown command: %v\n%s", err, out)
	}
	if out, err := exec.Command(tool, "-P", strconv.Itoa(upstream), "server", "status").CombinedOutput(); err != nil {
		t.Errorf("the device host's adbgo server did not survive: %v\n%s", err, out)
	}

	out, err := adbgo("connect", "radb-shutdown")
	if err != nil || !strings.Contains(out, "radb is stopping") {
		t.Errorf("adbgo connect radb-shutdown: %v\n%s", err, out)
	}
	select {
	case err := <-r.done:
		if err != nil {
			t.Errorf("link ended with %v after a remote shutdown; want a clean exit", err)
		}
	case <-time.After(15 * time.Second):
		t.Error("link did not stop when adbgo asked it to")
	}
}

func TestBothAdbsAreStartedTheirOwnWay(t *testing.T) {
	for _, c := range []struct {
		tool adbTool
		want string
	}{
		{adbTool{path: "adb"}, "adb -P 5037 start-server"},
		{adbTool{path: "adbgo", adbgo: true}, "adbgo -P 5037 server start"},
	} {
		if got := strings.Join(c.tool.startServer("5037").Args, " "); got != c.want {
			t.Errorf("%s would be started with %q; want %q", c.tool.Name(), got, c.want)
		}
	}
}
