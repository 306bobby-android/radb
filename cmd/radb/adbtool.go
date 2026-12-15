package main

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
)

// adbTool is the adb program on this machine. radb only ever needs it for two
// things -- bringing the server up and saying what version it is -- and both
// stock adb and adbgo (github.com/306-labs/platform-tools-go) can do them, with
// different spellings. Everything else goes to the server over its socket,
// which the two speak alike.
type adbTool struct {
	path string
	// adbgo is true for platform-tools-go's adb rather than Google's.
	adbgo bool
}

// findADBTool locates the adb to use: the one named, or else stock adb, or else
// adbgo. Stock comes first only so that a machine with both behaves as it did
// before radb knew of the other.
func findADBTool(name string) (adbTool, error) {
	names := []string{"adb", "adbgo"}
	if name != "" {
		names = []string{name}
	}
	for _, n := range names {
		if p, err := exec.LookPath(n); err == nil {
			base := strings.TrimSuffix(filepath.Base(p), ".exe")
			return adbTool{path: p, adbgo: strings.HasPrefix(base, "adbgo")}, nil
		}
	}
	if name != "" {
		return adbTool{}, fmt.Errorf("%s is not on PATH here", name)
	}
	return adbTool{}, errors.New("neither adb nor adbgo is on PATH here. Install Android platform-tools " +
		"or platform-tools-go on this machine, or pass -adb=false if an adb server is already running " +
		"and radb should not start one")
}

// Name is what to call the tool in a message.
func (t adbTool) Name() string {
	if t.adbgo {
		return "adbgo"
	}
	return "adb"
}

// startServer is the command that brings a server up on port, and returns
// once it is listening. Both tools leave a server that is already there alone.
func (t adbTool) startServer(port string) *exec.Cmd {
	if t.adbgo {
		return exec.Command(t.path, "-P", port, "server", "start")
	}
	return exec.Command(t.path, "-P", port, "start-server")
}

// startHint is startServer as someone would type it.
func (t adbTool) startHint() string {
	if t.adbgo {
		return "adbgo server start"
	}
	return "adb start-server"
}

// version is the first line of what the tool says about itself.
func (t adbTool) version() (string, error) {
	out, err := exec.Command(t.path, "version").Output()
	if err != nil {
		return "", err
	}
	return strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0], nil
}
