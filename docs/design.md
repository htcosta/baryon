# baryon design decisions

Status: draft, for review. Resolves the open questions of `requirements.md` section 9.
Library choices and their health/security screening are in `dependencies.md`.

## 1. ISO installs

`bn launch <name> --iso <path> [--disk 20GiB]`

- Creates an empty disk and attaches the ISO as a CD-ROM (`-device ide-cd` / `scsi-cd`).
  ISO URLs are downloaded into the image cache and verified like images.
- First boot uses `-boot once=d`: the CD-ROM is tried first for the first boot of that QEMU
  process only; after the guest resets, QEMU falls back to the normal order (disk).
- The daemon watches QMP `RESET` and `SHUTDOWN` events. On the first one after the install
  boot it ejects the medium (`blockdev-remove-medium`) and removes the `iso` field from
  `instance.yaml`, so later starts never attach it. Installers that power off instead of
  rebooting are covered by the `SHUTDOWN` case.
- Validated 2026-12-09 with QEMU 11.1.4, q35 + SeaBIOS, TCG (`TestISOBootsOnce`, build tag
  `integration`): an Alpine ISO booted first; after `system_reset` the bootable disk booted and
  the ISO did not; `blockdev-open-tray` + `blockdev-remove-medium` on the `cdrom0` device
  ejected it (`query-block` then reports no medium). The CD-ROM device must carry an explicit
  `id` (`qemu.CDROMID`) for QMP to address it.
- With UEFI the legacy `-boot once=d` does not apply: the order is spelled out with `bootindex` on
  the devices (CD-ROM first for an install, the disk behind it; disk first otherwise), and the same
  eject on the first reset puts the disk first.
- Not covered: an installer that never leaves a bootable disk: firmware then falls back to the CD-ROM
  again (seen with an empty disk), which is acceptable but means "ISO booted again" is not by itself a
  failure signal.
- **Manual control (built)**: every VM has a CD-ROM drive from the start, empty when there is no ISO (an
  empty drive must not name a format; QEMU refuses `format=raw` without a file, which only the real QEMU
  said). `bn iso attach NAME ISO` inserts one (`blockdev-change-medium`, after a forced tray open: a
  guest may have locked the tray) in a running VM at once and records it (`media`) for every later start;
  `bn iso eject NAME` takes out the install ISO or an attached one. An attached ISO is not booted from
  and replaces an install ISO that was still in (a later reset then ejects nothing). MicroVMs and
  containers have no drive.
- Caveat: an installer that resets mid-install (two-stage installs) would trigger an early
  eject. Mitigation is the manual override (`bn iso attach` and `bn iso eject`); to be confirmed
  with real installers (Debian, Alma, Windows).
- A graphical installer needs a screen, which baryon does not have yet (see "Graphical console").

## 2. Container networking

Goal: containers and VMs on a baryon network can reach each other, by IP and by name.

Decision: **the daemon plumbs container networking itself, CNI-bridge style**, instead of
using Podman's own networks.

1. Containers are created with `--network none` (Podman).
2. When Podman reports the container started (events API), the daemon reads its PID,
   creates a veth pair, attaches one end to the baryon bridge (`baryon0`) and moves the other
   into `/proc/<pid>/ns/net` (`vishvananda/netlink` + netns handle).
3. The address comes from baryon's IPAM (same pool and DHCP/DNS as VMs); the name is registered
   in baryon's DNS.
4. Port forwarding to containers (and VMs) is done by baryon with nftables DNAT, because
   Podman's own `-p` publishing does not apply with `--network none`.

Why not Podman's network: Podman owns its bridge and firewall rules
(Podman's isolation chains can block cross-bridge forwarding), so bridging them with baryon's
network means fighting two firewall managers and two Podman' behaviours.

Trade-offs: baryon has to re-plumb on every container (re)start, and the container's process
may start a moment before the interface appears (mitigation: start the container paused or
with a start-delay hook; to be validated). Limited to Podman's rootful socket.

### Address pool, DHCP and DNS (built)

For a `nat` network `internal/network` provides:

- **Pool**: the subnet's first host address is the gateway (the host, on the bridge); the others are
  handed out lowest-first and kept per instance in `networks/<name>/leases.yaml` until the instance
  is deleted, so an instance keeps its address across restarts. A MAC address can only be leased
  once.
- **DHCP**: answers on the bridge only (`SO_BINDTODEVICE`) and **only for MAC addresses that hold a
  lease**; anything else on the bridge gets no answer. It sends address, mask, router, DNS server,
  search domain, hostname and lease time. It is baryon's own small RFC 2131 codec rather than a
  library, see `dependencies.md`.
- **DNS** on the gateway address: `<instance>.<domain>` (default `baryon.internal`) and
  `gateway.<domain>` resolve, reverse lookups work for leased addresses, unknown names inside the
  domain are NXDOMAIN, everything else is forwarded to the host's resolvers (`dns:` in the config,
  or `/etc/resolv.conf` minus loopback stubs). It listens on the gateway address only, so it is not
  an open resolver.

All three are exercised by tests over real sockets on loopback. The host side (bridge, tap devices,
NAT rules) is separate and needs privileges.

### Host side and how instances join (built, not yet run against a kernel)

- `network.Networks` brings each configured network up at daemon start and records, per network, why
  one could not come up (no CAP_NET_ADMIN, port 53 taken, a bridged network whose bridge is missing).
  The daemon keeps running; starting an instance on a down network fails with that reason, and
  `--network user` keeps working.
- Starting an instance on a baryon network reserves its address, creates a persistent tap device
  (`bn` + 10 hex digits of a hash, as interface names are limited to 15 characters) attached to the
  bridge, and gives QEMU `-netdev tap,...,script=no`. The tap is removed when QEMU exits; the address is
  kept until the instance is deleted. Leases of instances that vanished are pruned at daemon start.
- `nat` networks: baryon creates the bridge (and removes it on shutdown, but never one that already
  existed), enables IPv4 forwarding (and leaves it enabled) and installs one nftables table `ip baryon`
  with a masquerade rule per network, replaced atomically whenever the set changes. No other table is touched.
- quarkos filters what comes in to the host, not what is forwarded (see "Firewall and `bn doctor`"). Something else that sets a
  drop policy on the forward hook (Docker does) drops the traffic of baryon networks as well; allow the bridge there.
  baryon does not manage that.
- Verify on a real host (root, KVM): `mise run test-privileged`; then run the daemon as root, launch two
  instances (`bn launch a --image debian-13` and `b`), and from `a` check that `ping b` resolves and
  answers, and that `curl https://example.com` works. `bn network list` shows both under INSTANCES.

