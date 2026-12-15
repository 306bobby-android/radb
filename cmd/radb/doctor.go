package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/306bobby-android/radb/internal/adbproxy"
	"github.com/306bobby-android/radb/internal/fastboot"
	"github.com/306bobby-android/radb/internal/remote"
)

// doctor reports on each moving part of the setup, in the order a failure would
// bite: the tools, the adb server, the device, then the bridge.
func doctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	adbPort := fs.Int("adb-port", remote.DefaultADBPort, "adb server port to probe")
	fbPort := fs.Int("fastboot-port", remote.DefaultFastbootPort, "fastboot bridge port to probe")
	proxyPort := fs.Int("adb-proxy-port", remote.DefaultProxyPort, "adb proxy port to probe")
	adbBin := fs.String("adb-bin", "", "adb program to report on (default: adb if installed, else adbgo)")
	fs.Parse(args)

	tool, adbVer := checkADB(*adbBin)
	checkADBServer(*adbPort, tool)
	checkFastbootUSB()
	checkBridge(*fbPort)
	checkProxy(*proxyPort)

	fmt.Println()
	fmt.Println("On the remote machine:")
	fmt.Printf("  export ADB_SERVER_SOCKET=tcp:127.0.0.1:%d\n", *adbPort)
	fmt.Printf("  export ANDROID_ADB_SERVER_PORT=%d     # for adbgo\n", *adbPort)
	fmt.Printf("  export FASTBOOT_DEVICE=tcp:127.0.0.1:%d\n", *fbPort)
	fmt.Println("  (radb ssh USER@HOST sets these and opens the shell for you)")
	if adbVer != "" {
		fmt.Println()
		fmt.Printf("  The server here is %s. A stock adb client on the remote\n", adbVer)
		fmt.Println("  machine has to agree with the protocol version above: one that does not")
		fmt.Println("  tries to kill the server and start its own; the proxy refuses, tells that")
		fmt.Println("  client why, and records it here. adbgo as the client makes no such check.")
	}
	fmt.Println()
	fmt.Println("  To stop radb from the remote machine, without an ssh session back:")
	fmt.Printf("      adb connect %s          (or adbgo connect %[1]s)\n", adbproxy.ShutdownHost)
	return nil
}

// checkProxy asks the proxy for its own report, which is where refused kill
// attempts -- the fingerprint of a version mismatch -- are recorded.
func checkProxy(port int) {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		warn("adb proxy not listening on %s (the tunnel would be pointed here)", addr)
		return
	}
	defer conn.Close()
	answered, body, err := adbproxy.Ask(conn, adbproxy.StatusService)
	if err != nil || !answered {
		bad("something is listening on %s but it is not the radb proxy", addr)
		return
	}

	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	ok("adb proxy on %s: %s", addr, lines[0])
	for _, l := range lines[1:] {
		// The proxy marks the lines worth drawing attention to; everything
		// else is it reporting that things are as they should be.
		if rest, flagged := strings.CutPrefix(l, "! "); flagged {
			warn("%s", rest)
		} else {
			ok("%s", l)
		}
	}
}

func ok(format string, a ...any)   { fmt.Printf("  ok    %s\n", fmt.Sprintf(format, a...)) }
func bad(format string, a ...any)  { fmt.Printf("  FAIL  %s\n", fmt.Sprintf(format, a...)) }
func warn(format string, a ...any) { fmt.Printf("  warn  %s\n", fmt.Sprintf(format, a...)) }

// checkADB reports which adb is installed here and its version. For stock adb
// that is a number both ends have to agree on.
func checkADB(name string) (adbTool, string) {
	tool, err := findADBTool(name)
	if err != nil {
		bad("%v", err)
		return adbTool{}, ""
	}
	line, err := tool.version()
	if err != nil {
		bad("%s is not runnable: %v", tool.path, err)
		return tool, ""
	}
	ok("%s (%s)", line, tool.path)
	return tool, line
}

// checkADBServer asks the server itself, rather than an adb client, so that it
// does not matter which adb is installed -- or whether one is at all.
func checkADBServer(port int, tool adbTool) {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	hint := "adb start-server, or adbgo server start"
	if tool.path != "" {
		hint = tool.startHint()
	}
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		bad("adb server not listening on %s (run: %s)", addr, hint)
		return
	}
	v, err := adbproxy.Version(conn)
	conn.Close()
	if err != nil {
		bad("something is listening on %s but it is not an adb server: %v", addr, err)
		return
	}
	ok("adb server listening on %s, protocol version %d", addr, v)

	conn, err = net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return
	}
	defer conn.Close()
	answered, body, err := adbproxy.Ask(conn, "host:devices-l")
	if err != nil || !answered {
		bad("the adb server on %s would not list its devices: %s %v", addr, body, err)
		return
	}
	found := 0
	for _, line := range strings.Split(body, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			ok("adb device: %s", strings.Join(strings.Fields(line), " "))
			found++
		}
	}
	if found == 0 {
		warn("no devices in adb mode (fine if the device is sitting in the bootloader)")
	}
}

func checkFastbootUSB() {
	list, err := fastboot.List()
	if err != nil {
		bad("could not enumerate USB: %v", err)
		return
	}
	if len(list) == 0 {
		warn("no devices in fastboot mode (fine if the device is booted into Android)")
		return
	}
	for _, d := range list {
		ok("bootloader: %s on usb:%s", d.Serial, d.Path)
	}
}

// checkBridge does the real handshake rather than just opening a socket, so
// that something else squatting on the port is reported as such.
func checkBridge(port int) {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		bad("fastboot bridge not listening on %s (run: radb serve)", addr)
		return
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	// The bridge hangs up without a word when it has no bootloader to offer,
	// so silence followed by a close is one of its two answers.
	var hello [4]byte
	if _, err := io.ReadFull(conn, hello[:]); errors.Is(err, io.EOF) {
		ok("something on %s hangs up at once, as the bridge does with no device in fastboot mode", addr)
		return
	} else if err != nil || hello[0] != 'F' || hello[1] != 'B' {
		bad("something is listening on %s but it is not the bridge: sent %q, %v", addr, hello[:], err)
		return
	}
	ok("fastboot bridge on %s speaking protocol v%s, with a device behind it", addr, hello[2:])
}
