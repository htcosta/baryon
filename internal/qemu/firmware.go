package qemu

import (
	"os"
	"path/filepath"
	"strings"
)

// Firmware is a UEFI (OVMF/edk2) build: the read-only code and the template for a VM's own
// variable store. The two come as a pair and must be the same size, so they are always chosen together.
type Firmware struct {
	Code string
	Vars string
	// SecureVars is the variable-store template with keys enrolled, for VMs that boot with Secure Boot enforced.
	// Without it Secure Boot cannot be turned on: the plain template has no keys, which means no enforcement.
	SecureVars string
}

// SecureBootReady reports whether this firmware can run a VM with Secure Boot on: an SMM build of the code and a
// variable store that has keys enrolled.
func (f Firmware) SecureBootReady() bool {
	if !f.SMM() || f.SecureVars == "" {
		return false
	}
	fi, err := os.Stat(f.SecureVars)
	return err == nil && fi.Mode().IsRegular()
}

// SMM reports whether the code is a build that needs the machine's System Management Mode (the "secure" or
// "secboot" builds). That is also what lets a guest started on it have CPUs added while it runs, which a firmware
// without SMM cannot do: it would never set the new CPU up. Such a build with a variable store that has no keys
// enrolled boots anything, like the plain one, so it is the better default where there is a choice.
func (f Firmware) SMM() bool {
	b := strings.ToLower(filepath.Base(f.Code))
	return strings.Contains(b, "secure") || strings.Contains(b, "secboot")
}

// Usable reports whether both files exist.
func (f Firmware) Usable() bool {
	for _, p := range []string{f.Code, f.Vars} {
		if p == "" {
			return false
		}
		if fi, err := os.Stat(p); err != nil || !fi.Mode().IsRegular() {
			return false
		}
	}
	return true
}

// firmwareCandidates are where distributions put OVMF, newest layouts first. The "4M" builds are what
// current Debian, Ubuntu and Fedora ship; an older, smaller pair is a different size and must not be mixed in.
var firmwareCandidates = []Firmware{
	{"/usr/share/OVMF/OVMF_CODE_4M.secboot.fd", "/usr/share/OVMF/OVMF_VARS_4M.fd", "/usr/share/OVMF/OVMF_VARS_4M.ms.fd"},
	{"/usr/share/edk2/ovmf/OVMF_CODE.secboot.fd", "/usr/share/edk2/ovmf/OVMF_VARS.fd", "/usr/share/edk2/ovmf/OVMF_VARS.secboot.fd"},
	{"/usr/share/edk2/x64/OVMF_CODE.secboot.4m.fd", "/usr/share/edk2/x64/OVMF_VARS.4m.fd", "/usr/share/edk2/x64/OVMF_VARS.4m.secboot.fd"},
	{"/usr/share/qemu/edk2-x86_64-secure-code.fd", "/usr/share/qemu/edk2-x86_64-vars.fd", ""},
	{"/usr/share/OVMF/OVMF_CODE_4M.fd", "/usr/share/OVMF/OVMF_VARS_4M.fd", ""},
	{"/usr/share/edk2/ovmf/OVMF_CODE.fd", "/usr/share/edk2/ovmf/OVMF_VARS.fd", ""},
	{"/usr/share/edk2/x64/OVMF_CODE.4m.fd", "/usr/share/edk2/x64/OVMF_VARS.4m.fd", ""},
	{"/usr/share/edk2-ovmf/x64/OVMF_CODE.fd", "/usr/share/edk2-ovmf/x64/OVMF_VARS.fd", ""},
	{"/usr/share/OVMF/OVMF_CODE.fd", "/usr/share/OVMF/OVMF_VARS.fd", ""},
	{"/usr/share/qemu/edk2-x86_64-code.fd", "/usr/share/qemu/edk2-x86_64-vars.fd", ""},
}

// FindFirmware looks for a UEFI firmware pair: in the directories QEMU itself reads its data from
// (the -L option, where QEMU's own edk2 build lives), then in the usual distribution locations.
func FindFirmware(dataDirs ...string) (Firmware, bool) {
	var all []Firmware
	for _, d := range dataDirs { // QEMU's own build: the SMM-capable one first
		all = append(all, Firmware{Code: filepath.Join(d, "edk2-x86_64-secure-code.fd"), Vars: filepath.Join(d, "edk2-x86_64-vars.fd")},
			Firmware{Code: filepath.Join(d, "edk2-x86_64-code.fd"), Vars: filepath.Join(d, "edk2-x86_64-vars.fd")})
	}
	for _, f := range append(all, firmwareCandidates...) {
		if f.Usable() {
			return f, true
		}
	}
	return Firmware{}, false
}

// DataDirs returns the directories given with -L in QEMU's extra arguments.
func DataDirs(extra []string) []string {
	var dirs []string
	for i := 0; i < len(extra); i++ {
		switch a := extra[i]; {
		case a == "-L" && i+1 < len(extra):
			dirs = append(dirs, extra[i+1])
			i++
		case strings.HasPrefix(a, "-L") && len(a) > 2:
			dirs = append(dirs, a[2:])
		}
	}
	return dirs
}
