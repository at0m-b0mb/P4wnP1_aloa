# changelog

## v0.9.5 -- 2026-12-12 -- the engine can be told from whatever else holds its port

### Callers on the device

- **The JSON API also listens on a unix socket, `/run/p4wnp1-engine/api.sock`.**
  The CardputerZero panel and the hotspot helper both called the API at
  `127.0.0.1:8000`. That port is unprivileged, so while the service is down
  (an upgrade, a crash, a stop) any local process can bind it and answer in
  the engine's place. It cannot use the token it is handed, because sessions
  die with the service, but it can lie: a join QR for a network it chose on
  the panel, or a name and key that the root hotspot helper then writes into
  `hostapd.conf`. A port says nothing about who is behind it. The service now
  makes a directory only root can write (0755) and listens on a socket in it
  (0666), so a caller can check with `lstat` that root made it and ask the
  kernel for the peer's uid before sending anything.
- The socket serves `/api/v1/` and nothing else: no console files, no login,
  no gRPC-web. It is the same handler as port 8000, so every request still
  needs a bearer token and the panel's credential is still held to its
  allowlist.
- The service makes the directory itself, because it starts before
  `sysinit.target` and `systemd-tmpfiles` may not have run. A socket left by
  a killed service is replaced; anything else at the path is refused and left
  alone. If the socket cannot be made the service logs a warning and carries
  on: the console and the CLI do not need it.
- Ports 8000 and 50051 are unchanged. The web console, the CLI and panels
  from before this change work as they did.
- Tests: `service/api_socket_test.go`; `tools/smoke-test.sh` checks the modes,
  the answers and that the socket goes away on shutdown, against the real
  binary.

### The CardputerZero packages (p4wnp1-aloa 0.9.5 .deb, p4wnp1-panel 0.9.13)

- **The hotspot helper asks the engine on the socket only.** It runs as root
  and writes the hotspot's name and key into `hostapd.conf`; it used to take
  them from whatever answered on port 8000. It now checks that the socket and
  its folders are root's and that root is listening, and has no fallback.
- **The package installs a marker, `/usr/lib/p4wnp1-aloa/api-socket`.** It
  tells the panel that this engine has a socket, so a panel that finds no
  socket talks to nothing instead of falling back to the port. The package
  build refuses an engine binary that has no socket.
- **The boot gate probes the socket**, and the port only when no socket
  exists.
- The panel's side is in panel 0.9.13.

## v0.9.4 -- 2026-12-09 -- Eject means eject, and uninstalling gives the launcher back

### USB Mass Storage

- **Eject works while the host has the disk mounted.** The console's Eject and
  image swap both promise that the host loses the disk at once, but the engine
  cleared `lun.0/file`, which the kernel refuses (EBUSY) for exactly the disk a
  host has mounted: every operating system locks the medium on mount, so Eject
  failed in the ordinary case. On EBUSY the engine now writes
  `lun.0/forced_eject` (Linux 5.18 and later), which detaches the image
  whatever the host thinks; the host sees "medium not present", as if a card
  were pulled from a reader. A kernel without that attribute still gets the
  old explanation (eject on the host first), now with the reason the forced
  eject failed. Tests: `service/ums_mount_test.go`.

### The CardputerZero packages (p4wnp1-aloa 0.9.4 .deb, p4wnp1-panel 0.9.4)

- **Uninstalling while P4wnP1 is the auto-start app returns to the launcher.**
  After an auto-start boot the gate has stopped APPLaunch, and only the
  panel's wrapper started it again. Removal stopped the panel's unit, systemd
  killed the wrapper with the panel, and the launcher never came back: the
  screen kept the panel's last frame. A reboot before the removal had
  finished went straight back into P4wnP1. Now the wrapper survives the stop
  and reopens the launcher, the panel's prerm reopens it for the user who
  owns one (never a second launcher), and the uninstaller switches auto-start
  off as its very first step, so even an interrupted removal boots to the
  launcher.
- **The Cable page follows the cable.** It read what was deployed only when
  opened, so a deploy from the web console never reached a device showing
  Cable. It now re-reads every 1.5 s; toggles the owner has not changed
  follow the cable, edits not yet deployed are kept. The footer says what is
  on the cable and whether a computer is connected, and "Deployed" no longer
  says the host sees the gadget when nothing is plugged in.
- **The store icon is the gold bolt again**, the launcher's own mark. A repo
  art refresh had put the November bar-chart icon back.

## v0.9.3 -- 2026-12-06 -- the device names its maintainer, and the CardputerZero boots straight into P4wnP1

### The USB identity

- **New default strings.** The default gadget's manufacturer string is now
  `at0m-b0mb` (was `MaMe82`) and its product `P4wnP1 A.L.O.A.` (was
  `P4wnP1 by MaMe82`): in the service's default, the shipped database
  (`dist/db/init.db`), the fallback script `servicestart.sh`, the defaults of
  `P4wnP1_cli usb set` and the tutorial. A USB descriptor names the maker of
  the device in the port; MaMe82 stays credited as P4wnP1's author in the
  README, the source headers and this file. The strings live in one place,
  `common_web/usb_identity.go`, shared by the service and the CLI.
- **Unchanged on purpose:** VID:PID `0x1d6b:0x1347`, the serial
  `deadbeef1337`, the MAC defaults and the word "P4wnP1" in the product name,
  all of which detection rules match. The configfs gadget is still called
  `mame82_gadget`; no host sees that name.
- **Existing devices are migrated when the engine starts.** A stored USB
  template whose manufacturer AND product both still equal the old defaults,
  exactly, gets the new ones before the startup template deploys. A template
  where an operator changed either string is not touched, not even rewritten.
  Tested against the database v0.9.2 shipped
  (`service/testdata/init-v0.9.2.db`, hash pinned).
