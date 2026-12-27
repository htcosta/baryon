// Package iso9660 writes small ISO 9660 images with Joliet names, the filesystem cloud-init reads a
// "cidata" volume from. It exists so baryon can hand a guest its cloud-init data on hosts whose QEMU lacks
// the vvfat driver. It writes only what that needs: one flat directory of files, whose real names (up to 64
// characters, any case, hyphens) are the Joliet ones; the plain ISO 9660 names are an 8.3 shadow of them.
package iso9660

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf16"
)

const (
	sector      = 2048
	maxJoliet   = 64 // characters of a Joliet name
	maxFiles    = 4096
	maxFileSize = 1<<32 - 1 // one extent: a 32-bit length
)

// File is one file of the image.
type File struct {
	Name string
	Size int64
	Open func() (io.ReadCloser, error)
}

// FromDir lists the regular files of dir, following symbolic links (the seed links the agent binary in).
// Subdirectories are an error: the image is flat.
func FromDir(dir string) ([]File, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []File
	for _, e := range ents {
		p := filepath.Join(dir, e.Name())
		st, err := os.Stat(p) // follows links
		if err != nil {
			return nil, err
		}
		if !st.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file: the image holds a flat set of files", p)
		}
		out = append(out, File{Name: e.Name(), Size: st.Size(), Open: func() (io.ReadCloser, error) { return os.Open(p) }})
	}
	return out, nil
}

// entry is a file with its two names and place in the image.
type entry struct {
	File
	iso    string // the ISO 9660 name, e.g. USER_DAT.;1
	joliet []byte // UCS-2BE
	lba    uint32
}

func validName(n string) error {
	switch {
	case n == "" || n == "." || n == "..":
		return fmt.Errorf("name %q is not usable", n)
	case len([]rune(n)) > maxJoliet:
		return fmt.Errorf("name %q is longer than %d characters", n, maxJoliet)
	case strings.ContainsAny(n, "/\\;*?:\x00") || strings.ContainsFunc(n, func(r rune) bool { return r < 0x20 }):
		return fmt.Errorf("name %q has a character an ISO 9660 volume cannot hold", n)
	}
	return nil
}

// isoName makes the 8.3 shadow of a name: upper case, d-characters only, unique within the image.
func isoName(n string, taken map[string]bool) string {
	clean := func(s string, max int) string {
		var b strings.Builder
		for _, r := range strings.ToUpper(s) {
			if b.Len() >= max {
				break
			}
			if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
				b.WriteRune(r)
			} else {
				b.WriteByte('_')
			}
		}
		return b.String()
	}
	base, ext, _ := strings.Cut(n, ".")
	if i := strings.LastIndex(n, "."); i >= 0 {
		base, ext = n[:i], n[i+1:]
	}
	b, e := clean(base, 8), clean(ext, 3)
	if b == "" {
		b = "_"
	}
	for i := 1; ; i++ {
		name := b + "." + e + ";1"
		if !taken[name] {
			taken[name] = true
			return name
		}
		suffix := fmt.Sprintf("%d", i)
		b = clean(base, 8-len(suffix)) + suffix
	}
}

