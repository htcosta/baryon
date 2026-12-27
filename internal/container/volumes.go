package container

import (
	"regexp"

	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/podman"
)

// anonymousName is how Podman name a volume they made themselves, for an image's VOLUME line: 64 hex digits. A volume
// the user named (in the spec's volumes) never looks like it.
var anonymousName = regexp.MustCompile(`^[0-9a-f]{64}$`)

// anonymousVolumes returns the binds that give a new container the anonymous volumes of the one it replaces ("name:target"),
// except where the spec itself now mounts something at that target. When a spec change makes the container again (an
// environment variable, a port), the data of a database would otherwise stay behind in a volume nobody uses.
func anonymousVolumes(old *podman.Container, spec instance.Spec) []string {
	taken := map[string]bool{}
	for _, v := range spec.VolumeMounts() {
		taken[v.Target] = true
	}
	var binds []string
	for _, mt := range old.Mounts {
		if mt.Type == "volume" && anonymousName.MatchString(mt.Name) && mt.Destination != "" && !taken[mt.Destination] {
			binds = append(binds, mt.Name+":"+mt.Destination)
		}
	}
	return binds
}
