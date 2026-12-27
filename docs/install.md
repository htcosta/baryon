# Install

baryon supports [quarkos](https://github.com/htcosta/quarkos) hosts, and only those.

There are two ways to run baryon, and a host has one of them:

- **The system daemon**, for a server: one daemon that is root's, used by the members of the `baryon` group.
- **[User mode](#user-mode-as-yourself-without-root)**, for a workstation: everybody runs their own daemon, and root runs only a
  small network helper.

The system daemon:

```sh
mise run build                              # bin/bn
sudo packaging/install.sh --add-user $USER  # binary, baryon group, /etc/baryon/config.yaml, systemd unit, start
bn doctor                                 # what this host is missing
```

Or from a release, with nothing to build: each tag `vX.Y.Z` publishes `baryon-X.Y.Z-linux-amd64.tar.gz` and `-arm64` (the static
binary, the install script and unit, the docs), on the repository's *Releases* page. Download the tarball, `SHA256SUMS` and, to
verify more than the checksum, the files named below, into one directory.

```sh
sha256sum -c --ignore-missing SHA256SUMS
tar -xzf baryon-*-linux-amd64.tar.gz && cd baryon-*/ && sudo ./install.sh --add-user $USER
```

### Verifying a release

A release is signed without a key: the certificate names the release workflow of this repository at the tag, and the signature is
recorded in the public Sigstore log. Set `V` to the version you downloaded.

**The signature** over `SHA256SUMS`, which lists every tarball and SBOM (needs [cosign](https://docs.sigstore.dev/) 3):

```sh
V=1.2.3
cosign verify-blob --bundle SHA256SUMS.sigstore.json \
  --certificate-identity https://github.com/htcosta/baryon/.github/workflows/release.yml@refs/tags/v$V \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com SHA256SUMS
sha256sum -c --ignore-missing SHA256SUMS
```

**Provenance** (which workflow built the file, from which commit), with the [GitHub CLI](https://cli.github.com/):

```sh
gh attestation verify baryon-$V-linux-amd64.tar.gz --repo htcosta/baryon --bundle baryon-$V.provenance.sigstore.json
```

**The SBOM** (`baryon-$V-linux-amd64.cdx.json`, CycloneDX: every Go module in the binary and the Go version), and that it is
the one made for this tarball:

```sh
gh attestation verify baryon-$V-linux-amd64.tar.gz --repo htcosta/baryon \
  --bundle baryon-$V-linux-amd64.sbom.sigstore.json --predicate-type https://cyclonedx.org/bom
```

Without `--bundle`, `gh` asks GitHub for the attestation instead of reading the published file. For arm64, replace `amd64`.

`mise run package` builds the same tarballs into `dist/` (`VERSION=1.2.3 mise run package`). Before there is a release, the
`usermode` workflow of the repository builds the tarball of each change and keeps it as the artifact `baryon-package` of the run
(*Actions*, the run, *Artifacts*; or `gh run download RUN -n baryon-package`).

On an **immutable OS** (read-only `/usr`: Fedora Atomic/CoreOS, bootc images, Flatcar, MicroOS ...) the script puts the binary in
`/opt/baryon/bin` (or `/var/lib/baryon/bin`) when `/usr/local/bin` cannot be written, and writes `/etc/profile.d/baryon.sh` so
`bn` is on the PATH at the next login; `--bindir DIR` chooses the place, which must allow running programs (not `noexec`).
Only `/etc`, `/var` and that directory are written. An upgrade stays where the first install went.

`packaging/install.sh` is safe to run again to upgrade (it never overwrites your configuration) and has `--uninstall`
(and `--purge` to delete configuration, instances and images too). The unit sets `KillMode=process` and
`RuntimeDirectoryPreserve=yes` so that a crashed or restarted daemon does not take its guests down with it (the next one
takes them over); a normal `systemctl stop baryon` still shuts them down unless `daemon.keep_instances` is set.
Old image versions pile up: `bn image prune` (keeps the newest of each and anything a linked clone is based on) and
`bn image rm NAME[@TAG]` clean them out.

## User mode: as yourself, without root

Your own daemon keeps everything in your own directories and runs your guests as you. Root runs `bn netd`, which makes the
networks the administrator lists, for the users they name, and nothing else (`docs/user-mode.md`). From the unpacked tarball
(or `packaging/install.sh` in a clone, after `mise run build`):

```sh
sudo ./install.sh --user-mode --add-user $USER
```

That installs the binary, the helper (`baryon-netd.socket`: it starts when a daemon first asks), the user units for everybody,
`/etc/baryon/networks.yaml` if there is none (the network `default` on `baryon0`, for the group `wheel` and the `--add-user` user),
and for `/dev/vhost-vsock` a udev rule and a `modules-load.d` entry. Then, **not as root**, in your own session:

```sh
systemctl --user daemon-reload
systemctl --user start baryon.socket          # later logins start it by themselves
systemctl --user enable --now podman.socket # containers (Podman 6.2 or later)
loginctl enable-linger                      # only if guests should run while you are logged out
bn doctor                                 # the helper, what it lets you use, KVM, vsock, Podman, lingering
bn launch vm1 --image debian-13 --agent
bn exec --wait 5m vm1 uname -a
```

- Guests need access to `/dev/kvm`; if `bn doctor` says you cannot open it, join the `kvm` group (`--add-user` does) and log
  in again.
- A locked screen changes nothing. Logging out stops your daemon and its guests unless you enabled lingering.
- Your configuration is `~/.config/baryon/config.yaml` (the system file is not read).
- `systemctl --user enable baryon.service` if instances with autostart should start without a first `bn` command.
- To let somebody else use a network, add them to `users` in `/etc/baryon/networks.yaml` (one user holds a network at a time, so
  give each their own), then `sudo systemctl try-restart baryon-netd`; they run `systemctl --user try-restart baryon`, because a
  daemon asks for its networks when it starts.
- If the helper does not start (a mistake in the policy): `journalctl -u baryon-netd`, fix it, then
  `sudo systemctl reset-failed baryon-netd.service baryon-netd.socket; sudo systemctl restart baryon-netd.socket`.
- **Upgrade:** run `install.sh` from the new tarball again (it remembers user mode), then `systemctl --user daemon-reload` and
  `systemctl --user try-restart baryon`.
- **Remove:** `sudo ./install.sh --uninstall` (`--purge` also removes `/etc/baryon`). Your images and instances in
  `~/.local/share/baryon` stay; the bridges stay until the next boot.

## Container images

quarkos refuses every container image it has no rule for (`/etc/containers/policy.json` rejects by default), so
`bn launch --container` fails with `... is rejected by policy` until you allow where your images come from. Add the registry, or
better only the part of it you use, under `transports.docker`, for example:

```json
"docker.io/library": [{ "type": "insecureAcceptAnything" }]
```

`insecureAcceptAnything` takes whatever that place serves; where a publisher signs its images, require the signature instead
(`sigstoreSigned`, see `man containers-policy.json`). Where the rule goes:

- **User mode:** copy `/etc/containers/policy.json` to `~/.config/containers/policy.json` and add the rule to the copy, which
  Podman then reads for you instead of the system's.
- **The system daemon:** add the rule to `/etc/containers/policy.json`. `quarkos audit` reports it.

Either way your file no longer follows the one of quarkos. An update keeps your edited file, so when quarkos changes its signing
key, take the new rules over by hand, or the machine refuses the new images.

## The firewall

quarkos drops everything that comes in unless a rule accepts it. With `firewall: auto` (the default, in the daemon's
configuration and in the helper's policy) baryon keeps one file, `/etc/nftables/user.d/baryon.nft`, which the ruleset of
quarkos reads: it lets the guests of baryon's nat networks reach **DHCP, DNS and ping** on the host, and nothing else. The
file is read again whenever the firewall is loaded. What follows from that:

- A guest cannot reach ssh or any other service of the host unless a rule of yours lets it: add one in quarkos Control
  (Firewall) or in a file of your own in `/etc/nftables/user.d/`, then `sudo systemctl reload nftables`.
- A published port of a guest on a baryon network is reachable from the host itself. Other machines need a rule that accepts
  the port, because a program of the host serves it.
- A firewall that you stopped is not started.
- `firewall: off` leaves the rules to you. `--uninstall` removes the file.