// Write writes the image to w. label is the volume label (cloud-init wants "cidata"); t stamps the volume and
// the files, and is the one source of variation, so the same inputs give the same bytes.
func Write(w io.Writer, files []File, label string, t time.Time) error {
	if len(files) > maxFiles {
		return fmt.Errorf("too many files (%d, at most %d)", len(files), maxFiles)
	}
	if err := validLabel(label); err != nil {
		return err
	}
	t = t.UTC()
	taken := map[string]bool{}
	seen := map[string]bool{}
	ents := make([]*entry, 0, len(files))
	for _, f := range files {
		if err := validName(f.Name); err != nil {
			return err
		}
		if seen[f.Name] {
			return fmt.Errorf("name %q appears twice", f.Name)
		}
		seen[f.Name] = true
		if f.Size < 0 || f.Size > maxFileSize {
			return fmt.Errorf("%s: size %d does not fit one extent", f.Name, f.Size)
		}
		u := utf16.Encode([]rune(f.Name))
		j := make([]byte, 2*len(u))
		for i, c := range u {
			binary.BigEndian.PutUint16(j[2*i:], c)
		}
		ents = append(ents, &entry{File: f, iso: isoName(f.Name, taken), joliet: j})
	}

	// Layout, in sectors: system area (16), PVD, SVD, terminator, then the path tables (L and M,
	// for each tree), the two root directories, and the files.
	const (
		lbaPVD = 16
		lbaSVD = 17
		lbaEnd = 18
		lbaPL  = 19 // primary path table, little-endian; M at +1; Joliet L at +2, M at +3
		lbaDir = 23 // primary root; Joliet root follows
	)
	primary := dirBytes(ents, func(e *entry) []byte { return []byte(e.iso) }, func(a, b *entry) bool { return a.iso < b.iso }, lbaDir, t)
	jol := dirBytes(ents, func(e *entry) []byte { return e.joliet }, func(a, b *entry) bool { return string(a.joliet) < string(b.joliet) }, 0, t)
	primSectors := (len(primary) + sector - 1) / sector
	jolSectors := (len(jol) + sector - 1) / sector
	lbaJolDir := uint32(lbaDir + primSectors)
	next := lbaJolDir + uint32(jolSectors)
	for _, e := range ents {
		e.lba = next
		next += uint32((e.Size + sector - 1) / sector)
	}
	// Directory records carry the final extents, so build them again now that they are known.
	primary = dirBytes(ents, func(e *entry) []byte { return []byte(e.iso) }, func(a, b *entry) bool { return a.iso < b.iso }, lbaDir, t)
	jol = dirBytes(ents, func(e *entry) []byte { return e.joliet }, func(a, b *entry) bool { return string(a.joliet) < string(b.joliet) }, lbaJolDir, t)
	total := next

	pathTable := func(le bool, dirLBA uint32) []byte {
		b := make([]byte, 10) // the root only: id length 1, extent, parent 1, id 0x00, padding
		b[0] = 1
		if le {
			binary.LittleEndian.PutUint32(b[2:], dirLBA)
			binary.LittleEndian.PutUint16(b[6:], 1)
		} else {
			binary.BigEndian.PutUint32(b[2:], dirLBA)
			binary.BigEndian.PutUint16(b[6:], 1)
		}
		return b
	}

	pvd := volumeDescriptor(1, label, false, total, 10, lbaPL, lbaPL+1, lbaDir, uint32(len(primary)), t)
	svd := volumeDescriptor(2, label, true, total, 10, lbaPL+2, lbaPL+3, lbaJolDir, uint32(len(jol)), t)
	end := make([]byte, sector)
	end[0] = 255
	copy(end[1:], "CD001")
	end[6] = 1

	out := &countWriter{w: w}
	put := func(b []byte, sectors int) error {
		if _, err := out.Write(b); err != nil {
			return err
		}
		if pad := sectors*sector - len(b); pad > 0 {
			_, err := out.Write(make([]byte, pad))
			return err
		}
		return nil
	}
	for _, step := range []struct {
		b       []byte
		sectors int
	}{
		{nil, lbaPVD}, {pvd, 1}, {svd, 1}, {end, 1},
		{pathTable(true, lbaDir), 1}, {pathTable(false, lbaDir), 1},
		{pathTable(true, lbaJolDir), 1}, {pathTable(false, lbaJolDir), 1},
		{primary, primSectors}, {jol, jolSectors},
	} {
		if err := put(step.b, step.sectors); err != nil {
			return err
		}
	}
	for _, e := range ents {
		if err := copyFile(out, e); err != nil {
			return err
		}
	}
	if got := uint32(out.n / sector); got != total {
		return fmt.Errorf("internal error: wrote %d sectors, laid out %d", got, total)
	}
	return nil
}

