package adbproxy

import (
	"fmt"
	"io"
	"net"
	"strconv"
	"time"
)

// StatusService is the request radb's own proxy answers with a report on
// itself. A real adb server does not know it, which is what makes it a way to
// tell the two apart.
const StatusService = svcStatus

// askTimeout bounds one request. Every service asked for here is answered from
// memory, so anything slower than this is not an adb server.
const askTimeout = 5 * time.Second

// Ask sends one service request down conn and reads the answer: whether the
// server said OKAY, and the frame that followed, which is the payload on
// success and the reason on failure.
func Ask(conn net.Conn, service string) (ok bool, body string, err error) {
	conn.SetDeadline(time.Now().Add(askTimeout))
	defer conn.SetDeadline(time.Time{})

	if err := writeFrame(conn, []byte(service)); err != nil {
		return false, "", err
	}
	var status [4]byte
	if _, err := io.ReadFull(conn, status[:]); err != nil {
		return false, "", err
	}
	switch string(status[:]) {
	case "OKAY", "FAIL":
	default:
		return false, "", fmt.Errorf("not an adb server: it answered %q", status[:])
	}
	payload, err := readFrame(conn)
	if err != nil {
		return false, "", err
	}
	return string(status[:]) == "OKAY", string(payload), nil
}

// Version asks a server for its protocol version, the number an adb client
// compares against its own before doing anything else.
func Version(conn net.Conn) (int, error) {
	ok, body, err := Ask(conn, "host:version")
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, fmt.Errorf("server refused host:version: %s", body)
	}
	n, err := strconv.ParseUint(body, 16, 32)
	if err != nil {
		return 0, fmt.Errorf("server sent a malformed version %q", body)
	}
	return int(n), nil
}

// Kill tells an adb server to exit, as `adb kill-server` does. The server
// answers by going away, so there is nothing worth reading back: whether it
// worked is whether the port comes free.
func Kill(conn net.Conn) error {
	conn.SetDeadline(time.Now().Add(askTimeout))
	defer conn.SetDeadline(time.Time{})
	if err := writeFrame(conn, []byte(svcKill)); err != nil {
		return err
	}
	io.Copy(io.Discard, conn)
	return nil
}
