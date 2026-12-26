package cli

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/htcosta/bunk/internal/instance"
	"github.com/htcosta/bunk/internal/ui"
	"github.com/htcosta/bunk/internal/vm"
)

// describe is the readable form of `bunk info`: what the instance is, what it has and how to reach it. The raw record
// is `bunk info -o yaml`.
func describe(u ui.UI, i *vm.Info, now time.Time) string {
	var b strings.Builder
	what := string(i.Kind)
	if src := sourceOf(i); src != "" {
		what += " · " + src
	}
	if i.Firmware != "" {
		what += " · " + i.Firmware
	}
	fmt.Fprintf(&b, "%s  %s  %s\n", u.Bold(u.Cyan(i.Name)), u.State(string(i.State)), u.Dim(what))
	rule := "─"
	if !u.Unicode {
		rule = "-"
	}
	fmt.Fprintf(&b, "%s\n", u.Dim(strings.Repeat(rule, 60)))

	row := func(label string, lines ...string) {
		for n, l := range lines {
			if n == 0 {
				fmt.Fprintf(&b, "%s%s\n", u.Dim(fmt.Sprintf("%-11s", label)), l)
			} else {
				fmt.Fprintf(&b, "%-11s%s\n", "", l)
			}
		}
	}

	var res []string
	if i.CPUs != 0 {
		c := fmt.Sprintf("%d CPU", i.CPUs)
		if i.MaxCPUs > i.CPUs {
			c += u.Dim(fmt.Sprintf(" (up to %d)", i.MaxCPUs))
		}
		res = append(res, c)
	}
	if i.Memory != 0 {
		m := i.Memory.String()
		if i.MaxMemory > i.Memory {
			m += u.Dim(" (up to " + i.MaxMemory.String() + ")")
		}
		res = append(res, m)
	}
	if i.Disk != 0 {
		res = append(res, "disk "+i.Disk.String())
	}
	if len(res) > 0 {
		row("Resources", strings.Join(res, u.Dim(" · ")))
	}

	if i.Network != "" {
		n := u.Cyan(i.Network)
		if i.IP != "" {
			n += "  " + u.Cyan(i.IP)
		}
		if i.MAC != "" {
			n += "  " + u.Dim(i.MAC)
		}
		lines := []string{n}
		for _, nic := range i.NICs {
			lines = append(lines, u.Dim("+ ")+u.Cyan(nic.Network)+"  "+u.Dim(nic.MAC))
		}
		row("Network", lines...)
	}
	if len(i.Ports) > 0 {
		row("Ports", strings.Join(i.Ports, u.Dim(", ")))
	}
	if len(i.Volumes) > 0 {
		row("Volumes", i.Volumes...)
	}
	if len(i.Disks) > 0 {
		var ds []string
		for _, d := range i.Disks {
			s := d.Name
			switch {
			case d.Path != "":
				s += " " + u.Dim(d.Path)
			case d.Size != 0:
				s += " " + u.Dim(d.Size.String())
			}
			if d.ReadOnly {
				s += u.Dim(" (read-only)")
			}
			ds = append(ds, s)
		}
		row("Disks", strings.Join(ds, u.Dim(" · ")))
	}
	if i.Media != "" {
		row("CD-ROM", filepath.Base(i.Media))
	}

	var feats []string
	for _, f := range []struct {
		on   bool
		name string
	}{{i.Display == instance.DisplayWindow, "window"}, {i.SecureBoot, "secure boot"}, {i.TPM, "TPM 2.0"}, {i.Agent, "guest agent"}, {i.Autostart, "autostart"}} {
		if f.on {
			feats = append(feats, f.name)
		}
	}
	if len(feats) > 0 {
		row("Features", strings.Join(feats, u.Dim(" · ")))
	}

	if i.Kind != instance.KindContainer {
		access := []string{u.Cyan("bunk console " + i.Name)}
		if i.State == vm.StateRunning {
			if _, _, ok := sshAddr(i); ok {
				access = append([]string{u.Cyan("bunk ssh " + i.Name)}, access...)
			}
			if i.Agent {
				access = append(access, u.Cyan("bunk exec "+i.Name))
			}
		}
		row("Access", strings.Join(access, u.Dim("  ·  ")))
	} else {
		row("Access", u.Cyan("bunk exec "+i.Name+" sh")+u.Dim("  ·  ")+u.Cyan("bunk logs "+i.Name))
	}
	if i.PID != 0 {
		row("PID", fmt.Sprint(i.PID))
	}
	if !i.CreatedAt.IsZero() {
		row("Created", ui.Age(int64(now.Sub(i.CreatedAt).Seconds()))+" ago")
	}
	if len(i.Pending) > 0 {
		fmt.Fprintf(&b, "%s%s\n", u.Yellow(fmt.Sprintf("%-11s", "Pending")), u.Yellow("! "+strings.Join(i.Pending, ", ")+": applies at the next start"))
	}
	return b.String()
}

// sourceOf is what an instance was made from, as the list and the description show it.
func sourceOf(i *vm.Info) string {
	if i.ISO != "" {
		src := "iso:" + filepath.Base(i.ISO)
		if !i.ISOAttached {
			src += " (installed)"
		}
		return src
	}
	return i.Image
}
