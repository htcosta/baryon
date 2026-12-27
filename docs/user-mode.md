# User mode: a daemon without root, and a small helper for the network

*Status: **steps 1 (the daemon in user mode), 2 (the helper, `bn netd`, and a user's daemon that uses it) and the packaging of step 4 (systemd units, `install.sh --user-mode`, the doctor checks; `docs/install.md`) are built and run in CI; the quarkos guest (step 3) and the quarkos recipe are not.** Written from the code as it is (`develop`) and from what the real-Podman runs in CI proved
(`docs/podman-api.md`). Where a claim is not proven it says so, and the step that proves it is named.*

baryon is a developer tool for a workstation (and the quarkos image ships it). Today its daemon runs as root, because the network side
needs it. This note describes how it runs as the user instead, while VMs, microVMs and containers still share **one private internal
LAN segment**, which is the part of baryon that must not be lost. Root mode stays, for servers.

## Decisions already made
- Podman only, from 6.2, native API (done: `docs/podman-api.md`).
- The daemon runs as the user: sockets, storage and config in the user's own directories; no group, no `chown`.
- A small root helper, `baryon-netd`, does the few things that need privilege, with a **fixed vocabulary** and nothing generic in it.
- Root mode (`bn daemon` as root, the `baryon` group) is kept for shared servers, on the same code.
- `develop` is where this happens; promotion to `main` is discussed with the owner first.

## Why not "start as root, then drop privileges"
It was the first idea, and it does not hold for this daemon: the privileged work is not at start-up. Taps are made per instance start,
a container's veth when Podman reports it started, DHCP and DNS are re-bound whenever a network is brought up again after a daemon
restart (`Leave`/`Reattach`), and `keep_instances` makes a new daemon take over the old one's guests. A daemon that dropped root after
binding would have to keep a root part to ask anyway, and that part is exactly the helper, with the rest of the daemon needlessly kept
in the same process. Splitting it is the honest shape.

## What needs root today, and who does it in user mode

| Work (today, in the root daemon) | In user mode |
|---|---|
| bridge for a nat network, its gateway address, up | **netd**, for a network named in a root-owned file |
| nftables `ip baryon` table: masquerade, isolation | **netd**, from the same file; the user can only ask for the network to be opened |
| firewalld / ufw: let the bridge through | **netd**, for the bridges of that file only |
| tap device for a VM's NIC | **netd** creates it, owned by the caller; QEMU (the user) opens it |
| veth into a container's network namespace | **netd**, after checking the namespace is the caller's |
| DHCP on the bridge (UDP 67, bound to the device), DNS on the gateway address (53) | **netd opens the sockets and hands them over** (`SCM_RIGHTS`); the daemon serves them, IPAM stays in the daemon |
| QEMU, swtpm, disks, images, QMP, serial, vsock | the daemon, as the user (`/dev/kvm`, `/dev/vhost-vsock` through the `kvm` group or the seat's ACL) |
| published ports | already user space (`internal/portfwd`); a port below 1024 needs `net.ipv4.ip_unprivileged_port_start` |
| `--window` | the daemon is already the user: QEMU runs as it, with no `chown` of taps or runtime directory |
| Podman | the user's rootless socket, `$XDG_RUNTIME_DIR/podman/podman.sock` (already the default for a non-root baryon) |

## The daemon in user mode

- **Mode:** by the effective uid (`bn daemon` as root is system mode, as today; as anybody else is user mode); the CLI picks the
  socket the same way, `--socket` or `BARYON_SOCKET` override it.
- **Paths** (XDG): config `~/.config/baryon/config.yaml`, storage `~/.local/share/baryon`, runtime `$XDG_RUNTIME_DIR/baryon/` with the API
  socket `baryon.sock`, mode **0600**, and the instance directories as now. No `baryon` group in user mode; the authorizer already lets
  in the daemon's own uid (and root, who could do anything to it anyway) and nobody else.
- **Starting it:** a systemd *user* socket unit (`baryon.socket`) starts the daemon on the first `bn` command, so nothing runs on a
  workstation that does not use it; `KillMode=process`, as `keep_instances` already needs. Guests then survive the daemon but not the
  user's logout, unless the user enables lingering (`loginctl enable-linger`), which `bn doctor` mentions.
- **Networks in the user's config** name a network the helper knows; the subnet, bridge and `isolated` come from the helper's file, not from
  the user: `networks: {default: {}}` is enough. Today's `mode`/`subnet`/`bridge` stay for root mode. DHCP, DNS (`domain`, `dns`
  forwarders) and the leases (`networks/<name>/leases.yaml`) are the daemon's, in the user's storage.
- **User networking** (`--network user`, QEMU's slirp) needs nothing and works without the helper, as it does now. A host without the
  helper is a host where only that works, and `bn doctor` says why.

## The helper: `baryon-netd`

One more subcommand of the same binary (`bn netd`), run by systemd as root from a socket unit (`baryon-netd.socket`, activated on
demand). It does not exit when idle: the firewall allowance and the forwarding it keeps must outlast the last request, since guests
may outlive the daemon that asked. After a restart it makes the bridges and rules again before it answers, and a daemon takes its
networks back by showing the DHCP socket it was given, so that nobody else can take them in between. It listens on `/run/baryon/netd.sock`, mode 0666: **who may do what is not the file mode, it is the check of
`SO_PEERCRED` against the policy file**, as the API guard of the daemon does today.

### The policy file, `/etc/baryon/networks.yaml` (root-owned, 0644, refused otherwise)
```yaml
networks:
  default:
    mode: nat                    # nat or bridged
    bridge: baryon0
    subnet: 10.10.0.0/24         # the gateway is the first host address
    isolated: true               # nftables keeps its guests from the host and from the other baryon networks
    users: [alice]               # names, uids, or @group
  lab:
    mode: bridged
    bridge: br0                  # made by the administrator: netd only attaches taps
    users: ["@lab"]
limits: {taps_per_user: 32, links_per_user: 64}
```
**No network is shared between users** (decided): a **network has one owner at a time**: only one daemon serves its DHCP and DNS, so a second user's `open` is refused while the first
holds it ("in use by uid N"). On a shared machine each user gets a network of their own, and no segment is shared between them; the quarkos recipe writes the first one for
the user it installs for. (A bridged network has no DHCP of ours, so it is shared freely.)

### The vocabulary (JSON requests over the socket, strict decoding, one request in flight per connection)
| Request | Does | Refuses |
|---|---|---|
| `networks` | lists what the caller may use: name, bridge, subnet, gateway, isolated, mode | nothing: it only answers about the caller |
| `open{network}` | **opens** the DHCP socket (UDP 67, `SO_BINDTODEVICE`) and the DNS sockets (UDP and TCP, on the gateway) and returns them as descriptors; the connection is the lease on the network. (The bridge, its address, the NAT and the firewall allowance are made when the helper starts, from the policy, not on request.) | a network the caller may not use, or one that another user holds ("busy"); a network that does not exist and one that is not for the caller get the same answer |
| `tap{network, name}` | creates a persistent tap, **owned by the caller**, enslaved to the bridge, up. `name` is baryon's own `TapName` (`bn` and ten hex digits); the device is named by the helper, `bn` and a hash of (uid, name), so that one user cannot take another's names, and the daemon computes the same name for QEMU | a network not opened by the caller; another name than a `TapName`; a device of that name that is not the caller's tap; more than `taps_per_user` |
| `untap{name}` | removes it (what is not there is not an error) | a device that is not a tap of the caller's (`/sys/class/net/<n>/owner`) |
| `link{network, name, pid, ifname, mac, addr, gateway}` | puts a container on the network (below); the host end is named by the helper (`bv` and a hash of the uid and `name`) | see the next section |

There is nothing that takes a firewall rule, an interface name to create, a path, a command or a subnet from the caller.

### The check that matters: `link`
The helper enters a namespace of a process the caller names. The check is that the namespace is **the caller's**, and it is done on the
namespace itself, not on a pid that can be reused:

1. `pidfd_open(pid)`, then open `/proc/<pid>/ns/net` and keep the fd; every later step is on that fd. Check the pidfd is still
   alive afterwards (the pid did not exit and get reused in between).
2. `ioctl(NS_GET_USERNS)` on the namespace fd, then `ioctl(NS_GET_OWNER_UID)` on that: it must equal the caller's uid. A rootless
   Podman container's namespaces belong to a user namespace the user created; a rootful container's belong to the initial one, owned
   by root, and are refused for everyone but root. So a user cannot reach into root's containers or another user's.
3. The address must be inside the subnet of the network and not the gateway; the gateway is the network's. The host end of the veth is
   named by the helper (hash), the name inside is the caller's. `links_per_user` bounds the count (the host ends, `bv…`, on the bridges the caller may use; one that exists is only reconnected, at the limit too).
4. Then what `SysHost.EnsureContainerLink` already does: veth, one end into the namespace, enslaved to the bridge, `eth0`, address,
   `lo`, default route. A second call reconnects (a restarted daemon, a new bridge).

### What the privileged side needs, honestly
`CAP_NET_ADMIN` (bridges, taps, veth, nftables), `CAP_NET_BIND_SERVICE` (53 and 67), **`CAP_SYS_ADMIN`** (`setns`, to configure the
inside of the container's namespace), `CAP_SYS_PTRACE` (to open that namespace, the process being another user's) and `CAP_NET_RAW`
(for a ufw on the legacy iptables). `CAP_SYS_ADMIN` is a broad capability; it is accepted because the process is small, has a fixed
vocabulary, decodes strictly, and runs with `NoNewPrivileges`, a system-call filter, `ProtectSystem=strict`, a private `/tmp`, and only
the capabilities above (`packaging/baryon-netd.service`). (Moving the veth end into the namespace needs only `CAP_NET_ADMIN`; configuring its inside is what needs
`setns`. A variant that avoids it, a pre-configured pair, is not obvious and is left for later.)

### What a hostile user, or a guest that escaped into QEMU (the user's own uid), gets from the helper
Taps and links on **its own** networks, up to the limits, with any address and MAC inside its own subnet. Not another user's
network, not the host's firewall, not a rule, not a root container, not a path. The helper adds nothing a user could not already do
to their own network segment. What it does not defend against: a user who is allowed on a **bridged** network (`br0`) can put a tap
on the LAN, which is what that mode is for.

## How it fits the code
- `network.Host` is already the line: `SysHost` (direct, root mode) and a new `HelperHost` (asks netd). `EnsureTap`, `DeleteTap`,
  `EnsureContainerLink`, `EnsureBridge`, `SetNAT` map onto the vocabulary; `SetNAT` in user mode is no call at all (netd derives the rules
  from the file), `EnsureBridge` is `open`.
- `network.Config.ListenDHCP` is already an injectable function; DNS gets the same (today `dns.go` listens itself). In user mode both take
  the fds netd returned.
- `internal/vm/window.go` and `internal/caller`: with the daemon as the user, QEMU runs as it without any hand-over; the code stays for
  root mode.
- `api.Listen`/`GroupAuthorizer`: user mode passes no group and mode 0600.
- `bn doctor` learns the user-mode checks: helper present and its socket answering, the caller named in the policy, `/dev/kvm` and
  `/dev/vhost-vsock` openable, Podman's user socket, lingering.

## Steps, each its own PR into `develop`, each with its own test
1. **The daemon in user mode, no helper.** XDG paths, 0600 socket, uid-only auth, no `chown` for the window, `--network user` only.
   Test in CI: a non-root daemon on a runner with KVM boots a microVM and runs a command in it through the agent; a rootless Podman
   container is created and run through the same daemon.
2. **`baryon-netd` and `HelperHost`.** The vocabulary above, the policy file, the fd handover. Tests in CI, as root and as another user:
   a VM's tap (owned by the caller, QEMU opens it), DHCP and DNS served from handed-over fds, a rootless container linked and
   reachable from a VM on the same bridge, **and the refusals** (another uid's container, a rootful container for a user, a network
   not allowed, an address outside the subnet, a tap of another uid, the limits).
3. **A VM end to end, with quarkos as the guest** (a disk image for it is still to be decided: quarkos publishes an ISO and a container
   image, no disk image), on a headless Wayland compositor for the window.
4. **Packaging:** the systemd units (user `baryon.socket`/`baryon.service`, system `baryon-netd.socket`/`.service`), the quarkos recipe, the
   doctor checks, the docs.

## Not known yet, and how each is settled
- ~~`NS_GET_OWNER_UID` on a rootless container's network namespace~~ **proven** (step 2, `podman.yml`, `TestRealPodmanContainerIsLinkedForItsOwnerOnly`):
  for a rootless Podman container the namespace belongs to the user (uid 1000), the helper linked it for that user and refused another
  ("belongs to uid 1000"); for a rootful one it belongs to the initial user namespace (root's) and was refused to uid 1000 and to another
  user. `privileged_test.go` does the same with namespaces made by the callers themselves.
- **`/dev/vhost-vsock`** access for a user (the agent's transport): expected `root:kvm 0660` through udev, to be checked on a real quarkos
  and by the doctor. Without it the agent has no channel; there is no fallback, so this one matters.
- **A desktop's `WAYLAND_DISPLAY`** reaching a user service: GNOME and KDE import it into the user manager at login; others may not.
  The window code already looks for `wayland-*` in the runtime directory.
- **The start race** (a container's process runs a moment before its interface appears) is as in `design.md` section 2; unchanged.
- **Rootless limits and stats** under real cgroups (a desktop session), still open from `podman-api.md`.
- **A multi-user machine** is served by one network per user; a segment shared between users is not wanted (decided with the owner).

## What step 2 proved, and what it found
Run in CI (`privileged.yml`, `podman.yml`, `usermode.yml`), on a real kernel and a real Podman 6.2.1:
- the helper as root, with callers that are **other users** (so `SO_PEERCRED` is the kernel's): a network is exclusive and let go when its
  holder's connection ends, DHCP and DNS sockets arrive as descriptors (`0.0.0.0:67` on the bridge, the gateway's `:53`), a tap is the
  caller's and QEMU (as that user) opens it with `TUNSETIFF`, the helper chooses the name, and a link needs a container of the caller's;
- `usermode.yml`, the real `bn netd` as root and the real `bn daemon` as the runner's user: two Debian VMs on the helper's network get
  their addresses by DHCP, resolve each other by name, connect to each other, and reach the internet through the helper's NAT with the
  daemon's forwarding DNS; their taps are the user's, and are gone when the VMs stop.

Found on the way, and worth knowing:
- a host whose forward policy is DROP (**Docker** sets it, so the GitHub runners have it) drops what the guests send out, as `design.md` says
  of the firewalls baryon does not manage. `firewall: auto` in the policy lets the bridges through firewalld and ufw; for anything else the
  administrator allows the bridge. The CI job does it by hand and prints the policy first.
- the client names devices by its **effective** uid, which is what `SO_PEERCRED` reports; the first version used the real one and the unit
  tests passed only where the test process happened to be uid 1000.
- users and groups in the policy are looked up in `/etc/passwd` and `/etc/group` (the binary is static, without NSS): somebody from
  LDAP or systemd-homed is named by uid.
