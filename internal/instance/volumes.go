package instance

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

// Volume is a directory or named volume of the host that appears inside a container.
type Volume struct {
	Source   string // an absolute host path (a bind mount), or the name of an engine-managed volume
	Target   string // an absolute path in the container
	ReadOnly bool
	// Label asks the engine to relabel the files for SELinux so the container may use them: "z" shares
	// them between containers, "Z" makes them private to this one. Needed on hosts that enforce SELinux (the
	// AlmaLinux family), harmless elsewhere.
	Label string
}

var volumeNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

// String is the form ParseVolume reads.
func (v Volume) String() string {
	s := v.Source + ":" + v.Target
	var opts []string
	if v.ReadOnly {
		opts = append(opts, "ro")
	}
	if v.Label != "" {
		opts = append(opts, v.Label)
	}
	if len(opts) > 0 {
		s += ":" + strings.Join(opts, ",")
	}
	return s
}

// ParseVolume reads SOURCE:TARGET[:OPTIONS], where SOURCE is an absolute host path or a volume name, TARGET an
// absolute path in the container, and OPTIONS a comma-separated list of ro, rw, z and Z.
func ParseVolume(s string) (Volume, error) {
	bad := func(why string) (Volume, error) {
		return Volume{}, fmt.Errorf("volume %q: %s (use SOURCE:TARGET[:ro][,z|Z], SOURCE an absolute path or a volume name)", s, why)
	}
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return bad("expected a source and a target")
	}
	v := Volume{Source: parts[0], Target: parts[1]}
	if strings.IndexByte(s, 0) >= 0 || strings.ContainsAny(s, "\n\r") {
		return bad("it contains a control character")
	}
	switch {
	case strings.HasPrefix(v.Source, "/"):
		if path.Clean(v.Source) != v.Source {
			return bad("the host path must be clean (no .., //, or trailing /)")
		}
	case volumeNameRe.MatchString(v.Source):
	default:
		return bad("the source must be an absolute path or a volume name")
	}
	if !strings.HasPrefix(v.Target, "/") || path.Clean(v.Target) != v.Target || v.Target == "/" {
		return bad("the target must be a clean absolute path other than /")
	}
	if len(parts) == 3 {
		rw := false
		for _, o := range strings.Split(parts[2], ",") {
			switch o {
			case "ro":
				v.ReadOnly = true
			case "rw":
				rw = true
			case "z", "Z":
				if v.Label != "" && v.Label != o {
					return bad("z and Z exclude each other")
				}
				v.Label = o
			default:
				return bad(fmt.Sprintf("unknown option %q", o))
			}
		}
		if rw && v.ReadOnly {
			return bad("ro and rw exclude each other")
		}
	}
	return v, nil
}

// VolumeMounts returns the parsed Volumes. Validate has checked them, so an entry that does not parse is skipped.
func (s Spec) VolumeMounts() []Volume {
	out := make([]Volume, 0, len(s.Volumes))
	for _, v := range s.Volumes {
		if p, err := ParseVolume(v); err == nil {
			out = append(out, p)
		}
	}
	return out
}

func validateVolumes(vols []string) []error {
	var errs []error
	targets := map[string]string{}
	for _, v := range vols {
		p, err := ParseVolume(v)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if prev, dup := targets[p.Target]; dup {
			errs = append(errs, fmt.Errorf("volume %q: %s is already a mount point of %q", v, p.Target, prev))
		}
		targets[p.Target] = v
	}
	if len(vols) > maxContainerArgs {
		errs = append(errs, fmt.Errorf("at most %d volumes", maxContainerArgs))
	}
	return errs
}