## 3. Daemon API

Decision: **HTTP/JSON over a unix socket, standard library `net/http`**, no gRPC.

- Lightweight: zero extra dependencies for the API; gRPC would add `grpc`, `protobuf` and a
  codegen toolchain, plus a bigger binary and supply chain.
- Streams: events via **Server-Sent Events**; console and exec via
  **WebSocket** (`coder/websocket`).
- Typed: request/response structs live in one shared Go package used by the daemon and the CLI.
  An OpenAPI description can be generated later if external clients appear.
- Debuggable: `curl --unix-socket /run/baryon/baryon.sock http://baryon/v1/instances`.

Security:
- Socket `0660`, group `bn`; the daemon reads the caller's uid/gid with `SO_PEERCRED`, so
  authorization is by real identity, not just file access. v1 policy: members of the group
  may do everything; root-only operations (host network changes) are checked separately.
- No TCP listener in v1. Remote access later: opt-in TCP with mTLS (stdlib `crypto/tls`).
- Strict request decoding (unknown fields rejected), size limits, no shelling out with
  user-controlled strings (arguments are passed as argv, never through a shell).

## 4. Storage layout

```
/etc/baryon/config.yaml                 daemon configuration (section 5)
/var/lib/baryon/                        storage root (configurable)
  images/<name>/<tag>/
    disk.qcow2                        golden image, mode 0444, never modified
    image.yaml                        source URL, sha256/sha512, size, os, arch, fetched_at, boot
    vmlinuz, initrd.img               the image's own kernel and initrd (microVMs), mode 0444
  cache/                              partial downloads (*.part, resumable), ISOs
  instances/<name>/
    instance.yaml                     desired spec = source of truth
    disk.qcow2                        copy of the golden image, or overlay with --linked
    seed/                             cloud-init data (see below)
    nvram.fd                          per-instance UEFI variables (OVMF_VARS copy)
  networks/<name>/
    network.yaml
    leases.yaml                       IPAM: instance -> address
/run/baryon/                            runtime (tmpfs)
  baryon.sock                           daemon API
  instances/<name>/{qmp.sock,serial.sock,vsock-cid,pid}
```

- **No database in v1.** Desired state is plain YAML files (also what `apply -f` consumes);
  runtime state (running/stopped, IPs) comes from QMP and is held in the daemon's memory and
  rebuilt on start by scanning `/run/baryon`.
- Writes are atomic (write temp file, `fsync`, `rename`).
- Disk operations use `qemu-img` (already required by QEMU): `create`, `convert` (flatten),
  `resize`, `info`. Linked clones record `backing_file` in `instance.yaml` and refcount the
  golden image.
- A copy of a golden image uses `copy_file_range`/reflink where the filesystem supports it
  (XFS, btrfs), so a "full copy" can still be near-instant.
- Images are downloaded over HTTPS, verified against the published checksum file
  (SHA512SUMS for Debian, CHECKSUM for AlmaLinux), then moved into place.
  Signature verification of the checksum files is a later hardening step.
- Firmware: UEFI (OVMF) by default for VMs when the host has it, per-instance `nvram.fd` (see Firmware below).
- Later: multiple storage pools with different paths (not in v1).

### cloud-init seed (decided: QEMU's vvfat, validated)

cloud-init's NoCloud datasource wants a volume labelled `cidata` with `user-data`, `meta-data` and
optionally `network-config`. QEMU can present a host directory as exactly that, read-only:
`-blockdev driver=vvfat,node-name=seed,label=cidata,read-only=on,dir=<instance>/seed` plus a
`virtio-blk` device. No extra dependency, no ISO tooling.

- Validated 2026-12-10 with QEMU 11.1.4 and the Debian 13 genericcloud image as a microVM under TCG
  (`TestRealCloudInit`, tag `integration`): cloud-init reports `Datasource DataSourceNoCloud
  [seed=/dev/vdb1]`; the hostname comes from meta-data, the ssh key is installed for the default user,
  user-data runs, and a second boot of the same instance does not run the first-boot modules again.
- `cloud_init:` in the instance spec holds `user_data`, `network_config` and `ssh_keys`. baryon writes
  `meta-data` itself: `instance-id` (`<name>-<creation time>`, fixed for the life of the instance),
  `local-hostname` (the instance name) and `public-keys`. Keys therefore work with any user-data.
- The seed directory is rebuilt from the spec on every start, mode 0700/0600 as it may hold passwords.
  It is attached only when the spec has `cloud_init`; golden cloud images have no login without it, so
  give at least `--ssh-key`.
- Spec validation rejects what the guest would silently ignore: user-data that starts with
  `#cloud-config` but is not YAML, a broken network-config, malformed ssh keys, anything over 256 KiB.
- Some distribution QEMU builds omit the vvfat driver. baryon asks the binary once (`-drive format=help`) when such
  an instance starts and, if it is missing, writes the seed as an ISO 9660 image labelled `cidata` instead
  (`internal/iso9660`, no dependency): a primary tree with 8.3 shadow names, and a Joliet tree carrying the real
  names (`user-data`, `meta-data`, `baryon-agent`...), which is what the guest's kernel reads. It is attached like the
  vvfat volume (a read-only virtio-blk disk, serial `cidata`), is private to the daemon's user because the seed may
  hold secrets, and is rebuilt at every start, reproducibly (stamped with the instance's creation time). The image is
  flat: no subdirectories, names up to 64 characters, no Rock Ridge. Verified: a unit-tested writer checked with an
  independent reader, and a real Debian guest under QEMU whose cloud-init took its hostname from `meta-data`, a key
  and a command from `user-data` out of such an image. Not verified: the guest agent travelling in an ISO (the
  16 MB binary; the writer handles large files, but no guest unpacked one).
- Not covered: changing user-data of an existing instance (the instance-id does not change, so
  cloud-init does not re-run first-boot modules), and non-cloud-init guests (Windows, ISO installs).

## Serial console (built)

`GET /v1/instances/{name}/console[?history=false]` upgrades to a WebSocket: binary messages carry output
to the client and keystrokes back. Errors before the upgrade (unknown, not running) are normal HTTP
statuses. QEMU's serial chardev is a unix socket that serves one client, so the daemon connects as soon as
an instance starts and keeps that connection: a 256 KiB ring buffer holds recent output, and any number of
viewers get history followed by live output (joined under one lock, so nothing is lost or repeated). A
viewer that falls 512 chunks behind is cut off with a reason, and the guest never waits for a viewer. The
session ends with the reason "the instance stopped" when QEMU exits, and with a going-away close when the
daemon shuts down. The ring buffer lives in memory only. Anything that used to
open `serial.sock` itself (scripts, tests) must now go through the console API.

**Console log.** Every byte the console receives is also appended to `<instance>/console.log` (mode 0600), which is
moved to `console.log.1` when it passes 4 MiB, so at most 8 MiB are kept per instance, and each start, and each
takeover by a new daemon, adds a marker line to tell the sessions apart. `bn logs NAME` (`GET .../logs`) reads it for a VM
as it does a container's output, with `--tail N` and `-f` (which follows across the rotation and ends when the instance
stops); it works on a stopped or crashed instance, which is the point. Not recorded: what a guest prints while no
daemon is attached (between a daemon's exit and its successor's start), since QEMU's serial socket then has no client
and discards it; the log says where such a gap is.

