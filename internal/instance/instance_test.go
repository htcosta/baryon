package instance

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

func TestParseSize(t *testing.T) {
	for in, want := range map[string]Size{
		"0": 0, "512": 512, "512B": 512, "1KiB": KiB, "64MiB": 64 * MiB, "2GiB": 2 * GiB,
		"2 GiB": 2 * GiB, "20G": 20 * GiB, "1T": TiB, "  3M ": 3 * MiB,
	} {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "GiB", "-1GiB", "1.5GiB", "two", "1XiB", "9999999999TiB"} {
		if _, err := ParseSize(in); err == nil {
			t.Errorf("ParseSize(%q) should fail", in)
		}
	}
}

func TestSizeStringRoundTrips(t *testing.T) {
	for in, want := range map[Size]string{0: "0B", 100: "100B", KiB: "1KiB", 1536 * MiB: "1536MiB", 2 * GiB: "2GiB", 3 * TiB: "3TiB", 1025 * KiB: "1025KiB"} {
		if got := in.String(); got != want {
			t.Errorf("%d.String() = %q, want %q", in, got, want)
		}
		if back, err := ParseSize(in.String()); err != nil || back != in {
			t.Errorf("round trip of %d gave %d, %v", in, back, err)
		}
	}
	if got := (Size(MiB + 1)).MiB(); got != 2 {
		t.Errorf("MiB() must round up, got %d", got)
	}
}

func TestSpecYAMLMatchesTheRequirementsExample(t *testing.T) {
	var s Spec
	dec := yaml.NewDecoder(strings.NewReader("name: web1\nkind: vm\nimage: debian-13\ncpus: 2\nmemory: 2GiB\ndisk: 20GiB\nclone: linked\nautostart: true\n"))
	dec.KnownFields(true)
	if err := dec.Decode(&s); err != nil {
		t.Fatal(err)
	}
	want := Spec{Name: "web1", Kind: KindVM, Image: "debian-13", CPUs: 2, Memory: 2 * GiB, Disk: 20 * GiB, Clone: CloneLinked, Autostart: true}
	if !reflect.DeepEqual(s, want) {
		t.Errorf("got %+v, want %+v", s, want)
	}
	out, err := yaml.Marshal(s)
	if err != nil || !strings.Contains(string(out), "memory: 2GiB") || !strings.Contains(string(out), "disk: 20GiB") {
		t.Errorf("marshaled: %s, %v", out, err)
	}
	var bad Spec
	if err := yaml.Unmarshal([]byte("memory: lots\n"), &bad); err == nil || !strings.Contains(err.Error(), "invalid size") {
		t.Errorf("bad size err = %v", err)
	}
}

func validVM() Spec { return Spec{Name: "web1", Image: "debian-13"}.WithDefaults() }
func validMicro() Spec {
	return Spec{Name: "m1", Kind: KindMicroVM, Image: "debian-13", Kernel: "/k"}.WithDefaults()
}

func TestWithDefaults(t *testing.T) {
	s := Spec{Name: "a", Image: "x"}.WithDefaults()
	if s.Kind != KindVM || s.CPUs != 1 || s.Memory != GiB || s.Clone != CloneFull || s.Disk != 0 {
		t.Errorf("defaults = %+v", s)
	}
	iso := Spec{Name: "a", ISO: "/i.iso"}.WithDefaults()
	if iso.Disk != DefaultDisk || iso.Clone != "" {
		t.Errorf("iso defaults = %+v: an ISO install needs a disk size and has nothing to clone", iso)
	}
	if kept := (Spec{Name: "a", Image: "x", CPUs: 4, Memory: 8 * GiB}.WithDefaults()); kept.CPUs != 4 || kept.Memory != 8*GiB {
		t.Errorf("explicit values were overridden: %+v", kept)
	}
	if err := validVM().Validate(); err != nil {
		t.Errorf("valid VM: %v", err)
	}
	if err := validMicro().Validate(); err != nil {
		t.Errorf("valid microVM: %v", err)
	}
}

