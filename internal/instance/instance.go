// Package instance defines bunk's VM and microVM resources and stores them on disk.
package instance

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Kind is the type of instance.
type Kind string

const (
	KindVM      Kind = "vm"
	KindMicroVM Kind = "microvm"

	// KindContainer runs on the host's Podman or Docker instead of QEMU. Its image is an OCI image
	// reference, and cpus and memory are limits (zero means unlimited, not the VM defaults).
	KindContainer Kind = "container"
)

// Firmware of a VM.
const (
	FirmwareUEFI = "uefi" // OVMF, with a variable store of its own (nvram.fd) in the instance directory
	FirmwareBIOS = "bios" // SeaBIOS, QEMU's default
)

// Display of a VM: how its screen is shown. Without one a VM has the serial console, `bunk exec` and ssh.
const (
	DisplayWindow = "window" // QEMU's own window (GTK) in the desktop session of the user who made the VM, run as that user
)

// NetworkEngine is the container network that is the engine's own default: how a container is
// connected until bunk networks can be joined by containers.
const NetworkEngine = "engine"

// Clone says how a disk is made from its golden image.
type Clone string

const (
	CloneFull   Clone = "full"   // independent copy
	CloneLinked Clone = "linked" // qcow2 overlay on the golden image
)

// Defaults applied by WithDefaults.
const (
	DefaultCPUs   = 1
	DefaultMemory = 1 * GiB
	DefaultDisk   = 10 * GiB // for ISO installs, which start from an empty disk
)