The CLI puts a terminal into raw mode (so every key reaches the guest, including Ctrl-C) and detaches on
Ctrl-]. A serial console has no window size and needs a getty on ttyS0 in the guest.

## Declarative manifests (built)

`bn apply -f` reads documents of the same shape as `instance.Spec` (what `bn export` prints) plus an
optional `state`. The file is strictly parsed and every document validated before anything is sent, so a
typo anywhere applies nothing. For each instance the CLI asks the daemon: if it does not exist it is
created (and started); otherwise `PUT /v1/instances/{name}` (optionally `?dry_run=true`) makes the
mutable fields match and reports `changed` and `restart_required`. The daemon is authoritative about
what may change, so the same rules hold for any API client. Mutable: cpus, memory, autostart, network,
kernel, initrd, cmdline, cloud_init, agent. Fixed at creation: kind, image, iso, and clone/disk when given
(left out means "do not care", since the daemon fills defaults at creation). Omitted `network` keeps the
current one. Removing an instance from a file does not delete it unless `apply --prune` is used: apply marks the instances it creates
(`managed: true` in the record, part of the spec) and prune deletes only managed instances that no given manifest names,
after stopping them; instances created by `launch`, and ones that already existed when apply first listed them, are never
touched, nothing is pruned when any instance failed or the manifests are empty, and `--dry-run` lists the deletions. Networks and
images are daemon configuration and are not manifest kinds; containers are instances of `kind: container` in the same documents.

## Guest agent and exec (built)

The agent is the baryon binary run as `bn agent` inside a guest. It listens on **virtio-vsock** (port
`0x62617279`, "bary"), so it works before the guest has a network, needs no IP and cannot be reached from
other guests; it also refuses any peer that is not the host. The host needs `vhost_vsock` (and read-write
access to `/dev/vhost-vsock` for the daemon's user). vsock was chosen over virtio-serial because it
gives one connection per command, with no multiplexing layer to write.

**Protocol** (`internal/agent`): one connection runs one command. Frames are a type byte, a 4-byte length
and a payload of at most 64 KiB; the same frames travel as WebSocket messages (type byte + payload), so
the daemon relays them without parsing the command. The host sends a `Request` (version, argv, env, cwd, user,
tty, term, size), then `Stdin`, `StdinEOF`, `Resize` and `Signal` frames; the agent sends `Stdout`,
`Stderr`, `Exit` (code and signal) or `Error`, and `StdinAck`. A terminal merges stdout and stderr, as it
does anywhere. An empty argv runs the guest's login shell.

`user` is `USER[:GROUP]` (names or numeric ids). The agent resolves it against the guest's passwd and group files and
starts the command with those credentials (uid, gid, supplementary groups), a terminal owned by that user, and HOME, USER,
LOGNAME and SHELL set; the default working directory is the user's home and the default command their shell. A numeric uid
with no passwd entry needs its group given explicitly rather than guessing one. An unknown user is reported like a command
that cannot be run (exit 127). For containers the string goes to Podman's exec as `User`. Verified: parsing, resolution
against passwd/group files, environment and terminal handling when running as the agent's own user, and the container path
against the fake Podman. Not verified: switching to another uid, which needs the agent to run as root in a guest.

- **Stdin is flow controlled.** The host may have at most 256 KiB of stdin outstanding; the agent
  acknowledges what the command consumes. A command that never reads its stdin therefore cannot make the
  agent buffer without limit, and signals and resizes, which are not counted, always get through. A host
  that exceeds its window is hung up.
- **The exit status is sent after the output has drained**, but a descendant that inherited the output
  cannot hold it back: after a short grace period the streams are closed and the status is sent.
- **If the host goes away** the command gets SIGHUP and then, after a grace period, SIGKILL. Signals from the
  host go to the command's whole process group, like ^C from a terminal.
- A command that is not found or not executable ends like a shell's would (message on stderr, status 127
  or 126); an unusable working directory is an error instead. The command is looked up on the request's
  PATH, not the agent's.
- Limits: 32 concurrent commands, requests bounded in size, the first frame within 10 seconds.

**Getting the agent into a guest.** `agent: true` on an instance (`launch --agent`) does two things:
QEMU is given a `vhost-vsock-pci` (`vhost-vsock-device` on microvm) with a context id that is unique among
running instances (the lowest free one from 3, chosen at each start), and the cloud-init seed gets a
`vendor-data` shell script plus a link to a copy of the baryon binary, which QEMU's vvfat follows. On first
boot the script mounts the `cidata` volume, installs the binary as `/usr/local/bin/bn` and enables a
`baryon-agent` systemd service. It is vendor-data rather than user-data so that it does not compete with the
user's own `runcmd`, which a second cloud-config would replace. The copy is made under
`<storage>/agent/baryon` when the first such instance starts, so an upgrade of the daemon's own file cannot
change what guests are given mid-boot. Because cloud-init runs vendor scripts once per instance, a guest
keeps the agent it was first given; the protocol version in the request tells a stale agent apart.

The same `vendor-data` script, for a guest on a baryon network, has systemd-networkd use the search domain DHCP
gives (`UseDomains=yes`, which is off by default). Without it such a guest looks up a bare instance name only
with LLMNR, which a container does not answer. It needs a seed, so a guest without cloud-init data and agent
uses `<name>.baryon.internal`.
Guests without cloud-init or systemd can run `bn agent` themselves.

