# radb

Forward a USB-attached Android device over SSH so a remote machine (build server, CI runner, or agent) can drive it with stock `adb`/`fastboot` or [platform-tools-go](https://github.com/306-labs/platform-tools-go) as if it were plugged in locally.

`radb` only runs on the machine with the physical device. The remote host needs nothing installed beyond `adb` and `fastboot` (no Go, no libusb, no root, no daemon) and works with stock `sshd` defaults (`AllowTcpForwarding yes`, `GatewayPorts no`).

## Requirements

**Device host (local):**
- Go and `libusb` (to build)
- `adb` or `adbgo`
- Active desktop login session (for `systemd-logind` USB ACLs) or a udev rule granting access to the device

**Remote host:**
- `adb` and `fastboot` from Android platform-tools, or `adbgo` and `fastbootgo` from `platform-tools-go`
- If using stock `adb`, its version must match the server on the device host (`adbgo` skips this check)
- Optional: `shim/rfastboot` if the remote `fastboot` is too old to read `FASTBOOT_DEVICE`

## Install

On the device host:

```sh
go build -o ~/.local/bin/radb ./cmd/radb
```

## Quick Start

### Interactive shell (`radb ssh`)

Replace `ssh` with `radb ssh` on the device host:

```sh
radb ssh me@build-box
```

This starts the local adb server (if needed), launches the adb proxy and fastboot bridge, opens the SSH tunnel, and drops you into your normal login shell with `ADB_SERVER_SOCKET`, `ANDROID_ADB_SERVER_PORT`, and `FASTBOOT_DEVICE` already set:

```sh
adb shell getprop ro.product.model
adb push ./build/app.apk /data/local/tmp/
fastboot flash boot boot.img
```

- Extra arguments after the destination are passed to `ssh` (e.g., `radb ssh me@build-box -p 2222 -A`).
- The shell shares the tunnel's SSH connection (single login) and exits with the shell's exit code.
- Once the shell opens, `radb` redirects its own logs to `~/.cache/radb/ssh-<host>.log` (override with `-log`) so they don't clobber your terminal.
- Logging out tears down the link. There is no idle timeout in this mode unless you pass `-idle`.

### Background tunnel (`radb link`)

If you want to use the device from multiple remote terminals, a build job, or an agent:

```sh
radb link me@build-box
```

This forwards remote port `5037` to the local adb proxy (`5038`) and remote port `5554` to the local fastboot bridge (`5554`). Your local adb server stays on `5037` unaffected. Once connected, `radb` prints the environment variables to export on the remote host:

```sh
export ADB_SERVER_SOCKET=tcp:127.0.0.1:5037
export FASTBOOT_DEVICE=tcp:127.0.0.1:5554
```

> Use `127.0.0.1`, not `localhost`. SSH binds the forward on IPv4 only, so clients resolving `localhost` to `::1` will fail to connect.

- Extra arguments after the destination are passed to `ssh` (e.g., `radb link me@build-box -p 2222 -i ~/.ssh/lab`).
- If the initial SSH connection fails (bad host, rejected key), `radb` exits immediately. Once established, dropped tunnels reconnect automatically with backoff.
- Run `radb remote-env` on the device host at any time to reprint the `export` lines.

## Commands & Flags

| Command | Description |
| :--- | :--- |
| `radb ssh <dest> [ssh args]` | Open an SSH shell with the device forwarded and env vars set. |
| `radb link <dest> [ssh args]` | Run the local proxy/bridge and maintain an SSH reverse tunnel. |
| `radb serve` | Run only the local proxy and fastboot bridge (for VPNs, systemd, or custom tunnels). Pair with `radb link -serve=false`. |
| `radb remote-env` | Print the `export` lines needed on the remote host. |
| `radb devices` | List devices attached locally in either adb or fastboot mode. |
| `radb doctor` | Verify local/remote components and show recent proxy errors. |

**Common flags:**

| Flag | Default | Description |
| :--- | :--- | :--- |
| `-adb-port` | `5037` | Remote port to bind for adb. |
| `-fastboot-port` | `5554` | Remote port to bind for fastboot. |
| `-adb-bin` | auto | Local adb binary (`adb` or `adbgo`). |
| `-takeover` | `true` | Stop a stale `adb`/`adbgo` server holding the remote adb port. |
| `-fastboot-list` | `true` | Temporarily add the bridge to remote `~/.fastboot/devices`. |
| `-idle` | `20m` | Exit `link`/`serve` after this much idle time (`0` disables; off by default in `ssh`). |
| `-remote-shutdown` | `true` | Allow `adb connect radb-shutdown` from the remote host to stop `radb`. |
| `-inject` | `true` | Inject status/error lines into `adb devices` output. |
| `-log` | stderr / file | Log file path (used by `radb ssh` once the shell opens). |
| `-v` | `false` | Verbose logging (bootloader `INFO`, `host:version`, port checks). |

## How It Handles Edge Cases

### Remote port conflicts
If a stale `adb` (or `adbgo`) server is already listening on remote port `5037`, `radb` speaks the adb protocol over SSH to stop it—no remote `adb` on `PATH` required—and then binds the tunnel. Another active `radb` link or a non-adb process is left untouched.

If the remote host has its own local devices you don't want disconnected, disable takeover and pick another port:

```sh
radb link me@build-box -takeover=false -adb-port 5039
```

Fastboot port `5554` (which can conflict with the Android emulator console) is never taken over automatically; use `-fastboot-port` to move it.

### `fastboot devices` visibility
`fastboot devices` ignores `FASTBOOT_DEVICE` and only lists USB devices plus entries in `~/.fastboot/devices`. While a link is active, `radb` adds `tcp:127.0.0.1:5554` to `~/.fastboot/devices` via a small remote `sh` helper that cleans up the entry as soon as the SSH connection closes (even if `radb` is killed). When the phone is booted into Android, `fastboot devices` shows it as `offline`. Pass `-fastboot-list=false` to leave that file untouched.

### Protecting your local adb server
When a remote `adb` client has a different protocol version than the local server, it normally sends `host:kill` to restart the server—which over a tunnel would kill your local server for everyone. `radb` proxies adb traffic and rejects `host:kill` (including `adb kill-server` and `adbgo server stop`), returning an error message directly to the remote client.

### Stopping a link from the remote host
To tear down `radb`, the tunnel, and both bridges from the remote side:

```sh
adb connect radb-shutdown
```

The proxy intercepts this command, exits cleanly, and returns a `connected to ...` response so `adb` exits `0`. Disable with `-remote-shutdown=false` on shared machines.

### Idle timeouts
`radb link` and `radb serve` exit after `-idle` (default `20m`) if there are no active connections or no device attached in either mode for the full window. Open sessions (such as an idle `adb shell` or a long `fastboot erase`) count as active.

### Status lines in `adb devices`
Because `adb devices` goes blank when a device reboots into the bootloader—or when a mismatched client fails silently—`radb` injects synthetic status rows below real devices:

```text
List of devices attached
0A021FDD4005CG                  in-fastboot-mode-use-fastboot-not-adb
radb-ADB-VERSION-MISMATCH       a-client-tried-to-kill-this-v41-server-at-10:16:04
```

Pass `-inject=false` if your scripts parse `adb devices` strictly.

## `platform-tools-go` (`adbgo` / `fastbootgo`)

`radb` works with `adbgo` and `fastbootgo` on either end, mixed freely with stock tools:
- **Device host:** `radb` uses an already-running server if present; otherwise it prefers `adb`, falling back to `adbgo` (override with `-adb-bin adbgo`). `adbgo` reports protocol version 41, so stock remote `adb` clients accept it.
- **Remote host:** `adbgo` reads `ANDROID_ADB_SERVER_PORT` instead of `ADB_SERVER_SOCKET` (both are set by `radb ssh` and printed by `radb remote-env`).
- **Fastboot waiting:** Unlike stock `fastboot`, `fastbootgo` exits immediately with a handshake error if no device is in fastboot mode. After `adb reboot bootloader`, wait until `fastbootgo devices` no longer shows `offline`.

## Older `fastboot` (`shim/rfastboot`)

If the remote `fastboot` is too old to recognize `FASTBOOT_DEVICE`, copy `shim/rfastboot` into your remote `PATH` and call `rfastboot` instead of `fastboot`. It injects `-s "$FASTBOOT_DEVICE"` unless you pass `-s` explicitly, and respects `RADB_REAL_FASTBOOT` to pin the underlying binary.

## Troubleshooting & Notes

- **Harmless fastboot error while waiting:** When no device is in fastboot mode, stock `fastboot` prints `error: No initialization message received (...). Target may not support TCP fastboot` followed by `< waiting for tcp:127.0.0.1:5554>`. The error line is expected; fastboot will retry every second until the device enters the bootloader.
- **Headless / systemd USB permissions:** Running `radb serve` without an active desktop session bypasses `systemd-logind` ACLs. Add a udev rule granting your user/group access to the bootloader VID:PID (e.g., `18d1:4ee0` for Google Pixels).
- **Stalled USB writes:** If a device stops accepting data during a transfer for 30 seconds, `radb` aborts the session with a warning so it doesn't block queued clients indefinitely.
- **One fastboot client at a time:** Only one process can claim the USB interface; additional `fastboot` clients queue until the first finishes.
- **Bootloader vs. `fastbootd`:** Both expose the same USB interface. Use `fastboot getvar is-userspace` to check which mode you're in.

## Prior Art

- `adb`-only forwarding: [adb-proxy](https://github.com/paulo-raca/adb-proxy), [remote-adb](https://github.com/nisargjhaveri/remote-adb)
- Fastboot TCP bridge (C, unmaintained): [remote-fastboot](https://github.com/geo-stark/remote-fastboot)