// Spec is what the user declares. It is also the body of a create request.
type Spec struct {
	Name   string `yaml:"name" json:"name"`
	Kind   Kind   `yaml:"kind" json:"kind"`
	Image  string `yaml:"image,omitempty" json:"image,omitempty"` // golden image to clone the disk from
	ISO    string `yaml:"iso,omitempty" json:"iso,omitempty"`     // installer ISO (VMs); the disk starts empty
	CPUs   int    `yaml:"cpus,omitempty" json:"cpus,omitempty"`
	Memory Size   `yaml:"memory,omitempty" json:"memory,omitempty"`
	Disk   Size   `yaml:"disk,omitempty" json:"disk,omitempty"` // grows the cloned disk; size of the empty disk for ISO installs; can be raised later, never lowered
	// Disks and NICs are extra disks and network interfaces, which can be added and removed while a q35 VM runs.
	Disks []Disk `yaml:"disks,omitempty" json:"disks,omitempty"`
	NICs  []NIC  `yaml:"nics,omitempty" json:"nics,omitempty"`
	// MaxCPUs and MaxMemory are how far CPUs and memory can be raised while the VM runs (hot-add; q35 VMs only,
	// not microVMs). Left out, memory gets room for four times its size, chosen at each start, and CPUs get none:
	// set max_cpus to be able to add CPUs live, for a guest whose kernel takes them (Debian 13's did not in testing).
	MaxCPUs   int   `yaml:"max_cpus,omitempty" json:"max_cpus,omitempty"`
	MaxMemory Size  `yaml:"max_memory,omitempty" json:"max_memory,omitempty"`
	Clone     Clone `yaml:"clone,omitempty" json:"clone,omitempty"`

	// Network is the bunk network the NIC joins, or "user" for QEMU's built-in networking
	// (no setup, but instances cannot reach each other). Empty is filled in when the instance
	// is created; instances stored without one use "user", which is what they were started with.
	Network string `yaml:"network,omitempty" json:"network,omitempty"`

	// Direct kernel boot for microVMs. Temporary: once image import extracts the kernel and
	// initrd from the golden image these come from there.
	Kernel  string `yaml:"kernel,omitempty" json:"kernel,omitempty"`
	Initrd  string `yaml:"initrd,omitempty" json:"initrd,omitempty"`
	Cmdline string `yaml:"cmdline,omitempty" json:"cmdline,omitempty"`

	// CloudInit configures the guest on first boot (see package cloudinit). Golden cloud images
	// have no login until it provides one, so most instances want at least ssh_keys.
	CloudInit *CloudInit `yaml:"cloud_init,omitempty" json:"cloud_init,omitempty"`

	// Agent gives the guest the bunk agent, which is what `bunk exec` talks to: the instance gets a
	// virtio-vsock device (the host needs the vhost_vsock module) and a first-boot script, run by
	// cloud-init, installs the agent as a systemd service. It therefore needs a guest with
	// cloud-init and systemd; other guests can run `bunk agent` themselves.
	Agent bool `yaml:"agent,omitempty" json:"agent,omitempty"`

	// Display gives a VM a screen: "window" opens QEMU's own window in the desktop session of the user who created it, and QEMU
	// then runs as that user, not as root (its disk files are made theirs). That needs a Wayland session at every start, a
	// full clone (a QEMU that is not root cannot read the image store) and a VM of kind vm. Fixed at creation.
	Display string `yaml:"display,omitempty" json:"display,omitempty"`

	// Firmware is how a VM boots: "uefi" or "bios". Left out, a new VM gets UEFI when this host has it,
	// else BIOS, and the choice is recorded: it cannot change later, as the installed system depends
	// on it. Instances stored before this field existed boot with BIOS. Not for microVMs (direct kernel
	// boot) or containers.
	Firmware string `yaml:"firmware,omitempty" json:"firmware,omitempty"`
	// SecureBoot makes the VM boot with UEFI Secure Boot enforced, Microsoft's keys enrolled: signed bootloaders and
	// kernels only (Debian, Ubuntu, Fedora, AlmaLinux and Windows are). Fixed at creation, like the firmware: the
	// variable store it starts from has the keys. Needs OVMF with an SMM ("secboot") build and an enrolled template,
	// which `bunk doctor` checks for.
	SecureBoot bool `yaml:"secure_boot,omitempty" json:"secure_boot,omitempty"`
	// TPM gives the VM a TPM 2.0, emulated by swtpm, whose state is kept with the instance across restarts. Windows
	// 11 needs one; Linux can seal disk keys to it. Takes effect at the next start.
	TPM bool `yaml:"tpm,omitempty" json:"tpm,omitempty"`

	// Ports publishes ports of the instance on the host: [HOSTIP:]HOSTPORT:GUESTPORT[/tcp|udp], e.g.
	// "8080:80". The host address defaults to loopback; use 0.0.0.0 to open it to the network. For a VM
	// on the user network QEMU does the forwarding; on a bunk network the daemon proxies the traffic to
	// the instance's address; for a container the engine publishes the port.
	Ports []string `yaml:"ports,omitempty" json:"ports,omitempty"`

	// Container settings; they are only for containers.
	Command []string `yaml:"command,omitempty" json:"command,omitempty"` // replaces the image's command
	Env     []string `yaml:"env,omitempty" json:"env,omitempty"`         // KEY=value
	// Volumes mount host directories or engine volumes into a container: SOURCE:TARGET[:ro][,z|Z], SOURCE an
	// absolute host path or a volume name, TARGET an absolute path in the container. Only for containers.
	Volumes []string `yaml:"volumes,omitempty" json:"volumes,omitempty"`

	Autostart bool `yaml:"autostart,omitempty" json:"autostart,omitempty"`
	// Managed marks an instance that bunk apply created: only those are ever removed by apply --prune, so
	// an instance made by hand with launch is never deleted because a manifest does not mention it.
	Managed bool `yaml:"managed,omitempty" json:"managed,omitempty"`
}

// CloudInit is what the guest's cloud-init is given. bunk adds meta-data itself: a fixed
// instance-id, the hostname (the instance name) and the ssh keys.
type CloudInit struct {
	UserData      string   `yaml:"user_data,omitempty" json:"user_data,omitempty"`           // a #cloud-config document or a script, used as is
	NetworkConfig string   `yaml:"network_config,omitempty" json:"network_config,omitempty"` // netplan-style v2 YAML; empty lets the guest use DHCP
	SSHKeys       []string `yaml:"ssh_keys,omitempty" json:"ssh_keys,omitempty"`             // public keys for the image's default user
}

// MaxCloudInitData bounds each cloud-init document; the seed is a small volume read at boot.
const MaxCloudInitData = 256 << 10

