# radb

Lend a USB-attached Android device to a machine that cannot reach it, so stock
`adb` and `fastboot` running there drive it as if it were plugged in.

Built for the case where the device is on a desktop and the work -- an agent, a
build, a test run -- happens on a remote server.

## Why there are two halves

**adb needs no protocol work.** `adb` is already split into a client and a
server that talk over TCP, and the client will happily talk to a server on
another host. Point `ADB_SERVER_SOCKET` at a tunnelled port 5037 and `shell`,
`push`, `pull`, `install` and `logcat` all work -- file transfer included, since
it rides the same connection.

**fastboot has no such split.** It drives USB directly. But it *does* know how
to reach a bootloader over TCP (`fastboot -s tcp:HOST:PORT`), and that protocol
is simple: a four byte `FB01` handshake each way, then packets prefixed with an
unsigned eight byte big-endian length. So `radb serve` pretends to be a
network-attached bootloader and relays each packet to the real one over USB.
The `fastboot` binary on the remote machine is stock and unmodified.

## What goes where

**radb only ever runs on the machine with the device.** The remote server needs
no part of it -- no Go, no libusb, no root, no daemon. It runs the stock tools
against ports that ssh puts on its loopback.

On the device host:

- `radb`, built with Go and libusb: `go build -o ~/.local/bin/radb ./cmd/radb`
- `adb` or `adbgo`, whose server radb proxies
- the device, and a login session (see the note on USB permissions below)

On the remote server:

