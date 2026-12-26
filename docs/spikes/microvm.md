# Spike: QEMU `microvm` with stock cloud images

Date: 2026-12-09. Question: can the golden qcow2 images from the default config also be
used as microVMs under QEMU's `microvm` machine type, or do microVMs need their own image
type?

## Short answer

Yes for Debian 13: the stock `genericcloud` image booted to a `login:` prompt as a microVM,
using **the kernel and initrd that live inside the image** and a **qcow2 overlay** on the
golden image as its disk. No custom kernel or initrd was needed.

## Environment and limits

- This box has no `/dev/kvm`, no root and no `/dev/vhost-vsock`. QEMU 11.1.4 (Wolfi
  packages, unpacked into a private directory) ran with **TCG software emulation**.
- So: functional results are meaningful, **timings are not** (a full Debian boot to the
  login prompt took roughly 4 minutes of emulation here), and **vsock could not be tested
  end to end**.

## Findings

1. **Kernel config (Debian 13 cloud kernels 6.12.117 and 6.12.121):**
   `CONFIG_VIRTIO_MMIO=m`, `CONFIG_VIRTIO_BLK=m`, `CONFIG_VIRTIO_NET=m`,
   `CONFIG_VIRTIO_VSOCKETS=m`, `CONFIG_VIRTIO_MMIO_CMDLINE_DEVICES` **not set**,
   `CONFIG_ACPI=y`, `CONFIG_EXT4_FS=y`, serial 8250 console built in.
   Consequences: the virtio drivers are modules, so an initrd must load them, and devices
   must be discovered through **ACPI** (QEMU `microvm` default), not through kernel command
   line parameters.
2. **Minimal test (own kernel + hand-built initramfs):** the Debian cloud kernel booted
   under `-M microvm`, found both virtio-mmio devices via ACPI, loaded `virtio_blk` and
   `virtio_net` from the initrd, mounted an ext4 disk and saw `eth0`. The vsock guest modules
   (`vsock`, `vmw_vsock_virtio_transport_common`, `vmw_vsock_virtio_transport`) load without
   error. The `PCI: Fatal: No config space access function found` kernel message is expected
   (no PCI bus).
3. **Real golden image:** `debian-13-genericcloud-amd64.qcow2` (checksum verified against
   `SHA512SUMS`). `/boot/vmlinuz-6.12.121+deb13-cloud-amd64` and the image's stock
   `initrd.img-...` were extracted offline from the root partition (no mount, no root; GPT
   parsed, ext4 read with 7-Zip). Booted with:

   ```
   qemu-system-x86_64 -M microvm -accel tcg -cpu max -smp 4 -m 1024 -nodefaults -nographic \
     -kernel vmlinuz-6.12.121+deb13-cloud-amd64 -initrd initrd.img-6.12.121+deb13-cloud-amd64 \
     -append "console=ttyS0 root=/dev/vda1 rootwait ro" \
     -drive id=d0,file=overlay.qcow2,format=qcow2,if=none -device virtio-blk-device,drive=d0 \
     -netdev user,id=n0 -device virtio-net-device,netdev=n0
   ```

   Result: `virtio_blk virtio0: [vda] ... 3.00 GiB`, systemd reached `multi-user.target`
   and `localhost login:`. `overlay.qcow2` was created with
   `qemu-img create -f qcow2 -b <golden> -F qcow2`, so linked clones work for microVMs too.
4. **Firmware:** with `-kernel` the default `bios-microvm.bin` (SeaBIOS) is used. No UEFI
   and no OVMF needed for microVMs.
5. **Distro kernel vs. image kernel:** the initrd and modules inside the image match the
   image's own kernel, so kernel and initrd must come from the same image (not a separately
   downloaded kernel package).

## Reproduced through bunk's own code (2026-12-09)

`internal/qemu` `TestBootMicroVM` (build tag `integration`) repeats the boot above using only
bunk packages: `disk.CloneLinked` creates the overlay, `qemu.Spec.Args` builds the command
line, `qmp` drives the monitor. Under TCG it reaches `login:` on the serial socket after
about 60 seconds (the earlier "4 minutes" was a test timeout, not boot time), then
`system_powerdown` makes the guest shut down, QEMU exits 0, and the QMP client delivers
`SHUTDOWN guest=true reason=guest-shutdown` although the socket closes right after it.

## Not verified

- Boot time under KVM, and the memory footprint (the main reason for microVMs). TCG numbers
  are not representative.
- Whether the guest NIC came up and DHCP worked, and whether cloud-init ran: the serial log
  reached the login prompt with `systemd-networkd` started but does not show either.
- vsock end to end (needs `vhost_vsock` on the host).
- AlmaLinux 9/10 (RPM kernel and dracut initrd; not looked at yet).
- Windows and graphical guests: out of scope for microVMs by design.

## Consequences for the design

- **No separate microVM image type is needed for v1.** A microVM is "the same golden image,
  booted with `-M microvm` and direct kernel boot".
- The daemon has to obtain the kernel and initrd. Options: (a) extract them from the image
  at import time (`bunk image pull` reads `/boot` once and stores `kernel` and `initrd`
  beside `disk.qcow2` in the image directory; ext4 reading in Go or via an external tool,
  to be chosen and screened), (b) use `qemu-img`/`nbd` tooling (needs root), or (c) let
  image sources optionally list kernel and initrd URLs. (a) is preferred; the image import
  step already exists.
- `image.yaml` gains optional `kernel` and `initrd` fields; `bunk launch --microvm` fails
  clearly if they are missing.
- After a guest kernel update, the stored kernel/initrd go stale. Re-extract after
  `bunk image pull`; for long-lived microVMs a refresh hook (or an agent report of the
  installed kernel) is a later question.
- The command line (`root=`) is derived from the image (root partition number), with a
  per-image override in `image.yaml`.