- **`tools/initdb -usb-identity`** applies that same migration to the shipped
  database, and the tool now writes live values only. A badger backup keeps
  every version of every key, so after the SSID rename the file still held the
  old 32-byte SSID as a superseded version; it now holds one version per key.

### The CardputerZero package (p4wnp1-aloa 0.9.3 .deb, p4wnp1-panel 0.9.3)

- **Auto-start goes from the boot logo straight to P4wnP1.** The gate used to
  fire from a timer 8 s after login, so the launcher drew first and was closed
  again. Now the gate starts with the session, ordered before APPLaunch, and
  decides before the launcher draws: if the engine answers, the launcher's
  start is cancelled and the panel opens instead; if the engine is stopped or
  silent, the launcher opens as usual and nothing takes the screen later.
- **The boot logo gives way to the panel.** The image's splash (`fb_load`)
  holds the display until it sees APPLaunch running, so with the launcher
  skipped the panel ran hidden behind the logo. The gate now waits for the
  panel's first frame, then ends the splash: logo to panel, no black gap.
  **New polkit grant:** the `sudo` group may stop `fb_load.service`, and only
  stop it. If the panel cannot start, or the splash cannot be ended, the
  launcher opens instead and ends the splash by itself. The saved screen
  brightness is restored, as APPLaunch does. On the device: logo at 15.7 s,
  panel at 31.2 s, splash ended at 33.0 s; the launcher never started.
- **The panel's Target row** reads the USB controller's own status register.
  Unplugging the cable used to leave it on "computer connected": the CM0 has
  no VBUS sense and the UDC state never leaves `configured`.

## v0.9.2 -- 2026-12-06 -- the panel's key opens only the panel's doors

A security review of the engine, the CardputerZero panel and the packaging
between them. The largest finding: the panel's copy of the engine credential
was the full-power local token, so any program running as the device's user
(another store app, a browser exploit, a script) could read it and run
anything as root through the API. Everything below is fixed and tested; what
is not fixed is listed at the end.

A signed-in console session is still root on purpose (it runs payloads and
reflexes as root). **Guard the console password and keep the console off
networks you do not trust.**

### The panel's credential is limited to what the panel does

- **A new panel token, `/run/p4wnp1/panel.token`.** It reaches the 37 RPCs the
  panel uses and nothing else: no file writes, no bash, no event stream, no
  method list, no panel mirror, no session list or revoke. The handoff now
  copies THIS token to the user, never `local.token`, which stays root's
  alone. Both are re-issued when sessions are revoked.

### The web console

- **A Content-Security-Policy** (`script-src 'self'`, `frame-ancestors
  'none'`, `object-src 'none'`, `base-uri 'none'`), plus `X-Frame-Options:
  DENY`, `nosniff` and `Referrer-Policy: no-referrer`. The one inline script
  (the theme boot) moved to its own file so the policy needs no exception.
  Console assets are `?v=35`.
- **No directory listings** of the console's folders.
- **Only the device's own `.local` name is accepted.** Any `*.local` used to
  pass the Host check, so a machine on the network that answered mDNS for a
  name of its own could serve a page and rebind it to the device.
- **The auth endpoints' answers are not cached** (`Cache-Control: no-store`).
- **Typing in a dialog or on a button no longer triggers page shortcuts.**

### The engine

- **The DHCP server's lease script is confined to the scripts folder**, like
  trigger scripts. Any absolute path used to be written into dnsmasq's config,
  and dnsmasq runs it as root on every lease.
- **DHCP settings are checked before the interface is torn down.** A bad
  setting used to take the interface down first and then fail.
- **Connections that never finish are cut off.** Every request gets 15 s to
  arrive before it has signed in; each listener takes at most 128 connections;
  the service may run at most 512 tasks. A peer that sent headers and then
  trickled a body (or nothing) used to hold a socket and a goroutine in this
  root process for as long as it liked.
- **The LCD mirror is refused while the first-boot password is waiting** to be
  shown on the panel (409), and the engine only talks to a panel socket owned
  by a user who is running `/usr/bin/p4wnp1_panel`.
- **A trigger group that sends to itself stops after 8 hops** (and 64 sends in
  flight), instead of looping until the engine fell over.
- **Bluetooth pairing codes are no longer written to the log.**

### The CardputerZero panel and its package (p4wnp1-panel 0.9.2)

- Environment overrides (API address, token path, install command, ...) are
  honoured only by the desktop simulator, never by the device build.
- The engine installer runs with a fixed PATH, locale and directory; holds the
  manifest's package names to Debian's rule; never lets apt remove anything;
  and no longer finishes another package's interrupted install as root (it
  stops and says so).
- The password typed on the setup card is never in the screenshot, the remote
  mirror or remote keys; its buffer is wiped and not copied; the child gets no
  other open file descriptors.
- Answers from the engine are capped at 1 MB and never go through a proxy.
- Screenshots are written 0600, never followed through a symlink, never to
  `/tmp`.
- The first-run password is wiped from memory, and from the screen's labels,
  when the walkthrough closes.
- The hotspot helper only trusts a root-owned config file, and only counts
  root's hostapd.
- Install and removal can no longer hang on a user session that does not
  answer.

### Not fixed (known)

- The console is reachable on every interface the engine serves, home Wi-Fi
  included, over plain HTTP.
- 128 connection slots can still be held by a peer cycling connections; a
  signed-in gRPC connection may idle for 15 minutes.
- A loop that goes through a bash script calling `P4wnP1_cli`, or through a
  template deploy, is not counted by the hop limit.
