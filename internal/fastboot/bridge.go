package fastboot

import (
	"bufio"
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/306bobby-android/radb/internal/activity"
)

// Bridge serves the fastboot-over-TCP protocol on a listener and relays each
// client to a bootloader attached over USB.
type Bridge struct {
	// Serial picks a USB device when more than one is in fastboot mode.
	Serial string
	// Timeout bounds a single USB transfer.
	Timeout time.Duration
	Log     *slog.Logger

	// usb serialises clients. The bulk endpoints can only be claimed by one
	// session, and fastboot is strictly one command at a time anyway.
	usb sync.Mutex

	act activity.Tracker

	// list defaults to List; tests replace it with a scripted USB bus.
	list func() ([]Info, error)
	// open defaults to opening the bootloader over USB; tests replace it with
	// a scripted one, so that real fastboot clients can be run at the bridge.
	open func(serial string) (*bootloader, error)

	waitMu   sync.Mutex
	lastWait time.Time
}

// bootloader is an opened device, as a session needs it.
type bootloader struct {
	port         usbPort
	serial, path string
	close        func()
}

// openUSB opens the bootloader on the real bus.
func (b *Bridge) openUSB(serial string) (*bootloader, error) {
	dev, err := Open(serial)
	if err != nil {
		return nil, err
	}
	dev.Timeout = b.Timeout
	return &bootloader{port: dev, serial: dev.Serial, path: dev.Path, close: dev.Close}, nil
}

// attached reports whether there is a bootloader this bridge could serve.
func (b *Bridge) attached() bool {
	// A session holding the interface is proof enough, and enumerating USB
	// underneath it is worth nobody's trouble.
	if b.InUse() {
		return true
	}
	enumerate := b.list
	if enumerate == nil {
		enumerate = List
	}
	list, err := enumerate()
	if err != nil {
		// Let Open fail and say why, on the wire.
		return true
	}
	for _, d := range list {
		if b.Serial == "" || d.Serial == b.Serial {
			return true
		}
	}
	return false
}

// turnAway notes a client refused for want of a bootloader. A fastboot that is
// waiting for the device asks again every second, so only the first of a run
// is news.
func (b *Bridge) turnAway(log *slog.Logger) {
	b.waitMu.Lock()
	first := time.Since(b.lastWait) > 5*time.Second
	b.lastWait = time.Now()
	b.waitMu.Unlock()
	if first {
		log.Info("a fastboot client is asking, but no device is in fastboot mode here; it has been told to wait")
	} else {
		log.Debug("fastboot client turned away: no bootloader")
	}
}

// Busy reports whether a fastboot client is connected right now.
func (b *Bridge) Busy() bool { return b.act.Busy() }

// LastActivity is when a fastboot client was most recently served.
func (b *Bridge) LastActivity() time.Time { return b.act.Last() }

// Serve accepts clients until ctx is cancelled or the listener fails.
func (b *Bridge) Serve(ctx context.Context, ln net.Listener) error {
	go func() {
		<-ctx.Done()
		ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go b.handle(ctx, conn)
	}
}

// handle runs one client from handshake to disconnect.
func (b *Bridge) handle(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	idle := b.act.Begin()
	defer idle()
	log := b.Log.With("peer", conn.RemoteAddr().String())

	// With no bootloader, hang up before the handshake. That is how a TCP
	// bootloader that is not there looks to fastboot, so it does what it does
	// on USB: "devices" lists the address as offline, and a command waits,
	// trying again every second, until the device turns up.
	if !b.attached() {
		b.turnAway(log)
		return
	}
	log.Info("fastboot client connected")
	defer log.Info("fastboot client disconnected")

	if tc, ok := conn.(*net.TCPConn); ok {
		// Every command is a small write followed by a read, so Nagle would add
		// a round trip of latency to each one across the tunnel.
		tc.SetNoDelay(true)
	}

	if _, err := Handshake(conn); err != nil {
		log.Warn("handshake failed", "err", err)
		return
	}

	if !b.usb.TryLock() {
		// Otherwise this client just hangs, with nothing at either end to say
		// what it is hanging on.
		log.Info("fastboot client is waiting: another one has the device")
		b.usb.Lock()
	}
	defer b.usb.Unlock()

	open := b.open
	if open == nil {
		open = b.openUSB
	}
	dev, err := open(b.Serial)
	if err != nil {
		// Stay on the wire and answer FAIL rather than dropping the connection:
		// fastboot then prints the reason instead of a bare reset, which is the
		// difference between a usable error and a mystery.
		log.Warn("no bootloader to bridge to", "err", err)
		serveNoDevice(conn, err.Error())
		return
	}
	defer dev.close()
	log.Info("bridging", "serial", dev.serial, "usb", dev.path)

	s := NewSession(dev.port, NewPacketReader(bufio.NewReaderSize(conn, 256<<10)), NewPacketWriter(conn), log)
	if err := s.Serve(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Warn("session ended", "err", err)
	}
}

// serveNoDevice answers every command with FAIL so the operator is told why the
// bridge could not help.
func serveNoDevice(conn net.Conn, reason string) {
	r := NewPacketReader(bufio.NewReader(conn))
	w := NewPacketWriter(conn)
	msg := []byte(respFAIL + reason)
	if len(msg) > respMax {
		msg = msg[:respMax]
	}
	for {
		if _, err := r.Next(); err != nil {
			return
		}
		if _, err := r.Full(); err != nil {
			return
		}
		if err := w.Send(msg); err != nil {
			return
		}
	}
}

// InUse reports whether a client currently holds the bootloader, so that
// callers can avoid touching USB underneath an active flash.
func (b *Bridge) InUse() bool {
	if b.usb.TryLock() {
		b.usb.Unlock()
		return false
	}
	return true
}
