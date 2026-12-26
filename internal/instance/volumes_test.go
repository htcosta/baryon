package instance

import "testing"

func TestParseVolume(t *testing.T) {
	for in, want := range map[string]Volume{
		"/srv/data:/data":    {Source: "/srv/data", Target: "/data"},
		"/srv/data:/data:ro": {Source: "/srv/data", Target: "/data", ReadOnly: true},
		"/srv/data:/data:rw": {Source: "/srv/data", Target: "/data"},
		"pgdata:/var/lib/pg": {Source: "pgdata", Target: "/var/lib/pg"},
		"/srv/x:/x:ro,Z":     {Source: "/srv/x", Target: "/x", ReadOnly: true, Label: "Z"},
		"/srv/x:/x:z":        {Source: "/srv/x", Target: "/x", Label: "z"},
	} {
		got, err := ParseVolume(in)
		if err != nil || got != want {
			t.Errorf("%s = %+v, %v; want %+v", in, got, err, want)
			continue
		}
		if again, err := ParseVolume(got.String()); err != nil || again != got {
			t.Errorf("%s: %q does not read back: %+v, %v", in, got.String(), again, err)
		}
	}
}

func TestParseVolumeRefusals(t *testing.T) {
	for _, in := range []string{
		"", "/srv", "/srv:", ":/data", "relative/dir:/data", "../x:/data", "/srv/../etc:/data", "/srv//x:/data", "/srv/x/:/data",
		"/srv:data", "/srv:/", "/srv:/a/../b", "/srv:/data:", "/srv:/data:bogus", "/srv:/data:ro,rw", "/srv:/data:z,Z", "/a:/b:ro:extra",
		"has space:/data", "-lead:/data", "/srv:/da\x00ta", "a\nb:/data",
	} {
		if _, err := ParseVolume(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestVolumesAreOnlyForContainersAndTargetsAreUnique(t *testing.T) {
	c := Spec{Name: "c1", Kind: KindContainer, Image: "alpine:3", Volumes: []string{"/srv/a:/data", "b:/cache:ro"}}.WithDefaults()
	if err := c.Validate(); err != nil {
		t.Fatalf("valid: %v", err)
	}
	c.Volumes = []string{"/srv/a:/data", "/srv/b:/data"}
	if err := c.Validate(); err == nil {
		t.Error("two volumes on one mount point accepted")
	}
	c.Volumes = []string{"nonsense"}
	if err := c.Validate(); err == nil {
		t.Error("a malformed volume accepted")
	}
	vm := Spec{Name: "web", Image: "debian-13", Volumes: []string{"/srv/a:/data"}}.WithDefaults()
	if err := vm.Validate(); err == nil {
		t.Error("a VM was given a volume")
	}
}