- Any local user can start the real panel binary under their own account;
  the mirror check cannot tell that apart from the panel.

## v0.9.1 -- 2026-12-06 -- installs as a package beside the OS, and four ways out of the console are closed

v0.9.0 assumed it owned the whole device. This release is the one the
CardputerZero panel installs as an ordinary Debian package on a stock OS, and
most of it is what that exposed: an engine that took the Wi-Fi from
NetworkManager at boot, a first boot that rotated the owner's root password and
SSH host keys, and several API inputs a signed-in session could use to make
root read or write files outside the folders it is given. Existing installs update in place with
`p4wnp1-update`; the images are still v0.9.0's (flash one, then update).

### Four ways out of the console's folders (fixed)

A signed-in console session is still root on purpose: it runs bash payloads
and reflexes as root, which is what the tool is for. **Guard the console
password and keep the console off networks you do not trust.** What changed is
that these inputs could reach files and configuration beyond what the console
is meant to touch:

- **Mass storage served any file.** `umsBackingPath` honoured absolute paths
  and `../`, so a console session could hand the USB host `/etc/shadow` or the
  whole SD card (`/dev/mmcblk0`) read-write. Images are now bare names only,
  the extension must match the kind, the resolved file must be a regular file
  inside its folder after following symlinks, and the check runs before the
  current gadget is torn down.
- **DHCP settings wrote dnsmasq configuration.** Every field is written as one
  `key=value` line, so a line break in any of them added configuration of the
  caller's choosing, and dnsmasq runs `dhcp-script` as root. Fields with line
  breaks are refused, and the lease file must be `/tmp/dnsmasq_<iface>.leases`
  (it was used as given, so root would create or delete any path).
- **Change-password trusted the username in the body.** Any live session,
  including the device's own local-script token, could set any user's
  password. A session now changes only its own, and the old-password check
  goes through the same throttle and bcrypt queue as login (it used to sleep
  on its own goroutine, so parallel guesses cost one delay in total).
- **The auth body had no read deadline**, so a client trickling bytes held a
  goroutine and a socket before any password was checked.

### Living beside NetworkManager