- `adb` and `fastboot` from platform-tools, or `adbgo` and `fastbootgo` from
  [platform-tools-go](https://github.com/306-labs/platform-tools-go)
- a stock `adb` must report the same version as the server on the device host
  (`adbgo` as the client makes no such check)
- optionally `shim/rfastboot`, a single shell script, for a `fastboot` too old
  to read `FASTBOOT_DEVICE`

## Use

### With a shell: `radb ssh`

Where you would type `ssh me@build-box`, type this instead, on the machine the
device is plugged into:

    radb ssh me@build-box

You land in your usual login shell on build-box, and in that shell `adb` and
`fastboot` are the device on your desk:

    adb shell getprop ro.product.model
    adb push ./build/app.apk /data/local/tmp/
    fastboot flash boot boot.img

Nothing is installed on build-box. The one thing changed there is a line in
`~/.fastboot/devices`, so that `fastboot devices` shows the device; it is taken
out again when the link goes (see "Being listed by `fastboot devices`"). Log out
and the link is gone.

What it does, in order: starts the adb server here if it is not up, then the
adb proxy and the fastboot bridge; opens the ssh tunnel, stopping a stale adb
server on build-box if one holds the port (see below); checks the link end to
end; and only then opens the shell, with `ADB_SERVER_SOCKET` and
`FASTBOOT_DEVICE` already set in it. The shell rides the tunnel's ssh
connection, so there is one login, not two.

radb's log would trample the remote shell if both wrote to your terminal, so it
is shown while the link is being made and then goes to a file for the rest of
the session -- `~/.cache/radb/ssh-build-box.log`, or wherever `-log` says. The
path is printed as the shell opens; `tail -f` it in another terminal to watch
commands cross.

There is no idle timeout in this mode: the session is the lifetime. Anything
after the destination is handed to ssh for both the tunnel and the shell, so
`radb ssh me@build-box -p 2222 -A` behaves as you would expect, and radb exits
with the shell's exit status.

Only the shell radb opens has the variables set. Something else on build-box
that should use the device -- a second terminal, a build job, an agent -- needs
the two `export` lines from `radb remote-env`, or a link of its own:

### Without a shell: `radb link`

    radb link me@build-box

That starts the adb server if it is not up, the adb proxy on 5038, the fastboot
bridge on 5554, and an ssh reverse tunnel that reconnects on its own. The real
adb server keeps 5037 to itself, so anything local carries on unaffected; the
tunnel points the remote's 5037 at the proxy and its 5554 at the bridge.

Anything after the destination is handed to ssh, and wins over radb's own ssh
defaults: `radb link me@build-box -p 2222 -i ~/.ssh/lab`.

Once ssh is up, radb goes out through it and back in through the forwarded adb
port, and only then says the link is up -- followed by exactly what to type on
the other machine:

    14:02:09  connecting  to=me@build-box forwards="[adb:5037->5038 fastboot:5554->5554]"
    14:02:10  link is up  to=me@build-box

    The device attached here can now be driven from build-box:

        export ADB_SERVER_SOCKET=tcp:127.0.0.1:5037
        export FASTBOOT_DEVICE=tcp:127.0.0.1:5554
        adb devices
        fastboot getvar product
        adb connect radb-shutdown        # ends this link from there

A link that has been up is rebuilt, with backoff, whenever it drops. One that
never comes up at all -- a mistyped host, a rejected key -- ends radb at once
with ssh's own message, rather than being retried at a terminal nobody is
reading.

### An adb server already on the remote machine

Anyone who has ever run `adb` on the remote machine has left an adb server
behind on port 5037, which is the port the tunnel has to put there. ssh cannot
bind it, and the link used to fail until someone logged in and ran
`adb kill-server` by hand.

`radb ssh` and `radb link` now do that themselves. When ssh reports the port taken, radb opens a
second ssh session to look at what holds it, and:

- **an adb server** is stopped, exactly as `adb kill-server` would, and the
  link goes straight back in:

      14:02:09  ssh: Error: remote port forwarding failed for listen port 5037
      14:02:09  warning: an adb server is already running on the remote machine and holds the port the link needs; stopping it  host=build-box port=5037 version=41
      14:02:10  remote adb server stopped; the port is free  host=build-box port=5037
      14:02:10  link is up  to=me@build-box

- **another radb link** is left alone and named, with how to end it;
- **anything else** is left alone and reported as not being adb.

It is done by speaking adb's own protocol down the ssh connection, so it needs
no `adb` on the remote `PATH` and runs no command in the remote shell.

Stopping that server disconnects any device it was serving -- one plugged into
the remote machine itself, or reached with `adb connect`. If the remote machine
has devices of its own worth keeping, pass `-takeover=false` and give the link a
port to itself with `-adb-port 5039`; the remote side then selects the lent
device with `ADB_SERVER_SOCKET=tcp:127.0.0.1:5039`.

The fastboot port is never fought over. If 5554 is taken -- it is also the
Android emulator's console port -- radb says so and `-fastboot-port` moves it.

### Being listed by `fastboot devices`

`FASTBOOT_DEVICE` tells fastboot which device to drive, but `fastboot devices`
never consults it: the list is whatever is on USB, plus the addresses
`fastboot connect` has recorded in `~/.fastboot/devices`. So a lent device took
commands and still was not listed, which reads as a device that is not there.

`radb ssh` and `radb link` therefore add the bridge's address to that file on
the remote machine while the link is up:

    $ fastboot devices
    tcp:127.0.0.1:5554	 fastboot

It says `offline` instead while the device is not in fastboot mode -- booted
into Android, or between the two. The entry is held by a small `sh` script on
the remote end that removes it when its ssh connection closes, so it goes with
the link however the link ends, radb being killed included. `-fastboot-list=false`
leaves the file alone; commands work either way.

`radb serve` runs just the local half, for when something else -- a VPN, a
systemd unit, your own ssh -- carries the ports. `radb link -serve=false` is the
other side of that, when the local half is already running.

Either of them gives up after twenty minutes of being no use to anyone; see
"When it stops" below.

Then on the remote server:

    export ADB_SERVER_SOCKET=tcp:127.0.0.1:5037
    export FASTBOOT_DEVICE=tcp:127.0.0.1:5554

    adb shell getprop ro.product.model
    adb push ./build/app.apk /data/local/tmp/
    fastboot getvar product

Use `127.0.0.1` rather than `localhost`: ssh binds the forward on IPv4 only, so
a client that resolves `localhost` to `::1` first will find nothing there.

Nothing special is needed in the server's sshd config. The forwards bind its
loopback, which stock `AllowTcpForwarding yes` and `GatewayPorts no` already
permit.

`radb doctor` checks each moving part and prints the remote-side setup, and
`radb devices` lists what is attached in either mode.

### adbgo and fastbootgo

[platform-tools-go](https://github.com/306-labs/platform-tools-go) is a second
implementation of both tools, and radb works with it on either end, mixed
freely with the stock ones.

On the device host, radb starts whichever adb server it finds: `adb` if it is
installed, otherwise `adbgo`, or the one named with `-adb-bin adbgo`. The two
servers both want port 5037 and the USB device, so only one can be running;
radb leaves a server that is already up alone, whichever kind it is. An adbgo
server reports protocol version 41, the same as current stock adb, so a stock
client on the remote machine accepts it.

On the remote machine, `adbgo` does not read `ADB_SERVER_SOCKET`; it takes the
port from `ANDROID_ADB_SERVER_PORT`, which `radb ssh` sets alongside and
`radb remote-env` prints. With the default port 5037 it needs nothing.
`fastbootgo` reads `FASTBOOT_DEVICE` as stock fastboot does, and lists the
bridge in `fastbootgo devices`. Everything else is the same with `go` on the
end:

    adbgo shell getprop ro.product.model
    fastbootgo flash boot boot.img
    adbgo connect radb-shutdown

An adbgo server squatting on the remote port is stopped just as a stock one is.

One difference to know about: with no device in fastboot mode, stock `fastboot`
waits for it and `fastbootgo` gives up at once with a handshake error. So after
`reboot bootloader`, a `fastbootgo` command issued before the device is back
fails rather than waiting; `fastbootgo devices` showing it as other than
`offline` is the cue to go on.

### rfastboot

Current `fastboot` reads its device from `FASTBOOT_DEVICE`, which is what radb
sets. One too old to know that variable only takes a device on the command
line, so `-s` has to be on every invocation, and forgetting it produces
`no devices/emulators found`, which reads like an unplugged phone rather than a
missing flag.

For that case `shim/rfastboot` supplies it:

    rfastboot getvar product
    rfastboot flash boot boot.img

Copy it anywhere on the remote `PATH`. It deliberately does not shadow
`fastboot`, so the real binary still means the real binary and a server with its
own USB devices behaves normally. An explicit `-s` passes straight through, and
`RADB_REAL_FASTBOOT` pins which binary it wraps.

## What the log says

radb runs on the device host, and its stderr is the only place either half of
the link reports anything. Each line is the time, what happened, then the
particulars; warnings say so and, on a terminal, are coloured. There are four
kinds of line.

A device arriving or leaving, in either mode. The adb half rides the adb
server's own `host:track-devices`; the fastboot half is a poll of USB every few
seconds, because a bootloader is invisible to adb and nothing else would
mention it:

    14:02:11  adb device connected  serial=56161FDCH005V4 state=device
    14:07:40  adb device disconnected  serial=56161FDCH005V4 was=device
    14:07:52  bootloader connected  serial=56161FDCH005V4 usb=7-1

A device adb can see but not use is called out with what to do about it, since
the remote side only ever gets the bare word:

    14:02:11  warning: the device is waiting for USB debugging to be allowed: unlock it and accept the prompt on its screen  serial=56161FDCH005V4 state=unauthorized

and so is having no device at all a few seconds after starting.

Each adb command, with what the server made of it. The service a client asks
for first is a transport switch that says nothing about the work, so the proxy
follows it one step and reports the command that arrives behind it on the same
connection:

    14:03:02  adb  peer=127.0.0.1:49064 service=host:tport:any command="shell:getprop ro.product.model" status=OKAY

Each fastboot command, with the bootloader's verdict, how long it took, and how
much data crossed. A transfer of 16 MiB or more is announced as it starts, since
its verdict can be minutes off:

    14:08:01  fastboot  cmd=getvar:product result=OKAY took=3ms said=redfin
    14:08:09  fastboot  cmd=flash:boot_a result=FAIL took=1.2s said="device is locked"
    14:08:15  fastboot data  cmd=download:0ffff034 bytes=268431412

A client that has to queue for the device, or that asks while nothing is in
fastboot mode, gets a line too, so a `fastboot` hanging on the far side is never
hanging on nothing:

    14:09:02  fastboot client is waiting: another one has the device  peer=127.0.0.1:36222
    14:11:40  a fastboot client is asking, but no device is in fastboot mode here; it has been told to wait

And the refusals and shutdowns, as warnings. What ssh itself prints is relayed
with an `ssh:` prefix.

Reading a command out of a spliced connection never holds a byte back: the
proxy inspects the leading bytes of a stream it is already copying, and copies
them whether or not it made sense of them.

`-v` adds the bootloader's INFO chatter, the adb bookkeeping -- the
`host:version` that goes out before every single command -- and the ssh session
radb uses to inspect a taken port, all filtered out by default for being noise
rather than news.

## When it stops

`radb ssh` stops when you log out, and has no idle timeout unless `-idle` gives
it one. `radb serve` and `radb link` exit on their own after `-idle` (20 minutes
by default) of being no use, which is either of:

- nothing connected, and nothing since,
- or no device attached in either mode, for that whole span.

An open connection counts as use even when it is silent, so an `adb shell`
nobody is typing into and a `fastboot` sitting on a long erase both hold it
open. Plugging a device in counts as someone arriving, so radb left waiting for
a phone does not exit seconds after the phone turns up.

The reason for exiting rather than idling is what the far end can see. An ssh
tunnel to a machine whose phone was unplugged hours ago looks exactly like a
working one until a command is run through it; an ssh that has gone away does
not. `-idle 0` stays up regardless.

From the remote machine, this stops radb, the tunnel and both bridges with it:

    adb connect radb-shutdown

There is no adb service for "stop whatever is behind this server", but `adb
connect` is the one stock command that carries a word of your choosing to the
server and prints the answer, so the proxy answers that one itself instead of
passing it on. Nothing is connected to anything; radb replies and exits:

    connected to radb-shutdown: radb is stopping. The tunnel and both bridges
    go with it; run radb link again on the device host to bring them back.

The wording opens with `connected to` because adb exits non-zero on any other
answer, and a shutdown that worked should not look like one that failed.

`-remote-shutdown=false` withholds it. Reaching that port already means being
able to drive the device, so it grants nobody anything new -- but on a box where
a stray script could take the link down mid-flash, it is worth turning off.

## Things that will bite you

**A mismatched adb client will try to kill your adb server.** This is the one
failure worth understanding, because the client does real damage before it
reports anything useful. When the version it expects differs from the server's,
it sends `host:kill` and starts a replacement -- which across a tunnel means it
takes down the server every other session is using and cannot put one back.

`radb serve` therefore puts a proxy in front of the adb server and points the
tunnel at that instead. The proxy refuses `host:kill`, so the server survives,
and answers with a message the client prints verbatim:

    adb server version (40) doesn't match this client (41); killing...
    error: radb refused to kill this adb server: it is shared over a tunnel and
    other sessions depend on it. If your adb just complained of a version
    mismatch, it disagrees with this server (which reports 40): install
    platform-tools whose adb matches and retry. If you meant to end the link,
    use: adb connect radb-shutdown

The same answer meets an `adb kill-server` or `adbgo server stop` typed on the
remote machine, which is why it says how to end the link properly.

The proxy never rewrites the version itself. That number is a compatibility
contract, and lying about it would trade a loud failure for a quiet one.

**The bootloader and fastbootd are the same thing to the bridge.** Both expose
the same USB interface, and whichever is attached is what a client gets;
`fastboot getvar is-userspace` says which.

**While no device is in fastboot mode, fastboot waits.** The bridge hangs up on
a client before the handshake when it has nothing to offer, which is how a
network bootloader that is not there looks. Stock fastboot then prints

    error: No initialization message received (...). Target may not support TCP fastboot
    < waiting for tcp:127.0.0.1:5554>

and tries again every second until the device appears, as it would on USB. The
first line is noise; the second is the truth. This is also what carries
`fastboot reboot fastboot` and `reboot bootloader` across the gap while the
device re-enumerates.

**A device that stops taking data is given up on after 30 seconds.** A write to
the device that makes no progress for that long ends the session with a warning
saying so, rather than holding the device -- and every client queued behind it --
for the whole of `-timeout`. A device in that state has usually lost its place in
a download and needs rebooting.

**One client at a time.** A USB interface can only be claimed once. A second
`fastboot` waits for the first to disconnect, and the log says that it is.

**USB permissions.** Access to the device node usually comes from the ACL
`systemd-logind` grants the active login session, which is why this works
without root from a desktop session. A `radb serve` started as a system service
with no session has no such ACL and needs a udev rule granting your group access
to the bootloader (`18d1:4ee0` for Pixels).

**A device in the bootloader is invisible to adb.** A remote `adb devices` goes
quiet at exactly the moment you want to know where the device went. The proxy
fills that silence in, which is what the extra entries below are for.

**Which fastboot commands exist is up to the device.** `fetch` needs userspace
fastbootd and an unlocked device, and bootloaders restrict which partitions it
will read. `get_staged` is frequently unimplemented. The bridge relays whatever
the bootloader says, including its refusals.

## The device list as a status channel

Both columns of `adb devices` are free text that the client prints without
interpreting, so the proxy uses them to explain states that would otherwise be an
empty list:

    List of devices attached
    0A021FDD4005CG                  device
    radb-ADB-VERSION-MISMATCH       a-client-tried-to-kill-this-v41-server-at-10:16:04

and, when the device has gone into its bootloader:

    0A021FDD4005CG                  in-fastboot-mode-use-fastboot-not-adb

Real devices are always listed first and untouched. Note the reach of each
channel: the version check runs before `host:devices`, so a client that fails it
never asks for the list and only ever sees the `error:` line above. The entry is
a breadcrumb for whoever looks next -- a healthy client, or `radb doctor`, which
reports the same incidents with full timestamps.

Pass `-inject=false` to `radb serve` if anything you run parses `adb devices`
strictly enough to object.

## Verified against

A Pixel 5 (`redfin`), unlocked, over the bridge with stock `fastboot` 37.0.0:

- `getvar` including `getvar all` -- 186 INFO lines relayed in order
- download data phase -- `stage` of 32 MiB at ~18 MB/s
- upload data phase -- `fetch vendor_boot_b`, 96 MiB, twice, byte-identical
  (`sha256 eb3058d8...`), ~40 MB/s
- `FAIL` relaying, `reboot`, `reboot fastboot`

The adb half was checked against a real client driven into a genuine version
disagreement (a stand-in server reporting 40 to a client expecting 41): the
client sent `host:kill`, the proxy refused it, zero kills reached the server, and
the client printed the explanation above.

The whole path was then run over a real ssh reverse tunnel into a throwaway sshd
left at its stock forwarding defaults -- device list, `host-features`, the
refused kill and its message, and a fastboot command reaching the bridge.

The logging, the idle timeout and the remote shutdown were checked against a
Pixel 10 Pro through the proxy with `adb` 1.0.41: `shell`, `push` and a failing
`shell` each produced one line naming the command and its status, the device was
reported present at startup, `adb connect radb-shutdown` printed its answer and
exited 0 with radb gone a moment later, and both idle paths -- no client, and no
device -- brought it down on their own and said which one had.

Stopping a remote adb server was checked against a throwaway sshd left at its
stock forwarding defaults, with stand-in adb servers on both ends
(`go test ./cmd/radb`, which skips if there is no `sshd` to run): a server
squatting on the remote port is identified, stopped, and replaced by the link;
`-takeover=false`, another radb's proxy, and a listener that is not adb are each
left running and reported. `radb ssh` was checked the same way: the remote shell
sees both variables, the port answers for as long as the shell is open and is
gone when it exits, the shell's exit status comes back, and the log stays out of
the terminal while the shell has it. It was also run once under a
pseudo-terminal into a fish login shell. None of this has yet been run against
a real `adb` or `fastboot` binary, or a real device.

Not yet run against a device: download payloads now reach the device in whole
1 MiB writes however the network delivers them. Before, a payload that arrived in
uneven pieces was written in uneven pieces, each ending in a short USB packet. A
256 MiB sparse chunk sent that way to a userspace fastbootd (MT6878) stopped
after a few MiB and held the bridge for ten minutes; a short packet ending the
transfer early on fastbootd's side is the explanation that fits, but it is an
inference until a flash over a real tunnel confirms it. The pre-handshake
refusal and the `~/.fastboot/devices` entry were checked with stock `fastboot`
34.0.4 and 37.0.0 against the bridge with no device, and by `go test`.

With platform-tools-go (`adbgo` and `fastbootgo` built from 64731a4), using its
real binaries rather than stand-ins: an `adbgo` client through the proxy to an
`adbgo` server and platform-tools-go's fake device -- `devices`, `shell` with
exit status, a 3 MB `push` byte-identical, `pull`, `ls` -- then the same client
over a real link, where an `adbgo` server holding the remote port was stopped,
`server stop` was refused, and `connect radb-shutdown` ended it; radb starting
the `adbgo` server itself; and `fastbootgo` through the bridge to a scripted
bootloader for `getvar`, `devices` and a 3 MiB `flash`, byte-identical. The
last two parts are `go test` cases that skip when the tools are not installed.
Not run: any of it against a real device, or stock `adb` as the client of an
`adbgo` server.

## Prior art

`adb` alone is covered by [adb-proxy](https://github.com/paulo-raca/adb-proxy)
and [remote-adb](https://github.com/nisargjhaveri/remote-adb).
[remote-fastboot](https://github.com/geo-stark/remote-fastboot) is the same idea
as the bridge here, in C, unmaintained.
