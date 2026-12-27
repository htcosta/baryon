package qemu

import (
	"bytes"
	"strings"
	"testing"
)

func vm() Spec {
	return Spec{
		Name: "web1", CPUs: 2, MemoryMiB: 2048,
		Disk:      "/var/lib/baryon/instances/web1/disk.qcow2",
		QMPSocket: "/run/baryon/instances/web1/qmp.sock", SerialSocket: "/run/baryon/instances/web1/serial.sock",
		NICs: []NIC{{MAC: "52:54:00:12:34:56", Tap: "tap-web1"}},
	}
}

func microvm() Spec {
	s := vm()
	s.MicroVM = true
	s.Kernel = "/var/lib/baryon/images/debian-13/abc/vmlinuz"
	s.Initrd = "/var/lib/baryon/images/debian-13/abc/initrd.img"
	s.Cmdline = "console=ttyS0 root=/dev/vda1 rootwait ro"
	return s
}

func join(a []string) string { return strings.Join(a, " ") }

func TestVMArgsBasic(t *testing.T) {
	s := vm()
	a, err := s.Args()
	if err != nil {
		t.Fatal(err)
	}
	want := "-name web1,process=baryon-web1 -nodefaults -no-user-config -display none " +
		"-machine q35,accel=kvm -cpu host -smp 2 -m 2048 " +
		"-qmp unix:/run/baryon/instances/web1/qmp.sock,server=on,wait=off " +
		"-chardev socket,id=serial0,path=/run/baryon/instances/web1/serial.sock,server=on,wait=off -serial chardev:serial0 " +
		"-drive id=disk0,node-name=n-disk0,if=none,format=qcow2,discard=unmap,file=/var/lib/baryon/instances/web1/disk.qcow2 -device virtio-blk-pci,drive=disk0 " +
		"-drive id=cd0,if=none,media=cdrom,readonly=on -device ide-cd,id=cdrom0,drive=cd0 " +
		"-netdev tap,id=net0,ifname=tap-web1,script=no,downscript=no -device virtio-net-pci,netdev=net0,mac=52:54:00:12:34:56"
	if got := join(a); got != want {
		t.Errorf("args:\n got %s\nwant %s", got, want)
	}
}

func TestMicroVMArgs(t *testing.T) {
	s := microvm()
	s.Accel = AccelTCG
	s.VsockCID = 42
	a, err := s.Args()
	if err != nil {
		t.Fatal(err)
	}
	got := join(a)
	for _, want := range []string{
		"-machine microvm,accel=tcg", "-cpu max",
		"-device virtio-blk-device,drive=disk0", "-device virtio-net-device,netdev=net0,mac=52:54:00:12:34:56",
		"-device vhost-vsock-device,guest-cid=42",
		"-kernel /var/lib/baryon/images/debian-13/abc/vmlinuz", "-initrd /var/lib/baryon/images/debian-13/abc/initrd.img",
		"-append console=ttyS0 root=/dev/vda1 rootwait ro",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "-pci") {
		t.Errorf("a microVM has no PCI bus:\n%s", got)
	}
}

