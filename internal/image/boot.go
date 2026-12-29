package image

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/htcosta/baryon/internal/disk"
	"github.com/htcosta/baryon/internal/ext4"
	"github.com/htcosta/baryon/internal/fsutil"
	"github.com/htcosta/baryon/internal/xfs"
)

const (
	kernelFile = "vmlinuz"
	initrdFile = "initrd.img"

	sectorSize = 512
	maxEntries = 256 // GPT partition entries we are willing to read
)

// Boot says where a golden image's kernel and initrd were put by import, so a microVM can boot
// the image's own kernel directly. The names are relative to the image's directory.
type Boot struct {
	Version  string `yaml:"version"`
	Kernel   string `yaml:"kernel"`
	Initrd   string `yaml:"initrd,omitempty"`
	RootPart int    `yaml:"root_partition"`           // partition number holding the root file system; 0 when the disk is not partitioned
	NoMMIO   bool   `yaml:"no_virtio_mmio,omitempty"` // the kernel has no virtio-mmio driver, so no microVM can boot it
}

// BootFiles are absolute paths of a stored image's kernel and initrd.
type BootFiles struct {
	Kernel, Initrd string
	RootPart       int
	Version        string
}

// Cmdline returns the kernel command line that boots the image's root file system on the first
// virtio disk.
func (b BootFiles) Cmdline() string {
	root := "/dev/vda"
	if b.RootPart > 0 {
		root += strconv.Itoa(b.RootPart)
	}
	return "console=ttyS0 root=" + root + " rootwait ro"
}

// BootFiles returns the kernel and initrd of the stored image with the given name and tag; an empty
// tag means the newest. An instance asks for its own tag, because its disk came from that image.
func (s *Store) BootFiles(name, tag string) (*BootFiles, error) {
	_, meta, err := s.Disk(name)
	if err != nil {
		return nil, err
	}
	if tag != "" && tag != meta.Tag {
		all, err := s.List()
		if err != nil {
			return nil, err
		}
		meta = nil
		for i := range all {
			if all[i].Name == name && all[i].Tag == tag {
				meta = &all[i]
			}
		}
		if meta == nil {
			return nil, fmt.Errorf("%w: %s %s", ErrNotFound, name, tag)
		}
	}
	if meta.Boot != nil && meta.Boot.NoMMIO {
		return nil, fmt.Errorf("the kernel of image %s (%s) has no virtio-mmio driver, which a microVM needs: run it as a VM, or pass --kernel and --initrd of one that has it", name, meta.Boot.Version)
	}
	if meta.Boot == nil {
		why := meta.BootNote
		if why == "" {
			why = "its kernel has not been extracted yet: run bn image pull " + name
		}
		return nil, fmt.Errorf("image %s has no kernel for a microVM (%s); pass --kernel and --initrd", name, why)
	}
	dir := filepath.Join(s.imagesDir(), name, meta.Tag)
	bf := &BootFiles{Kernel: filepath.Join(dir, meta.Boot.Kernel), RootPart: meta.Boot.RootPart, Version: meta.Boot.Version}
	if meta.Boot.Initrd != "" {
		bf.Initrd = filepath.Join(dir, meta.Boot.Initrd)
	}
	return bf, nil
}

// extractBoot copies the newest kernel and its initrd out of the image at disk into dir. It reads the
// image through a temporary raw copy, so it needs no privileges. qemuImg is the qemu-img binary.
func extractBoot(ctx context.Context, qemuImg, diskPath, dir, scratch string) (*Boot, error) {
	if err := os.MkdirAll(scratch, 0o755); err != nil {
		return nil, err
	}
	raw, err := os.CreateTemp(scratch, "boot-*.raw")
	if err != nil {
		return nil, err
	}
	defer os.Remove(raw.Name())
	defer raw.Close()
	if err := (disk.QemuImg{Bin: qemuImg}).ToRaw(ctx, diskPath, raw.Name()); err != nil {
		return nil, err
	}
	return findBoot(raw, dir)
}