// Instance is a Spec plus what bunk decided or learned while creating and running it.
type Instance struct {
	Spec        `yaml:",inline"`
	MAC         string    `yaml:"mac" json:"mac"`
	ImageTag    string    `yaml:"image_tag,omitempty" json:"image_tag,omitempty"` // which version of the golden image was used
	CreatedAt   time.Time `yaml:"created_at" json:"created_at"`
	ISOAttached bool      `yaml:"iso_attached,omitempty" json:"iso_attached,omitempty"` // cleared once the install has finished
	// Media is an ISO the user put in the drive with `bunk iso attach`, in the drive at every start until
	// ejected. It is not booted from first (the install ISO is); it is for drivers, rescue disks and the like.
	Media string `yaml:"media,omitempty" json:"media,omitempty"`
	// OwnerUID and OwnerGID are who made a VM with a window: the QEMU of that VM runs as them. Set by the daemon from who is on the
	// other end of its socket, never taken from a request.
	OwnerUID uint32 `yaml:"owner_uid,omitempty" json:"owner_uid,omitempty"`
	OwnerGID uint32 `yaml:"owner_gid,omitempty" json:"owner_gid,omitempty"`
}

var nameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)

// ValidName reports whether s is acceptable as an instance name. Names become directory
// names and interface names, so the rule is strict and also keeps paths from escaping.
func ValidName(s string) bool { return nameRe.MatchString(s) }

// WithDefaults fills in unset fields.
func (s Spec) WithDefaults() Spec {
	if s.Kind == "" {
		s.Kind = KindVM
	}
	if s.Kind == KindContainer {
		if s.Network == "" {
			s.Network = NetworkEngine
		}
		return s // limits stay unset: a container is not given a VM's defaults
	}
	if s.CPUs == 0 {
		s.CPUs = DefaultCPUs
	}
	if s.Memory == 0 {
		s.Memory = DefaultMemory
	}
	if s.Clone == "" && s.Image != "" {
		s.Clone = CloneFull
	}
	if s.ISO != "" {
		if s.Disk == 0 {
			s.Disk = DefaultDisk
		}
	}
	return s
}

// Validate checks a spec (after defaults) and reports every problem.
func (s Spec) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	errs = append(errs, validatePorts(s.Ports)...)
	validateHardware(s, add)

	if !ValidName(s.Name) {
		add("name %q must match %s", s.Name, nameRe)
	}
	if s.Kind != KindVM && s.Kind != KindMicroVM && s.Kind != KindContainer {
		add("kind must be %q, %q or %q, got %q", KindVM, KindMicroVM, KindContainer, s.Kind)
	}
	if s.Kind == KindContainer {
		return errors.Join(append(errs, s.validateContainer()...)...)
	}
	if s.Kind != KindVM && (s.MaxCPUs != 0 || s.MaxMemory != 0) {
		add("max_cpus and max_memory are only for VMs (a microVM cannot hot-add, a container's limits change live)")
	}
	if s.MaxCPUs != 0 && s.MaxCPUs < s.CPUs {
		add("max_cpus %d is below cpus %d", s.MaxCPUs, s.CPUs)
	}
	if s.MaxCPUs > 512 || s.MaxCPUs < 0 {
		add("max_cpus must be between 1 and 512, got %d", s.MaxCPUs)
	}
	if s.MaxMemory != 0 && s.MaxMemory < s.Memory {
		add("max_memory %s is below memory %s", s.MaxMemory, s.Memory)
	}
	if len(s.Volumes) > 0 && s.Kind != KindContainer {
		add("volumes are only for containers")
	}
	if len(s.Command) > 0 || len(s.Env) > 0 {
		add("command and env are only for containers")
	}
	if s.CPUs < 1 || s.CPUs > 512 {
		add("cpus must be between 1 and 512, got %d", s.CPUs)
	}
	if s.Memory < 64*MiB {
		add("memory must be at least 64MiB, got %s", s.Memory)
	}
	switch {
	case s.Image == "" && s.ISO == "":
		add("one of image or iso is required")
	case s.Image != "" && s.ISO != "":
		add("image and iso are mutually exclusive: an ISO install starts from an empty disk")
	}
	if s.Clone != "" && s.Clone != CloneFull && s.Clone != CloneLinked {
		add("clone must be %q or %q, got %q", CloneFull, CloneLinked, s.Clone)
	}
	if s.Clone != "" && s.Image == "" {
		add("clone only applies to instances created from an image")
	}
	if s.ISO != "" && !filepath.IsAbs(s.ISO) {
		add("iso must be an absolute path, got %q", s.ISO)
	}
	if s.Disk < 0 {
		add("disk must not be negative")
	}
	if s.CloudInit != nil {
		if err := s.CloudInit.Validate(); err != nil {
			add("cloud_init: %v", err)
		}
	}
	if s.SecureBoot && s.Firmware == FirmwareBIOS {
		add("secure_boot needs UEFI firmware, not %q", FirmwareBIOS)
	}
	if (s.SecureBoot || s.TPM) && s.Kind != KindVM {
		add("secure_boot and tpm are only for VMs (a microVM boots a kernel directly, a container has no firmware)")
	}
	if s.Firmware != "" && s.Firmware != FirmwareUEFI && s.Firmware != FirmwareBIOS {
		add("firmware must be %q or %q, got %q", FirmwareUEFI, FirmwareBIOS, s.Firmware)
	}
	switch {
	case s.Display == "":
	case s.Display != DisplayWindow:
		add("display must be %q, got %q", DisplayWindow, s.Display)
	case s.Kind != KindVM:
		add("display is only for VMs (a microVM has no graphics, a container no screen)")
	case s.Clone == CloneLinked:
		add("a VM with a window cannot be a linked clone: its QEMU runs as you and cannot read the image store; use a full clone")
	}
	if s.Network != "" && !ValidName(s.Network) {
		add("network %q must match %s", s.Network, nameRe)
	}

	switch s.Kind {
	case KindMicroVM:
		if s.ISO != "" {
			add("a microVM cannot be installed from an ISO")
		}
		if s.Kernel == "" && s.Image == "" {
			add("kernel is required for a microVM without an image (an image brings its own)")
		}
		if s.Firmware != "" {
			add("a microVM boots a kernel directly, so firmware does not apply")
		}
	case KindVM:
		if s.Kernel != "" || s.Initrd != "" || s.Cmdline != "" {
			add("kernel, initrd and cmdline are only for microVMs")
		}
	}
	for field, p := range map[string]string{"kernel": s.Kernel, "initrd": s.Initrd} {
		if p != "" && !filepath.IsAbs(p) {
			add("%s must be an absolute path, got %q", field, p)
		}
	}
	if strings.ContainsAny(s.Cmdline, "\n\x00") {
		add("cmdline contains a control character")
	}
	return errors.Join(errs...)
}

