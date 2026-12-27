# Install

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

`mise run package` builds the same tarballs into `dist/` (`VERSION=1.2.3 mise run package`).

On an **immutable OS** (read-only `/usr`: Fedora Atomic/CoreOS, Flatcar, MicroOS ...) the script puts the binary in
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

## As yourself, without root (in development)

A `bunk` that is not run as root keeps everything in the user's own directories, and its daemon is the user's alone:

```sh
bunk daemon &                 # socket $XDG_RUNTIME_DIR/bunk/bunk.sock (mode 0600), storage ~/.local/share/bunk
bunk launch vm1 --image debian-13 --agent --network user
bunk exec --wait 5m vm1 uname -a
```

The configuration is `~/.config/bunk/config.yaml` (the system file is not read), the container engine is your own rootless Podman
(6.2 or later), and guests run as you, which needs access to `/dev/kvm` (the `kvm` group) and, for `--agent`, to
`/dev/vhost-vsock`. **Bunk networks need the network helper**, a small process that runs as root (`docs/user-mode.md`): without it, use
`--network user`. Somebody who is in the `bunk` group of a system daemon and has no daemon of their own talks to the system one, as before.

The helper makes the networks the administrator lists, for the users the administrator names, and nothing else. Until the packaging
starts it from systemd, run it by hand:

```sh
sudo install -d /etc/bunk && sudo tee /etc/bunk/networks.yaml <<'EOF'
networks:
  default:
    mode: nat
    bridge: bunk0
    subnet: 10.88.0.0/24
    users: [alice]            # names, uids, or @group; one user at a time holds a network, so no segment is shared
EOF
sudo bunk netd &              # listens on /run/bunk/netd.sock; the file and /etc/bunk must be root's and not writable by others
bunk daemon &                 # asks it for the networks it may use; ~/.config/bunk/config.yaml may name a domain and dns for them
bunk launch web1 --image debian-13 --agent    # on the network "default"
```

