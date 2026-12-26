# bunk requirements

Status: the starting requirements. The tool is built; `design.md` records what was decided and what is verified, and where it differs from this file.

`bunk` manages VMs, microVMs and containers on a single Linux host. It has a simple
command line, with declarative YAML resources on top. It is written in Go and ships as one
binary.

## 1. Scope

- Single host, Linux only. Multi-host and overlay networking are out of scope.
- Three workload kinds: **VM**, **microVM**, **container**.
- Non-goals for v1: live migration, clustering, SPICE, a TUI (dropped; the CLI and
  declarative files are the interface), a web management UI (other than the noVNC console),
  Windows/macOS hosts.

## 2. Architecture

- **One binary, `bunk`**, with subcommands:
  - `bunk daemon` - long-lived service (run by systemd).
  - `bunk <verb> ...` - CLI client (`launch`, `list`, `exec`, `console`, `apply`, ...).
  - `bunk agent` - guest agent, runs inside VMs.
- **Daemon owns all state and processes.** It starts and watches QEMU, manages networks,
  and publishes events to clients. The daemon provides:
  - an event stream for `bunk events`,
  - autostart of instances after a host reboot,
  - cleanup of tap devices and other leftovers when an instance dies,
  - the DHCP/DNS service for the virtual network,
  - a single source of truth for state (no concurrent-CLI corruption).
- **Privilege split.** Only the daemon needs root (or `CAP_NET_ADMIN` and `/dev/kvm` access).
  The CLI runs unprivileged and talk to the daemon over a unix socket, access controlled
  by group membership (e.g. a `bunk` group).

## 3. Workloads

### 3.1 VMs (QEMU/KVM)

- Driven directly via QEMU and **QMP** (no libvirt).
- Create from a **golden qcow2 image**:
  - default: full **copy** of the golden image into the instance,
  - option `--linked`: qcow2 overlay with the golden image as backing file (fast, small).
    Golden images referenced by a linked clone are immutable and cannot be deleted while in
    use. A linked clone can be flattened into an independent copy (`qemu-img convert`).
- Create from an **ISO** to install:
  - enabled with the `--iso <path>` flag, which attaches the ISO as a CD-ROM for the
    first boot,
  - **after the install finishes, the ISO is detached** (so the VM boots from disk):
    automatic on the first guest reset/shutdown, plus `bunk iso eject <vm>` as a manual
    override. Details in `design.md` section 1.
- **cloud-init** support: the daemon generates a per-instance `cidata` seed ISO
  (user-data, meta-data, network-config) for hostname, SSH keys, users and network.
- Resources per instance: vCPU, memory, disk size, NICs, boot source, cloud-init data.

### 3.2 MicroVMs

- Use the same QEMU backend with the **`microvm` machine type** (minimal devices, fast boot).
- Reuse qcow2/image handling, networking and QMP code from VMs.

### 3.3 Containers

- Talk to the **Docker-compatible API** of **Podman or Docker**, whichever socket is
  present. Socket search order is configurable.
- Exec/logs/lifecycle go through that API (no guest agent needed).

## 4. Networking

- Virtual network (Linux bridge, NAT via nftables, built-in DHCP and DNS) so instances can
  reach each other and the outside world by name.
- **Bridged mode**: instances attach to the network the host is on (host bridge or macvtap).
- Instances can talk to each other on the virtual network or on the host's LAN, selected
  per NIC.
- How containers attach to bunk networks is an open design question (section 9).

## 5. Consoles and exec

- **Serial console** for every VM/microVM (`bunk console <name>`), built in.
- **VNC** for graphical consoles and ISO installs:
  - QEMU's built-in VNC server on a unix socket,
  - `bunk console <name> --vnc` launches an installed viewer,
  - **`bunk console <name> --web`**: the daemon serves a **noVNC** page with a
    websocket-to-VNC proxy for local browser access. Binds to `127.0.0.1` only by default,
    random per-session token in the URL, session-limited lifetime, noVNC assets embedded
    in the binary (`go:embed`, pinned version, no CDN). Binding beyond localhost needs an
    explicit opt-in flag.
- **Exec into VMs** via the guest agent (`bunk agent`, same binary) over **virtio-vsock**.
  Host needs the `vhost_vsock` kernel module. The agent is delivered in the golden image
  or installed through cloud-init.
- SPICE is deferred to a later version.

## 6. Declarative resources

- **YAML only**, multi-document files (`---`), one `kind` per document
  (e.g. `VM`, `MicroVM`, `Container`, `Network`, `Image`).
- `bunk apply -f <file|dir>` reconciles the host to the declared state; the same resources
  can be created imperatively with CLI flags.
- Example:

  ```yaml
  name: web1
  image: debian-13
  cpus: 2
  memory: 2GiB
  network: default
  ```

## 7. CLI output

- Human-readable tables by default; `-o json|yaml` for scripting.
- `bunk events` streams daemon events (state changes, installs, errors).

## 8. Quality: dependencies, security and health

Every Go dependency must pass a health and security gate before it is added, and the same
gate re-runs in CI.

- **Vulnerabilities**: `govulncheck` (reachability-aware) in CI, and the OSV.dev advisories of the exact
  version of every module, queried by `depcheck` in CI; either one fails the build.
- **Health criteria for adding a dependency**: not archived, a release or commit within
  the last 12 months (`depcheck` checks the last commit), permissive license, maintained module path. Deviations need a recorded
  justification.
- **Minimal footprint**: prefer the standard library and `golang.org/x/*`. Every dependency
  is listed with its purpose in `docs/dependencies.md`.
- **Pinned and verifiable**: committed `go.sum`, checksum DB enabled. Updates are made by hand and
  screened by `depcheck`; an update bot (Renovate or Dependabot) is not set up yet.
- **Licenses**: `depcheck` accepts a short list of permissive licenses and warns about any other.
- **Optional**: OpenSSF Scorecard check for candidate dependencies.
- The embedded noVNC bundle is a vendored dependency and is held to the same policy.
- Checks are exposed as mise tasks (e.g. `mise run vulncheck`), and run in GitHub Actions on every change.

Dependency checks done so far:

| Dependency | Purpose | Result (2026-12-09) |
|---|---|---|
| `github.com/mdlayher/vsock` | guest agent transport (AF_VSOCK) | not archived, last push 2026-12-01, v1.4.0 released 2026-11-01, MIT, no OSV advisories |

## 9. Decisions and open questions

Decided in `design.md` (draft, under review): ISO install flow (`--iso`, boot-once then
auto-detach), container networking (daemon-plumbed veth on the bunk bridge), daemon API
(HTTP/JSON over unix socket + SSE/WebSocket, no gRPC), storage layout and default config
with image sources (Debian, AlmaLinux), no database in v1. Library selection and health
screening are in `dependencies.md`.

Still open (spikes listed in `design.md` section 6):

- microVM boot path (kernel/image handling under QEMU's `microvm` machine).
- cloud-init seed generation without an unhealthy ISO library.
- Container start ordering with daemon-plumbed networking.
- Image signature verification (checksums only in v1).
- Authorization beyond group membership.
