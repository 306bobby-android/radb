package fastboot

import (
	"bytes"
	"context"
	"crypto/rand"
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
)

// liveBoot is a bootloader that answers: unlike fakeBoot's script, it reads the
// commands it is sent and replies as a device would, so a real fastboot client
// can hold a conversation with it through the bridge.
type liveBoot struct {
	mu       sync.Mutex
	replies  chan []byte
	want     int          // bytes of download still to arrive
	staged   bytes.Buffer // the download in progress, or the last one finished
	flashed  map[string][]byte
	commands []string
}

func newLiveBoot() *liveBoot {
	return &liveBoot{replies: make(chan []byte, 16), flashed: map[string][]byte{}}
}

func (l *liveBoot) InPacketSize() int { return 512 }

func (l *liveBoot) Recv(ctx context.Context, b []byte) (int, error) {
	select {
	case r := <-l.replies:
		return copy(b, r), nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (l *liveBoot) Send(_ context.Context, b []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.want > 0 {
		l.staged.Write(b)
		if l.want -= len(b); l.want <= 0 {
			l.replies <- []byte("OKAY")
		}
		return nil
	}
	cmd := string(b)
	l.commands = append(l.commands, cmd)
	name, arg, _ := strings.Cut(cmd, ":")
	switch name {
	case "getvar":
		switch arg {
		case "product":
			l.replies <- []byte("OKAYliveboot")
		case "max-download-size":
			l.replies <- []byte("OKAY0x10000000")
		case "has-slot:boot":
			l.replies <- []byte("OKAYno")
		case "is-userspace":
			l.replies <- []byte("OKAYno")
		default:
			l.replies <- []byte("FAILunknown variable")
		}
	case "download":
		n, err := strconv.ParseUint(arg, 16, 32)
		if err != nil {
			l.replies <- []byte("FAILbad size")
			break
		}
		l.staged.Reset()
		l.want = int(n)
		l.replies <- []byte(fmt.Sprintf("DATA%08x", n))
	case "flash":
		l.flashed[arg] = append([]byte(nil), l.staged.Bytes()...)
		l.replies <- []byte("INFOwriting " + arg)
		l.replies <- []byte("OKAY")
	default:
		l.replies <- []byte("OKAY")
	}
	return nil
}

func (l *liveBoot) saw() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.commands, " | ")
}

// fastbootgo is platform-tools-go's fastboot. It is a separate implementation
// of the TCP transport from stock fastboot's, so agreeing with one says
// nothing about the other; this runs the real binary at the bridge.
func TestFastbootgoDrivesTheBootloaderThroughTheBridge(t *testing.T) {
	tool, err := exec.LookPath("fastbootgo")
	if err != nil {
		t.Skip("fastbootgo is not installed")
	}
	boot := newLiveBoot()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	var logMu sync.Mutex
	b := &Bridge{
		Log:  slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) { logMu.Lock(); defer logMu.Unlock(); return log.Write(p) }), nil)),
		list: func() ([]Info, error) { return []Info{{Serial: "LIVE", Path: "1-1"}}, nil },
		open: func(string) (*bootloader, error) {
			return &bootloader{port: boot, serial: "LIVE", path: "1-1", close: func() {}}, nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Serve(ctx, ln) }()
	defer func() {
		cancel()
		<-done
	}()

	// The device is named the way radb ssh names it: in the environment, with
	// nothing on the command line.
	home := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(tool, args...)
		cmd.Env = append(os.Environ(), "FASTBOOT_DEVICE=tcp:"+ln.Addr().String(), "HOME="+home)
		out, err := cmd.CombinedOutput()
		if err != nil {
			logMu.Lock()
			defer logMu.Unlock()
			t.Fatalf("fastbootgo %s: %v\n%s\nbootloader saw: %s\nbridge log:\n%s",
				strings.Join(args, " "), err, out, boot.saw(), log.String())
		}
		return string(out)
	}

	if out := run("getvar", "product"); !strings.Contains(out, "liveboot") {
		t.Errorf("getvar product printed %q; want the bootloader's answer", out)
	}
	if out := run("devices"); !strings.Contains(out, "tcp:"+ln.Addr().String()) || strings.Contains(out, "offline") {
		t.Errorf("devices does not list the bridge as reachable:\n%s", out)
	}

	// A flash is the download phase and a command behind it; big enough to
	// cross many packets, odd enough not to end on a boundary.
	image := make([]byte, 3<<20+123)
	rand.Read(image)
	path := filepath.Join(t.TempDir(), "boot.img")
	if err := os.WriteFile(path, image, 0o600); err != nil {
		t.Fatal(err)
	}
	run("flash", "boot", path)
	boot.mu.Lock()
	got := boot.flashed["boot"]
	boot.mu.Unlock()
	if !bytes.Equal(got, image) {
		t.Errorf("the bootloader was flashed %d bytes that differ from the %d sent\nbootloader saw: %s",
			len(got), len(image), boot.saw())
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

var _ io.Writer = writerFunc(nil)