// findBoot looks through the file systems of a raw disk for kernels and copies the newest into dir.
func findBoot(r io.ReaderAt, dir string) (*Boot, error) {
	parts, err := partitions(r)
	if err != nil {
		return nil, err
	}
	type found struct {
		fs      bootFS
		part    int
		version string
		kernel  string
		initrd  string
	}
	var best *found
	root := 0
	rootSeen := false
	var skipped []string
	for _, p := range parts {
		fs, err := openFS(r, p.offset)
		if err != nil {
			if !errors.Is(err, errUnknownFS) {
				skipped = append(skipped, fmt.Sprintf("partition %d: %v", p.number, err))
			} else if p.number > 0 {
				skipped = append(skipped, fmt.Sprintf("partition %d is neither ext4 nor XFS", p.number))
			}
			continue
		}
		if !rootSeen && fs.Exists("/etc") {
			root, rootSeen = p.number, true
		}
		for _, d := range []string{"/boot", "/"} {
			names, err := fs.ReadDir(d)
			if err != nil {
				continue
			}
			if k := newestKernel(d, names); k != nil && (best == nil || versionLess(best.version, k.version)) {
				best = &found{fs: fs, part: p.number, version: k.version, kernel: k.kernel, initrd: k.initrd}
			}
		}
	}
	if best == nil {
		why := "no kernel found in any ext4 or XFS file system of the image"
		if len(skipped) > 0 {
			why += " (" + strings.Join(skipped, "; ") + ")"
		}
		return nil, errors.New(why)
	}
	if !rootSeen {
		root = best.part
	}
	b := &Boot{Version: best.version, Kernel: kernelFile, RootPart: root}
	if err := copyOut(best.fs, best.kernel, filepath.Join(dir, kernelFile)); err != nil {
		return nil, err
	}
	b.NoMMIO = lacksMMIO(best.fs, filepath.Join(filepath.Dir(best.kernel), "config-"+best.version))
	if best.initrd != "" {
		b.Initrd = initrdFile
		if err := copyOut(best.fs, best.initrd, filepath.Join(dir, initrdFile)); err != nil {
			return nil, err
		}
	}
	return b, nil
}

// lacksMMIO reports whether the kernel's build configuration says it has no virtio-mmio driver. An image without
// the file is taken to have one.
func lacksMMIO(fs bootFS, config string) bool {
	r, err := fs.open(config)
	if err != nil {
		return false
	}
	s := bufio.NewScanner(io.LimitReader(r, maxKernelConfig))
	for s.Scan() {
		if s.Text() == "# CONFIG_VIRTIO_MMIO is not set" {
			return true
		}
	}
	return false
}

// maxKernelConfig bounds how much of a kernel's configuration is read; they are some hundreds of KiB.
const maxKernelConfig = 4 << 20

// bootFS is what finding a kernel needs of a file system; ext4 and XFS provide it.
type bootFS interface {
	Exists(path string) bool
	ReadDir(path string) ([]string, error)
	open(path string) (io.Reader, error)
}

var errUnknownFS = errors.New("neither ext4 nor XFS")

type ext4FS struct{ *ext4.FS }

func (f ext4FS) open(p string) (io.Reader, error) {
	file, err := f.Open(p)
	if err != nil {
		return nil, err
	}
	return file.Reader(), nil
}

type xfsFS struct{ *xfs.FS }

func (f xfsFS) open(p string) (io.Reader, error) {
	file, err := f.Open(p)
	if err != nil {
		return nil, err
	}
	return file.Reader(), nil
}

// openFS recognises the file system at offset by its superblock.
func openFS(r io.ReaderAt, offset int64) (bootFS, error) {
	if e, err := ext4.Open(r, offset); err == nil {
		return ext4FS{e}, nil
	} else if !errors.Is(err, ext4.ErrNotExt4) {
		return nil, err
	}
	if x, err := xfs.Open(r, offset); err == nil {
		return xfsFS{x}, nil
	} else if !errors.Is(err, xfs.ErrNotXFS) {
		return nil, err
	}
	return nil, errUnknownFS
}

