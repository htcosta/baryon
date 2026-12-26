# Using bunk

What bunk can do today, command by command. `bunk examples` prints the same kind of recipes, and `bunk --help` lists every command.

## What works today

Run the daemon (as root from systemd, or as a user who can use KVM), then drive it with the CLI:

```
bunk daemon                                  # owns all instances; stops them gracefully on SIGTERM (or leaves them running: keep_instances)

bunk image pull debian-13                    # download, verify against the published checksum, store
bunk launch web1 --image debian-13 --cpus 2 --memory 2GiB --disk 20GiB
bunk ssh web1                                # the address and the image's user are looked up for you
bunk wait --ssh web1                         # block until it is up (for scripts)
bunk status                                  # daemon, instances by state, networks, what is wrong with the host
bunk examples                                # copy-and-paste recipes
bunk launch web2 --image debian-13 --linked  # qcow2 overlay on the golden image: instant, tiny
bunk launch inst1 --iso ./debian.iso --disk 20GiB   # install; the ISO is detached after the first reboot
bunk launch web3 --image debian-13 --network lab    # join a network from the config (default: "default")
bunk launch web4 --image debian-13 --network user   # QEMU's built-in networking: no setup, no instance-to-instance traffic
bunk launch web5 --image debian-13 --ssh-key ~/.ssh/id_ed25519.pub --user-data ./web.yaml   # cloud-init
bunk launch web6 --image debian-13 --agent --ssh-key ~/.ssh/id_ed25519.pub   # with the guest agent, for exec
bunk exec --wait 3m web6 uname -a            # run a command in the guest (no command: a login shell)
bunk launch db1 --container --image docker.io/library/postgres:17 -e POSTGRES_PASSWORD=x   # a container
bunk logs -f db1                             # a container's output, or a VM's serial console log (kept across stops and restarts)
bunk set web1 --memory 8GiB --disk 100GiB    # live on a running VM: memory hot-added, the disk grown (CPUs: at the next start)
bunk disk add web1 data --size 200GiB        # an extra disk, plugged in live; bunk disk rm|grow|list
bunk nic add web1 --network lab              # an extra network interface, live; bunk nic rm|list
bunk snapshot create web1 before-upgrade     # a running VM is snapshotted with its memory; restore resumes it; list|restore|delete
bunk launch win1 --iso win11.iso --disk 80GiB --secure-boot --tpm    # UEFI Secure Boot enforced and a TPM 2.0, for Windows 11
bunk top                                     # CPU, memory, disk and network of every instance, live (--once, --json, --sort mem)
bunk console web1                            # serial console: boot log, login prompt; Ctrl-] detaches
bunk launch inst2 --image debian-13 --vnc    # a VM with a display (ISO installs always have one)
bunk iso attach web1 ./drivers.iso           # put an ISO in a VM's CD-ROM drive (running or not); 'iso eject' takes it out
bunk console inst2 --vnc                     # open it in a desktop VNC viewer (vncviewer or remote-viewer)
bunk console inst2 --web                     # or print a URL for a browser on this host (noVNC)
bunk apply -f vms.yaml [--dry-run]           # declarative: create or update instances to match the file(s)
bunk export web1 web2 > vms.yaml             # the other way round: an existing instance as a manifest
bunk network list                            # networks from the config and whether they are up
bunk list [-o table|json|yaml]
bunk info web1
bunk stop web1 [--force]
bunk start web1
bunk delete web1
bunk events                                  # started / stopped / crashed / iso-ejected ...

bunk config show --defaults                  # the shipped default config, incl. Debian and AlmaLinux image sources
bunk config validate
```

