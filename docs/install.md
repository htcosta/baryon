# Install

There are two ways to run bunk, and a host has one of them:

- **The system daemon**, for a server: one daemon that is root's, used by the members of the `bunk` group.
- **[User mode](#user-mode-as-yourself-without-root)**, for a workstation: everybody runs their own daemon, and root runs only a
  small network helper.

The system daemon:

```sh
mise run build                              # bin/bunk
sudo packaging/install.sh --add-user $USER  # binary, bunk group, /etc/bunk/config.yaml, systemd unit, start
bunk doctor                                 # what this host is missing
```

Or from a release, with nothing to build: each tag `vX.Y.Z` publishes `bunk-X.Y.Z-linux-amd64.tar.gz` and `-arm64` (the static
binary, the install script and unit, the docs) with a `SHA256SUMS` file, on the repository's *Releases* page. Each file also has
a signed provenance attestation (which workflow built it, from which commit).

```sh
sha256sum -c --ignore-missing SHA256SUMS
gh attestation verify bunk-*-linux-amd64.tar.gz --repo htcosta/bunk   # optional: the file was built by this repository's release workflow
tar -xzf bunk-*-linux-amd64.tar.gz && cd bunk-*/ && sudo ./install.sh --add-user $USER
```

`mise run package` builds the same tarballs into `dist/` (`VERSION=1.2.3 mise run package`). Before there is a release, the
`usermode` workflow of the repository builds the tarball of each change and keeps it as the artifact `bunk-package` of the run
(*Actions*, the run, *Artifacts*; or `gh run download RUN -n bunk-package`).

On an **immutable OS** (read-only `/usr`: Fedora Atomic/CoreOS, bootc images, Flatcar, MicroOS ...) the script puts the binary in
`/opt/bunk/bin` (or `/var/lib/bunk/bin`) when `/usr/local/bin` cannot be written, and writes `/etc/profile.d/bunk.sh` so
`bunk` is on the PATH at the next login; `--bindir DIR` chooses the place, which must allow running programs (not `noexec`).
Only `/etc`, `/var` and that directory are written. An upgrade stays where the first install went. On NixOS, where `/etc` is
generated, install the unit through the system configuration instead.

`packaging/install.sh` is safe to run again to upgrade (it never overwrites your configuration) and has `--uninstall`
(and `--purge` to delete configuration, instances and images too). The unit sets `KillMode=process` and
`RuntimeDirectoryPreserve=yes` so that a crashed or restarted daemon does not take its guests down with it (the next one
takes them over); a normal `systemctl stop bunk` still shuts them down unless `daemon.keep_instances` is set.
Old image versions pile up: `bunk image prune` (keeps the newest of each and anything a linked clone is based on) and
`bunk image rm NAME[@TAG]` clean them out.

## User mode: as yourself, without root

Your own daemon keeps everything in your own directories and runs your guests as you. Root runs `bunk netd`, which makes the
networks the administrator lists, for the users they name, and nothing else (`docs/user-mode.md`). From the unpacked tarball
(or `packaging/install.sh` in a clone, after `mise run build`):

```sh
sudo ./install.sh --user-mode --add-user $USER
```

That installs the binary, the helper (`bunk-netd.socket`: it starts when a daemon first asks), the user units for everybody,
`/etc/bunk/networks.yaml` if there is none (the network `default` on `bunk0`, for the group `wheel` and the `--add-user` user),
and for `/dev/vhost-vsock` a udev rule and a `modules-load.d` entry. Then, **not as root**, in your own session:

```sh
systemctl --user daemon-reload
systemctl --user start bunk.socket          # later logins start it by themselves
systemctl --user enable --now podman.socket # containers (Podman 6.2 or later)
loginctl enable-linger                      # only if guests should run while you are logged out
bunk doctor                                 # the helper, what it lets you use, KVM, vsock, Podman, lingering
bunk launch vm1 --image debian-13 --agent
bunk exec --wait 5m vm1 uname -a
```

- Guests need access to `/dev/kvm`; if `bunk doctor` says you cannot open it, join the `kvm` group (`--add-user` does) and log
  in again.
- A locked screen changes nothing. Logging out stops your daemon and its guests unless you enabled lingering.
- Your configuration is `~/.config/bunk/config.yaml` (the system file is not read).
- `systemctl --user enable bunk.service` if instances with autostart should start without a first `bunk` command.
- To let somebody else use a network, add them to `users` in `/etc/bunk/networks.yaml` (one user holds a network at a time, so
  give each their own), then `sudo systemctl try-restart bunk-netd`; they run `systemctl --user try-restart bunk`, because a
  daemon asks for its networks when it starts.
- If the helper does not start (a mistake in the policy): `journalctl -u bunk-netd`, fix it, then
  `sudo systemctl reset-failed bunk-netd.service bunk-netd.socket; sudo systemctl restart bunk-netd.socket`.
- **Upgrade:** run `install.sh` from the new tarball again (it remembers user mode), then `systemctl --user daemon-reload` and
  `systemctl --user try-restart bunk`.
- **Remove:** `sudo ./install.sh --uninstall` (`--purge` also removes `/etc/bunk`). Your images and instances in
  `~/.local/share/bunk` stay; the bridges stay until the next boot.
- A host with a forward policy of DROP that is neither firewalld's nor ufw's (Docker sets one) needs the bridge allowed by hand:
  `iptables -I FORWARD -i bunk0 -j ACCEPT` and `-o bunk0`.