- The startup deploy no longer puts hostapd, 172.24.0.1 and a DHCP server on
  `wlan0` when NetworkManager holds it as the uplink (it was serving DHCP on
  the owner's home LAN). The access point's identity is still recorded, so the
  panel's join code and sharing hotspot have something to broadcast.
  `servicestart.sh` has the same guard.
- First boot recognises a package install and leaves the root password, SSH
  host keys, accounts and the boot partition alone. It used to rotate them,
  which looked like a man-in-the-middle the next time the owner used ssh.
- Generated passwords and keys use an alphabet without look-alikes
  (no l/I/1 or 0/O), because they are read off a 1.9-inch screen.

### Reliability

- One misbehaving payload ends that job, not the root service that owns USB,
  Wi-Fi and the console. Two triggers firing together can no longer run two
  scripts on one VM; job IDs are atomic; finished jobs keep their last 32
  results instead of vanishing.
- Gadget redeploys no longer leak two goroutines each (LED watcher and read
  loop); Wi-Fi and Ethernet settings are validated before teardown, not after.
- A Bluetooth controller error no longer panics on a nil pointer.
- `p4wnp1-healthcheck` finds units in `/usr/lib/systemd/system` and its
  `--login-test` logs in again; `p4wnp1-update` refuses to run on a package
  install, where apt owns the files.

### The CardputerZero panel

The engine serves the panel's screen and keys to the web console
(`/panel.png`, `/panel/press`, `/panel/info`, all behind login) and refuses
both while the panel is showing the first-boot admin password, so a remote
viewer can neither see it nor press the key that erases it. The live view
refetches on each key instead of polling every 500 ms.

## v0.9.0 -- 2026-11-26 -- you can update without losing your work, and the journal stops collecting your payloads

v0.8.0 could only be installed by flashing a card, which costs the operator
everything they had on the device. This release adds an in-place updater, and
fixes two defects found by continuing the audit that produced v0.8.0 -- one of
which could erase the datastore that updater exists to protect.

### A restore could erase everything and report success (audit S2)

`Restore(replace=true)` cleared the live database **first**, then loaded the
backup file, then discarded the error that load returned and ended in
`return nil`. Hand it a truncated or corrupt backup and every template, loadout
and reflex was gone, with "Restored" on screen.

That is not an exotic input for this device. It is powered off by being pulled
out of a USB port, which is exactly how a half-written backup comes to exist --
the same reason badger is opened with `Truncate` in the first place.

The order is now: load the backup into a temporary database, count its keys,
refuse it if there are none, and only then touch the live data. Failures are
counted and reported rather than swallowed.

Writing the test for this found a second thing: badger's `Load()` does not
return an error on a malformed file, it **panics**. Checking the error was not
enough, so the load runs inside a `recover()`. Four tests cover a corrupt
backup, a truncated one, an empty one, and -- as the control, because every
other test here would pass for an implementation that refused all restores -- a
good one.

### The service log printed what the payloads typed (audit S3)

`jsType` logged the first fifteen characters of every `type()` call, and the
**entire string** when a write failed. On a tool whose payloads type passwords
into a host, the journal was collecting them. It now logs the length and the
error.

**That fix was not enough, and an earlier draft of this entry wrongly said the
leak was closed.** An adversarial review of this release found the real one
sitting next to it: `controller.go` packed the **complete HIDScript source**
into the `JOB_STARTED` event, and both event handlers printed the whole struct
with `%+v`. The unit sends stdout to the journal, so every payload's full text
— every `type()` literal in it — was archived on **every single run**, not only
on error, and in full rather than truncated. The narrow fix had shrunk a
fifteen-character leak while a complete one stayed open beside it.

Three things changed:

- The script source is no longer put in the event at all. Nothing read it:
  every other event carries a fixed English string, no console view consumes
  it, and the commented-out `ScriptSource` field beside it says it was never
  finished.
- `hid.Event` now has a `String()` method that reports `Message` as a byte
  count. `fmt` consults it for `%v`, `%+v` and `%s`, so this covers the two
  handlers that exist and any added later — which matters more than patching
  the call sites, because the next `%+v` on an event is the kind of line nobody
  reads twice.
- The payload's **result** no longer goes to the journal either. A recon script
  returns hostnames, usernames and network configuration; that still reaches
  the operator over the authenticated event stream, which is the channel they
  asked for, rather than being written to the card forever. Errors are still
  logged in full, deliberately: they describe the operator's own script, which
  is the thing to debug with, whereas the result describes the target.

`hid/keyboard.go` also logged each character it could not map, quoted and as
hex. That line is reached from the call `jsType` makes immediately after it
stops logging what it types, and the characters it fires on are the unusual,
high-entropy part of a passphrase. It now reports the position and the layout
name, which is enough to fix a layout problem with the script in front of you
and says nothing on its own.

### Two latent bugs in `hid/`, found by giving the package a test target

`hid/` is linux-only, so it never compiled on the development machine and **no
test from it had ever run** — in `verify` or anywhere else. That is how the
leak above survived the first pass. Adding `./hid/...` to `test-linux` made
`go vet` run against it for the first time and it immediately reported two
real defects:

- `KeyboardOutReport.String()` fell back to `fmt.Sprintf("%+v", kr)` **on
  itself**, which calls `String()` again until the stack runs out and takes the
  service with it. The author had left a `//ToDo: check if this works or calls
  a loop`. It called a loop. Only reachable when `MarshalJSON` fails, which is
  why it sat there unexercised.
- `RunAsync`'s busy error was `fmt.Sprintf("VM %d ...")` with no argument, so
  the operator saw `VM %!d(MISSING) couldn't start new job` — losing the only
  fact in the message that says which VM is busy.

### The device could not say what version it was running

`common_web.VERSION` was a `const` pinned at `v0.1.1`, and `image/build.sh`
stamped `-X main.version`, a symbol that does not exist -- so the linker flag
was accepted and did nothing. A device running v0.8.0 introduced itself as
v0.1.1 in its own startup log. `VERSION` is now a `var` and the build stamps the
real tag into it.

### Updating in place

`p4wnp1-update` installs a ~25 MB bundle instead of a 650 MB image:

```bash
sudo p4wnp1-update              # the latest published release
sudo p4wnp1-update --check      # what is available; changes nothing
sudo p4wnp1-update --version v0.9.0
sudo p4wnp1-update --file bundle.tar.xz
sudo p4wnp1-update --rollback   # undo the last one
```

It replaces the binaries, units, console and keymaps; **merges** `scripts/` and
`HIDScripts/` so your own files survive; and never touches `store/`, `ums/`,
your `.db` backups, `/etc/p4wnp1/` or `/boot/firmware/`. It snapshots the
install to `/var/backups/p4wnp1/<stamp>` first, health-checks the API
afterwards, and replaces itself last, by atomic rename, only once the new
service has answered.

**This release is the first one the updater can actually use.** v0.8.0 shipped
images only, and the default mode resolves `latest` and then fetches
`P4wnP1-ALOA-<tag>-update-<arch>.tar.xz` -- which 404s against v0.8.0. Both
architectures' bundles are attached here.

Verified on hardware, in this order: update, rollback, update again. The
rollback exposed its own bug -- `[ -r "$SNAP/VERSION" ] && cp` silently does
nothing when the file is absent, so the device reported a version it was not
running. It now writes `unknown` rather than leaving a stale answer.

`PrivateTmp=yes` (v0.8.0's C6) is also now verified on hardware, by the update
that installed it. That produced a symptom worth writing down: afterwards the
service's `/tmp` is private, so a file put there through the API *before* the
update is no longer visible to it. That looks exactly like a failed upload and
is in fact proof the unit file took effect.

### Honest limits

- **The AUTOMATIC rollback has never fired.** Update, update again, and
  `--rollback` by hand are all verified on a real device. The path taken when
  the post-update health check *fails* is implemented and reviewed, not
  exercised -- triggering it means deliberately installing a service binary that
  will not start.
- **The arm64 images have never been booted.** Both arm64 variants ship
  untested on a real Pi Zero 2 W.
- **Twelve of the fifteen payloads have never typed into a host.** Passing:
  `mac-01-hello`, `mac-03-lock`, `platform-detect`, all against a Mac.
  `mac-02-recon` is a recorded **failure** -- Raycast owns CMD+SPACE on that
  host, so the script pressed ENTER on whatever the launcher had selected.
  `docs/payload-test-log.md` is the running record and each file's own
  `VERIFIED:` line is the authority.

## v0.8.0 -- 2026-10-14 -- security release

The first release since v0.7.1. Everything tagged between them (v0.7.2 to
v0.7.6) was never published, so if you are coming from v0.7.1 this also brings
the OLED panel work, the rebuilt web console and the USB mass-storage fixes.

Ten defects, from two audits and from driving a real device. Each is listed with
what an attacker could actually do, because "hardening" is not a description.

### Credentials were readable by anything on the device

The generated SSH password is written to `/boot/firmware/p4wnp1-credentials.txt`
-- deliberate, because a headless appliance has no other way to show it to you.
But vfat carries no Unix ownership, so the mount options set the mode for the
whole partition, and Raspberry Pi OS mounts it `defaults`, which is 0755.
Measured on a running device: `-rwxr-xr-x 1 root root`. Any unprivileged
process could read the password of an account holding `NOPASSWD:ALL` sudo --
no card, no physical access.

The boot partition now mounts `fmask=0177`, so every file on it is 0600. The
image build fails if that is missing, because the failure is silent: the image
boots, the file is correct, and only a mode nobody looks at is wrong.

Whoever holds the card can still read it. Nothing on the device can prevent
that, and the file still says so.

### A WiFi client could choose what the device typed into the attached host

`DHCP_LEASE_HOST` is the client's own DHCP option 12, and it was interpolated
raw into the HIDScript preamble: `var DHCP_LEASE_HOST='...'`. A hostname of
`x';type('...');var y='` closed the string and appended statements. An
unauthenticated party in radio range chose the keystrokes and the operator's own
trigger delivered them.

All nine interpolated values now go through a proper JavaScript string literal,
including `U+2028` and `U+2029`, which are line terminators in JavaScript and
end a statement from inside the quotes.

A stock device was not exposed, because no shipped template arms a DHCP-lease
trigger. But running a payload when a client takes a lease is what the feature
is for.

### Bluetooth paired on a PIN printed in this project's source

`1337`, in three places, with Discoverable, Bondable and the NAP network service
all on at every start -- and no equivalent of the guard WiFi already had. The
PIN was also written to the log on every pairing attempt, and `RequestPasskey`
returned the same constant.

A per-device PIN is now generated and substituted in the deploy path, which is
the one chokepoint the startup defaults, a restored template and the operator's
RPC all pass through.

This does not make legacy pairing strong: with Secure Simple Pairing off, the
link key derives from the PIN and a captured pairing exchange can be attacked
offline. It removes the part that needed no capture at all.

### Revoking a session did not stop a live event feed

A gRPC stream authenticated once, at open, and never again, so a revoked token
-- or a changed admin password -- kept receiving DHCP leases, HID job results
and trigger fires. Expiry did not stop it either. The control failed silently in
the operator's favour: the revoke returned 204 and the session list then omitted
it, so the console said the intruder was gone while the feed ran.

The JSON API's event stream had been fixed for exactly this. The gRPC sibling
now re-checks on the same 20-second interval.

### The rest

- **The WiFi passphrase was a command-line argument** to `wpa_passphrase`, so it
  sat in world-readable `/proc/<pid>/cmdline`. It goes on stdin now.
- **A failed hostapd config write was ignored** and the access point started on
  whatever was already at the fixed `/tmp` path -- the previous deployment's
  SSID or PSK, or an open network where WPA2 had just been asked for, while the
  console and panel reported the new settings.
- **One unauthenticated peer could open unlimited gRPC streams.** grpc-go leaves
  `MaxConcurrentStreams` effectively unlimited; it is 64 now, with keepalive
  bounds on connection age and idle time.
- **A login flood could lock the operator out.** `Login` ignored the request
  context, so a client that hung up still paid a full bcrypt and the failure
  delay, and nothing bounded the queue they were filling. The queue is capped
  and returns 503 rather than growing; abandoned logins stop costing.
- **Config files holding PSKs lived in the real `/tmp`.** The main unit now has
  `PrivateTmp=yes`, which the OLED and first-boot units already had.

### USB mass storage, found by using it

Four defects that no container could have caught, because a container has no
configfs:

- Mass storage could not be enabled **without an image at all** -- the empty
  backing path was a zero-length write, which configfs answers with EFAULT, and
  the whole deploy reverted. The shipped default is an empty path, so "a
  removable drive with no media" never worked.
- An empty LUN read back as `"."`, so the console reported a drive with no media
  as holding an image named dot.
- `EBUSY` on eject now says the attached **host** is holding the medium and must
  release it, instead of an errno that reads like a fault on the Pi.
- Copying payloads from a Mac left AppleDouble sidecars (`._name.js`) in the
  payload list, because the filter only looked at the extension.

Attaching, reading, hot-swapping and ejecting are all verified on hardware now.

### Payloads

Fifteen HIDScripts for Windows, macOS, Linux, Android and iOS, plus a keymap
verifier and an LED-based OS guess. **None has been run against a real host
yet**; every file says so in its own header.

Android and iOS are deliberately short. The shipped USB HID descriptor declares
only the Keyboard/Keypad usage page, so the Android HOME and BACK buttons, the
iOS system keys and every media key are not sendable by this device -- which is
what most published Android BadUSB material depends on.

### Tooling

- `tools/hidscript-check` -- the first gate that looks at the payloads. It
  compiles each with the real otto and validates every `press()` token and
  `layout()` name. It self-tests on every run, which is how it caught itself
  reading its own documentation as code.
- `tools/deploy-service.sh` -- install a rebuilt service over SSH without
  reflashing, so a fix can be verified on hardware in the sitting it was
  written.


## unreleased -- console usability and stability

A second audit pass over v0.2.0, and the verification that would have caught
each of these the first time.

### The Keystrokes view did not work at all

Every RPC in the HIDScript path used a wrong request shape -- `dir` sent as a
boolean, `content` instead of `data`, an absolute path where a relative one was
required, a read with no `len`, and a response field that does not exist. You
could not run a script, and loading a stored one silently gave you an empty
string. That is the core creative task on this device.

### "Use at boot" erased the boot configuration

`SetStartupMasterTemplate` takes a `StringMessage` whose field is `msg`; the
console sent `templateName`. The JSON bridge discards unknown fields, so the
request succeeded and set the boot default to an empty string.

### Other fixes

- A self-recursive `dataTable()` helper silently removed every table from
  Radio, Reflexes and Loadouts. Valid syntax; `node --check` passed it.
- Tables scrolled the whole page sideways at 375px.
- A USB attach or detach re-rendered the Cable view and discarded in-progress
  edits -- an event that arrives exactly when someone is mid-edit.
- The focus indicator measured 1.27:1 against a 3:1 WCAG requirement.
- The HID warning was skipped when Keystrokes was deep-linked.
- The job list never refreshed, so a finished job showed as running.
- badger opened without `Truncate`, so an unclean shutdown -- the normal way
  this device is powered off -- left it refusing to open.
- `rm -rf "$P4ROOT/$d"` in the image builder, unguarded, as root in a chroot.

### Learnability

- **Overview**, now the default view: a plain-language primer on what the
  device is, a live status strip, and the four concepts explained in the
  product's own vocabulary. Assembled entirely from existing RPCs.
- **Reflexes can be built from the UI.** It was read-only -- the device's
  distinguishing capability was the one thing the console would not let you
  touch. Create, arm, disarm and delete, with the form driven by the same table
  that builds the wire payload.
- **A HIDScript reference** on the page you write scripts on, listing all 24
  functions the VM exposes. They are injected at runtime and appear in no file
  an operator can open.
- **Saving scripts to the device.** There was no way to do it; anything written
  in the console was lost on navigation.
- **Each USB function explains itself**, including the one genuinely
  non-obvious thing: RNDIS is what Windows accepts, CDC ECM is what macOS and
  Linux accept, and the answer is usually both.
- **Errors are translated** into what went wrong and what to do, with a button
  to the view that fixes it.
- Real dialogs replace all 10 `window.prompt`/`alert`/`confirm` calls. Those
  could not validate, could not explain consequences, and `prompt()` is blocked
  outright in some mobile browsers -- and this console is often driven from a
  phone.
- Skip link, nav landmark, labelled log region, and tables that scroll in place
  instead of taking the page with them.

### Verification added

Each of these exists because a bug got past the previous gate.

- `make check-rpc` -- every console RPC payload against the `.proto`. Would
  have caught all five wrong-field bugs.
- `make check-render` -- all seven views rendered in jsdom. Catches runtime
  failures that `node --check` cannot see.
- `make check-js` -- parses the console JavaScript.
- `make mock` -- a shape-strict mock device, so the console can be developed
  with no Pi. The previous mock accepted whatever it was sent, which is what
  let four wrong field names ship.
- `make smoke` grew to 24 checks; the contrast suite to 21 pairings, now
  including the focus indicator.
- shellcheck widened to the image pipeline and tools.


## v0.2.0 -- 2026-10-06

The project did not work. This release makes it boot, adds a usable interface,
and ships flashable images.

### The reason it was broken

`CheckLibComposite` ended in an unconditional `log.Panic(err)` that fired even
on its own success path. On a stock Raspberry Pi OS cold boot it was reached
every time, inside `NewService()`, with no `recover()` anywhere in the path. No
gRPC, no web console, no access point. Because the `modprobe` succeeded just
before the panic, a manual restart made the device look healthy -- only cold
boots failed, which is why it presented as intermittent.

Four more showstoppers sat behind it: an exposed RPC whose body was
`panic("implement me")` (any authenticated request ended the process), a WiFi
constructor that panicked on an ordinary udev race, 20 of 21 CLI call sites
dialling without the bearer token so nearly every command failed
`Unauthenticated`, and an access point broadcasting a PSK published in this
repository.

### Added

- **A working web console** (`dist/www/app/`). Plain HTML/CSS/JS, no framework,
  no build step, 188KB with webfonts. Six views named for what the device does.
  The signature view shows, live, which USB functions a host enumerates.
- **A JSON API** (`/api/v1/`). All 82 unary RPCs exposed by reflection, plus
  the event stream as SSE. Encoding is protojson, because the service
  definition uses oneofs that `encoding/json` cannot round-trip.
- **A flashable image pipeline** (`image/`). Builds from an official Raspberry
  Pi OS Lite release for armhf and arm64, on macOS or Linux, everything
  privileged inside a container. Every image is mounted and verified before
  publishing.
- **arm64 support.** Pi Zero 2 W / 3 / 4 / 5. The build tags that blocked it
  were incidental, not a real dependency.
- **DuckyScript conversion** (`duckyscript/`, `P4wnP1_cli ducky convert`).
- **A WCAG contrast test** for the console palette (`make contrast`).

### Fixed

- The cold-boot panic, and `CheckBnep`'s `log.Fatal`.
- `ListenWiFiStateChanges` panicking; added gRPC panic-recovery interceptors.
- `/api/auth/changepw` requiring no bearer token -- a CSRF-able full takeover.
- `FSReadFile` allocating an attacker-supplied length.
- Reboot and shutdown never reaching their syscalls.
- The WiFi constructor panicking on a cold-boot race with udev.
- 20 of 21 CLI dial sites missing the bearer token.
- The access point using a PSK published in this repo.
- `install.sh` never configuring `dwc2`, so USB silently did nothing; and
  `policykit-1` aborting the whole install on Debian 13.
- A wrong-oneof type assertion that panicked on every group-receive trigger.
- Six vet defects and an unbounded-restart hazard in the systemd unit.
- Mobile layout overflow in the console.

### Changed

- The systemd unit gained `Restart=on-failure` with bounded rate limiting.
- The GopherJS client is retired; `/` redirects to the new console.
- `build_support/rpi0w-nexmon-p4wnp1-aloa.sh` removed -- it could no longer
  produce a working image, and a silently-broken image builder is worse than
  none.

### Not verified

No physical Raspberry Pi was used. Builds, unit tests, vet, image assembly and
the console (against a mock) are all verified by automation. Nothing about
real-hardware behaviour is.


## unreleased

- **Removed `.github/workflows/ci.yml`.** GitHub's anti-abuse layer kept
  flagging the workflow's git-clone step on this repo (the runner saw
  "Your account is suspended" 403s even though the account itself was
  fine), most likely because of the security-themed pre-built ARM
  binaries committed under `build/`. For a solo personal fork, local
  verification covers the same ground:
    - `make test`         -- run the `service/auth` unit tests
    - `make lint`         -- shellcheck + golangci-lint
    - `make build-armv6`  -- cross-compile the three binaries
  `.golangci.yml` stays (used by `make lint`). If you want CI back later,
  the workflow file is one `git revert e91f5e18^..HEAD` away in history.

## unreleased (earlier in this branch)

- **CLI auth subcommands (Milestone 3).** `P4wnP1_cli` now has built-in
  `auth login` / `auth logout` / `auth whoami` / `auth changepw` commands.
  Tokens cache at `~/.p4wnp1/token` (mode 0600, written atomically via
  tmpfile + rename) and a `grpc.PerRPCCredentials` implementation attaches
  the cached token to every existing CLI command's gRPC call. After auth
  hardening, this is what makes the CLI usable again. New files:
  `cli_client/auth_client.go` (HTTP client + token store) and
  `cli_client/cmd_auth.go` (cobra subcommands). `cli_client/rpc_client.go`
  picks up `tokenAuthCreds` + a `metadataContextWithToken` helper. INSTALL.md
  "CLI authentication" section rewritten with the real flow.
- **Pre-built `linux/arm/6` binaries refreshed in `build/`.** The committed
  `P4wnP1_service`, `P4wnP1_cli`, and the new `p4wnp1-hashpw` binaries are
  now built from the current source -- they include auth, the path-traversal
  fixes, and the M3 CLI subcommands. Previous binaries were upstream's 2020
  build which lacked all of that. `install.sh` is now usable on a clean
  `git clone` without any local toolchain.
- **`make build-armv6` Makefile target** for rebuilding the three binaries
  on any host with Go 1.24+ (works on macOS via cross-compile -- no Docker
  needed). Includes `-trimpath -ldflags='-s -w'` for reproducible stripped
  binaries.
- **Tests: `service/auth/` now has 25 unit tests** covering bcrypt
  round-trip, atomic persist, file mode 0600, JSON format, token
  randomness, expiry, sliding window, revocation, prune, login flow,
  ChangePassword session revocation, and timing-oracle defense on
  failed login. Tests run on every push via the new `go test` CI job.
- **Deps: `go mod tidy` upgraded transitive dependencies.** Most
  notably, `golang.org/x/net` went from `v0.0.0-20211112…` to `v0.49.0`,
  which **closes CVE-2023-44487 (HTTP/2 Rapid Reset DoS)** -- a known
  issue tracked in KNOWN_ISSUES.md. Also bumped `golang.org/x/crypto`
  to v0.47.0 (latest), `golang.org/x/sys` to v0.40.0. `go.mod` directive
  bumped from `go 1.16` to `go 1.24` (required by the new dep versions).
- **CI bumped to Go 1.24** to match the new module directive. Added a
  dedicated `go test (auth package)` job so the unit tests run on every
  push.
- **New: `dist/scripts/p4wnp1-healthcheck.sh`** -- post-install smoke
  test the operator runs on the Pi after first boot. Verifies binaries,
  data files, systemd units, firstboot completion, auth.json shape, port
  listeners, the HTTP `/api/auth/health` endpoint, and (optionally with
  `--login-test`) a real login round-trip using the credentials in
  `INITIAL_CREDENTIALS.txt`. Color-coded PASS/WARN/FAIL output.
- **Build-tag fix in `hid/AsyncOtto.go`:** added `// +build linux` so the
  file no longer trips `go vet` on macOS / Darwin (it references
  `haltirq` which is defined in `hid/controller.go`, a Linux-only file).
  Pre-existing upstream bug, surfaced by running vet from a Mac.

## unreleased (earlier in this branch)

- **Auth (M1+M2): gRPC API is no longer wide-open.** New `service/auth/`
  package introduces a real authentication layer:
    - bcrypt (cost 12) password storage in `/etc/p4wnp1/auth.json` (mode 0600);
    - opaque 32-byte random tokens with a 24-hour sliding-window TTL;
    - unary + stream gRPC interceptors that reject every RPC without a
      valid `Authorization: bearer <token>` metadata;
    - HTTP endpoints under `/api/auth/` for login / logout / whoami /
      changepw / health (these are the only public surface).
  Closes [KNOWN_ISSUES.md](KNOWN_ISSUES.md) item #6.
- **First-boot bootstrap of admin account.** The first-boot helper now
  generates a random 20-char admin password, bcrypt-hashes it via the new
  `p4wnp1-hashpw` binary, writes it to `/etc/p4wnp1/auth.json`, and surfaces
  the plaintext in `/root/INITIAL_CREDENTIALS.txt`. After bootstrap, the
  helper restarts `P4wnP1.service` so the running service picks up the new
  auth file (the service starts early in boot, before firstboot runs).
- **New binary `p4wnp1-hashpw`** at [cmd/p4wnp1-hashpw](cmd/p4wnp1-hashpw/main.go)
  for offline bcrypt + auth file management. Used by the firstboot helper
  and available for emergency password reset over SSH.
- **`golang.org/x/crypto`** added to go.mod (bcrypt).
- **Deprecation pass:** `io/ioutil` was deprecated in Go 1.16. Replaced
  `ioutil.ReadFile`, `ioutil.WriteFile`, `ioutil.TempDir`, `ioutil.TempFile`,
  and `ioutil.ReadAll` with their `os` / `io` equivalents across 13 files
  (service/, cli_client/, cmd/testhid, hid/, service/datastore). Skipped
  `ioutil.ReadDir` in [service/SubSysUSB.go](service/SubSysUSB.go) and
  [service/common.go](service/common.go) — the `os.ReadDir` replacement
  returns `[]DirEntry` instead of `[]FileInfo`, an API change risky to
  refactor without compile testing on hardware.
- **`context.WithTimeout` cancel-leak fixes** in three call sites flagged by
  `go vet -lostcancel`:
    - [service/rpc_server.go](service/rpc_server.go) `HIDRunScript` — captures
      `cancel` and `defer`s it.
    - [service/rpc_server.go](service/rpc_server.go) `HIDRunScriptJob` — runs
      `cancel()` from a watchdog goroutine after the context's `Done()` fires
      (background job, so plain `defer` is wrong).
    - [cmd/testhid/testhid.go](cmd/testhid/testhid.go) — captures `cancel`.
- **`exec.Command("which", ...)` -> `exec.LookPath`** in
  [service/common.go](service/common.go) `binaryAvailable` — portable, no
  subprocess spawn, same $PATH semantics.
- **`go.mod`**: `go 1.13` -> `go 1.16` (needed for `os.ReadFile`); removed the
  deprecated `github.com/golang/lint` indirect dependency (replaced by
  `golang.org/x/lint` years ago, only present as `// indirect`).
- **CI workflow**: bumped `setup-go@v5` to Go 1.21 for the service-side build.
  The legacy GopherJS web-client build (Go 1.12) is now documented as a
  separate stage in `build_support/Dockerfile`.
- **Repo URLs** in README, INSTALL, CHANGELOG, install.sh, and the Dockerfile
  now point at the active fork: <https://github.com/at0m-b0mb/P4wnP1_aloa>.
- **Pi OS Lite version pin:** INSTALL.md now names the specific Bookworm Lite
  armhf image (`2025-05-13-raspios-bookworm-armhf-lite.img.xz`) and explains
  why Bookworm is preferred over Trixie for the Pi Zero W (kernel 6.1 LTS
  supported until Dec 2026, well-tested on 512 MB devices).

## unreleased (earlier in this branch)

- **Easy install on Raspberry Pi OS Lite.** New top-level [`install.sh`](install.sh)
  automates the full install on a stock Raspberry Pi OS Lite (Bookworm armhf)
  image: apt deps, binary placement, systemd units, conflicting-service
  disable, branding capture (`--ssid` / `--psk`). Defaults: SSID `HackProKP`,
  randomly generated 16-char PSK persisted to the first-boot credentials file.
  Pi OS Lite is now the recommended install path (Path A in INSTALL.md);
  the older Kali prebuilt image path is documented as Path B.
- **Security: path-traversal fixes in 4 gRPC RPCs.** Patched arbitrary file
  read/write/stat via `HIDRunScript`, `HIDRunScriptJob`, `FSReadFile`,
  `FSWriteFile`, and `FSGetFileInfo` in [service/rpc_server.go](service/rpc_server.go).
  Two new helpers in [service/common.go](service/common.go) (`safeJoinUnderBase`
  and `safePathInAllowlist`) enforce that user-supplied filenames stay under
  the explicitly allowed base directories (`/usr/local/P4wnP1/...`, `/tmp`).
  These bugs were exploitable against the no-auth gRPC API: anyone on the AP
  could read `/etc/shadow` or write executable bash scripts as root. Tracked
  in [KNOWN_ISSUES.md](KNOWN_ISSUES.md) findings #1, #2, and #4.
- **Branding: default WiFi SSID + PSK.** Changed in [service/defaults.go](service/defaults.go)
  from `P4wnP1` / `MaMe82-P4wnP1` to `HackProKP` / `HackProKP-changeme`. The
  source default is still meant to be overridden per device (by `install.sh`
  or via the web client); the new value is ASCII-only so it avoids the
  NetworkManager emoji-SSID crash (upstream #365).
- **Security: first-boot defaults** are no longer the shared `toor` / shared SSH
  host keys that prebuilt images ship with. A new `p4wnp1-firstboot.service`
  oneshot unit runs once at first boot and:
    - rotates the root password to a random 20-character secret;
    - regenerates SSH host keys (prebuilt images otherwise share one key);
    - writes the new credentials + SSH fingerprints to
      `/root/INITIAL_CREDENTIALS.txt` (mode 0600) and to the systemd journal.
  The WiFi AP PSK and Bluetooth PIN are *not* changed automatically (they live
  in the badger DB and need a known-good CLI invocation); the credentials file
  loudly flags that they remain on shared defaults and points the operator at
  the web client to rotate them. Delete `/var/lib/p4wnp1/firstboot.done` to
  force a re-run.
- **Docs:** `README.md` rewritten for clarity (1599 -> ~120 lines); new
  `INSTALL.md` covering three concrete install paths including the current
  state of the Kali RPi Zero W image lineup; original tutorial preserved at
  `docs/TUTORIAL.md`.
- **Quality:** GitHub Actions CI added (shellcheck, go vet, gofmt informational,
  armv6 cross-compile attempt); `.golangci.yml` with a conservative starting
  linter set; `make help`, `make lint`, `make test` targets.

## v0.1.1-beta

- fix #81: 100 percent CPU load in WiFI STA mode
- fix: Italian layout `it`
- fix: UK layout `gb`
- fix: French layout `fr`
- fix #38: file permission
- added Finnish `fi` and Swedish `sv` layout (same)
- added German(Switzerland) layout `ch`
- added French(Belgian) layout `be`
