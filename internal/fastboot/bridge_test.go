package fastboot

import (
	"context"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// With nothing in fastboot mode the bridge must look like a bootloader that is
// not there, which to fastboot means no handshake: that is what makes it wait
// for the device instead of failing, and list the address as offline.
func TestBridgeHangsUpBeforeTheHandshakeWithNoBootloader(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// Clients are served on their own goroutines, which can still be logging
	// when the test reads what was logged.
	var mu sync.Mutex
	var buf strings.Builder
	out := writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	})
	logged := func() string {
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
	b := &Bridge{
		Serial: "WANTED",
		Log:    slog.New(slog.NewTextHandler(out, nil)),
		list:   func() ([]Info, error) { return []Info{{Serial: "OTHER", Path: "1-2"}}, nil },
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Serve(ctx, ln) }()

	for i := 0; i < 3; i++ {
		conn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		if got, err := io.ReadAll(conn); err != nil || len(got) != 0 {
			t.Fatalf("bridge sent %q, %v; want a bare close", got, err)
		}
		conn.Close()
	}
	cancel()
	<-done
	// A waiting fastboot asks every second; only the first is worth a line.
	if n := strings.Count(logged(), "told to wait"); n != 1 {
		t.Errorf("%d lines for three refusals in a row; want 1:\n%s", n, logged())
	}
}