func TestVMWithEverything(t *testing.T) {
	s := vm()
	s.ISO, s.BootCD = "/isos/debian-13.iso", true
	s.SeedDir = "/var/lib/baryon/instances/web1/seed"
	s.FirmwareCode, s.FirmwareVars = "/usr/share/OVMF/code.fd", "/var/lib/baryon/instances/web1/nvram.fd"
	s.VsockCID = 7
	s.PIDFile = "/run/baryon/instances/web1/pid"
	a, err := s.Args()
	if err != nil {
		t.Fatal(err)
	}
	got := join(a)
	for _, want := range []string{
		"-drive if=pflash,unit=0,format=raw,readonly=on,file=/usr/share/OVMF/code.fd",
		"-drive if=pflash,unit=1,format=raw,file=/var/lib/baryon/instances/web1/nvram.fd",
		"-blockdev driver=vvfat,node-name=seed,label=cidata,read-only=on,dir=/var/lib/baryon/instances/web1/seed -device virtio-blk-pci,drive=seed,serial=cidata",
		// UEFI orders by bootindex: the CD-ROM first for an install, the disk behind it.
		"-device virtio-blk-pci,drive=disk0,bootindex=2",
		"-drive id=cd0,if=none,format=raw,media=cdrom,readonly=on,file=/isos/debian-13.iso -device ide-cd,id=cdrom0,drive=cd0,bootindex=1",
		"-device vhost-vsock-pci,guest-cid=7",
		"-pidfile /run/baryon/instances/web1/pid",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

func TestTheDriveIsThereWithoutAnISOButBootsNothing(t *testing.T) {
	s := vm()
	a, _ := s.Args()
	got := join(a)
	if strings.Contains(got, "-boot") || strings.Contains(got, "bootindex") || strings.Contains(got, "file=/isos") {
		t.Errorf("an empty drive must not change the boot order: %s", got)
	}
	if !strings.Contains(got, "-drive id=cd0,if=none,media=cdrom,readonly=on -device ide-cd,id=cdrom0,drive=cd0") {
		t.Errorf("the empty drive is missing, so media could not be inserted later: %s", got)
	}
}

func TestBootOrderForBIOSAndUEFI(t *testing.T) {
	bios := vm()
	bios.ISO, bios.BootCD = "/i.iso", true
	a, _ := bios.Args()
	if !strings.Contains(join(a), "-boot order=c,once=d,menu=off") || strings.Contains(join(a), "bootindex") {
		t.Errorf("bios install: %s", join(a))
	}
	bios.BootCD = false // media in the drive, but the disk boots
	a, _ = bios.Args()
	if strings.Contains(join(a), "-boot") {
		t.Errorf("bios with media: %s", join(a))
	}

	uefi := vm()
	uefi.FirmwareCode, uefi.FirmwareVars = "/f/code.fd", "/f/vars.fd"
	for _, tc := range []struct {
		name     string
		iso      string
		boot     bool
		disk, cd string
	}{
		{"no media", "", false, "bootindex=1", "bootindex=2"},
		{"media, disk first", "/i.iso", false, "bootindex=1", "bootindex=2"},
		{"install", "/i.iso", true, "bootindex=2", "bootindex=1"},
	} {
		uefi.ISO, uefi.BootCD = tc.iso, tc.boot
		a, err := uefi.Args()
		if err != nil {
			t.Fatal(err)
		}
		got := join(a)
		if !strings.Contains(got, "drive=disk0,"+tc.disk) || !strings.Contains(got, "ide-cd,id=cdrom0,drive=cd0,"+tc.cd) || strings.Contains(got, "-boot") {
			t.Errorf("%s: %s", tc.name, got)
		}
	}
}

func TestBootCDNeedsAnISOAndIsNotForMicroVMs(t *testing.T) {
	s := vm()
	s.BootCD = true
	if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "needs an iso") {
		t.Errorf("no iso: %v", err)
	}
	m := microvm()
	m.BootCD = true
	if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "not supported on a microVM") {
		t.Errorf("microvm: %v", err)
	}
	m2 := microvm()
	a, _ := m2.Args()
	if strings.Contains(join(a), "cdrom") {
		t.Errorf("a microVM has no IDE bus: %s", join(a))
	}
}

func TestUserNetworking(t *testing.T) {
	s := vm()
	s.NICs = []NIC{{MAC: "52:54:00:00:00:01", User: true}, {MAC: "52:54:00:00:00:02", Tap: "tap1"}}
	a, err := s.Args()
	if err != nil {
		t.Fatal(err)
	}
	got := join(a)
	if !strings.Contains(got, "-netdev user,id=net0 -device virtio-net-pci,netdev=net0,mac=52:54:00:00:00:01") ||
		!strings.Contains(got, "-netdev tap,id=net1,ifname=tap1,script=no,downscript=no -device virtio-net-pci,netdev=net1,mac=52:54:00:00:00:02") {
		t.Errorf("got %s", got)
	}
}

func TestCommasInPathsCannotInjectOptions(t *testing.T) {
	s := vm()
	s.ISO = "/isos/evil.iso,file=/etc/shadow"
	s.Disk = "/data/a,b/disk.qcow2"
	a, err := s.Args()
	if err != nil {
		t.Fatal(err)
	}
	var found int
	for _, arg := range a {
		if strings.Contains(arg, "evil.iso") {
			found++
			if arg != "id=cd0,if=none,format=raw,media=cdrom,readonly=on,file=/isos/evil.iso,,file=/etc/shadow" {
				t.Errorf("iso option = %q: the comma must be doubled", arg)
			}
		}
		if strings.Contains(arg, "disk.qcow2") && !strings.Contains(arg, "file=/data/a,,b/disk.qcow2") {
			t.Errorf("disk option = %q", arg)
		}
	}
	if found != 1 {
		t.Errorf("found %d iso options", found)
	}
}