func TestValidateRejects(t *testing.T) {
	tests := []struct {
		name   string
		spec   Spec
		mutate func(*Spec)
		want   string
	}{
		{"empty name", validVM(), func(s *Spec) { s.Name = "" }, "name"},
		{"uppercase name", validVM(), func(s *Spec) { s.Name = "Web" }, "name"},
		{"path in name", validVM(), func(s *Spec) { s.Name = "../etc" }, "name"},
		{"unknown kind", validVM(), func(s *Spec) { s.Kind = "jail" }, "kind must be"},
		{"no source", validVM(), func(s *Spec) { s.Image = "" }, "image or iso is required"},
		{"both sources", validVM(), func(s *Spec) { s.ISO = "/i.iso" }, "mutually exclusive"},
		{"relative iso", validVM(), func(s *Spec) { s.Image = ""; s.ISO = "i.iso"; s.Clone = "" }, "absolute"},
		{"clone without image", validVM(), func(s *Spec) { s.Image = ""; s.ISO = "/i.iso" }, "clone only applies"},
		{"bad clone", validVM(), func(s *Spec) { s.Clone = "snapshot" }, "clone must be"},
		{"too many cpus", validVM(), func(s *Spec) { s.CPUs = 1000 }, "cpus"},
		{"tiny memory", validVM(), func(s *Spec) { s.Memory = MiB }, "memory"},
		{"negative disk", validVM(), func(s *Spec) { s.Disk = -1 }, "disk"},
		{"kernel on a VM", validVM(), func(s *Spec) { s.Kernel = "/k" }, "only for microVMs"},
		{"microvm without kernel or image", validMicro(), func(s *Spec) { s.Kernel, s.Image = "", "" }, "kernel is required"},
		{"microvm with iso", validMicro(), func(s *Spec) { s.Image = ""; s.ISO = "/i.iso"; s.Clone = "" }, "cannot be installed from an ISO"},
		{"relative kernel", validMicro(), func(s *Spec) { s.Kernel = "k" }, "absolute"},
		{"bad network name", validVM(), func(s *Spec) { s.Network = "Bad Net" }, "network"},
		{"newline in cmdline", validMicro(), func(s *Spec) { s.Cmdline = "a\nb" }, "control character"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.spec
			tc.mutate(&s)
			if err := s.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func newInstance(name string) *Instance {
	return &Instance{
		Spec: Spec{Name: name, Kind: KindVM, Image: "debian-13", CPUs: 2, Memory: 2 * GiB, Clone: CloneFull},
		MAC:  "52:54:00:12:34:56", ImageTag: "5edd72927351",
		CreatedAt: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC), ISOAttached: true,
	}
}

func TestStoreRoundTrip(t *testing.T) {
	st := &Store{Root: t.TempDir()}
	want := newInstance("web1")
	if err := st.Create(want); err != nil {
		t.Fatal(err)
	}
	got, err := st.Get("web1")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
	got.ISOAttached = false
	if err := st.Save(got); err != nil {
		t.Fatal(err)
	}
	if again, _ := st.Get("web1"); again.ISOAttached {
		t.Error("Save did not persist the change")
	}
	raw, _ := os.ReadFile(filepath.Join(st.Root, "instances", "web1", "instance.yaml"))
	for _, want := range []string{"name: web1", "memory: 2GiB", `mac: "52:54:00:12:34:56"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("instance.yaml lacks %q:\n%s", want, raw)
		}
	}
}

func TestStoreCreateTwiceFails(t *testing.T) {
	st := &Store{Root: t.TempDir()}
	if err := st.Create(newInstance("a")); err != nil {
		t.Fatal(err)
	}
	if err := st.Create(newInstance("a")); !errors.Is(err, ErrExists) {
		t.Errorf("err = %v, want ErrExists", err)
	}
}

func TestStoreConcurrentCreateHasOneWinner(t *testing.T) {
	st := &Store{Root: t.TempDir()}
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if st.Create(newInstance("race")) == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Errorf("%d creators succeeded, want exactly 1", wins)
	}
}

func TestStoreNotFoundAndDelete(t *testing.T) {
	st := &Store{Root: t.TempDir()}
	if _, err := st.Get("nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get err = %v", err)
	}
	if err := st.Delete("nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Delete err = %v", err)
	}
	st.Create(newInstance("a"))
	dir, _ := st.Dir("a")
	os.WriteFile(filepath.Join(dir, "disk.qcow2"), []byte("x"), 0o644)
	if err := st.Delete("a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("Delete must remove the instance's disk and all other files too")
	}
}

func TestStoreRefusesHostileNames(t *testing.T) {
	root := t.TempDir()
	st := &Store{Root: filepath.Join(root, "bunk")}
	victim := filepath.Join(root, "victim")
	os.MkdirAll(victim, 0o755)
	os.WriteFile(filepath.Join(victim, "instance.yaml"), []byte("x"), 0o644)
	for _, name := range []string{"../victim", "..", ".", "a/b", "/etc", "", "A"} {
		if _, err := st.Dir(name); err == nil {
			t.Errorf("Dir(%q) should fail", name)
		}
		if _, err := st.Get(name); err == nil {
			t.Errorf("Get(%q) should fail", name)
		}
		if err := st.Delete(name); err == nil {
			t.Errorf("Delete(%q) should fail", name)
		}
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatal("a hostile name deleted something outside the store")
	}
}

func TestStoreListSortedAndReportsCorruption(t *testing.T) {
	st := &Store{Root: t.TempDir()}
	if got, err := st.List(); err != nil || got != nil {
		t.Fatalf("empty store: %v, %v", got, err)
	}
	for _, n := range []string{"zeta", "alpha", "mid"} {
		st.Create(newInstance(n))
	}
	got, err := st.List()
	if err != nil || len(got) != 3 || got[0].Name != "alpha" || got[2].Name != "zeta" {
		t.Fatalf("List = %v, %v", got, err)
	}

	// A corrupt instance must be reported, but must not hide the healthy ones.
	dir, _ := st.Dir("mid")
	os.WriteFile(filepath.Join(dir, "instance.yaml"), []byte("name: mid\nbogus_field: 1\n"), 0o644)
	got, err = st.List()
	if err == nil || !strings.Contains(err.Error(), "bogus_field") || len(got) != 2 {
		t.Errorf("List = %d instances, err = %v", len(got), err)
	}
	// A name that disagrees with its directory is refused (copy-paste or tampering).
	os.WriteFile(filepath.Join(dir, "instance.yaml"), []byte("name: other\nkind: vm\n"), 0o644)
	if _, err := st.Get("mid"); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Errorf("Get err = %v", err)
	}
}

func TestSizeJSON(t *testing.T) {
	out, err := json.Marshal(Spec{Name: "a", Memory: 2 * GiB, Disk: 20 * GiB})
	if err != nil || !strings.Contains(string(out), `"memory":"2GiB"`) || !strings.Contains(string(out), `"disk":"20GiB"`) {
		t.Fatalf("marshal = %s, %v", out, err)
	}
	var s Spec
	for in, want := range map[string]Size{
		`{"memory":"512MiB"}`: 512 * MiB, `{"memory":"2 GiB"}`: 2 * GiB, `{"memory":1048576}`: MiB, `{"memory":null}`: 0,
	} {
		s = Spec{}
		if err := json.Unmarshal([]byte(in), &s); err != nil || s.Memory != want {
			t.Errorf("%s -> %d, %v; want %d", in, s.Memory, err, want)
		}
	}
	for _, in := range []string{`{"memory":"lots"}`, `{"memory":-1}`, `{"memory":true}`, `{"memory":[1]}`} {
		if err := json.Unmarshal([]byte(in), &Spec{}); err == nil {
			t.Errorf("%s should fail", in)
		}
	}
}
func TestInstanceFilesArePrivate(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	if err := s.Create(&Instance{Spec: Spec{Name: "web1", Kind: KindVM, Image: "x"}, MAC: "52:54:00:00:00:01"}); err != nil {
		t.Fatal(err)
	}
	dir, _ := s.Dir("web1")
	for path, want := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, "instance.yaml"): 0o600} {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: %v, %v; want %v", path, fi, err, want)
		}
	}
}

func TestHardenFixesInstancesMadeWorldReadable(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	s.Create(&Instance{Spec: Spec{Name: "old", Kind: KindVM, Image: "x"}, MAC: "52:54:00:00:00:01"})
	dir, _ := s.Dir("old")
	os.Chmod(dir, 0o755)
	os.Chmod(filepath.Join(dir, "instance.yaml"), 0o644)
	if err := s.Harden(); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Errorf("dir mode = %v", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(filepath.Join(dir, "instance.yaml")); fi.Mode().Perm() != 0o600 {
		t.Errorf("file mode = %v", fi.Mode().Perm())
	}
	if err := (&Store{Root: t.TempDir()}).Harden(); err != nil {
		t.Errorf("no instances yet: %v", err)
	}
}

func validContainer() Spec {
	return Spec{Name: "db1", Kind: KindContainer, Image: "docker.io/library/postgres:17", Env: []string{"POSTGRES_PASSWORD=x"}, Command: []string{"postgres", "-c", "fsync=on"}}
}

func TestContainerDefaultsDoNotGiveItAVMsLimits(t *testing.T) {
	s := validContainer().WithDefaults()
	if s.CPUs != 0 || s.Memory != 0 || s.Network != NetworkEngine || s.Clone != "" {
		t.Fatalf("got %+v", s)
	}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	s.CPUs, s.Memory = 2, 512*MiB
	if err := s.Validate(); err != nil {
		t.Fatalf("limits: %v", err)
	}
}

func TestContainerValidationRefusesWhatIsNotAContainersBusiness(t *testing.T) {
	for name, tc := range map[string]struct {
		mut  func(*Spec)
		want string
	}{
		"no image":       {func(s *Spec) { s.Image = "" }, "image is required"},
		"spaces":         {func(s *Spec) { s.Image = "nginx latest" }, "not a valid image reference"},
		"iso":            {func(s *Spec) { s.ISO = "/x.iso" }, "iso is not for containers"},
		"disk":           {func(s *Spec) { s.Disk = GiB }, "disk is not for containers"},
		"clone":          {func(s *Spec) { s.Clone = CloneLinked }, "clone is not for containers"},
		"kernel":         {func(s *Spec) { s.Kernel = "/k" }, "kernel is not for containers"},
		"cloud-init":     {func(s *Spec) { s.CloudInit = &CloudInit{} }, "cloud_init is not for containers"},
		"agent":          {func(s *Spec) { s.Agent = true }, "agent is not for containers"},
		"user network":   {func(s *Spec) { s.Network = "user" }, "bunk nat network by name"},
		"bad network":    {func(s *Spec) { s.Network = "Not A Name" }, "bunk nat network by name"},
		"negative cpus":  {func(s *Spec) { s.CPUs = -1 }, "cpus must be"},
		"too many cpus":  {func(s *Spec) { s.CPUs = 513 }, "cpus must be"},
		"tiny memory":    {func(s *Spec) { s.Memory = MiB }, "memory must be at least 6MiB"},
		"bad env":        {func(s *Spec) { s.Env = []string{"NOEQUALS"} }, "KEY=value"},
		"empty env key":  {func(s *Spec) { s.Env = []string{"=x"} }, "KEY=value"},
		"nul in command": {func(s *Spec) { s.Command = []string{"a\x00"} }, "NUL"},
		"too much env":   {func(s *Spec) { s.Env = make([]string, maxContainerArgs+1) }, "at most"},
	} {
		s := validContainer().WithDefaults()
		tc.mut(&s)
		if err := s.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
	}
}

func TestAContainerMayJoinABunkNetworkByName(t *testing.T) {
	s := validContainer().WithDefaults()
	s.Network = "default"
	if err := s.Validate(); err != nil {
		t.Fatalf("a container on a bunk network: %v", err)
	}
}

func TestCommandAndEnvAreOnlyForContainers(t *testing.T) {
	s := validVM()
	s.Command = []string{"x"}
	if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "only for containers") {
		t.Fatalf("got %v", err)
	}
}

func TestAnISOInstallGetsADefaultDisk(t *testing.T) {
	if iso := (Spec{Name: "inst1", ISO: "/isos/debian.iso"}).WithDefaults(); iso.Disk != DefaultDisk {
		t.Fatalf("got %+v", iso)
	}
}

// vnc: true no longer means anything. A manifest that says it is told so, and a stored record that has it still loads.
func TestTheRemovedVNCFieldIsRefusedInAManifestAndToleratedInAStoredRecord(t *testing.T) {
	s := validVM()
	s.RemovedVNC = true
	if err := s.WithDefaults().Validate(); err == nil || !strings.Contains(err.Error(), "vnc was removed") {
		t.Errorf("a spec with vnc: %v", err)
	}
	st := &Store{Root: t.TempDir()}
	if err := st.Create(newInstance("old1")); err != nil {
		t.Fatal(err)
	}
	dir, _ := st.Dir("old1")
	p := filepath.Join(dir, specFile)
	b, _ := os.ReadFile(p)
	if err := os.WriteFile(p, append(b, []byte("vnc: true\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := st.Get("old1")
	if err != nil || got.RemovedVNC {
		t.Fatalf("a record with vnc: true: %v (flag %v)", err, got != nil && got.RemovedVNC)
	}
}

func TestHeadroomSettingsAreValidated(t *testing.T) {
	vmSpec := func(mut func(*Spec)) error {
		s := Spec{Name: "web", Image: "debian-13", CPUs: 4, Memory: 4 * GiB}.WithDefaults()
		mut(&s)
		return s.Validate()
	}
	if err := vmSpec(func(s *Spec) { s.MaxCPUs, s.MaxMemory = 16, 32*GiB }); err != nil {
		t.Errorf("valid: %v", err)
	}
	for name, mut := range map[string]func(*Spec){
		"max cpus below cpus":     func(s *Spec) { s.MaxCPUs = 2 },
		"max memory below memory": func(s *Spec) { s.MaxMemory = GiB },
		"absurd max cpus":         func(s *Spec) { s.MaxCPUs = 100000 },
		"on a microvm":            func(s *Spec) { s.Kind, s.Kernel, s.MaxCPUs = KindMicroVM, "/k", 8 },
	} {
		if err := vmSpec(mut); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