**Exec path.** `GET /v1/instances/{name}/exec[?wait=DURATION]` upgrades to a WebSocket and the daemon
relays agent frames between it and the guest's vsock connection, checking only their direction (a client
may not send agent-side frames). The dial happens before the upgrade, so "no such instance", "not running",
"no agent" (409, 409, 409) and "agent not answering" (503) are ordinary HTTP errors; `wait` (at most ten
minutes) keeps dialing while the guest boots. A client that goes away closes the guest connection, which
hangs the command up; a daemon shutdown closes both with a going-away status. The CLI puts a terminal in
raw mode, sends its size and follows SIGWINCH; without a terminal it forwards SIGINT/SIGTERM/SIGHUP/SIGQUIT
as signal frames, and after three it stops waiting for a command that ignores them. Flags go before the
instance name; everything after is the command, with an optional `--`.

**Not verified on a real host:** the vsock device and the host-to-guest connection (`vhost_vsock`, which
the development box lacks): `TestVsockLoopback` skips without a vsock stack. Verified without it: the
agent's behaviour with real processes and terminals, the whole path CLI - daemon API - relay - agent over
in-memory connections, and `TestRealAgentInstall` (tag `integration`), which boots a real Debian guest
under QEMU and checks that cloud-init installs the agent from the seed and systemd runs it.

## Containers (built, first slice)

`kind: container` instances run on the host's Podman, and **only on Podman**: Docker is not supported, and the model of everything
container-related is Podman's. `podman.socket` names its API socket; left empty it is the system socket for root and the user's
own (`$XDG_RUNTIME_DIR/podman/podman.sock`, rootless Podman) for anybody else. `podman.Connect` pings it and asks its version, and
refuses anything that does not call itself Podman, with a message that says so. Podman is contacted lazily and again after a failure, so a daemon that starts before Podman
still works once Podman is there. The client (`internal/podman`) is standard library only: the official
client's module tree fails the dependency gate (see `dependencies.md`). It speaks Podman's **native (libpod) API** and nothing else, from Podman 6.2: the
paths, bodies and answers are in `docs/podman-api.md`, written from Podman's source. `podman.Connect` tells Podman from Docker by the
header `Libpod-API-Version` of the ping, and refuses anything older than 6.2.0. A container is made from Podman's `SpecGenerator`, exec
has Podman's own kill, and the events are Podman's (`died`, with `containerExitCode`).

- **Podman owns the containers.** baryon keeps the instance record (the desired spec) and asks Podman for
  state, so a container's state survives a daemon restart, and the daemon's shutdown leaves containers running
  (VMs are stopped, because QEMU is the daemon's child). If Podman cannot be reached the state is `unknown`
  and `delete` is refused, so a container is never orphaned behind a deleted record.
- **Created at first start, kept across stops.** `start` pulls the image if Podman lacks it (a failed pull is
  found even though Podman answers 200 with the error in the stream), then creates the container
  `baryon-<name>` with labels `baryon.managed`, `baryon.instance` and `baryon.spec`. The spec label is a hash of image,
  network, command, env, ports and volumes (not the limits, which Podman changes in place and baryon sets at every start):
  if it differs at the next start the container is recreated, otherwise reused. A recreate keeps the old container's anonymous
  volumes (removed without `v=true` and handed to the new one), and refuses to replace a container without the `baryon.managed` label.
  Image, cpus, memory, command, env and autostart can be changed with `apply`/update; a running container
  gets them at its next start. Data written inside a container is lost when it is recreated; volumes do not exist yet.
- **No VM defaults.** `cpus` and `memory` are limits and mean "unlimited" when left out. VM-only settings
  (`iso`, `disk`, `clone`, `kernel`, `initrd`, `cmdline`, `cloud_init`, `agent`) are refused rather than ignored.
- **Events** come from Podman's event stream filtered on the managed label. A `die` right after a stop that
  baryon asked for is `stopped`; exit status 0 is `stopped (exited)`; anything else is `crashed (exit status N)`.
- **Logs**: `GET /v1/instances/{name}/logs[?follow=&tail=]` streams agent frames (stdout/stderr) in a chunked
  response; errors before the first byte are ordinary HTTP errors. VMs have `bn console` instead.
- **Exec** reuses the agent protocol: for a container the daemon runs `podman.ServeExec`, which turns frames into
  Podman exec (an HTTP upgrade for the raw stream) and back, so `bn exec` is the same command for VMs and
  containers, including the stdin flow control and terminal resize. An empty command runs `/bin/sh`. Podman API
  has no call to signal an exec'd process, so the daemon does it itself: the exec's inspect reports the command's pid
  on this host, and the daemon (root, on the same host) signals that process and everything below it (read from
  `/proc`), which is what a terminal's ^C does to a job. The same SIGHUP goes to the command when its client goes
  away before it ends, as in a VM. Signals and client loss are tested against the fake Podman, whose exec runs real
  processes with host pids; with rootless Podman, or one in another pid namespace, the pid would be wrong.
- **Networking** is Podman's own by default (`network: podman`), or a baryon nat network by name (`network: default`,
  `launch --network`): see "Containers on baryon networks" below.

**Not verified against a real Podman:** everything above is tested against `internal/podman/podmantest`, an
in-process fake that speaks the same subset of the API (its exec runs real local processes through a real HTTP
upgrade). Podman's compat API differs from the fake in details it cannot show: the exact status of an exec
start, the attributes of event messages (the exit code of a `die` is read from `exitCode`), the shape of pull
errors, and API version negotiation (baryon sends `/v1.41`). Run `bn launch x --container --image alpine:3`
and `bn exec x -- echo hi` against both Podman before relying on it.

## Graphical console: a window of QEMU's own (built, unverified on a real desktop)

baryon had a graphical console made of QEMU's VNC server, a desktop-viewer bridge and a noVNC page served by the daemon on a loopback
port. It was removed: the web part put an HTTP and WebSocket server, a token and a cookie inside a root daemon, and a vendored
JavaScript client to keep up to date, to serve a developer's own workstation. What replaces it is smaller.