func copyOut(fs bootFS, from, to string) error {
	r, err := fs.open(from)
	if err != nil {
		return err
	}
	if err := fsutil.WriteFileFrom(to, &cappedReader{r: r, left: maxBootFile}, 0o444); err != nil {
		return fmt.Errorf("copy %s: %w", from, err)
	}
	return nil
}

// maxBootFile is the most a kernel or an initrd may be. The file systems report a size and read holes as zeros, so a
// forged inode of a few bytes could otherwise make the copy write until the disk is full.
const maxBootFile = 1 << 30

var errTooBig = errors.New("file is too large for a kernel or an initrd")

// cappedReader gives at most left bytes and fails, rather than truncates, when the source has more.
type cappedReader struct {
	r    io.Reader
	left int64
}

func (c *cappedReader) Read(p []byte) (int, error) {
	if c.left <= 0 {
		var b [1]byte
		if n, _ := c.r.Read(b[:]); n > 0 {
			return 0, errTooBig
		}
		return 0, io.EOF
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	return n, err
}

type kernel struct{ version, kernel, initrd string }

// newestKernel picks the highest-versioned vmlinuz-<version> among names of directory dir, with its
// initrd. Debian names the initrd initrd.img-<version>; Red Hat's family, initramfs-<version>.img.
func newestKernel(dir string, names []string) *kernel {
	set := map[string]bool{}
	for _, n := range names {
		set[n] = true
	}
	var best *kernel
	for _, n := range names {
		v, ok := strings.CutPrefix(n, "vmlinuz-")
		if !ok || strings.HasSuffix(v, ".hmac") {
			continue
		}
		k := &kernel{version: v, kernel: filepath.Join(dir, n)}
		for _, cand := range []string{"initrd.img-" + v, "initramfs-" + v + ".img", "initrd-" + v} {
			if set[cand] {
				k.initrd = filepath.Join(dir, cand)
				break
			}
		}
		if best == nil || versionLess(best.version, k.version) {
			best = k
		}
	}
	return best
}

// versionLess orders kernel versions such as 6.12.9+deb13-cloud-amd64 by their numbers.
func versionLess(a, b string) bool {
	ap, bp := versionParts(a), versionParts(b)
	for i := 0; i < len(ap) && i < len(bp); i++ {
		if ap[i] != bp[i] {
			return ap[i] < bp[i]
		}
	}
	if len(ap) != len(bp) {
		return len(ap) < len(bp)
	}
	return a < b
}

func versionParts(v string) []int {
	var out []int
	for _, f := range strings.FieldsFunc(v, func(r rune) bool { return !unicode.IsDigit(r) }) {
		n, _ := strconv.Atoi(f)
		out = append(out, n)
	}
	return out
}

type partition struct {
	number int   // 1-based slot, as the kernel names /dev/vdaN; 0 for an unpartitioned disk
	offset int64 // byte offset
}

// partitions reads the GPT of a disk. A disk without one is taken to be a single file system.
func partitions(r io.ReaderAt) ([]partition, error) {
	hdr := make([]byte, 92)
	if _, err := r.ReadAt(hdr, sectorSize); err != nil || string(hdr[:8]) != "EFI PART" {
		return []partition{{number: 0, offset: 0}}, nil
	}
	le := binary.LittleEndian
	table := int64(le.Uint64(hdr[72:])) * sectorSize
	n, size := int64(le.Uint32(hdr[80:])), int64(le.Uint32(hdr[84:]))
	if n > maxEntries || size < 128 || size > 4096 {
		return nil, fmt.Errorf("unreasonable GPT: %d entries of %d bytes", n, size)
	}
	var out []partition
	e := make([]byte, size)
	for i := int64(0); i < n; i++ {
		if _, err := r.ReadAt(e, table+i*size); err != nil {
			return nil, fmt.Errorf("read GPT entry %d: %w", i+1, err)
		}
		if allZero(e[:16]) {
			continue
		}
		first := int64(le.Uint64(e[32:]))
		out = append(out, partition{number: int(i) + 1, offset: first * sectorSize})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].number < out[j].number })
	return out, nil
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}
