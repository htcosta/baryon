<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/baryon-logo-dark.svg">
    <img src="docs/assets/baryon-logo.svg" alt="baryon" height="48">
  </picture>
</p>

<p align="center"><strong>VMs, microVMs and containers on one host.</strong><br>
One Go binary, a declarative YAML format and a daemon that keeps everything running.</p>

> [!WARNING]
> **baryon is still in development and is not ready for use.** Commands, the configuration and the manifest format change without
> notice, there are bugs, and parts of it have never run on a real host (see [docs/host-testing.md](docs/host-testing.md)). The
> daemon manages disks and networks, in part as root. Do not use it for anything you cannot afford to lose.

---

baryon manages virtual machines, microVMs and containers on a single Linux host from one program, with a
simple command line and declarative YAML resources on top. It drives QEMU
directly through QMP (no libvirt), runs the networks, DHCP and DNS itself, and talks to Podman for containers.
The daemon, the CLI and the guest agent are the same binary.

## Highlights

- **One tool for every workload.** Full VMs (UEFI, Secure Boot, TPM 2.0), microVMs on QEMU's `microvm` machine, and
  containers, all launched, listed, stopped and deleted the same way.
- **Declarative.** `bn apply -f vms.yaml` makes the host match the file; `bn export` writes the other way.
- **Batteries included.** Image download with checksum verification, cloud-init, NAT networks with DHCP and DNS by name,
  published ports, snapshots (with memory), live memory, disk and NIC changes, a serial console and copy and paste to a desktop guest.
- **Run commands in the guest.** `bn exec` over vsock with the guest agent, for VMs and containers alike.
- **Made to be read.** The terminal output follows one contract ([docs/cli-design.md](docs/cli-design.md)): colour and glyphs
  for people, plain text for scripts and pipes.
- **Supply chain.** Every Go dependency passes a health and vulnerability gate (`mise run security`) before it is compiled in.
  A release is signed, with build provenance and an SBOM for each tarball ([how to verify](docs/install.md#verifying-a-release)).

## Quick start

```sh
mise run build                                   # bin/bn
sudo packaging/install.sh --add-user $USER       # binary, baryon group, config, systemd unit
bn doctor                                      # what this host is missing, with the fix for each

bn image pull debian-13
bn launch web1 --image debian-13 --cpus 2 --memory 2GiB --disk 20GiB
bn ssh web1
bn list
```

Or take a release tarball (a static binary, the installer and the unit) from the [releases page](https://github.com/htcosta/baryon/releases). See [docs/install.md](docs/install.md) for releases, immutable operating systems and uninstalling.

## Requirements

**[quarkos](https://github.com/htcosta/quarkos) is the only supported host.** Other Linux distributions may work, but they are
not tested, and their firewalls are not opened for the guests. baryon needs `qemu-system-x86_64` and `qemu-img`. `/dev/kvm` makes guests fast (without it they run under TCG, slowly). UEFI VMs need
OVMF, containers need Podman, and networking needs root (or the right capabilities). `bn doctor` checks all
of it. The full list is in [docs/host-testing.md](docs/host-testing.md).

## Documentation

| | |
|---|---|
| [Install](docs/install.md) | releases, the install script, immutable operating systems |
| [Using baryon](docs/usage.md) | every command with examples: networks, manifests, cloud-init, console, exec, containers |
| [The command line](docs/cli-design.md) | what baryon prints and why: colours, glyphs, errors, exit statuses |
| [Design](docs/design.md) and [requirements](docs/requirements.md) | the decisions behind it |
| [Dependencies](docs/dependencies.md) | what is compiled in and the policy that lets it in |
| [Testing on a real host](docs/host-testing.md) | what has been verified and what still needs a host with KVM |
| [Brand](docs/brand.md) | the logo, its colours and type |

## Status

Early development, **not ready for use**. VMs and microVMs on one host work and are tested against real QEMU. Parts that need root, KVM or a real
Podman (the host network layer, vsock `exec`, Podman) have had little real-host testing so far:
[docs/host-testing.md](docs/host-testing.md) lists what is verified.

## Security

On a workstation each user runs their own daemon, and root runs only `bn netd`, which makes the networks the administrator
lists for the users they name ([docs/user-mode.md](docs/user-mode.md)). On a shared server one daemon runs as root and listens
on a unix socket: **members of the `baryon` group are then as powerful as root** on that host (they can attach host paths as
disks, mount them into containers and publish ports), the same trust model as the `docker` group. Guests and other local users
are untrusted. See [SECURITY.md](SECURITY.md) to report a vulnerability.

## Contributing

Pull requests are welcome. [CONTRIBUTING.md](CONTRIBUTING.md) has the setup, the checks and the conventions.

## Licence

Apache License 2.0, see [LICENSE](LICENSE). The third-party code and notices that ship in the binary are listed in
[THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES).
