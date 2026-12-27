// Package qemu builds QEMU command lines for baryon instances.
package qemu

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// CDROMID is the QMP/qdev id of the install-media drive, for blockdev-open-tray and blockdev-remove-medium.
const CDROMID = "cdrom0"

// Accelerators.
const (
	AccelKVM = "kvm"
	AccelTCG = "tcg" // software emulation: slow, but works without /dev/kvm
)

// NIC is one network interface of an instance.
type NIC struct {
	// ID names the QEMU network backend and device; empty makes it "net<index>". Hot-added interfaces are named by
	// their network (see NICID), which is how one is found again to be removed.
	ID  string
	MAC string // e.g. 52:54:00:12:34:56
	Tap string // host tap device, created by the daemon beforehand
	// User uses QEMU's built-in user-mode networking instead of a tap. It needs no
	// privileges and no host setup, which makes it useful for tests; instances on it
	// cannot be reached from other instances.
	User bool
	// Forwards publish guest ports on the host through QEMU's user-mode networking; only with User.
	Forwards []Forward
}

// Forward is one hostfwd rule of QEMU's user-mode networking.
type Forward struct {
	Proto     string // "tcp" or "udp"
	HostIP    string // IPv4 address; empty is every address
	HostPort  uint16
	GuestPort uint16
}

// Drive is an extra disk, plugged in at boot.
type Drive struct {
	Name     string // the guest sees it as the disk with this serial
	File     string
	Format   string // qcow2 or raw
	ReadOnly bool
}

// The ids of the QEMU objects of an extra disk: the device the guest sees, the block node behind it (what block_resize and
// the snapshot commands name) and, for a disk plugged in at boot, the -drive that makes the node. NICID is the id of
// the interface on a network.
func DevID(name string) string    { return "dsk-" + name }
func NodeID(name string) string   { return "n-" + name }
func DriveID(name string) string  { return "drv-" + name }
func NICID(network string) string { return "nic-" + network }

// SystemNode is the block node of the system disk.
const SystemNode = "n-disk0"

// Spec describes one VM or microVM. Paths must be absolute.
type Spec struct {
	Name      string
	MicroVM   bool   // QEMU's minimal "microvm" machine with direct kernel boot
	Accel     string // AccelKVM (default) or AccelTCG
	CPUs      int
	MemoryMiB int
	// Room to grow while running (VMs on the q35 machine only): CPUs up to MaxCPUs and memory, in DIMMs added
	// into MemSlots slots, up to MaxMemoryMiB, can be hot-added with QMP. Zero means no headroom.
	MaxCPUs      int
	MaxMemoryMiB int
	MemSlots     int
	HotplugPorts int // PCIe root ports left free for hot-adding disks and network interfaces

	Disk string // qcow2 system disk
	// ISO is the medium in the CD-ROM drive, if any. VMs always have the drive (QMP id CDROMID), empty
	// when there is no ISO, so media can be inserted and ejected while the guest runs.
	ISO string
	// BootCD makes the guest boot from that medium first, for the first boot of this QEMU process only:
	// an install. After the installer resets the guest it falls back to the disk.
	BootCD bool
	// SeedISO is the same cloud-init data as an ISO 9660 image labelled "cidata", for QEMU builds without
	// vvfat. Either this or SeedDir, not both.
	SeedISO string
	SeedDir string // optional cloud-init data (user-data, meta-data, ...): QEMU presents the directory as a read-only FAT volume labelled "cidata" (needs vvfat, see HasVVFAT)

	// UEFI firmware for VMs: both or neither. VarsFile is the instance's own writable copy.
	FirmwareSMM  bool // the code is an SMM build: the machine gets System Management Mode and the variable flash is protected
	FirmwareCode string
	FirmwareVars string

	// Direct kernel boot, required for microVMs and not allowed for VMs.
	Kernel  string
	Initrd  string
	Cmdline string

	NICs   []NIC
	Drives []Drive // extra disks
	// TPMSocket is the control socket of a running swtpm; the guest gets a TPM 2.0 (CRB interface) from it.
	TPMSocket string
	// Paused starts the guest stopped, to be let go with the monitor's "cont" once a snapshot has been loaded.
	Paused bool

	// Window shows the guest's screen in a window of QEMU's own (GTK), with a standard VGA and a USB tablet whose absolute pointer
	// lines up with the host's. QEMU needs a desktop session to open it in (the caller sets WAYLAND_DISPLAY and the like). Not for
	// microVMs, which have no graphics.
	Window bool

	QMPSocket    string // unix socket for the monitor
	SerialSocket string // unix socket for the serial console
	PIDFile      string // optional
	VsockCID     uint32 // optional, >= 3: enables the guest agent transport (needs vhost_vsock on the host)
}