VMs boot with UEFI (OVMF) when the host has it, else BIOS (`--firmware uefi|bios`, fixed at creation; `qemu.firmware` in the
configuration names the files if bunk does not find them). MicroVMs use QEMU's `microvm` machine (`bunk launch NAME --image debian-13 --microvm`): `bunk image pull` takes the
image's own kernel and initrd out of it (ext4 and XFS, so Debian and AlmaLinux images alike), and the microVM boots those
with the right root partition. `--kernel`, `--initrd` and `--cmdline` override them. An image pulled by an older bunk gets
its kernel with the next `bunk image pull`. (Whether a distribution's kernel can boot on the `microvm` machine, which has no
PCI and needs virtio-mmio drivers, is the image's business: Debian's does; AlmaLinux's has only been extracted, not booted.)

**Changing a running VM.** On a VM (the default q35 machine; not a microVM) `bunk set`, `bunk disk` and `bunk nic`
(or the same fields in a manifest, `bunk apply`) take effect while it runs: more memory is hot-added
(in blocks of 128 MiB), a disk is made bigger (the guest sees a bigger device; growing its partition and file system is
the guest's: `growpart`, `resize2fs`), and extra disks and network interfaces are plugged in and out. Taking something away
asks the guest to let go of it, so unmount a disk first. Less CPU or memory, and everything for a microVM, applies at the next
start, and `set` says so. A running container's CPU and memory limits change live too. How far memory can grow without a restart
is `max_memory` (default: four times the memory). **CPUs are the exception: a change in CPUs applies at the next start**,
because the Debian 13 cloud kernel ignores a CPU added to a running VM (see `docs/design.md`); set `max_cpus` to try it
on a guest that supports it.

**Secure Boot and TPM.** `--secure-boot` (fixed at creation) boots the VM with Secure Boot enforced: the variable store it starts from has
Microsoft's keys enrolled, so only signed bootloaders and kernels run (Debian, Ubuntu, Fedora, AlmaLinux and Windows ship them).
It needs OVMF with a `*.secboot.fd` code and an enrolled template, which `bunk doctor` looks for and `qemu.firmware.secure_vars`
names. `--tpm` gives the VM a TPM 2.0 emulated by `swtpm`, whose state is kept in the instance directory, so what Windows or Linux
seals to it survives restarts; it takes effect at the next start. Together they are what Windows 11 asks for. Not for microVMs.

**Disks attached by path.** `bunk disk add web1 backup --path /dev/vg/backup` (or `disks: [{name, path, format}]` in a manifest)
attaches an existing image or block device. Its format is **stated, never guessed**: `raw` unless you say `--format qcow2`.
The guest can write the disk, and a qcow2 header it forged could name any file of the host as its backing file, which the root
daemon would open, so bunk never lets the contents choose. A disk that starts like a qcow2 image but is not declared one is
refused with the fix, and a declared qcow2 image must be self-contained (no backing file or external data file; flatten it with
`qemu-img convert -O qcow2 old new`). Images pulled with `bunk image pull` are checked the same way after the download. A pull is bounded too: an image of more
than 64 GiB is refused (by its announced size, or when the server sends more than that), and an attempt that receives no data for
two minutes is given up and resumed from what arrived, so a server that stays silent cannot hold the pull for ever.

**Snapshots.** `bunk snapshot create NAME SNAP` of a running VM saves its memory and devices as well as its disks, without
stopping it (it pauses for the time the memory takes to write); `restore` puts it back exactly where it was, in place or
starting a stopped VM from it. Of a stopped VM it is the disks only. They live inside the qcow2 disks, so every disk of the
VM must be qcow2 (a raw image or device attached with `--path` has to be detached first), and a snapshot with memory can only
be restored on the same disks (`--disk-only` goes back to its disks only, with the VM stopped). Not for containers.

**Published ports.** `bunk launch web1 --image debian-13 -p 8080:80 -p 0.0.0.0:2222:22 -p 5353:53/udp` (or `ports:` in a
manifest) makes a guest port reachable on the host: `[HOSTIP:]HOSTPORT:GUESTPORT[/tcp|udp]`, with the host address
defaulting to `127.0.0.1`, so exposing a service to the network is something you write down. A VM on the `user` network
gets QEMU's own forwarding; a VM on a bunk NAT network gets a userspace relay in the daemon to the instance's address (no
firewall rules, works for loopback, needs the guest's service to listen on that address); a container gets the engine's
port publishing. A port that is taken fails the start. Not for bridged networks (bunk does not know the guest's address)
and IPv4 only. Changing `ports` applies at the next start.

**When the host shuts down.** systemd stops the daemon, which asks every running VM (ACPI power button) and container
(SIGTERM) to shut down, all in parallel, and kills what is still running after `daemon.stop_timeout` (default and maximum
`1m`; `bunk stop` uses the same limit). A power cut is a hard power-off, like any machine's. With `daemon.keep_instances: true`
the daemon leaves them running instead, which a workstation that shuts down should not use: systemd would then kill them
without warning. Only instances created with `--autostart` start again at the next boot.

**One daemon per host.** The daemon takes an exclusive lock on `bunk.lock` in its runtime directory (`/run/bunk` by default)
before it touches anything, and a second one refuses to start and names the first one's process. Before, a second daemon found the
first one's bridge, NAT rules and socket "stale", removed them and then failed, which cut the network of every running guest.
The lock ends with the process, so nothing is left to clean up after a crash.

**The daemon and running VMs.** A VM is a QEMU process of its own, so it outlives a daemon that crashes or is killed, and
the next daemon **takes it over** at start: it finds the process by its pid file and name, reconnects the monitor and
console, and from then on it is managed as usual (stop, console, exec, events). Two things are not recovered: the
console history from before, and how the process ends (it is no longer the daemon's child, so the event only says it
exited). `daemon.keep_instances: true` makes that the normal case: on SIGTERM the daemon exits and leaves the VMs and their
bridge, taps and NAT running, e.g. to upgrade it without interrupting guests (the DHCP and DNS services stop with the
daemon, so existing leases carry on and names do not resolve until it is back). Under systemd that needs
`KillMode=process`, or systemd kills the guests with the daemon. Without it (the default) VMs are shut down with the daemon.

The daemon API is HTTP/JSON on a unix socket (default `/run/bunk/bunk.sock`, mode 0660, group `bunk`).
Callers are checked by the credentials the kernel reports for the connection (root, the daemon's own
user, or a member of the group). `image` commands still operate directly on the store, so they need
write access to the storage directory (`--storage DIR` overrides it).

## The command line

On a terminal `bunk` uses colour, glyphs, a spinner and a download bar, shows `info` as a readable summary and puts a hint
under every error; anywhere else (a pipe, a file, CI) it prints the plain text it always did. `--color auto|always|never`
and `NO_COLOR` decide the colour. `bunk delete` asks first on a terminal (`--yes` skips it). Exit status: 1 failed, 2 usage,
3 not found, 4 the daemon cannot be reached. `bunk --help` is grouped; names complete in the shell
(`source <(bunk completion bash)`). The rules are in [docs/cli-design.md](cli-design.md).

## Networks

`networks:` in the config defines them (see `bunk config show --defaults`). A `nat` network gets a
bridge with the first host address of its subnet as gateway, a DHCP server that only answers instances
bunk knows (each keeps its address across restarts), a DNS server (`<name>.bunk.internal`, other names
forwarded to the host's resolvers) and masquerading to the outside. A `bridged` network attaches
instances to a bridge you made yourself, so they live on the host's own network.

The daemon needs CAP_NET_ADMIN for this (run it as root). Without it the networks are reported as down
with the reason, and instances can still use `--network user`.

**Verification status:** the address pool, DHCP and DNS are tested over real sockets, and the daemon was run
end to end for the unprivileged case. The bridge, tap and nftables code was never run against a kernel
(the development box has no root): run `mise run test-privileged` as root before relying on it, and see
`docs/design.md` for a manual check with two VMs.

## Declarative manifests

`bunk apply -f FILE|DIR|-` makes instances match YAML documents (one per `---`), and running it again
changes nothing:

```yaml
name: web1
image: debian-13
cpus: 2
memory: 2GiB
network: default
state: running            # optional: running | stopped
cloud_init:
  ssh_keys: [ssh-ed25519 AAAA... me@laptop]
---
name: micro1
kind: microvm
image: debian-13
# kernel: boot/vmlinuz    # optional: the image's own kernel is used when these are left out;
# initrd: boot/initrd     # relative paths are relative to the manifest
```

New instances are created and started (unless `state: stopped` or `--no-start`); existing ones keep
their state unless the manifest sets one. Changes to cpus, memory, autostart, network, kernel, initrd,
cmdline and cloud_init are applied to the existing instance (a running one picks them up at its next
start, and apply says so; a network change needs it stopped). What an instance was made from (kind,
image, iso, and clone or disk when the manifest sets them) cannot change: delete and recreate it.
`--dry-run` reports what would happen. A mistake anywhere in the files applies nothing. Networks and
images come from the daemon's config, not from manifests.

Removing an instance from the files does not delete it. `bunk apply --prune -f ...` does: it stops and deletes the
instances that **an earlier apply created** (marked `managed`) and that none of the given files mentions, and nothing
else, so instances made with `launch` are safe. The files are taken as the whole set; pass all of them. Nothing is
pruned if any instance failed to apply, or if the files declare no instance at all. `--prune --dry-run` lists what
it would delete.

## cloud-init

`--ssh-key` (a key or a file of keys; repeatable), `--user-data FILE` and `--network-config FILE` give the
guest its first-boot configuration; `cloud_init:` in the spec holds the same. The hostname is the instance
name. The files are read by the CLI and stored in the instance's `instance.yaml`. cloud-init runs its
first-boot modules once per instance. Golden cloud images have no login until you give them a key.
The seed is presented with QEMU's `vvfat` driver. Some distribution builds of QEMU leave that out; bunk notices
(it asks the binary once) and hands the guest the same files as an ISO 9660 image labelled `cidata` that it writes
itself (`seed.iso` in the instance directory, rebuilt at every start).

## Console

`bunk console NAME` attaches to the guest's serial console (ttyS0), so you see the boot log and get a
login prompt before the network or ssh work. The daemon holds the one connection QEMU's serial socket
allows and shares it: several people can attach at once, each first sees what the guest printed recently
(256 KiB, `--no-history` to skip), and a viewer that falls too far behind is disconnected instead of
slowing the guest. Ctrl-] detaches; the instance keeps running; it ends by itself when the instance stops.
It travels as a WebSocket over the daemon's unix socket.

`bunk console NAME --vnc` shows the graphical console of a VM created with `--vnc` (ISO installs have one)
in a desktop viewer (`vncviewer` or `remote-viewer`, if installed; otherwise it prints the local port to use).
The port is on 127.0.0.1 and takes one connection.

`bunk console NAME --web` prints a URL instead: the daemon serves noVNC (embedded in the binary) on a loopback port of
its own host, behind a random token, for `--ttl` (default 15 minutes, at most 8 hours). It works in a browser on the
machine the daemon runs on; from elsewhere use a tunnel (`ssh -L PORT:127.0.0.1:PORT host`). The link carries the
access token, so do not share it. Binding beyond localhost is not supported.

## Exec

`bunk exec NAME [COMMAND [ARG...]]` runs a command inside a guest through the **bunk agent**, which is the
bunk binary itself running as `bunk agent`. It talks over virtio-vsock, so it works before the guest has a
network. Without a command you get the guest's login shell. When stdin and stdout are terminals the
command runs on a terminal of its own (window resizes follow, ^C reaches the command; `-t`/`-T` force it
either way), otherwise stdout and stderr stay separate and piping works. bunk exits with the command's
status, passes signals sent to it on to the command, and `-e KEY=value`, `--cwd` set its environment.

An instance needs `agent: true` (`launch --agent`). That attaches a vsock device and has cloud-init install
the agent on the guest's first boot (it needs `cloud-init` and `systemd` in the guest; other guests can
run `bunk agent` themselves). So **the host needs the `vhost_vsock` kernel module**
(`modprobe vhost_vsock`, and the daemon's user must be able to open `/dev/vhost-vsock`); a start that cannot
have it fails with that hint. Right after `launch` the agent does not exist yet: give the guest time with
`bunk exec --wait 3m ...`. The agent runs commands as root unless `--user NAME|UID[:GROUP|GID]` says otherwise (looked up
in the guest's `/etc/passwd` and `/etc/group`; HOME, USER, LOGNAME and SHELL follow, and with no `:GROUP` the user's
supplementary groups apply) and only accepts connections from the host. See
`docs/design.md` for the protocol.

## Clipboard

`bunk clipboard send NAME` puts the text on your clipboard (the host's Wayland clipboard) on the guest's, and
`bunk clipboard get NAME` brings the guest's here (`--stdout` prints it instead, to look at it first). It runs
`wl-paste` and `wl-copy` (package wl-clipboard) on both sides: here, and in the guest through the agent, as the guest user whose
desktop session holds the clipboard (`--user`, by default the image's login user; the session is found by its
Wayland socket in `/run/user/UID`, or in `--runtime-dir`). Nothing moves unless you ask, so a guest cannot change what you
paste on the host by itself, and it is text only (UTF-8, up to 1 MiB). Bind them to keys, for example in sway:
`bindsym $mod+Shift+c exec bunk clipboard get web1`. It needs the agent (`launch --agent`) and a guest that runs a Wayland
desktop with the wlroots data-control protocol (sway does). Not verified yet on a real guest: only against stand-ins for
`wl-copy` and `wl-paste`.

## Containers

`kind: container` instances run on the host's **Podman or Docker** (the first socket in `container_engines`
that answers), through their Docker-compatible API. `--image` is an OCI image reference, `--cpus` and
`--memory` are limits (none unless given), `-e KEY=value` sets the environment and what follows `--`
replaces the image's command. The same commands work as for VMs: `list`, `info`, `start`, `stop`, `delete`,
`events`, `apply -f` (with `kind: container`), `exec` (through the engine, so no agent), and `bunk logs`.
bunk keeps only the spec; the engine keeps the container, so a container keeps running when the daemon stops.
An image is pulled at the first start. Changing the image, command, environment, ports, volumes or network (`apply`) recreates the
container at its next start: what was written inside it is gone, but its **data volumes are carried over** (the anonymous volumes an
image such as postgres declares with `VOLUME`, and your named volumes), so a database keeps its data. Changing `cpus` or `memory`
never recreates it: the limits are set on the container that exists, running or stopped. `bunk delete` removes the container and
its anonymous volumes; named volumes stay. bunk never replaces a container it did not make (a name clash is an error).

`-v SOURCE:TARGET[:ro][,z|Z]` mounts a host directory (SOURCE an absolute path) or an engine-managed volume (SOURCE a
name) into the container; `z` and `Z` relabel for SELinux hosts. `-p` publishes ports (see above). Changing either
recreates the container at its next start.

`--network NAME` puts a container on a bunk nat network instead of the engine's own: it gets an address from the same
pool as VMs, resolves and is resolved by name, and its ports are published by the daemon. That needs the daemon to run as
root, and **it has never run against a real kernel or engine**: see "Containers on bunk networks" in `docs/design.md`.

Everything here has only been tested against a fake engine, not a
real Podman or Docker: see `docs/design.md`.