`display: window` (`launch --window`) gives a VM `-display gtk` (scaled to the window, no menu bar, closing it does not stop the
VM), a standard VGA and an xhci USB tablet (an absolute pointer, so the mouse lines up without a grab). The GTK window is what quarkos
already ships. The decision that matters is whose QEMU it is. A root QEMU talking to a person's compositor is wrong, so **a window
VM's QEMU runs as the user who created it**: the daemon records the uid and gid it reads from the socket (`SO_PEERCRED`, never from
the request) as `owner_uid`/`owner_gid`, and root cannot own one. At each start it finds the owner's Wayland socket in
`/run/user/UID/wayland-*` (a plain file or a `.lock` does not count) and refuses to start without one, naming what is missing. Then,
before QEMU starts: the instance directory and the runtime directory are given to the user (symbolic links are not followed), a
copy of the agent is put in the instance directory (the daemon's own is out of the user's reach), each network tap is given to the
user (`TUNSETOWNER`, so no capability is needed to open it), and QEMU is started with the user's uid, gid and supplementary groups
(`kvm` for `/dev/kvm`) and an environment cut down to HOME, USER, PATH, `XDG_RUNTIME_DIR`, `WAYLAND_DISPLAY` and `GDK_BACKEND=wayland`.
It is not a microVM, not a container, not a linked clone (the image store is not readable by that user) and not changeable after
creation. The daemon, the swtpm and the networks stay root's. Disks attached by path are opened as the user, so the user cannot
attach what they cannot read: for these VMs the group's reach over the host is no longer "anything root can read".

Clipboard: `bn clipboard send|get` (see usage). Not built: a way to give a window to a VM that has none, and any use of the
host's USB devices through the window.

Unverified, needs a real desktop and root: that QEMU as that user opens the window on sway, the file ownership, the tap ownership
(`TestSysHostSetTapOwner` runs in CI), vsock for a user QEMU (`/dev/vhost-vsock` must be readable by the user's groups), TPM, and
a UEFI guest. `docs/host-testing.md` lists what to look at.

## Firmware (UEFI) (built)

A VM boots with UEFI (OVMF) when the host has it and with BIOS (SeaBIOS) when it does not; `firmware: uefi|bios`
(`launch --firmware`) chooses explicitly. The choice is made at creation and **recorded**: a VM that
was installed one way does not boot the other, so it cannot be changed (`apply` refuses it, restating the same value is
fine), and a host that later loses or gains OVMF changes nothing for existing VMs. Instances stored before
the field existed have none and keep booting with BIOS. MicroVMs boot a kernel directly and have no firmware.

The firmware is looked for at daemon start: `qemu.firmware.code` and `.vars` if set (both or neither, absolute,
a matching pair: the code and the variable template must be the same build and size), else in the data
directories given to QEMU with `-L` (where QEMU's own edk2 files live), else in the usual distribution
locations. A host with none logs that new VMs get BIOS; asking for `uefi` there is an error that says how to fix
it. Each UEFI VM gets its own copy of the variable template as `nvram.fd` in its instance directory at creation
(mode 0600, never shared: the firmware writes its boot entries to it); if it is missing at start it is made again
from the template and the VM rebuilds its boot entries.

Verified: unit tests of the choice, the copy, the arguments and the refusals, and `TestRealUEFIBoot` (build tag
`integration`) booting the Debian cloud image under QEMU's own OVMF and checking the guest's kernel
reports EFI and that the VM's variable store, not the template, was written. Not verified: Secure Boot (the
secure OVMF build is not used), AlmaLinux, Windows.

## MicroVM kernels (built)

A microVM boots a kernel directly, and the golden image already holds one, so `bn image pull` takes it out. It
copies the disk to a temporary sparse raw file with `qemu-img convert`, reads the GPT, and for each partition tries a
small read-only reader for ext4 (`internal/ext4`: extents, 64-bit, flex_bg, symlinks, hash-tree directories; it refuses
inline data, block-mapped files and other layouts rather than misread them) or XFS (`internal/xfs`: versions 4 and 5, every
directory layout from short-form to node, extent lists and B+tree forks, sparse inode chunks, local and remote symlinks;
inodes are found by arithmetic on their numbers, so the inode B+trees and the log are never read; unknown incompatible
features are refused), recognised by their superblocks. Whatever it finds as `vmlinuz-<version>`
in `/boot` (or at the top of a separate boot partition), with `initrd.img-<version>` or `initramfs-<version>.img`, the
highest version wins and is stored next to the disk as `vmlinuz` and `initrd.img`, with the version and the
partition number of the root file system (the one holding `/etc`) in `image.yaml`. No root, loop device or
libguestfs is involved.

A microVM created from an image without `kernel` gets those files, the initrd, and the command line
`console=ttyS0 root=/dev/vda<N> rootwait ro`; whatever the spec names is used as given. They are resolved once, at
creation, and recorded in the instance, and `apply` resolves a spec that leaves them out against the image
**version the instance's disk came from**, never a newer pull, so repeating `apply` changes nothing and a microVM never
boots a kernel whose modules are not on its disk. If extraction failed the reason is kept in `image.yaml`
(`boot_note`) and launch says it and asks for `--kernel`: the pull itself still succeeds, since the image works as a VM.

Verified: unit tests with synthetic ext4 and GPT images, and, against the real Debian 13 cloud image, byte-for-byte
the same kernel and initrd as extracted by other means, and a microVM created without any kernel flag booting to its
login prompt under QEMU; and the XFS reader against the real **AlmaLinux 9 cloud image** (a GPT with BIOS-boot, EFI,
XFS `/boot` and XFS root): it found kernel 5.14.0-741.27.1.el9_9 and its initramfs, a kernel with the EFI stub header, and the
root on partition 4. AlmaLinux builds that kernel without virtio-mmio, so it cannot boot as a microVM: the import reads
`/boot/config-<version>` and `--microvm` is refused with that reason. Not verified: other
distributions' images, images with an MBR partition table (a disk without a GPT is read as one file system), the XFS
reader's B+tree and node-directory paths against real data (the AlmaLinux image's `/boot` is small, so it exercises
short-form and block directories and extent lists; those paths have unit tests of the decoding only).

## Changing a running VM: hot-add, grow, extra disks and interfaces (built)

A VM starts with room to grow: `-smp cpus=N,maxcpus=M`, `-m size=...,slots=8,maxmem=...` and six free PCIe root ports
(`hp0`..`hp5`) that devices can be plugged into later (q35 only: a microVM has no ACPI and no PCI, so its changes wait for
the restart). M and the memory ceiling are `max_cpus` and `max_memory` or, left out, the host's CPU count (at most 32) and
four times the memory, chosen at each start. `Update` then does what it can to the running guest, and says which fields
it applied (`applied` in the result, "in effect now" in the CLI); the rest is `restart_required`:

