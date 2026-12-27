package instance

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// Disk is an extra disk of a VM, besides the system disk. The guest sees it as a virtio disk whose serial is the
// name, so it is /dev/disk/by-id/virtio-<name> however the guest numbers its devices.
type Disk struct {
	Name string `yaml:"name" json:"name"`
	// Size makes a new, empty qcow2 disk of that size in the instance's directory (it is kept when the disk is
	// detached, and removed with the instance). A bigger size later grows it.
	Size Size `yaml:"size,omitempty" json:"size,omitempty"`
	// Path attaches an existing image or block device of the host instead (never removed by baryon).
	Path string `yaml:"path,omitempty" json:"path,omitempty"`
	// Format is the format of the file behind Path: "raw" (the default) or "qcow2". It is stated and never guessed from
	// the contents, because a guest that can write the disk could otherwise make baryon treat it as a qcow2 image whose
	// header points at a file of the host. A qcow2 image must be self-contained (no backing file).
	Format   string `yaml:"format,omitempty" json:"format,omitempty"`
	ReadOnly bool   `yaml:"read_only,omitempty" json:"read_only,omitempty"`
}

// NIC is an extra network interface of a VM, besides the one on Spec.Network. Each is on a network of its own:
// the same network twice would need two leases for one instance.
type NIC struct {
	Network string `yaml:"network" json:"network"`
	// MAC is made up when the interface is added and then kept, so the guest's idea of the interface and its lease stay put.
	MAC string `yaml:"mac,omitempty" json:"mac,omitempty"`
}

var diskNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,19}$`) // a virtio serial is at most 20 characters

// reservedDiskNames are used by baryon's own devices.
var reservedDiskNames = map[string]bool{"disk0": true, "root": true, "seed": true, "cd0": true, "cidata": true}

// MaxExtraDisks and MaxExtraNICs bound what one instance can have.
const (
	MaxExtraDisks = 16
	MaxExtraNICs  = 8
)

func validateHardware(s Spec, add func(string, ...any)) {
	if len(s.Disks) > 0 || len(s.NICs) > 0 {
		if s.Kind == KindContainer {
			add("disks and nics are for VMs; a container has volumes and a network")
			return
		}
	}
	if len(s.Disks) > MaxExtraDisks {
		add("at most %d extra disks", MaxExtraDisks)
	}
	names := map[string]bool{}
	paths := map[string]bool{}
	for i, d := range s.Disks {
		switch {
		case !diskNameRe.MatchString(d.Name):
			add("disk %d: name %q must match %s (it is the disk's serial in the guest)", i, d.Name, diskNameRe)
		case reservedDiskNames[d.Name]:
			add("disk %d: the name %q is baryon's own", i, d.Name)
		case names[d.Name]:
			add("disk %d: the name %q is used twice", i, d.Name)
		}
		names[d.Name] = true
		switch {
		case d.Size == 0 && d.Path == "":
			add("disk %q: give a size (a new disk) or a path (an existing one)", d.Name)
		case d.Size != 0 && d.Path != "":
			add("disk %q: a size makes a new disk and a path attaches an existing one: not both", d.Name)
		case d.Size < 0:
			add("disk %q: size must be positive", d.Name)
		case d.Size != 0 && d.ReadOnly:
			add("disk %q: a new empty disk cannot be read-only", d.Name)
		}
		switch d.Format {
		case "":
		case "raw", "qcow2":
			if d.Path == "" {
				add("disk %q: format only applies to a disk attached with a path (new disks are qcow2)", d.Name)
			}
		default:
			add("disk %q: format must be raw or qcow2, not %q", d.Name, d.Format)
		}
		if d.Path != "" {
			if !filepath.IsAbs(d.Path) || strings.ContainsAny(d.Path, "\n\x00") || filepath.Clean(d.Path) != d.Path {
				add("disk %q: path %q must be a clean absolute path", d.Name, d.Path)
			}
			if paths[d.Path] {
				add("disk %q: path %q is already attached as another disk", d.Name, d.Path)
			}
			paths[d.Path] = true
		}
	}
	if len(s.NICs) > MaxExtraNICs {
		add("at most %d extra network interfaces", MaxExtraNICs)
	}
	// The primary interface on the user network does not stop an extra one on it: each is a separate QEMU network with no
	// lease or tap to clash. A baryon network is joined once per instance.
	nets := map[string]bool{}
	if s.Network != "user" {
		nets[s.Network] = true
	}
	for i, n := range s.NICs {
		switch {
		case n.Network != "user" && !ValidName(n.Network):
			add("nic %d: network %q must be a network name or \"user\"", i, n.Network)
		case nets[n.Network]:
			add("nic %d: network %q is already used by another interface of this instance", i, n.Network)
		}
		nets[n.Network] = true
		if n.MAC != "" && !macRe.MatchString(n.MAC) {
			add("nic %d: mac %q must be lower-case aa:bb:cc:dd:ee:ff", i, n.MAC)
		}
	}
}

var macRe = regexp.MustCompile(`^[0-9a-f]{2}(:[0-9a-f]{2}){5}$`)

// DiskByName returns the extra disk called name.
func (s Spec) DiskByName(name string) (Disk, bool) {
	for _, d := range s.Disks {
		if d.Name == name {
			return d, true
		}
	}
	return Disk{}, false
}

func (d Disk) String() string {
	if d.Path != "" {
		return fmt.Sprintf("%s (%s)", d.Name, d.Path)
	}
	return fmt.Sprintf("%s (%s)", d.Name, d.Size)
}