// maxContainerArgs bounds command and env, like the guest agent bounds a request.
const maxContainerArgs = 1024

// validateContainer checks the parts of a spec that matter for a container: what a container is
// made of is an image and a few settings, so everything VM-shaped is refused rather than ignored.
func (s Spec) validateContainer() []error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	errs = append(errs, validateVolumes(s.Volumes)...)
	switch {
	case s.Image == "":
		add("image is required: an OCI image reference such as docker.io/library/nginx:1.27")
	case strings.ContainsAny(s.Image, " \t\n\x00") || len(s.Image) > 512:
		add("image %q is not a valid image reference", s.Image)
	}
	for field, set := range map[string]bool{
		"iso": s.ISO != "", "disk": s.Disk != 0, "clone": s.Clone != "", "kernel": s.Kernel != "", "initrd": s.Initrd != "",
		"cmdline": s.Cmdline != "", "cloud_init": s.CloudInit != nil, "agent": s.Agent, "firmware": s.Firmware != "", "secure_boot": s.SecureBoot, "tpm": s.TPM,
	} {
		if set {
			add("%s is not for containers", field)
		}
	}
	if s.CPUs < 0 || s.CPUs > 512 {
		add("cpus must be between 1 and 512 (or left out for no limit), got %d", s.CPUs)
	}
	if s.Memory != 0 && s.Memory < 6*MiB { // the smallest limit engines accept
		add("memory must be at least 6MiB (or left out for no limit), got %s", s.Memory)
	}
	if s.Network != NetworkEngine && (!ValidName(s.Network) || s.Network == "user") {
		add("network %q: a container uses %q, the engine's own network, or a bunk nat network by name", s.Network, NetworkEngine)
	}
	if len(s.Command) > maxContainerArgs || len(s.Env) > maxContainerArgs {
		add("command and env may have at most %d entries", maxContainerArgs)
	}
	for _, a := range s.Command {
		if strings.IndexByte(a, 0) >= 0 {
			add("command contains a NUL byte")
			break
		}
	}
	for _, e := range s.Env {
		if k, _, ok := strings.Cut(e, "="); !ok || k == "" || strings.IndexByte(e, 0) >= 0 {
			add("env entry %q must be KEY=value", trunc(e))
		}
	}
	return errs
}

func trunc(s string) string {
	if len(s) > 40 {
		return s[:40] + "..."
	}
	return s
}