- **CPUs** (opt-in: `max_cpus`): `device_add` of the hot-pluggable CPUs `query-hotpluggable-cpus` lists, into a VM that was
  started with `maxcpus` above its CPU count. **Whether the guest uses them is its kernel's business, and the Debian 13
  cloud kernel (6.12) does not**: it logs `CPU topo: Allowing 1 present CPUs plus 0 hotplug CPUs` and `ACPI: Unable to
  map lapic to logical cpu number` when QEMU adds one. I ran into that and narrowed it down by booting the kernel directly
  with no firmware at all (so not OVMF), on the q35 and pc machine types, with the `max` and `qemu64` CPU models, with an
  older machine type (pc-q35-9.0) and with `possible_cpus=4` on the guest command line, QEMU 11.1.4 under TCG: the same
  every time. Without a way to say it works, CPUs are not given headroom by default, a change in CPUs is made at the next
  start and `set` says so; a user who knows their guest takes them sets `max_cpus` (which is also the ceiling), and then
  the CPUs are added to the running VM and reported as applied (at QEMU's level: the guest has to bring them online). Under
  UEFI the firmware must also be an SMM build (OVMF does not set up an added CPU otherwise), which baryon prefers where the
  host has one, so a UEFI VM without it gets no CPU headroom either. Not verified on any guest kernel.
- **Memory**: one `pc-dimm` for the difference, in whole 128 MiB blocks (Linux's unit; any other size is refused, not rounded),
  into the free slot. The guest kernel onlines it (the Debian cloud kernel has auto-online on).
- **Disk**: `block_resize` on the running QEMU (the file is QEMU's to resize while it runs), `qemu-img resize` when stopped;
  never smaller. The guest sees the bigger device; its partition and file system are its own business.
- **Extra disks** (`disks:`, `bn disk`): a qcow2 file of a size in `<instance>/disks/<name>.qcow2`, or an existing
  image or device by `path`. Plugged in as a virtio disk with the name as its serial (`/dev/disk/by-id/virtio-<name>`).
  Removal asks the guest to release it (`device_del`, then waits up to 30 s for the device to leave QEMU's peripherals),
  and the data stays in the file, found again if a disk of that name is added later. If the guest holds it, the update
  fails and the record keeps the disk.
- **Extra interfaces** (`nics:`, `bn nic`): one per network (a second one on the same network would need a second lease), each with a
  MAC made once and kept, a tap on the baryon network (or QEMU's user network), and its own lease, released when the interface goes.
  Ports published by `-p` apply to the primary interface only.

Live changes happen first and the record is saved only if they worked, so a refused change leaves both as they were; a
change that fails half-way (two disks, the second without a slot) can leave the first applied, which the next
restart reconciles with the record. A guest that is stopped, or a change that cannot be made live, is simply written down.
Containers: Podman's `update` changes CPU and memory limits live (both must be set; lifting a limit needs a restart).

Verified: unit tests against a fake QEMU that answers the hot-plug commands (every path above, including a guest that will not
release a disk, no free slot, no DIMM room) and real `qemu-img` for the disk file; **a real Debian guest under QEMU** that
saw, under UEFI with the SMM firmware: memory go from 855 MB to 1.9 GB and its disk from 3 to 5 GiB while it ran, an extra disk
appear as `/dev/disk/by-id/virtio-data` and an extra interface appear (`/sys/class/net` from 2 entries to 3) and both leave
again. Not verified: CPU hot-add on any real guest (see above), KVM.

## Secure Boot and TPM (built)

**Secure Boot** (`secure_boot: true`, `launch --secure-boot`). OVMF enforces it when its variable store holds the keys, and
without keys it runs in setup mode and boots anything. So a Secure Boot VM is one whose `nvram.fd` is copied from a template
with Microsoft's keys enrolled (`Firmware.SecureVars`: Debian's `OVMF_VARS_4M.ms.fd`, Fedora and AlmaLinux's
`OVMF_VARS.secboot.fd`) and whose code is an SMM build (`*.secboot.fd`, also what `smm=on` and the secure pflash
settings in the arguments are for). Creating one on a host without both is refused with what to install. It is fixed at
creation like the firmware (the installed system's boot entries and keys live in that store), a plain UEFI VM stays on the
empty template, and the default firmware is the SMM build wherever it exists, which behaves like the plain one with no keys.

**TPM** (`tpm: true`). `swtpm socket --tpm2 --terminate` per VM, state in `<instance>/tpm` (mode 0700), control socket in the
runtime directory, started before QEMU and given to it as `-chardev socket` + `-tpmdev emulator` + `tpm-crb`. `--terminate`
ends swtpm when QEMU disconnects; the daemon also kills it when it sees QEMU exit (its pid is in `run.json`, so a daemon
that took the guest over does too), and a start that fails after swtpm started stops it. A missing `swtpm` or one that exits at
once fails the start with the reason and its log. State persists, so Windows' sealed keys survive restarts. Turning `tpm`
on or off is applied at the next start.

Verified: unit tests (templates, the refusal, immutability, the arguments, a stand-in swtpm for the lifecycle) and a real
Debian guest started with Debian's `OVMF_CODE_4M.secboot.fd`, `OVMF_VARS_4M.ms.fd` and swtpm 0.7.1: its kernel read the
firmware variable `SecureBoot` as `01` and `/sys/class/tpm/tpm0` as TPM version `2`, and the VM started again from the
same TPM state. Not verified: Windows, AlmaLinux and Fedora guests, a TPM used by a real workload.

## Snapshots (built)

Internal qcow2 snapshots, one tag on every disk of the instance, listed in `<instance>/snapshots.yaml` (name, time, whether
it holds memory, which disks, a comment). **Running guest**: QMP `snapshot-save` (a job, which baryon starts, polls with
`query-jobs` and dismisses), with the system disk's block node (`n-disk0`) as the `vmstate` target and the nodes of all
the qcow2 disks as `devices`. Naming the devices is what lets a UEFI VM be snapshotted: its raw pflash variable store is
writable and cannot hold a snapshot, and a plain `savevm` would refuse it, so it is left out (after a restore its variables
are as they are now, not as they were). **Stopped instance**: `qemu-img snapshot -c` on each disk, all or none. **Restore**:
with memory and the VM running, `snapshot-load` then `cont`; with memory and the VM stopped, QEMU is started paused (`-S`),
the snapshot loaded and the guest let go, and if the load fails the process is killed and QEMU's reason is returned (changed
hardware is the usual one, which baryon checks first: the disk set must be the same); without memory, `qemu-img snapshot -a`
on every disk with the VM stopped. **Delete**: `snapshot-delete` when running, `qemu-img snapshot -d` otherwise. A raw disk
anywhere in the instance refuses the snapshot with the disk's name. Containers refuse with a reason.

Verified: unit tests against the fake QEMU (every path above, including a failed load) with real `qemu-img` snapshots on real
qcow2 files, and a real Debian guest under QEMU (UEFI, SMM firmware) that counts on the console: snapshotted at about tick
3 while running, it had counted to 14 when restored, and then counted 3, 4, ...: its memory was brought back; the same when
the VM was stopped first and restored by starting it paused and loading the snapshot. That also shows the pflash exclusion
works. Not verified: BIOS guests (the BIOS boot of this image never got past GRUB under TCG here), microVMs, many large disks.

## Resource use: `bn top` (built)

`GET /v1/stats` returns one reading per instance: cumulative CPU time, memory, and cumulative disk and network
bytes. The daemon keeps no state; `bn top` takes two readings `--interval` apart and divides, so any number of
clients can ask and counters that go backwards (an instance restarted in between) show no rate instead of a wrong one.
Where each number comes from, for a VM: CPU time and resident memory from `/proc/<qemu pid>/stat` (so memory is what QEMU
holds on the host, not what the guest thinks it uses, which the host cannot see without a balloon or the agent), disk
bytes from QMP `query-blockstats` summed over the devices, network from the tap's counters read from the guest's side (a tap's
tx is the guest's rx); the `user` network has no host-visible counters. For a container: Podman's stats (memory less the
page cache it leaves out, like `docker stats`), and for one on a baryon network the interface counters read from the
container's namespace in `/proc/<pid>/net/dev`, because Podman knows nothing of that interface.

Verified: the parsing and rate arithmetic, the API and CLI against the fake backend, the VM numbers against the fake
and a **real QEMU guest booting** (CPU, memory and disk reads grew as expected; `bn top` and `bn logs` run against a
real daemon and guest), and the container numbers against the fake Podman. Not verified: a real Podman's stats
JSON (cgroup v1 versus v2 differ in the memory fields; both are handled, only one shape has been seen).

## Firewall and `bn doctor`

quarkos is the only supported host, so baryon knows one firewall: the nftables ruleset of quarkos, whose table `inet quarkos`
drops what comes in unless a rule of its own accepts it (an accept in baryon's table cannot undo that). The input chain includes
every file in `/etc/nftables/user.d/`, and `internal/firewall` keeps one there, `baryon.nft`, with rules for DHCP, DNS and
ping from baryon's own nat bridges: what guests need from the host and what an isolated network gets too, not the whole bridge.
It is written when the daemon, or the network helper, starts, checked with `nft -c` and loaded with the main ruleset; a file
nft refuses is put back as it was. Being part of the ruleset, it survives a reload, so nothing has to be repeated while the
daemon runs. A stopped firewall is not started. The system daemon removes the file when it stops, unless its guests keep
running; the helper leaves it, and `install.sh --uninstall` removes it. A host without `/etc/nftables/quarkos.nft` is left
alone and told so. `firewall: off` leaves the rules to the administrator. A failure is logged and does not stop the daemon.

`bn doctor` (`internal/doctor`) asks the host the same kinds of questions without changing anything and prints a result
and, where something is wrong, the command that fixes it: QEMU and qemu-img (the only hard failures), the microvm machine,
vvfat, KVM, OVMF, vsock, `/dev/net/tun`, the firewall, Podman, SELinux, free disk, and whether the daemon is running and
reachable. `--json` for scripts.

Verified: both against fake command runners and fake hosts (the exact commands, idempotence, a refused ruleset being put
back, every doctor result). The workflow `usermode` loads a copy of the ruleset of quarkos on an Ubuntu runner, where guests
get their addresses and names only because of the rules the sandboxed helper wrote. A Docker backend of the firewall existed
and was removed with Docker support, and the firewalld and ufw backends with the support of hosts other than quarkos.

**Isolated networks (built, unverified on a real host).** The guests of a network reach the guests of every other baryon
network, and whatever on the host a rule of the administrator's lets in from the bridge. A network with `isolated: true` is cut
off from both by drops in baryon's own table, which no accept elsewhere can undo: priority -10 chains `input` (per isolated bridge: accept replies
to what the host started, DHCP, DNS over udp and tcp, ping; drop the rest) and `forward` (drop between that bridge and each
other baryon bridge, both ways). Forwarding to the internet and traffic inside the network are not touched. It is a setting,
not the default, because reaching another network, or a package cache or NFS export on the host, is what some installations
want.

## Containers on baryon networks (built, unverified: needs root)

As decided in section 2: a container with `network: <bn network>` is created with Podman's network mode `none`
and a hostname of its instance name, and its `/etc/resolv.conf` is a file baryon writes in the instance directory
(`nameserver <gateway>`, `search <domain>`) and bind-mounts read-only, because Podman know nothing of baryon's DNS.
Once Podman reports it started, the manager reads its pid, asks the networks to join it
(`Networks.AttachContainer`: a lease from the same pool as VMs, then `Host.EnsureContainerLink`), and starts the
published ports' relays (Podman has no network to publish on, so ports go through `internal/portfwd` as for a VM).
`SysHost` creates a veth pair, moves one end into `/proc/<pid>/ns/net`, enslaves the other to the bridge, and inside the
namespace (through a netlink handle opened there, so no daemon thread ever changes namespace) names it `eth0`, gives it
the address, brings it and `lo` up and adds the default route via the bridge's address. The pair dies with the
container's namespace, so there is nothing to clean up; the lease stays until the instance is deleted.

A daemon that starts finds containers that kept running: `Reattach` repeats the join for each running container on a
baryon network (the same address; the host end is only re-enslaved to the bridge, which may be new) and reopens the relays. A
failed join kills the container and fails the start rather than leaving it running without a network. The container
manager sees Podman's `die` event and closes the relays. Only nat networks work: on a bridged one baryon assigns no
addresses. Changing `network` recreates the container at its next start.

Known gap: the container's process starts a moment before its interface appears, as the section 2 trade-off says; an
image whose first act is a network call without a retry can fail there. **Verified:** the Manager against a fake
networks implementation and the fake Podman (create options, resolv file, pid and MAC handed over, ports relayed,
failure handling, release, reattach, recreate on change) and the network layer against a fake host. **Not verified:**
`SysHost.EnsureContainerLink` itself (veth, netns, routes: it needs root and a real netns), bind-mounting over
`/etc/resolv.conf` and `none` mode on real Podman, and the start race.

## Container volumes (built)

`volumes: ["SOURCE:TARGET[:ro][,z|Z]"]` (`launch -v`), containers only (a VM would need virtiofs or 9p, which baryon
does not set up). SOURCE is a clean absolute host path (a bind mount) or a volume name Podman manages and creates;
TARGET is a clean absolute path other than `/` and unique among the mounts. `ro`, `rw`, `z` and `Z` are the options
Podman share (`z`/`Z` are SELinux relabelling, needed on the AlmaLinux family). They go to Podman as
`HostConfig.Binds` and are part of the spec hash, so a change recreates the container at its next start. baryon does not
check that a host path exists: Podman refuses a missing one, and Podman's message is what the user sees.
Verified against the fake Podman only.

## Published ports (built)

`ports: ["[HOSTIP:]HOSTPORT:GUESTPORT[/tcp|udp]"]` on any instance (`launch -p`). HOSTIP is an IPv4 address and defaults to
`127.0.0.1`; two mappings may not take the same host port and protocol (a wildcard overlaps every specific address).

How it is done depends on where the traffic can be caught: on the **user network** QEMU's `hostfwd` rules (the guest's
address in slirp is fixed, so none is given); on a **baryon NAT network** `internal/portfwd` in the daemon, which listens
on the host address and relays each TCP connection, or UDP conversation (a socket per peer, 60 s idle, at most 1024), to
the instance's lease. It is a userspace relay and not a DNAT rule so that it works for loopback (which needs
`route_localnet` for nftables), is testable without root, and has no rules to clean up; the cost is a copy of the
traffic through the daemon and a loss of the client's address at the guest. Listening happens **before** QEMU starts so a
taken port fails the start with nothing left behind. On **bridged** networks the guest's address is unknown, so ports are
refused with that explanation. A daemon that takes over a running guest opens the relays again. For **containers** the
ports go to Podman as `ExposedPorts` and `HostConfig.PortBindings` (with the loopback default filled in), and are
part of the container's spec hash, so changing them recreates it at the next start.

Verified: parsing and validation, the relay (TCP both ways, half close, unreachable target, bind failure binding
nothing, close with open connections, UDP per peer), the Manager (user network arguments, relay to a "guest" on a
loopback network, taken port, bridged refusal, takeover), the container request against the fake Podman, and a real
QEMU listening on the forwarded host port. Not verified: traffic to a real guest service, real tap networks, real Podman
publishing.

## Surviving the daemon (built)

QEMU is started in its own process group, so a daemon that dies does not take its guests with it. At start, before
autostart, the daemon **adopts** each instance whose runtime directory holds a pid file for a live process that was
started with that instance's name (`-name <n>,process=baryon-<n>`; a recycled pid does not match, a zombie counts as
dead): it reconnects the QMP monitor and the serial console (QEMU allows one connection of each, and the previous
daemon's is gone), and records the process as running. The vsock context id is not on the command line or in the record,
so a start writes `run.json` in the runtime directory for it. Exit is detected by polling `/proc` every 500 ms, since the
process is not our child; the event is `stopped` with detail `exited`. A process that looks like ours but whose monitor
cannot be reached is logged and left alone, never killed.

`daemon.keep_instances` makes a graceful exit do the same: `Release` closes the monitor and console connections without
touching processes or runtime directories, and `Networks.Leave` stops DHCP and DNS but keeps bridge, taps and NAT (a marker file
remembers that baryon made the bridge, so a later normal exit still removes it).

Verified: unit tests with the fake QEMU (take over, stop, exit noticed, stale pid, unreachable monitor, the first
daemon not interfering), network `Leave` across a restart, a real QEMU taken over (console input, ACPI powerdown), and
the real binary: SIGKILL of the daemon, restart, the guest listed running with the same pid and stoppable, and the same
with `keep_instances` and SIGTERM. Not verified: tap networking across a restart (needs root), systemd `KillMode`.

## 5. Default configuration

`/etc/baryon/config.yaml` (shipped with the package; `bn daemon --config` overrides).
Image sources can be listed and pulled with `bn image pull <name>`; `bn launch` pulls an
image on demand if it is not yet local.

```yaml
daemon:
  socket: /run/baryon/baryon.sock
  group: baryon

storage:
  path: /var/lib/baryon

podman:
  socket: ""   # unix:///path; empty: /run/podman/podman.sock for root, $XDG_RUNTIME_DIR/podman/podman.sock for a user

networks:
  default:
    mode: nat              # nat | bridged
    subnet: 10.87.0.0/24
    bridge: baryon0

images:
  sources:
    - name: debian-13
      url: https://cloud.debian.org/images/cloud/trixie/latest/debian-13-genericcloud-amd64.qcow2
      checksum_url: https://cloud.debian.org/images/cloud/trixie/latest/SHA512SUMS
      checksum_type: sha512
    - name: debian-12
      url: https://cloud.debian.org/images/cloud/bookworm/latest/debian-12-genericcloud-amd64.qcow2
      checksum_url: https://cloud.debian.org/images/cloud/bookworm/latest/SHA512SUMS
      checksum_type: sha512
    - name: almalinux-10
      url: https://repo.almalinux.org/almalinux/10/cloud/x86_64/images/AlmaLinux-10-GenericCloud-latest.x86_64.qcow2
      checksum_url: https://repo.almalinux.org/almalinux/10/cloud/x86_64/images/CHECKSUM
      checksum_type: sha256
    - name: almalinux-9
      url: https://repo.almalinux.org/almalinux/9/cloud/x86_64/images/AlmaLinux-9-GenericCloud-latest.x86_64.qcow2
      checksum_url: https://repo.almalinux.org/almalinux/9/cloud/x86_64/images/CHECKSUM
      checksum_type: sha256
```

All eight URLs were confirmed to answer HTTP 200 on 2026-12-09. Both `latest` URLs move, so
the pulled image records the concrete checksum and fetch time; pulling an image again (`bn image pull`) refreshes it.
The default image sources are amd64/x86_64 only.

## 6. Risks to validate early (spikes)

- **microVMs**: first spike done, see `spikes/microvm.md`. The stock Debian 13 cloud image
  boots under QEMU's `microvm` machine with its own kernel and initrd, so the same golden
  qcow2 can back both VMs and microVMs. Still open: KVM timing, NIC and cloud-init in the
  guest, vsock end to end and AlmaLinux. The kernel and initrd now come from the image ("MicroVM kernels").
- Container start ordering with daemon-plumbed networking (section 2).
- Podman's behaviour with the `internal/podman` client (the `integration` tests and `.github/workflows/podman.yml` run it against a real 6.2, rootful and rootless) (see "Containers" above for what is unverified).
