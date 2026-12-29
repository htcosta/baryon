# Changelog

All notable changes are listed here. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the
project uses [Semantic Versioning](https://semver.org/) once it is released. No version has been tagged yet.

## [Unreleased]

### Fixed

- A container that is started again right after a stop keeps its published ports: an exit event of the earlier run that
  Podman delivered late closed them, and reported a crash.
- A daemon that is stopped waits for the VMs it took over from an earlier one to be gone: it could exit while one
  was still on its way out.
- **Breaking:** the default network is `10.87.0.0/24` (it was `10.88.0.0/24`, inside the network rootful Podman uses by
  default, which cut published ports of containers on Podman's network off). An existing configuration keeps its subnet.
- Containers on a `bn` network can read their `resolv.conf` under SELinux, so they resolve names on quarkos.
- `--microvm` with an image whose kernel has no virtio-mmio driver (AlmaLinux) is refused with that reason, instead of
  making a microVM that never finds its disk.
- Guests that use systemd-networkd (Debian) now find the other instances of their network by name: the seed has them
  use the search domain DHCP gives.
- `bn status` of a user's own daemon sums up the same checks as `bn doctor`: it no longer reports the firewall (which is the
  network helper's) as something to look at.
- Installing on an SELinux host into `/var/lib/baryon/bin` (quarkos, where `/usr/local/bin` cannot be written to) no longer
  leaves a denial in the journal: `install.sh` labels the binary before it asks systemd to run it, and `--uninstall` removes
  the labelling rule again.

### Added

- `docs/install.md` says how to allow container images on quarkos, which refuses every image it has no rule for.

- End-to-end tests of every command and option of `bn` in a quarkos machine, run for both channels of quarkos (stable and
  testing) with baryon installed in user mode and in root mode, together with the integration and privileged tests
  (`test/quarkos`, `.github/workflows/quarkos.yml`). Each image's signature is checked first, and a skipped test is a failure.

### Security

- A disk attached by path is raw unless the spec says `format: qcow2`, and a qcow2 image with a backing file or an external data
  file is refused. A pulled image is rejected when it names one. Before, the contents of a disk the guest can write decided how the
  root daemon opened it. **Breaking:** an attached qcow2 disk needs `format: qcow2` (`bn disk add --format qcow2`).
- The guests of a nat network reach DHCP, DNS and ping on the host and nothing else of it, unless a firewall rule of yours lets
  them. Before, the whole bridge was trusted, so every guest reached every service of the host, ssh among them.
- A second `bn daemon` started on the same host is refused before it touches anything (a lock file in the runtime directory).
  Before, it removed the first daemon's bridge and NAT rules, which cut the network of every running guest, and then failed.
- The API socket is created with mode 0660 at once (the umask no longer matters), and the group is given with `lchown`, which
  does not follow a symlink; for root a failure to give the group is an error.

### Changed

- **Breaking:** [quarkos](https://github.com/htcosta/quarkos) is the only supported host. The support for firewalld and ufw is
  removed: with `firewall: auto` baryon keeps one file of its own in quarkos's nftables firewall,
  `/etc/nftables/user.d/baryon.nft`, which stays across a reload of the firewall and which `install.sh --uninstall` removes.
  Elsewhere, let DHCP and DNS in from baryon's bridges yourself. A published port is reachable from other machines only with a
  rule that accepts it. The network helper no longer has `CAP_NET_RAW`.
- The project is now **baryon** (it was bunk), and its command is **`bn`**. Directories, systemd units, the group, environment
  variables, labels and the bridge are named `baryon`. Nothing under the old names is read or moved (`/etc/bunk`, `/var/lib/bunk`,
  `~/.local/share/bunk`): remove an installation of bunk before installing baryon.
- A new logo and favicon, the colours and type of quarkos, and a [brand page](docs/brand.md).

### Added

- Linters in `mise run lint`, part of the required `check`: golangci-lint with gosec, shellcheck, actionlint, zizmor and
  typos, pinned with their checksums in `mise.lock`. `mise run security` now also scans the history for secrets (betterleaks)
  and the lockfiles for advisories (osv-scanner).
- A release carries a CycloneDX SBOM for each tarball, a keyless Sigstore signature over `SHA256SUMS` and the provenance and
  SBOM attestations as files; the release job verifies them before it publishes. `mise run sbom` makes the SBOMs, and every
  pull request builds the tarballs and SBOMs.
- **baryon as yourself, without root** (first step of `docs/user-mode.md`): a `bn` run by a user has its configuration in
  `~/.config/baryon`, its storage in `~/.local/share/baryon`, and its daemon's socket in `$XDG_RUNTIME_DIR/baryon` with mode 0600 in a
  directory of mode 0700, and its client finds that daemon (or the system one, for somebody in its group) without flags. A daemon with
  no `daemon.group` has a socket for its owner alone. A VM with a window no longer tries to switch credentials to the user it already
  is.
- **The network helper, `bn netd`** (step 2 of `docs/user-mode.md`): a small root process that makes the bridges, NAT and firewall allowance
  of the networks in `/etc/baryon/networks.yaml` and, for the users it names, does only a fixed list of requests: take a network (its DHCP and
  DNS sockets are handed over as descriptors, and one user holds it at a time), a tap that is the caller's, a container linked to a network
  (only a container whose namespace belongs to the caller: a rootless Podman's is its user's, a rootful one is root's), with limits per user.
  A user's daemon asks it for its networks, so VMs and containers of a user without root share one private segment. `daemon.helper` names
  its socket.
- **A package for user mode:** `install.sh --user-mode` installs the helper (`baryon-netd.socket` and a sandboxed
  `baryon-netd.service`), the user units (`baryon.socket`, `baryon.service`), a first `/etc/baryon/networks.yaml` for the group `wheel`
  and access to `/dev/vhost-vsock`, and `--uninstall` takes it away. `bn daemon` and `bn netd` can be started by systemd
  socket activation. `bn doctor` checks a user's own setup: the helper, what it lets them use, KVM, vsock, their Podman socket
  and lingering.
- The daemon, the CLI and the guest agent as one binary; the daemon API on a unix socket, authorised by group.
- VMs on QEMU driven through QMP: UEFI (OVMF), Secure Boot, TPM 2.0 (swtpm), hot-plugged memory, disks and network interfaces,
  snapshots with memory, ISO attach and eject, linked clones, taking over running VMs after a daemon restart.
- MicroVMs on QEMU's `microvm` machine, booting the image's own kernel and initrd (ext4 and XFS images).
- Containers through Podman or Docker, with ports, volumes and baryon networks.
- Networks with a bridge, NAT through nftables, DHCP and DNS by instance name, and QEMU user networking.
- `bn exec` over vsock through the guest agent, with a pty, signals and exit status passthrough.
- Serial console.
- Declarative manifests: `bn apply` (with `--dry-run` and `--prune`) and `bn export`.
- cloud-init (user-data, network-config, SSH keys) through a seed image.
- Image download with checksum verification, resume and retry; Debian and AlmaLinux sources.
- `bn doctor`, `bn status`, `bn top`, `bn examples` and shell completion; `bn version --long` (commit, build time, Go).
- A command-line contract: colour and glyphs for terminals, plain text for scripts ([docs/cli-design.md](docs/cli-design.md)).
- Installation on classic and immutable operating systems, and release tarballs for amd64 and arm64.
- A dependency health gate (`mise run depcheck`) and vulnerability scan (`mise run vulncheck`).
- The Apache-2.0 licence, a security policy and contribution guide.

### Fixed

- Changing a container's spec no longer loses its data: the anonymous volumes of the old container (a database's `VOLUME`) are
  carried over to the new one instead of being deleted. A change of `cpus` or `memory` no longer recreates the container at all;
  it is applied to the existing one at the next start. baryon no longer replaces a container it did not make. Existing containers
  are recreated once, with their volumes, after this upgrade (the hash no longer includes the limits).
- `bn image pull` no longer crashes, hangs or fills the disk on a hostile image: the ext4 and XFS readers refuse an extent tree
  that points at itself or fans out, a negative size, an extent whose byte offset wraps around and a directory block that ends
  inside an entry; a kernel or initrd copied out of an image is capped at 1 GiB.
- Stopping an instance while it is still starting (or shutting the daemon down then) no longer hangs: the start gives up before it
  launches QEMU, and the stop returns. Deleting an instance can no longer race with starting it. A snapshot restore on an instance
  whose monitor is not up yet is refused instead of crashing the daemon. baryon no longer signals a QEMU it has already reaped, and
  kills a swtpm only after checking that the process is that instance's swtpm.
- The install script runs the new binary before it replaces the installed one, asks for the `--purge` confirmation before it removes
  anything (and fails when there is no answer to read), refuses to purge while a guest is still running, and relabels only the
  `bn` binary for SELinux, not the whole directory. The systemd unit gained the hardening that does not get in the daemon's way.
  Release tarballs are built only with GNU tar (they are reproducible), and `SHA256SUMS` lists only the tarballs built in that run.
- `bn image pull` is bounded: an image over 64 GiB is refused (and not kept on disk), and a download that receives no data for
  two minutes is given up and resumed, instead of waiting for ever. The checksum file has a time limit as well.
- New `isolated: true` for a nat network: its guests reach only DHCP, DNS and ping on the host, and no other baryon network, whatever
  a rule of the host's firewall accepts. Off by default.
- The DNS server of a nat network answers only addresses of that network (a packet routed to the bridge address no longer gets an
  open resolver), allows at most 16 lookups in flight per guest and 64 in all (more are answered SERVFAIL instead of piling up), and
  the DHCP and DNS servers log at most 20 lines per 10 seconds, with a count of what was held back, so one guest cannot fill the journal.
- Release pipeline: a release is made only from a `v*` tag whose commit is on main, each file has a signed provenance attestation, and
  each uploaded file is downloaded again and compared with what was built. Dependency exceptions are for one version and may run at most 180 days; a
  module whose origin is not on GitHub (the `golang.org/x/` modules apart) fails the dependency check unless excepted.
- A landing page and the documentation as a site (`site/`, Astro and Starlight on the baryon design system), published to GitHub
  Pages by `.github/workflows/pages.yml`. `mise run site` builds it.
- Containers: Start, Stop, Delete and Update of one instance no longer run at the same time (a Delete racing a Start could leave a
  container running for a deleted instance); a stop the engine refuses no longer closes the container's published ports or marks
  its later exit as asked for; and an engine that went away and came back no longer gets a second event follower, which published
  every event twice.
- `bn logs` on a terminal drops what a guest could use against it: the sequences that set the title, write the clipboard, make the
  terminal answer, move the cursor or reset it (colours stay); in a pipe the output is untouched. An image reference that would
  change the engine request (`..`, a query, an escape) is refused. Empty stdin frames from the host are no longer queued without
  bound, and a fast console no longer costs a copy of its history for every chunk.
- `bn set` on a running VM that fails half-way (CPUs hot-added, then the memory step fails) records what did take effect, and says
  so in the error, instead of leaving the record behind the guest.
- `bn clipboard send|get NAME` moves text between the host's Wayland clipboard and a desktop guest's, through the agent and
  wl-clipboard on both sides. Nothing moves unless asked; text only, up to 1 MiB.
- **Removed:** the graphical console (VNC, `bn console --vnc|--web`, `launch --vnc`, `vnc: true`) and the vendored noVNC client. Replaced by a window of QEMU's own:
  `launch --window` (`display: window`), whose QEMU runs as the user who made the VM, not as root.
- **Removed:** Docker support. Podman is the only container engine: the default `container_engines` no longer lists Docker's socket, the
  firewall no longer has a Docker backend (the `DOCKER-USER` rules), and the docs say Podman. The engine client still speaks the
  Docker-compatible API, which is how Podman is reached.
- Containers are Podman's, by name and by design: the package `engine` is now `podman` (`podman.Connect`, `podmantest`), the
  `container_engines` list of sockets is one `podman.socket` (empty: the system socket for root, the user's own for anybody else, so
  rootless Podman is found), a socket that does not call itself Podman is refused (Docker says so by name), the network a container
  gets from Podman itself is `network: podman` (it was `engine`), and the doctor and the messages say Podman.
- The Podman client speaks Podman's own (libpod) API and nothing else, and needs **Podman 6.2 or later** (it says so, with the version it
  found, when it is older, and says Docker is not supported when it is Docker). A container is made from Podman's SpecGenerator, a
  pull asks only for what is missing, a command in a container is signalled with Podman's exec kill (which works for a user that is not
  the daemon's, as in rootless Podman), the exit of a container is Podman's `died` event, and a real Podman 6.2 runs the tests in CI.
