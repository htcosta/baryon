// Package disk creates and inspects instance disks with qemu-img.
package disk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// QemuImg runs the qemu-img binary.
type QemuImg struct {
	Bin string // default "qemu-img"
}

func (q QemuImg) run(ctx context.Context, args ...string) ([]byte, error) {
	bin := q.Bin
	if bin == "" {
		bin = "qemu-img"
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("qemu-img %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// Info describes a disk image.
type Info struct {
	Format      string `json:"format"`
	VirtualSize int64  `json:"virtual-size"`
	ActualSize  int64  `json:"actual-size"`
	BackingFile string `json:"full-backing-filename"`
	// BackingName is the backing file as written in the image, which qemu-img reports even when it cannot resolve it.
	BackingName string `json:"backing-filename"`
	// FormatSpecific holds the details of the format; for qcow2 it names an external data file, if the image has one.
	FormatSpecific struct {
		Data json.RawMessage `json:"data"`
	} `json:"format-specific"`
}

// External names a file outside the image that reading it would open: its backing file, or an external data file.
// It is empty for a self-contained image. An image from an untrusted place (a download, a disk a guest can write)
// must have none: the daemon runs as root, so a header that names /etc/shadow or another instance's disk would
// hand that file to whoever reads the image.
func (i Info) External() string {
	if i.BackingFile != "" {
		return "backing file " + i.BackingFile
	}
	if i.BackingName != "" {
		return "backing file " + i.BackingName
	}
	var d struct {
		DataFile string `json:"data-file"`
	}
	if len(i.FormatSpecific.Data) > 0 && json.Unmarshal(i.FormatSpecific.Data, &d) == nil && d.DataFile != "" {
		return "data file " + d.DataFile
	}
	return ""
}

// Info returns what qemu-img knows about path, finding the format by looking at the file. The backing file is not
// opened, so a missing or moved backing file does not make this fail. Do not use it on a file whose contents are not
// trusted to say what it is: use InfoAs.
func (q QemuImg) Info(ctx context.Context, path string) (Info, error) { return q.InfoAs(ctx, path, "") }

// InfoAs is Info for a file that must be of the given format (qemu-img is told with -f, and fails if it is not).
// An empty format probes, as Info does.
func (q QemuImg) InfoAs(ctx context.Context, path, format string) (Info, error) {
	args := []string{"info", "--output=json", "--force-share"}
	if format != "" {
		args = append(args, "-f", format)
	}
	out, err := q.run(ctx, append(args, path)...)
	if err != nil {
		return Info{}, err
	}
	var info Info
	if err := json.Unmarshal(out, &info); err != nil {
		return Info{}, fmt.Errorf("qemu-img info: %w", err)
	}
	return info, nil
}

// LooksLikeQcow2 reports whether the file starts with the qcow2 magic number. It reads four bytes and trusts nothing
// else: it is how baryon notices an attached disk that is probably a qcow2 image although the spec does not say so.
func LooksLikeQcow2(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil // shorter than a header: not qcow2
		}
		return false, err
	}
	return string(magic[:]) == "QFI\xfb", nil
}

// Create makes an empty qcow2 image of the given size.
func (q QemuImg) Create(ctx context.Context, dst string, size int64) error {
	if size <= 0 {
		return errors.New("disk size must be positive")
	}
	_, err := q.run(ctx, "create", "-f", "qcow2", dst, fmt.Sprint(size))
	return err
}

// CloneLinked creates dst as a qcow2 overlay on golden: instant and tiny, but the golden
// image must stay unmodified and in place for as long as dst exists. size 0 keeps the
// golden image's virtual size.
func (q QemuImg) CloneLinked(ctx context.Context, golden, dst string, size int64) error {
	if !filepath.IsAbs(golden) {
		return fmt.Errorf("golden image path must be absolute, got %q", golden)
	}
	args := []string{"create", "-f", "qcow2", "-b", golden, "-F", "qcow2", dst}
	if size > 0 {
		args = append(args, fmt.Sprint(size))
	}
	_, err := q.run(ctx, args...)
	return err
}

// CloneFull makes dst an independent writable copy of golden. It uses a reflink on
// filesystems that support one (XFS, btrfs), which is instant, and a plain copy elsewhere.
// A positive size grows the virtual disk; it may not be smaller than the golden image's.
func (q QemuImg) CloneFull(ctx context.Context, golden, dst string, size int64) error {
	if size > 0 {
		info, err := q.Info(ctx, golden)
		if err != nil {
			return err
		}
		if size < info.VirtualSize {
			return fmt.Errorf("disk size %d is smaller than the image's virtual size %d", size, info.VirtualSize)
		}
	}
	if err := copyFile(ctx, golden, dst); err != nil {
		os.Remove(dst)
		return err
	}
	if size > 0 {
		if _, err := q.run(ctx, "resize", "-f", "qcow2", dst, fmt.Sprint(size)); err != nil {
			os.Remove(dst)
			return err
		}
	}
	return nil
}

// ToRaw converts a qcow2 image into a sparse raw file, which can be read at any offset without
// qemu: image import uses it to look inside a golden image.
func (q QemuImg) ToRaw(ctx context.Context, src, dst string) error {
	_, err := q.run(ctx, "convert", "-f", "qcow2", "-O", "raw", "-S", "4k", src, dst)
	return err
}

// Resize makes the virtual size of a qcow2 image bigger. The guest sees the new size at its next boot, or at once
// when the image is in a running QEMU that is told (see block_resize); growing the file system on it is the guest's.
func (q QemuImg) Resize(ctx context.Context, path string, size int64) error {
	if size <= 0 {
		return errors.New("disk size must be positive")
	}
	_, err := q.run(ctx, "resize", "-f", "qcow2", path, fmt.Sprint(size))
	return err
}

// Flatten turns a linked clone into an independent image by copying the backing data in.
func (q QemuImg) Flatten(ctx context.Context, path string) error {
	tmp := path + ".flatten"
	if _, err := q.run(ctx, "convert", "-O", "qcow2", path, tmp); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

const ficlone = 0x40049409 // FICLONE ioctl: share the source's extents with the destination

// copyFile copies src to a new file dst (mode 0600). It never overwrites.
func copyFile(ctx context.Context, src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, out.Fd(), ficlone, in.Fd()); errno == 0 {
		return out.Close()
	}
	if err := copyData(ctx, out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// copyData is the fallback for filesystems without reflinks: a plain, interruptible copy.
func copyData(ctx context.Context, out *os.File, in io.Reader) error {
	if _, err := io.Copy(out, &ctxReader{ctx, in}); err != nil {
		return err
	}
	return out.Sync()
}

// ctxReader stops a long copy when ctx is canceled. The wrapper also hides *os.File, so
// io.Copy does not take the copy_file_range shortcut, which could not be interrupted.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// SnapshotCreate makes an internal snapshot of a qcow2 image: the disk as it is now, kept inside the file. The image
// must not be in use by a running QEMU.
func (q QemuImg) SnapshotCreate(ctx context.Context, path, tag string) error {
	_, err := q.run(ctx, "snapshot", "-c", tag, path)
	return err
}

// SnapshotApply returns an image to a snapshot (the snapshot stays).
func (q QemuImg) SnapshotApply(ctx context.Context, path, tag string) error {
	_, err := q.run(ctx, "snapshot", "-a", tag, path)
	return err
}

// SnapshotDelete removes a snapshot from an image.
func (q QemuImg) SnapshotDelete(ctx context.Context, path, tag string) error {
	_, err := q.run(ctx, "snapshot", "-d", tag, path)
	return err
}

// SnapshotTags lists the tags of an image's internal snapshots.
func (q QemuImg) SnapshotTags(ctx context.Context, path string) ([]string, error) {
	out, err := q.run(ctx, "info", "--output=json", "--force-share", path)
	if err != nil {
		return nil, err
	}
	var info struct {
		Snapshots []struct {
			Name string `json:"name"`
		} `json:"snapshots"`
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return nil, fmt.Errorf("qemu-img info: %w", err)
	}
	tags := make([]string, 0, len(info.Snapshots))
	for _, s := range info.Snapshots {
		tags = append(tags, s.Name)
	}
	return tags, nil
}
