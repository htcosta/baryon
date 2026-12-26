# Testing bunk on a real host

Everything that could be checked without root, KVM or a container engine has been (see the "Verified / Not verified"
paragraph of each section of `design.md`). This is what is left, in the order that finds problems cheapest. Each step
says what a good result looks like. When something differs, the useful things to send back are the step number, the
command, its output, and the daemon's log (`journalctl -u bunk` or the stderr of `bunk daemon`).

## 0. What the host needs

| For | Need |
|---|---|
| everything | Linux x86-64, Go via `mise install`, `qemu-system-x86_64` and `qemu-img` |
| speed | `/dev/kvm` readable by the daemon's user (otherwise guests run under TCG, slowly) |
| UEFI VMs | OVMF (`edk2-ovmf` / `ovmf` package; bunk finds it next to QEMU or in the usual places) |
| networks, tap, nftables | root (or `CAP_NET_ADMIN` + `CAP_SYS_ADMIN`), `/dev/net/tun`, kernel `nf_tables` |
| `bunk exec` in VMs | `sudo modprobe vhost_vsock`, `/dev/vhost-vsock` openable by the daemon |
| containers | rootful Podman (`systemctl enable --now podman.socket`) or Docker; the daemon's user must reach the socket |
| web console | a browser on the host, or an ssh tunnel to it |

```sh
mise install
mise run build              # bin/bunk
mise run check              # fmt, vet, unit tests, build: should pass anywhere
sudo bin/bunk doctor        # what this host has and lacks, with the command that fixes each
sudo packaging/install.sh   # optional: the systemd service (otherwise run the daemon by hand as below); on an immutable OS it picks /opt/bunk/bin by itself, or pass --bindir
```

**Firewalls.** firewalld (AlmaLinux, Rocky, Fedora), ufw (Ubuntu) and Docker's forwarding rules drop what guests on a
bunk network need (DHCP and DNS to the host, forwarding out). With `firewall: auto` (the default) the daemon asks
whichever of them is active to trust the bunk bridge: firewalld gets it in the `trusted` zone at runtime and again after
a reload, ufw gets `allow in on` and `route allow in on` rules commented "bunk", Docker gets rules in `DOCKER-USER`. This
has only been tested against fake command runners: if guests get no address, check
`firewall-cmd --get-zone-of-interface=bunk0`, `ufw status`, `iptables -S DOCKER-USER`, and
`tcpdump -ni bunk0 port 67` (requests and no replies is the symptom). `bunk doctor` lists what is active. SELinux: the
volumes example below uses `:Z` for that reason.

