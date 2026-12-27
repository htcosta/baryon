package manifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/htcosta/baryon/internal/instance"
)

const two = `
name: web1
image: debian-13
cpus: 2
memory: 2GiB
network: lab
autostart: true
state: running
cloud_init:
  ssh_keys:
    - ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHeyKLWHP3cOBRUqtuhn0i3wg9cgZWrLcVbBmb25qQbT me@laptop
  user_data: |
    #cloud-config
    packages: [htop]
---
name: micro1
kind: microvm
image: debian-13
linked: ignored
`

func TestParseReadsEveryDocument(t *testing.T) {
	rs, err := Parse(strings.NewReader(strings.Replace(two, "linked: ignored\n", "kernel: boot/vmlinuz\ninitrd: /abs/initrd\n", 1)), "x.yaml", "/srv/vms")
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 2 {
		t.Fatalf("got %d resources", len(rs))
	}
	w := rs[0]
	if w.Spec.Name != "web1" || w.Spec.CPUs != 2 || w.Spec.Memory != 2*instance.GiB || w.Spec.Network != "lab" || !w.Spec.Autostart || w.State != StateRunning {
		t.Errorf("web1 = %+v", w)
	}
	if ci := w.Spec.CloudInit; ci == nil || len(ci.SSHKeys) != 1 || !strings.HasPrefix(ci.UserData, "#cloud-config\n") {
		t.Errorf("cloud_init = %+v", ci)
	}
	m := rs[1]
	if m.Spec.Kind != instance.KindMicroVM || m.Spec.Kernel != "/srv/vms/boot/vmlinuz" || m.Spec.Initrd != "/abs/initrd" {
		t.Errorf("micro1 = %+v (relative paths follow the manifest, absolute ones stay)", m.Spec)
	}
	if m.Source != "x.yaml (document 2)" {
		t.Errorf("source = %q", m.Source)
	}
}

func TestParseRejectsMistakesAndNamesTheDocument(t *testing.T) {
	for name, tc := range map[string]struct{ doc, want string }{
		"unknown field": {"name: a\nimage: x\ncpu: 2\n", "field cpu not found"},
		"bad state":     {"name: a\nimage: x\nstate: paused\n", `state must be "running" or "stopped"`},
		"invalid spec":  {"name: A\nimage: x\n", "name"},
		"no source":     {"name: a\n", "image or iso is required"},
		"bad yaml":      {"name: [a\n", "yaml"},
		"bad cloud":     {"name: a\nimage: x\ncloud_init:\n  ssh_keys: [nope]\n", "ssh_keys[0]"},
		"bad size":      {"name: a\nimage: x\nmemory: lots\n", `invalid size "lots"`},
	} {
		_, err := Parse(strings.NewReader(tc.doc), "f.yaml", "/")
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "f.yaml") {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

func TestParseReportsAllBadDocumentsAndKeepsTheGoodOnes(t *testing.T) {
	rs, err := Parse(strings.NewReader("name: ok\nimage: x\n---\nname: A\nimage: x\n---\nname: b\n---\nname: fine\nimage: y\n"), "f.yaml", "/")
	if len(rs) != 2 || err == nil || !strings.Contains(err.Error(), "document 2") || !strings.Contains(err.Error(), "document 3") {
		t.Errorf("rs = %d, err = %v", len(rs), err)
	}
}

func TestParseSkipsEmptyDocuments(t *testing.T) {
	rs, err := Parse(strings.NewReader("---\n# nothing\n---\nname: a\nimage: x\n---\n"), "f.yaml", "/")
	if err != nil || len(rs) != 1 {
		t.Errorf("rs = %d, err = %v", len(rs), err)
	}
	if rs, err := Parse(strings.NewReader(""), "f.yaml", "/"); err != nil || len(rs) != 0 {
		t.Errorf("empty file: %d, %v", len(rs), err)
	}
}

func TestLoadFilesDirectoriesAndStdin(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "b.yml"), []byte("name: bb\nimage: x\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "a.yaml"), []byte("name: aa\niso: rel.iso\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("name: not-read\n"), 0o600)
	os.Mkdir(filepath.Join(dir, "sub"), 0o700)

	rs, err := Load([]string{dir, "-"}, strings.NewReader("name: cc\nimage: x\n"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range rs {
		names = append(names, r.Spec.Name)
	}
	if strings.Join(names, ",") != "aa,bb,cc" {
		t.Errorf("names = %v (directory files in name order, then stdin; other files ignored)", names)
	}
	if rs[0].Spec.ISO != filepath.Join(dir, "rel.iso") {
		t.Errorf("iso = %q", rs[0].Spec.ISO)
	}
	if rs[2].Source != "stdin" {
		t.Errorf("source = %q", rs[2].Source)
	}
}

func TestLoadErrors(t *testing.T) {
	dir := t.TempDir()
	one := filepath.Join(dir, "one.yaml")
	os.WriteFile(one, []byte("name: a\nimage: x\n"), 0o600)
	if _, err := Load([]string{one, one}, nil); err == nil || !strings.Contains(err.Error(), `instance "a" is already defined`) {
		t.Errorf("duplicate: %v", err)
	}
	if _, err := Load([]string{filepath.Join(dir, "missing.yaml")}, nil); err == nil {
		t.Error("missing file accepted")
	}
	empty := t.TempDir()
	if _, err := Load([]string{empty}, nil); err == nil || !strings.Contains(err.Error(), "no .yaml") {
		t.Errorf("empty directory: %v", err)
	}
}

func TestMarshalRoundTrips(t *testing.T) {
	in := []instance.Spec{
		{Name: "web1", Kind: instance.KindVM, Image: "debian-13", CPUs: 2, Memory: 2 * instance.GiB, Network: "lab",
			CloudInit: &instance.CloudInit{UserData: "#cloud-config\nhostname: x\n", SSHKeys: []string{"ssh-ed25519 AAAA me"}}},
		{Name: "micro1", Kind: instance.KindMicroVM, Image: "debian-13", Kernel: "/k", Initrd: "/i", Cmdline: "console=ttyS0", Autostart: true},
	}
	b, err := Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	rs, err := Parse(strings.NewReader(string(b)), "out.yaml", "/")
	if err != nil || len(rs) != 2 {
		t.Fatalf("%v\n%s", err, b)
	}
	for i := range in {
		got, _ := Marshal([]instance.Spec{rs[i].Spec})
		want, _ := Marshal([]instance.Spec{in[i]})
		if string(got) != string(want) {
			t.Errorf("doc %d changed:\n%s\nwant\n%s", i, got, want)
		}
	}
}