func copyFile(out *countWriter, e *entry) error {
	if e.Size == 0 {
		return nil
	}
	r, err := e.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	n, err := io.Copy(out, io.LimitReader(r, e.Size+1))
	if err != nil {
		return err
	}
	if n != e.Size {
		return fmt.Errorf("%s changed while the image was written (%d bytes, expected %d)", e.Name, n, e.Size)
	}
	if pad := (sector - int(e.Size%sector)) % sector; pad > 0 {
		_, err = out.Write(make([]byte, pad))
	}
	return err
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

func validLabel(l string) error {
	if l == "" || len(l) > 16 {
		return errors.New("the volume label must be 1 to 16 characters")
	}
	for _, r := range l {
		if r > 0x7e || r < 0x20 {
			return fmt.Errorf("volume label %q must be printable ASCII", l)
		}
	}
	return nil
}

func both32(b []byte, v uint32) {
	binary.LittleEndian.PutUint32(b, v)
	binary.BigEndian.PutUint32(b[4:], v)
}

func both16(b []byte, v uint16) {
	binary.LittleEndian.PutUint16(b, v)
	binary.BigEndian.PutUint16(b[2:], v)
}

func recDate(t time.Time) []byte {
	return []byte{byte(t.Year() - 1900), byte(t.Month()), byte(t.Day()), byte(t.Hour()), byte(t.Minute()), byte(t.Second()), 0}
}

func volDate(t time.Time) []byte {
	return []byte(t.Format("20060102150405") + "00\x00")
}

// record is one directory record.
func record(id []byte, lba, size uint32, dir bool, t time.Time) []byte {
	n := 33 + len(id)
	if n%2 == 1 {
		n++ // records have an even length
	}
	b := make([]byte, n)
	b[0] = byte(n)
	both32(b[2:], lba)
	both32(b[10:], size)
	copy(b[18:], recDate(t))
	if dir {
		b[25] = 2
	}
	both16(b[28:], 1)
	b[32] = byte(len(id))
	copy(b[33:], id)
	return b
}

// dirBytes lays out a root directory: "." and "..", then the files in name order. A record never
// crosses a sector boundary.
func dirBytes(ents []*entry, name func(*entry) []byte, less func(a, b *entry) bool, lba uint32, t time.Time) []byte {
	sorted := append([]*entry(nil), ents...)
	sort.Slice(sorted, func(i, j int) bool { return less(sorted[i], sorted[j]) })
	var recs [][]byte
	recs = append(recs, record([]byte{0}, lba, 0, true, t), record([]byte{1}, lba, 0, true, t))
	for _, e := range sorted {
		recs = append(recs, record(name(e), e.lba, uint32(e.Size), false, t))
	}
	var out []byte
	for _, r := range recs {
		if rem := sector - len(out)%sector; len(r) > rem {
			out = append(out, make([]byte, rem)...)
		}
		out = append(out, r...)
	}
	if len(out)%sector != 0 {
		out = append(out, make([]byte, sector-len(out)%sector)...)
	}
	// The size of the directory is in its own records.
	size := uint32(len(out))
	both32(out[10:], size)
	r2 := out[out[0]:]
	both32(r2[10:], size)
	return out
}

func volumeDescriptor(typ byte, label string, joliet bool, blocks, pathSize, lPath, mPath, rootLBA, rootSize uint32, t time.Time) []byte {
	b := make([]byte, sector)
	b[0] = typ
	copy(b[1:], "CD001")
	b[6] = 1
	str := func(off, n int, s string) {
		if joliet {
			// UCS-2BE, padded with spaces
			for i := 0; i < n/2; i++ {
				c := uint16(' ')
				if i < len(s) {
					c = uint16(s[i])
				}
				binary.BigEndian.PutUint16(b[off+2*i:], c)
			}
			return
		}
		pad := strings.Repeat(" ", n)
		copy(b[off:off+n], (strings.ToUpper(s) + pad)[:n])
	}
	str(8, 32, "")     // system identifier
	str(40, 32, label) // volume identifier
	both32(b[80:], blocks)
	if joliet {
		copy(b[88:], "%/E") // escape sequence: UCS-2 level 3
	}
	both16(b[120:], 1) // volume set size
	both16(b[124:], 1) // volume sequence number
	both16(b[128:], sector)
	both32(b[132:], pathSize)
	binary.LittleEndian.PutUint32(b[140:], lPath)
	binary.BigEndian.PutUint32(b[148:], mPath)
	copy(b[156:], record([]byte{0}, rootLBA, rootSize, true, t)[:34])
	str(190, 128, "") // volume set, publisher, preparer, application
	str(318, 128, "")
	str(446, 128, "")
	str(574, 128, "baryon")
	for _, off := range []int{702, 739, 776} { // file identifiers: none
		if joliet {
			continue
		}
		copy(b[off:off+37], strings.Repeat(" ", 37))
	}
	copy(b[813:], volDate(t))
	copy(b[830:], volDate(t))
	copy(b[847:], []byte("0000000000000000\x00")) // no expiration
	copy(b[864:], volDate(t))
	b[881] = 1
	return b
}
