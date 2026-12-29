package image

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/ext4/ext4test"
)

// gptDisk lays file systems out as GPT partitions 1 MiB apart; a nil entry leaves that slot empty.
func gptDisk(fs ...[]byte) []byte {
	const mib = 1 << 20
	disk := make([]byte, (len(fs)+2)*mib)
	copy(disk[512:], "EFI PART")
	le := binary.LittleEndian
	le.PutUint64(disk[512+72:], 2) // entries start at LBA 2
	le.PutUint32(disk[512+80:], 128)
	le.PutUint32(disk[512+84:], 128)
	for i, data := range fs {
		if data == nil {
			continue
		}
		e := disk[1024+i*128:]
		e[0] = 1 // a non-zero type GUID marks the slot as used
		le.PutUint64(e[32:], uint64((i+1)*mib/sectorSize))
		copy(disk[(i+1)*mib:], data)
	}
	return disk
}

func rootWithKernels(t *testing.T, versions ...string) []byte {
	b := ext4test.New(t)
	boot := b.Dir(ext4test.Root, "boot")
	for _, v := range versions {
		b.File(boot, "vmlinuz-"+v, []byte("kernel "+v))
		b.File(boot, "initrd.img-"+v, []byte("initrd "+v))
	}
	b.File(boot, "vmlinuz-9.9.9.hmac", []byte("not a kernel"))
	b.Dir(ext4test.Root, "etc")
	return b.Bytes()
}

func TestTheNewestKernelAndItsInitrdAreCopiedOut(t *testing.T) {
	disk := gptDisk(rootWithKernels(t, "6.1.9-cloud", "6.12.2-cloud", "6.2.0-cloud"))
	dir := t.TempDir()
	b, err := findBoot(bytes.NewReader(disk), dir)
	if err != nil {
		t.Fatal(err)
	}
	if b.Version != "6.12.2-cloud" || b.RootPart != 1 || b.Kernel != kernelFile || b.Initrd != initrdFile {
		t.Fatalf("boot = %+v", b)
	}
	for file, want := range map[string]string{kernelFile: "kernel 6.12.2-cloud", initrdFile: "initrd 6.12.2-cloud"} {
		got, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v; want %q", file, got, err, want)
		}
		if fi, _ := os.Stat(filepath.Join(dir, file)); fi.Mode().Perm() != 0o444 {
			t.Fatalf("%s is %v: stored images are read-only", file, fi.Mode().Perm())
		}
	}
}

func TestAKernelWithoutVirtioMMIOIsNotGivenToAMicroVM(t *testing.T) {
	for config, want := range map[string]bool{"# CONFIG_VIRTIO_MMIO is not set\n": true, "CONFIG_VIRTIO_MMIO=m\n": false, "": false} {
		fs := ext4test.New(t)
		boot := fs.Dir(ext4test.Root, "boot")
		fs.File(boot, "vmlinuz-5.14.0", []byte("k"))
		if config != "" {
			fs.File(boot, "config-5.14.0", []byte("CONFIG_VIRTIO_BLK=m\n"+config))
		}
		b, err := findBoot(bytes.NewReader(gptDisk(fs.Bytes())), t.TempDir())
		if err != nil || b.NoMMIO != want {
			t.Fatalf("config %q: boot = %+v, %v", config, b, err)
		}
	}
}