**Isolated networks.** `networks.NAME.isolated: true` (nat networks only) adds drop rules to bunk's own nftables table, so no
firewall that trusts the bridge can undo them: from the guests the host accepts only replies to what it started, DHCP, DNS
and ping, and nothing passes between the bridge and any other bunk bridge. Not tested against a real kernel except by
`TestSysHostIsolation` (below), which only reads the rules back. On a real host, with two networks `a` (isolated) and `b`:
a guest of `a` must get its address and resolve names, reach the internet, **not** reach `ssh` or any port on the host (also
on the host's other addresses), not reach a guest of `b`, and not be reached from `b`; two guests of `a` still see each
other; `nft list table ip bunk` shows the `input` and `forward` chains, and they are gone again with `isolated` removed
and the daemon restarted. IPv6 is not covered: the table is IPv4 only.

Run the daemon as root in one terminal, with a throwaway config and storage so nothing of yours is touched:

```sh
export B=$PWD/bin/bunk
sudo $B --storage /var/lib/bunk-test daemon        # leave it running; the CLI below runs as the same user or via the group
$B version
```

## 1. The privileged tests (VM network layer and container links)

```sh
mise run test-privileged     # or: sudo -E env "PATH=$PATH" go test -tags privileged -count=1 -v -run TestSysHost ./internal/network
```

Good: `TestSysHostBridgeAndTap`, `TestSysHostNAT` and `TestSysHostContainerLink` all pass (none skip). The first two are the
bridge/tap/NAT code that has never run on a kernel; the third is the veth-into-a-namespace code for containers.

## 2. Real QEMU through the Manager

```sh
export BUNK_QEMU=$(command -v qemu-system-x86_64) BUNK_QEMU_IMG=$(command -v qemu-img)
export BUNK_QEMU_DATADIR=/usr/share/qemu          # where edk2-x86_64-code.fd lives, if OVMF is bundled with QEMU
$B image pull debian-13                            # also takes the kernel out of the image
export BUNK_GOLDEN=$(ls /var/lib/bunk-test/images/debian-13/*/disk.qcow2)
go test -tags integration -timeout 30m -count=1 -v ./internal/vm ./internal/image ./internal/qemu
```

Good: every `TestReal*` passes (with KVM they take seconds to a minute instead of minutes). Some need `BUNK_KERNEL`,
`BUNK_INITRD` and `BUNK_ISO` (an Alpine or Debian installer ISO); the ones without them skip and say so.

## 3. VMs on a bunk network (needs root)

```sh
$B launch web1 --image debian-13 --ssh-key ~/.ssh/id_ed25519.pub     # network "default" (bunk0, 10.88.0.0/24)
$B launch web2 --image debian-13 --ssh-key ~/.ssh/id_ed25519.pub
$B list                                                              # both running, with 10.88.0.x addresses
```

Good: `ip -br addr show bunk0` has 10.88.0.1; each VM gets its address by DHCP within a minute; `ssh debian@10.88.0.2`
works; from web1, `ping web2` and `ping web2.bunk.internal` resolve; `ping 1.1.1.1` works (NAT); `sudo nft list table ip bunk`
shows a masquerade rule. `$B stop web1` removes its tap (`ip link`).

## 4. Agent and exec over vsock

```sh
sudo modprobe vhost_vsock
$B launch web3 --image debian-13 --agent --ssh-key ~/.ssh/id_ed25519.pub
$B exec --wait 3m web3 uname -a           # first boot installs the agent through cloud-init
$B exec web3                              # a login shell on a terminal; try vim, resize the window, ^C
$B exec --user nobody web3 id             # a different user: this is the credential switch that was only tested as the agent's own user
echo hello | $B exec web3 cat
```

Good: output and exit statuses are right (`$B exec web3 sh -c 'exit 3'; echo $?` prints 3), `id` shows uid=65534.

## 5. Surviving the daemon

```sh
$B launch keep1 --image debian-13 --network default
sudo kill -KILL $(pidof bunk | cut -d' ' -f1)        # the daemon only; or: pkill -KILL -f 'bunk.*daemon' by hand
sudo $B --storage /var/lib/bunk-test daemon &
$B list                                              # keep1 still running, same pid; `$B stop keep1` works
```

Then set `daemon.keep_instances: true` in the config, `kill -TERM` the daemon, check the guest still pings, start it
again and confirm `$B list` still shows it. Under systemd this needs `KillMode=process`.

## 6. Published ports

```sh
$B launch web4 --image debian-13 -p 8022:22 --ssh-key ~/.ssh/id_ed25519.pub                      # user network: QEMU forwards
ssh -p 8022 debian@127.0.0.1
$B launch web5 --image debian-13 --network default -p 0.0.0.0:8023:22 --ssh-key ~/.ssh/id_ed25519.pub   # bunk network: daemon relays
ssh -p 8023 debian@<this host's address>
```

## 7. Containers (needs Podman or Docker)

```sh
$B launch c1 --container --image docker.io/library/nginx:1.27 -p 8080:80 -v /tmp/site:/usr/share/nginx/html:ro,Z
curl http://127.0.0.1:8080/                              # engine network, engine port publishing, bind mount
$B exec c1 nginx -v ; $B logs c1 ; $B exec --user nginx c1 id

$B launch c2 --container --image docker.io/library/nginx:1.27 --network default -p 8081:80
$B list                                                  # c2 has a 10.88.0.x address
curl http://127.0.0.1:8081/                              # relayed by the daemon
```

From a VM on `default`: `curl http://c2.bunk.internal/` and `ping c2`. From inside the container:
`$B exec c2 cat /etc/resolv.conf` shows `nameserver 10.88.0.1`. This is the part that has never run: if the container
starts but has no network, look for `ip netns` / `nsenter -t <pid> -n ip a` and the daemon log first.

Restart the daemon with c2 running (`kill` it, start it again): the log should say it reconnected c2, and `curl` on 8081
works again.

## 8. Console, ISO installs, UEFI

```sh
$B console web1                    # serial; ^] to leave
$B launch inst1 --iso ./debian-netinst.iso --disk 20GiB --firmware uefi
$B console inst1                   # a text installer on the serial console; at the first reboot the ISO is ejected and the installed disk boots
$B iso attach inst1 ./other.iso ; $B iso eject inst1
```

## 9. Hot-plug, snapshots, Secure Boot, TPM

```sh
$B launch hw1 --image debian-13 --ssh-key ~/.ssh/id_ed25519.pub
$B set hw1 --memory 4GiB --disk 40GiB        # live: `free -m` and `lsblk` in the guest change at once
$B disk add hw1 data --size 10GiB            # /dev/disk/by-id/virtio-data appears; then: bunk disk rm hw1 data (unmount it first)
$B nic add hw1 --network default             # a new interface appears in the guest
$B set hw1 --cpus 4                          # says "the rest applies at the next start": CPUs are not hot-added by default
$B snapshot create hw1 s1                    # of a running guest: memory included; change something, then
$B snapshot restore hw1 s1                   # the guest is back where it was
$B launch sb1 --image debian-13 --secure-boot --tpm   # in the guest: mokutil --sb-state, ls /dev/tpm0
$B top                                       # live use of everything
```

Good: each change is visible from inside the guest, and `snapshot restore` takes the guest back to the moment of the snapshot
(a counter or an open file shows it). If `--secure-boot` is refused, `bunk doctor` says which file is missing.

## 10. A window, and the clipboard (as your own user, in a Wayland desktop such as sway)

```sh
$B launch win1 --image debian-13 --window --agent --ssh-key ~/.ssh/id_ed25519.pub   # a VM with a window; not with sudo
ps -o user,pid,cmd -C qemu-system-x86_64                      # the QEMU of win1 runs as YOU, not as root
ls -ln /var/lib/bunk/instances/win1 /run/bunk/instances/win1  # its files and sockets are yours (uid and gid)
ip -d link show | grep -A1 'tap'                              # and its tap: "tun ... user YOU"
$B stop win1 ; $B start win1                                  # the window opens in your session; closing it does not stop the VM
$B launch win2 --image debian-13 --window --linked            # refused: a window VM must be a full clone
sudo $B launch win3 --image debian-13 --window                # refused: run it as yourself
```

Without a desktop session (a text login, or ssh without a graphical session) `bunk start win1` must fail saying no Wayland
socket was found, and start nothing. The clipboard needs a guest that runs a Wayland desktop and has `wl-clipboard`:

```sh
echo hello | wl-copy ; $B clipboard send win1                 # then paste in the guest
$B clipboard get win1 --stdout                                # what the guest copied, to look at it
$B clipboard get win1                                         # and now it is on your clipboard
```

Look for: the window and its pointer (does the mouse line up without a grab?), the keyboard, the size of the picture when the window
is resized, and whether `kvm`, `vhost-vsock` (the agent) and the tap work for a QEMU that is not root. Windows guests with a TPM:
`--tpm --secure-boot` together with `--window`.

## 11. What to send back

For each step: worked / did not, and for failures the output and the daemon log. A failure in step 1 or 7 is the most
likely and the most useful: those are the code that could only be written, not run.