var (
	nameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)
	macRe  = regexp.MustCompile(`^[0-9a-f]{2}(:[0-9a-f]{2}){5}$`)
	ifRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,14}$`)

	driveNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,19}$`)
	idRe        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,40}$`)
)

// Validate checks the spec and reports every problem.
func (s *Spec) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	abs := func(field, p string, required bool) {
		switch {
		case p == "" && required:
			add("%s is required", field)
		case p != "" && !filepath.IsAbs(p):
			add("%s must be an absolute path, got %q", field, p)
		case strings.ContainsAny(p, "\n\x00"):
			add("%s contains a control character", field)
		}
	}

	if !nameRe.MatchString(s.Name) {
		add("name %q must match %s", s.Name, nameRe)
	}
	if s.Accel != "" && s.Accel != AccelKVM && s.Accel != AccelTCG {
		add("accel must be %q or %q, got %q", AccelKVM, AccelTCG, s.Accel)
	}
	if s.CPUs < 1 || s.CPUs > 512 {
		add("cpus must be between 1 and 512, got %d", s.CPUs)
	}
	if s.MaxCPUs != 0 && s.MaxCPUs < s.CPUs {
		add("max cpus %d is below cpus %d", s.MaxCPUs, s.CPUs)
	}
	if s.MaxMemoryMiB != 0 && (s.MaxMemoryMiB < s.MemoryMiB || s.MemSlots < 1 || s.MemSlots > 256) {
		add("max memory %d MiB needs at least the boot memory %d MiB and 1 to 256 DIMM slots (got %d)", s.MaxMemoryMiB, s.MemoryMiB, s.MemSlots)
	}
	if s.HotplugPorts < 0 || s.HotplugPorts > 24 {
		add("hotplug ports must be between 0 and 24, got %d", s.HotplugPorts)
	}
	if s.MemoryMiB < 64 {
		add("memory must be at least 64 MiB, got %d", s.MemoryMiB)
	}
	abs("disk", s.Disk, true)
	abs("iso", s.ISO, false)
	if s.BootCD && s.ISO == "" {
		add("boot_cd needs an iso to boot from")
	}
	abs("seed dir", s.SeedDir, false)
	abs("seed iso", s.SeedISO, false)
	abs("tpm socket", s.TPMSocket, false)
	if s.SeedDir != "" && s.SeedISO != "" {
		add("seed dir and seed iso are exclusive")
	}
	abs("qmp socket", s.QMPSocket, true)
	abs("serial socket", s.SerialSocket, true)
	abs("pid file", s.PIDFile, false)
	abs("firmware code", s.FirmwareCode, false)
	abs("firmware vars", s.FirmwareVars, false)
	if (s.FirmwareCode == "") != (s.FirmwareVars == "") {
		add("firmware code and vars must be set together")
	}
	if s.VsockCID != 0 && s.VsockCID < 3 {
		add("vsock CID must be 3 or higher, got %d", s.VsockCID) // 0-2 are reserved
	}
	if strings.ContainsAny(s.Cmdline, "\n\x00") {
		add("kernel command line contains a control character")
	}

	if s.MicroVM {
		if s.Window {
			add("a window is not supported on a microVM (no PCI, no graphics)")
		}
		if s.TPMSocket != "" {
			add("a TPM is not supported on a microVM")
		}
		if s.MaxCPUs > 0 || s.MaxMemoryMiB > 0 || s.HotplugPorts > 0 {
			add("hot-adding CPUs, memory, disks and network interfaces needs the q35 machine, not microvm")
		}
		abs("kernel", s.Kernel, true)
		abs("initrd", s.Initrd, false)
		for field, v := range map[string]string{"iso": s.ISO, "firmware": s.FirmwareCode} {
			if v != "" {
				add("%s is not supported on a microVM (no PCI, no UEFI, no graphics)", field)
			}
		}
		if s.BootCD {
			add("boot_cd is not supported on a microVM")
		}
	} else {
		for field, v := range map[string]string{"kernel": s.Kernel, "initrd": s.Initrd, "cmdline": s.Cmdline} {
			if v != "" {
				add("%s is only for microVMs; a VM boots from its disk", field)
			}
		}
	}

	for i, d := range s.Drives {
		abs(fmt.Sprintf("drive %d file", i), d.File, true)
		if !driveNameRe.MatchString(d.Name) {
			add("drive %d: name %q must match %s", i, d.Name, driveNameRe)
		}
		if d.Format != "qcow2" && d.Format != "raw" {
			add("drive %q: format must be qcow2 or raw, got %q", d.Name, d.Format)
		}
	}
	for i, n := range s.NICs {
		if n.ID != "" && !idRe.MatchString(n.ID) {
			add("nic %d: id %q is not valid", i, n.ID)
		}
		if !macRe.MatchString(n.MAC) {
			add("nic %d: mac %q must be lower-case aa:bb:cc:dd:ee:ff", i, n.MAC)
		}
		for _, f := range n.Forwards {
			a, err := netip.ParseAddr(f.HostIP)
			if f.HostIP != "" && (err != nil || !a.Is4()) {
				add("nic %d: forward host address %q must be an IPv4 address", i, f.HostIP)
			}
			if (f.Proto != "tcp" && f.Proto != "udp") || f.HostPort == 0 || f.GuestPort == 0 {
				add("nic %d: forward %s %d->%d is not valid", i, f.Proto, f.HostPort, f.GuestPort)
			}
		}
		switch {
		case n.User && n.Tap != "":
			add("nic %d: set either tap or user, not both", i)
		case !n.User && len(n.Forwards) > 0:
			add("nic %d: port forwards are only for user-mode networking", i)
		case !n.User && !ifRe.MatchString(n.Tap):
			add("nic %d: tap %q is not a valid interface name", i, n.Tap)
		}
	}
	return errors.Join(errs...)
}

// smmArg turns on System Management Mode for firmware built to use it. Such firmware keeps its variables
// behind SMM, so the flash is made writable only from it, and it cannot do S3 sleep.
func smmArg(s *Spec) string {
	if s.FirmwareSMM && s.FirmwareCode != "" {
		return ",smm=on"
	}
	return ""
}

func smpArg(s *Spec) string {
	if s.MaxCPUs > s.CPUs {
		return fmt.Sprintf("cpus=%d,maxcpus=%d", s.CPUs, s.MaxCPUs)
	}
	return strconv.Itoa(s.CPUs)
}

func memArg(s *Spec) string {
	if s.MaxMemoryMiB > s.MemoryMiB {
		return fmt.Sprintf("size=%dM,slots=%d,maxmem=%dM", s.MemoryMiB, s.MemSlots, s.MaxMemoryMiB)
	}
	return strconv.Itoa(s.MemoryMiB)
}

// HotplugPortID is the id of the n-th free PCIe root port, which a hot-added device is plugged into.
func HotplugPortID(n int) string { return "hp" + strconv.Itoa(n) }

// opt escapes a value for use inside a comma-separated QEMU option: "," becomes ",,".
// Without this a path such as "x.iso,file=/etc/shadow" would inject extra options.
func opt(v string) string { return strings.ReplaceAll(v, ",", ",,") }

// Args returns the arguments for qemu-system-x86_64 (without the binary itself).
func (s *Spec) Args() ([]string, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	accel := s.Accel
	if accel == "" {
		accel = AccelKVM
	}
	cpu := "host"
	if accel == AccelTCG {
		cpu = "max"
	}
	// Device names differ because microvm has no PCI bus (virtio-mmio instead).
	suffix := "-pci"
	machine := "q35"
	if s.MicroVM {
		suffix, machine = "-device", "microvm"
	}

	a := []string{
		"-name", s.Name + ",process=baryon-" + s.Name,
		"-nodefaults", "-no-user-config", "-display", displayArg(s),
		"-machine", machine + ",accel=" + accel + smmArg(s),
		"-cpu", cpu,
		"-smp", smpArg(s),
		"-m", memArg(s),
		"-qmp", "unix:" + opt(s.QMPSocket) + ",server=on,wait=off",
		"-chardev", "socket,id=serial0,path=" + opt(s.SerialSocket) + ",server=on,wait=off",
		"-serial", "chardev:serial0",
	}
	if s.Paused {
		a = append(a, "-S")
	}
	if s.TPMSocket != "" {
		a = append(a, "-chardev", "socket,id=chrtpm,path="+opt(s.TPMSocket),
			"-tpmdev", "emulator,id=tpm0,chardev=chrtpm", "-device", "tpm-crb,tpmdev=tpm0")
	}
	if s.PIDFile != "" {
		a = append(a, "-pidfile", s.PIDFile)
	}

	if s.FirmwareCode != "" && s.FirmwareSMM {
		a = append(a, "-global", "driver=cfi.pflash01,property=secure,value=on", "-global", "ICH9-LPC.disable_s3=1")
	}
	if s.FirmwareCode != "" {
		a = append(a,
			"-drive", "if=pflash,unit=0,format=raw,readonly=on,file="+opt(s.FirmwareCode),
			"-drive", "if=pflash,unit=1,format=raw,file="+opt(s.FirmwareVars))
	}

	// Boot order. The legacy -boot option is what SeaBIOS reads; UEFI firmware orders devices by
	// their bootindex, so with firmware the order is spelled out on the devices instead.
	uefi := s.FirmwareCode != ""
	diskIndex, cdIndex := "", ""
	if uefi {
		diskIndex, cdIndex = ",bootindex=1", ",bootindex=2"
		if s.BootCD {
			diskIndex, cdIndex = ",bootindex=2", ",bootindex=1"
		}
	}
	a = append(a,
		"-drive", "id=disk0,node-name="+SystemNode+",if=none,format=qcow2,discard=unmap,file="+opt(s.Disk),
		"-device", "virtio-blk"+suffix+",drive=disk0"+diskIndex)
	if s.SeedDir != "" {
		// read-only matters twice: the guest cannot write into the host directory, and vvfat
		// refuses to open a writable view of a directory that is mounted read-only.
		a = append(a,
			"-blockdev", "driver=vvfat,node-name=seed,label=cidata,read-only=on,dir="+opt(s.SeedDir),
			"-device", "virtio-blk"+suffix+",drive=seed,serial=cidata")
	}
	if s.SeedISO != "" {
		a = append(a,
			"-drive", "id=seed,if=none,format=raw,readonly=on,file="+opt(s.SeedISO),
			"-device", "virtio-blk"+suffix+",drive=seed,serial=cidata")
	}
	if !s.MicroVM { // microvm has no IDE bus, so no CD-ROM
		// An empty drive must not name a format (QEMU wants a file for one); the format of a medium
		// inserted later is given with it.
		cd := "id=cd0,if=none,media=cdrom,readonly=on"
		if s.ISO != "" {
			cd = "id=cd0,if=none,format=raw,media=cdrom,readonly=on,file=" + opt(s.ISO)
		}
		a = append(a, "-drive", cd, "-device", "ide-cd,id="+CDROMID+",drive=cd0"+cdIndex)
		if s.BootCD && !uefi {
			// Boot the CD-ROM first, but only for the first boot of this QEMU process: after the
			// installer resets the guest, QEMU falls back to the disk (order=c).
			a = append(a, "-boot", "order=c,once=d,menu=off")
		}
	}

	for _, d := range s.Drives {
		ro := ""
		if d.ReadOnly {
			ro = ",readonly=on"
		}
		a = append(a,
			"-drive", "id="+DriveID(d.Name)+",node-name="+NodeID(d.Name)+",if=none,format="+d.Format+ro+",discard=unmap,file="+opt(d.File),
			"-device", "virtio-blk"+suffix+",id="+DevID(d.Name)+",drive="+DriveID(d.Name)+",serial="+d.Name)
	}
	for i, n := range s.NICs {
		id := "net" + strconv.Itoa(i)
		if n.ID != "" {
			id = n.ID
		}
		backend := "tap,id=" + id + ",ifname=" + opt(n.Tap) + ",script=no,downscript=no"
		if n.User {
			backend = "user,id=" + id
			for _, f := range n.Forwards {
				// hostfwd=proto:hostaddr:hostport-guestaddr:guestport; the guest address is left to QEMU's DHCP lease.
				backend += fmt.Sprintf(",hostfwd=%s:%s:%d-:%d", f.Proto, f.HostIP, f.HostPort, f.GuestPort)
			}
		}
		a = append(a, "-netdev", backend,
			"-device", "virtio-net"+suffix+",netdev="+id+",mac="+n.MAC)
	}

	for i := 0; i < s.HotplugPorts; i++ { // empty slots a disk or interface can be plugged into while the guest runs
		a = append(a, "-device", fmt.Sprintf("pcie-root-port,id=%s,chassis=%d,slot=%d", HotplugPortID(i), 10+i, i))
	}
	if s.Window {
		// The tablet reports absolute positions, so the pointer in the window lines up with the guest's without the capture
		// and drift of a relative mouse.
		a = append(a, "-device", "VGA", "-device", "qemu-xhci,id=xhci", "-device", "usb-tablet,bus=xhci.0")
	}
	if s.VsockCID != 0 {
		dev := "vhost-vsock-pci"
		if s.MicroVM {
			dev = "vhost-vsock-device"
		}
		a = append(a, "-device", dev+",guest-cid="+strconv.FormatUint(uint64(s.VsockCID), 10))
	}

	if s.MicroVM {
		a = append(a, "-kernel", s.Kernel)
		if s.Initrd != "" {
			a = append(a, "-initrd", s.Initrd)
		}
		if s.Cmdline != "" {
			a = append(a, "-append", s.Cmdline)
		}
	}
	return a, nil
}

// RandomMAC returns a locally administered unicast MAC address from the 52:54:00 prefix
// that QEMU uses for its own devices.
func RandomMAC(r interface{ Read([]byte) (int, error) }) (string, error) {
	b := make([]byte, 3)
	if _, err := r.Read(b); err != nil {
		return "", err
	}
	return net.HardwareAddr{0x52, 0x54, 0x00, b[0], b[1], b[2]}.String(), nil
}

// HasVVFAT reports whether the QEMU binary can present a directory as a disk. Some distribution
// builds leave that driver out (it is not meant for production disks), and then cloud-init
// seeds cannot be attached this way.
func HasVVFAT(ctx context.Context, bin string, extra ...string) (bool, error) {
	out, err := exec.CommandContext(ctx, bin, append(append([]string{}, extra...), "-drive", "format=help")...).CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("%s -drive format=help: %w", bin, err)
	}
	for _, w := range strings.Fields(string(out)) {
		if w == "vvfat" {
			return true, nil
		}
	}
	return false, nil
}

// displayArg is what -display says: nothing, or a GTK window that scales the picture to its size and does not close the VM
// when it is closed (a VM is stopped with `bn stop`, not by a click on the corner of a window).
func displayArg(s *Spec) string {
	if s.Window {
		return "gtk,show-menubar=off,zoom-to-fit=on,window-close=off"
	}
	return "none"
}