func TestASeparateBootPartitionIsFoundAndTheRootIsTheOneWithEtc(t *testing.T) {
	bootFS := ext4test.New(t)
	bootFS.File(ext4test.Root, "vmlinuz-6.1.0", []byte("k"))
	bootFS.File(ext4test.Root, "initrd.img-6.1.0", []byte("i"))
	root := ext4test.New(t)
	root.Dir(ext4test.Root, "etc")
	b, err := findBoot(bytes.NewReader(gptDisk(bootFS.Bytes(), root.Bytes())), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if b.RootPart != 2 || b.Version != "6.1.0" {
		t.Fatalf("boot = %+v", b)
	}
}

func TestAnEmptyGPTSlotKeepsPartitionNumbers(t *testing.T) {
	b, err := findBoot(bytes.NewReader(gptDisk(nil, rootWithKernels(t, "6.1.0"))), t.TempDir())
	if err != nil || b.RootPart != 2 {
		t.Fatalf("boot = %+v, %v: the kernel names partitions by slot", b, err)
	}
}

func TestADiskWithoutAPartitionTableIsOneFileSystem(t *testing.T) {
	b, err := findBoot(bytes.NewReader(rootWithKernels(t, "6.1.0")), t.TempDir())
	if err != nil || b.RootPart != 0 {
		t.Fatalf("boot = %+v, %v", b, err)
	}
	if got := (BootFiles{RootPart: b.RootPart}).Cmdline(); got != "console=ttyS0 root=/dev/vda rootwait ro" {
		t.Fatalf("cmdline = %q", got)
	}
}

func TestAKernellessImageSaysSo(t *testing.T) {
	root := ext4test.New(t)
	root.Dir(ext4test.Root, "etc")
	_, err := findBoot(bytes.NewReader(gptDisk(root.Bytes(), []byte("not ext4 at all"))), t.TempDir())
	if err == nil {
		t.Fatal("expected an error")
	}
	t.Log(err)
}

func TestAKernelWithoutAnInitrdIsStillUsable(t *testing.T) {
	b := ext4test.New(t)
	b.File(b.Dir(ext4test.Root, "boot"), "vmlinuz-6.1.0", []byte("k"))
	got, err := findBoot(bytes.NewReader(gptDisk(b.Bytes())), t.TempDir())
	if err != nil || got.Initrd != "" {
		t.Fatalf("boot = %+v, %v", got, err)
	}
}

func TestGPTWithAbsurdSizesIsRefused(t *testing.T) {
	disk := gptDisk()
	binary.LittleEndian.PutUint32(disk[512+80:], 1<<30)
	if _, err := partitions(bytes.NewReader(disk)); err == nil {
		t.Fatal("a GPT with a billion entries must not be walked")
	}
}

func TestKernelVersionsOrderByTheirNumbers(t *testing.T) {
	for _, c := range []struct{ lo, hi string }{
		{"6.1.9", "6.12.2"}, {"6.12.2", "6.12.10"}, {"5.10.0-1-amd64", "6.1.0-1-amd64"}, {"6.1", "6.1.1"},
		{"5.14.0-503.el9.x86_64", "5.14.0-611.el9.x86_64"},
	} {
		if !versionLess(c.lo, c.hi) || versionLess(c.hi, c.lo) {
			t.Errorf("%s should sort before %s", c.lo, c.hi)
		}
	}
}

func TestBootFilesNeedAnExtractedKernel(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	dir := filepath.Join(s.imagesDir(), "deb", "abc")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, diskFile), []byte("x"), 0o644)
	writeMeta(dir, &Meta{Name: "deb", Tag: "abc", BootNote: "no kernel found"})
	if _, err := s.BootFiles("deb", ""); err == nil || !bytes.Contains([]byte(err.Error()), []byte("no kernel found")) {
		t.Fatalf("err = %v: it should say why", err)
	}
	writeMeta(dir, &Meta{Name: "deb", Tag: "abc", Boot: &Boot{Version: "6.1", Kernel: kernelFile, Initrd: initrdFile, RootPart: 1}})
	bf, err := s.BootFiles("deb", "")
	if err != nil || bf.Kernel != filepath.Join(dir, kernelFile) || bf.Initrd != filepath.Join(dir, initrdFile) || bf.RootPart != 1 {
		t.Fatalf("bf = %+v, %v", bf, err)
	}
	if bf.Cmdline() != "console=ttyS0 root=/dev/vda1 rootwait ro" {
		t.Fatalf("cmdline = %q", bf.Cmdline())
	}
}

func TestAnInstanceGetsTheKernelOfItsOwnImageVersion(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	for _, tag := range []string{"old", "new"} {
		dir := filepath.Join(s.imagesDir(), "deb", tag)
		os.MkdirAll(dir, 0o755)
		os.WriteFile(filepath.Join(dir, diskFile), []byte("x"), 0o644)
		at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		if tag == "new" {
			at = at.AddDate(0, 1, 0)
		}
		writeMeta(dir, &Meta{Name: "deb", Tag: tag, FetchedAt: at, Boot: &Boot{Version: tag, Kernel: kernelFile}})
	}
	for tag, want := range map[string]string{"": "new", "new": "new", "old": "old"} {
		bf, err := s.BootFiles("deb", tag)
		if err != nil || bf.Version != want {
			t.Errorf("tag %q: %+v, %v; want %s", tag, bf, err, want)
		}
	}
	if _, err := s.BootFiles("deb", "gone"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown tag: %v", err)
	}
}

// A forged inode can claim a size of terabytes and read as zeros: copying a kernel out of an image must have an end.
func TestCappedReaderFailsInsteadOfTruncating(t *testing.T) {
	read := func(src string, limit int64) (string, error) {
		b, err := io.ReadAll(&cappedReader{r: strings.NewReader(src), left: limit})
		return string(b), err
	}
	if got, err := read("12345", 5); err != nil || got != "12345" {
		t.Errorf("exactly the limit: %q, %v", got, err)
	}
	if got, err := read("12", 5); err != nil || got != "12" {
		t.Errorf("under the limit: %q, %v", got, err)
	}
	if _, err := read("123456", 5); !errors.Is(err, errTooBig) {
		t.Errorf("over the limit must fail, got %v", err)
	}
	if _, err := read("", 0); err != nil {
		t.Errorf("an empty file under a zero cap: %v", err)
	}
}