func TestValidateRejects(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Spec)
		want   string
	}{
		{"bad name", func(s *Spec) { s.Name = "Web 1" }, "name"},
		{"name with comma", func(s *Spec) { s.Name = "a,b" }, "name"},
		{"zero cpus", func(s *Spec) { s.CPUs = 0 }, "cpus"},
		{"tiny memory", func(s *Spec) { s.MemoryMiB = 16 }, "memory"},
		{"no disk", func(s *Spec) { s.Disk = "" }, "disk is required"},
		{"relative disk", func(s *Spec) { s.Disk = "disk.qcow2" }, "disk must be an absolute path"},
		{"newline in path", func(s *Spec) { s.ISO = "/a\n-b" }, "control character"},
		{"bad accel", func(s *Spec) { s.Accel = "hvf" }, "accel"},
		{"half firmware", func(s *Spec) { s.FirmwareCode = "/c.fd" }, "set together"},
		{"vsock CID reserved", func(s *Spec) { s.VsockCID = 2 }, "CID"},
		{"kernel on a VM", func(s *Spec) { s.Kernel = "/k" }, "only for microVMs"},
		{"cmdline on a VM", func(s *Spec) { s.Cmdline = "quiet" }, "only for microVMs"},
		{"bad mac", func(s *Spec) { s.NICs[0].MAC = "52-54-00-12-34-56" }, "mac"},
		{"upper-case mac", func(s *Spec) { s.NICs[0].MAC = "52:54:00:AA:BB:CC" }, "mac"},
		{"tap and user", func(s *Spec) { s.NICs[0].User = true }, "not both"},
		{"bad tap name", func(s *Spec) { s.NICs[0].Tap = "this-name-is-way-too-long" }, "tap"},
		{"no tap and no user", func(s *Spec) { s.NICs[0].Tap = "" }, "tap"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := vm()
			tc.mutate(&s)
			if _, err := s.Args(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestMicroVMRejects(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(*Spec)
		want   string
	}{
		"no kernel": {func(s *Spec) { s.Kernel = "" }, "kernel is required"},
		"iso":       {func(s *Spec) { s.ISO = "/x.iso" }, "iso is not supported"},
		"uefi":      {func(s *Spec) { s.FirmwareCode, s.FirmwareVars = "/c", "/v" }, "firmware is not supported"},
		"window":    {func(s *Spec) { s.Window = true }, "window is not supported"},
	} {
		t.Run(name, func(t *testing.T) {
			s := microvm()
			tc.mutate(&s)
			if _, err := s.Args(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestValidateReportsAllProblems(t *testing.T) {
	s := vm()
	s.Name, s.CPUs, s.MemoryMiB = "BAD", 0, 1
	err := s.Validate()
	for _, want := range []string{"name", "cpus", "memory"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error %v does not mention %q", err, want)
		}
	}
}

func TestRandomMAC(t *testing.T) {
	mac, err := RandomMAC(bytes.NewReader([]byte{0x0a, 0xbc, 0xde}))
	if err != nil || mac != "52:54:00:0a:bc:de" {
		t.Errorf("mac = %q, %v", mac, err)
	}
	s := vm()
	s.NICs[0].MAC = mac
	if err := s.Validate(); err != nil {
		t.Errorf("a generated MAC must pass validation: %v", err)
	}
	if _, err := RandomMAC(bytes.NewReader(nil)); err == nil {
		t.Error("a short random source must be an error")
	}
}

func TestUserNetworkingForwardsPorts(t *testing.T) {
	s := vm()
	s.NICs = []NIC{{MAC: "52:54:00:12:34:56", User: true, Forwards: []Forward{
		{Proto: "tcp", HostIP: "127.0.0.1", HostPort: 8080, GuestPort: 80},
		{Proto: "udp", HostIP: "0.0.0.0", HostPort: 5353, GuestPort: 53},
	}}}
	args, err := s.Args()
	if err != nil {
		t.Fatal(err)
	}
	if want := "user,id=net0,hostfwd=tcp:127.0.0.1:8080-:80,hostfwd=udp:0.0.0.0:5353-:53"; !strings.Contains(join(args), want) {
		t.Fatalf("args = %q", args)
	}
	for name, f := range map[string]Forward{
		"injected option": {Proto: "tcp", HostIP: "127.0.0.1,hostfwd=tcp::22-:22", HostPort: 1, GuestPort: 1},
		"bad protocol":    {Proto: "icmp", HostIP: "127.0.0.1", HostPort: 1, GuestPort: 1},
		"zero port":       {Proto: "tcp", HostIP: "127.0.0.1", HostPort: 0, GuestPort: 1},
	} {
		bad := vm()
		bad.NICs = []NIC{{MAC: "52:54:00:12:34:56", User: true, Forwards: []Forward{f}}}
		if _, err := bad.Args(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	tap := vm()
	tap.NICs = []NIC{{MAC: "52:54:00:12:34:56", Tap: "tap0", Forwards: []Forward{{Proto: "tcp", HostPort: 1, GuestPort: 1}}}}
	if _, err := tap.Args(); err == nil {
		t.Error("forwards on a tap NIC accepted: only user-mode networking can do them")
	}
}

func TestHeadroomAndHotplugPortsOnQ35(t *testing.T) {
	s := vm()
	s.MaxCPUs, s.MaxMemoryMiB, s.MemSlots, s.HotplugPorts = 8, 8192, 8, 2
	a, err := s.Args()
	if err != nil {
		t.Fatal(err)
	}
	got := join(a)
	for _, want := range []string{"-smp cpus=2,maxcpus=8", "-m size=2048M,slots=8,maxmem=8192M",
		"-device pcie-root-port,id=hp0,chassis=10,slot=0", "-device pcie-root-port,id=hp1,chassis=11,slot=1"} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "id=hp2") {
		t.Error("more root ports than asked")
	}
	// No headroom: plain arguments.
	pv := vm()
	plain, _ := pv.Args()
	if g := join(plain); !strings.Contains(g, "-smp 2 ") || !strings.Contains(g, "-m 2048 ") || strings.Contains(g, "root-port") {
		t.Errorf("a spec without headroom changed: %s", g)
	}
	for name, mut := range map[string]func(*Spec){
		"max cpus below cpus": func(s *Spec) { s.MaxCPUs = 1 },
		"max memory no slots": func(s *Spec) { s.MaxMemoryMiB, s.MemSlots = 4096, 0 },
		"too many ports":      func(s *Spec) { s.HotplugPorts = 99 },
		"headroom on microvm": func(s *Spec) { *s = microvm(); s.MaxCPUs = 4 },
	} {
		bad := vm()
		mut(&bad)
		if _, err := bad.Args(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestSMMFirmwareGetsTheMachineAndFlashSettingsItNeeds(t *testing.T) {
	s := vm()
	s.FirmwareCode, s.FirmwareVars, s.FirmwareSMM = "/fw/OVMF_CODE.secboot.fd", "/inst/web1/nvram.fd", true
	a, _ := s.Args()
	got := join(a)
	for _, want := range []string{"-machine q35,accel=kvm,smm=on", "-global driver=cfi.pflash01,property=secure,value=on", "-global ICH9-LPC.disable_s3=1"} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
	s.FirmwareSMM = false
	a, _ = s.Args()
	if got := join(a); strings.Contains(got, "smm=on") || strings.Contains(got, "secure") {
		t.Errorf("a firmware without SMM must not get it:\n%s", got)
	}
	for in, want := range map[string]bool{"/x/OVMF_CODE_4M.secboot.fd": true, "/x/edk2-x86_64-secure-code.fd": true, "/x/OVMF_CODE.fd": false, "/x/edk2-x86_64-code.fd": false} {
		if got := (Firmware{Code: in}).SMM(); got != want {
			t.Errorf("SMM(%s) = %v", in, got)
		}
	}
}

func TestExtraDrivesAndNamedInterfaces(t *testing.T) {
	s := vm()
	s.NICs = append(s.NICs, NIC{ID: NICID("lab"), MAC: "52:54:00:12:34:99", Tap: "bnabc"})
	s.Drives = []Drive{{Name: "data", File: "/d/data.qcow2", Format: "qcow2"}, {Name: "backup", File: "/dev/vg0/backup", Format: "raw", ReadOnly: true}}
	a, err := s.Args()
	if err != nil {
		t.Fatal(err)
	}
	got := join(a)
	for _, want := range []string{
		"-drive id=drv-data,node-name=n-data,if=none,format=qcow2,discard=unmap,file=/d/data.qcow2",
		"-device virtio-blk-pci,id=dsk-data,drive=drv-data,serial=data",
		"format=raw,readonly=on,discard=unmap,file=/dev/vg0/backup",
		"-netdev tap,id=nic-lab,ifname=bnabc", "netdev=nic-lab,mac=52:54:00:12:34:99",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
	for name, d := range map[string]Drive{
		"bad format": {Name: "x", File: "/d", Format: "vmdk"},
		"bad name":   {Name: "X Y", File: "/d", Format: "raw"},
		"relative":   {Name: "x", File: "d", Format: "raw"},
	} {
		bad := vm()
		bad.Drives = []Drive{d}
		if _, err := bad.Args(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestAWindowReplacesNoDisplayAndAddsAScreenAndATablet(t *testing.T) {
	s := vm()
	s.Window = true
	a, err := s.Args()
	if err != nil {
		t.Fatal(err)
	}
	got := join(a)
	for _, want := range []string{
		"-display gtk,show-menubar=off,zoom-to-fit=on,window-close=off",
		"-device VGA -device qemu-xhci,id=xhci -device usb-tablet,bus=xhci.0",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "-display none") {
		t.Errorf("a window VM also has no display:\n%s", got)
	}
	// and without one nothing of it is there
	plain := vm()
	a, _ = plain.Args()
	if got := join(a); !strings.Contains(got, "-display none") || strings.Contains(got, "VGA") || strings.Contains(got, "usb-tablet") {
		t.Errorf("a VM without a window has display devices:\n%s", got)
	}
}
