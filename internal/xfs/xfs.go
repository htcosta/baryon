// Package xfs reads files out of an XFS file system image, read-only. It exists so image import can take the kernel
// and initrd out of an AlmaLinux or Rocky cloud image (whose /boot is XFS) without root, loop devices or libguestfs,
// like internal/ext4 does for Debian's.
//
// It reads version 5 (and 4) file systems as cloud images have them: files and directories in every layout (short-form,
// one block, leaf and node directories; extent lists and B+tree forks), sparse inode chunks, big timestamps and 64-bit
// extent counts. It does not read the log, so a file system that was not cleanly unmounted may show what the log
// still held; a golden image is built clean.
package xfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
)

const (
	magicSB    = 0x58465342 // "XFSB"
	magicInode = 0x494e     // "IN"

	rootDefault = 0 // the root inode is in the superblock

	fmtLocal   = 1 // the fork holds the data itself (short-form directory, short symlink)
	fmtExtents = 2 // the fork is a list of extents
	fmtBtree   = 3 // the fork is the root of a B+tree of extents

	incompatFtype    = 0x1
	incompatSpinodes = 0x2
	incompatMeta     = 0x4
	incompatBigtime  = 0x8
	incompatNrext64  = 0x20
	incompatKnown    = incompatFtype | incompatSpinodes | incompatMeta | incompatBigtime | incompatNrext64

	maxSymlinks = 8
	maxDepth    = 8       // levels of a B+tree fork: far more than any file has
	maxNodes    = 4096    // blocks of an extent B+tree that one file may have
	maxExtents  = 1 << 18 // extents of one file
	maxFileSize = 1 << 50 // a file system block number times the block size must stay far below the int64 limit
	maxDirSize  = 256 << 20
	// dirLeafOffset is where a directory's hash index starts in its own address space (32 GiB): everything below it
	// is entries.
	dirLeafOffset = 1 << 35

	modeType    = 0xF000
	modeDir     = 0x4000
	modeRegular = 0x8000
	modeSymlink = 0xA000
)

// ErrNotXFS means the data is not an XFS file system.
var ErrNotXFS = errors.New("not an XFS file system")

// ErrNotFound is returned for a path that does not exist.
var ErrNotFound = errors.New("no such file or directory")

// FS is an opened file system.
type FS struct {
	r    io.ReaderAt
	base int64

	blockSize  int64
	agBlocks   int64
	agBlkLog   uint
	inoPBLog   uint
	inodeSize  int64
	dirBlkLog  uint
	rootIno    uint64
	v5         bool
	ftype      bool
	nrext64    bool
	agBlkShift uint // bits an AG number is shifted by in an inode number
	label      string
}

// Open reads the superblock of the file system that starts at byte offset base of r.
func Open(r io.ReaderAt, base int64) (*FS, error) {
	sb := make([]byte, 264)
	if _, err := r.ReadAt(sb, base); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotXFS, err)
	}
	be := binary.BigEndian
	if be.Uint32(sb[0:]) != magicSB {
		return nil, ErrNotXFS
	}
	f := &FS{
		r: r, base: base,
		blockSize: int64(be.Uint32(sb[4:])),
		rootIno:   be.Uint64(sb[56:]),
		agBlocks:  int64(be.Uint32(sb[84:])),
		inodeSize: int64(be.Uint16(sb[104:])),
		agBlkLog:  uint(sb[124]),
		inoPBLog:  uint(sb[123]),
		dirBlkLog: uint(sb[192]),
		label:     strings.TrimRight(string(sb[108:120]), "\x00"),
	}
	version := be.Uint16(sb[100:]) & 0xf
	switch version {
	case 4:
		f.ftype = be.Uint32(sb[200:])&0x200 != 0 // features2: FTYPE
	case 5:
		f.v5 = true
		incompat := be.Uint32(sb[216:])
		if unknown := incompat &^ incompatKnown; unknown != 0 {
			return nil, fmt.Errorf("xfs: unsupported incompatible features 0x%x", unknown)
		}
		f.ftype = incompat&incompatFtype != 0
		f.nrext64 = incompat&incompatNrext64 != 0
	default:
		return nil, fmt.Errorf("xfs: unsupported version %d", version)
	}
	if f.blockSize < 512 || f.blockSize > 65536 || f.blockSize&(f.blockSize-1) != 0 || f.inodeSize < 256 || f.inodeSize > 2048 ||
		f.agBlocks == 0 || f.agBlkLog > 32 || f.inoPBLog > 10 || f.dirBlkLog > 8 {
		return nil, fmt.Errorf("%w: inconsistent superblock", ErrNotXFS)
	}
	f.agBlkShift = f.agBlkLog + f.inoPBLog
	return f, nil
}

// Label is the volume label.
func (f *FS) Label() string { return f.label }

func (f *FS) readAt(p []byte, off int64) error {
	_, err := f.r.ReadAt(p, f.base+off)
	if errors.Is(err, io.EOF) && len(p) > 0 {
		return io.ErrUnexpectedEOF
	}
	return err
}

// fsblock turns a file system block number (AG number and block within it, as the extents store them) into a byte offset.
func (f *FS) fsblockOffset(b uint64) int64 {
	ag := int64(b >> f.agBlkLog)
	rel := int64(b & (1<<f.agBlkLog - 1))
	return (ag*f.agBlocks + rel) * f.blockSize
}

type inode struct {
	mode   uint16
	format uint8
	size   int64
	nexts  int64
	forkAt int64 // where the data fork starts in the inode
	fork   []byte
}

func (f *FS) inode(ino uint64) (*inode, error) {
	ag := int64(ino >> f.agBlkShift)
	agbno := int64(ino>>f.inoPBLog) & (1<<f.agBlkLog - 1)
	slot := int64(ino) & (1<<f.inoPBLog - 1)
	off := (ag*f.agBlocks+agbno)*f.blockSize + slot*f.inodeSize
	raw := make([]byte, f.inodeSize)
	if err := f.readAt(raw, off); err != nil {
		return nil, fmt.Errorf("xfs: read inode %d: %w", ino, err)
	}
	be := binary.BigEndian
	if be.Uint16(raw[0:]) != magicInode {
		return nil, fmt.Errorf("xfs: inode %d is not an inode", ino)
	}
	version := raw[4]
	in := &inode{mode: be.Uint16(raw[2:]), format: raw[5], size: int64(be.Uint64(raw[56:]))}
	core := int64(100)
	if version >= 3 {
		core = 176
	}
	in.forkAt = core
	in.nexts = int64(be.Uint32(raw[76:]))
	if f.nrext64 && version >= 3 && be.Uint64(raw[120:])&0x10 != 0 { // flags2: NREXT64
		in.nexts = int64(be.Uint64(raw[24:]))
	}
	forkEnd := f.inodeSize
	if off := int64(raw[82]) * 8; off != 0 { // an attribute fork follows the data fork
		forkEnd = core + off
	}
	if forkEnd > f.inodeSize || forkEnd < core {
		return nil, fmt.Errorf("xfs: inode %d has a bad fork offset", ino)
	}
	in.fork = raw[core:forkEnd]
	if in.size < 0 {
		return nil, fmt.Errorf("xfs: inode %d has a negative size", ino)
	}
	return in, nil
}

// extent maps a run of file blocks to file system blocks.
type extent struct {
	off, start, count int64 // in blocks
	unwritten         bool
}

// unpack decodes a 128-bit packed extent record.
func unpack(rec []byte) extent {
	be := binary.BigEndian
	l0, l1 := be.Uint64(rec[0:]), be.Uint64(rec[8:])
	return extent{
		unwritten: l0>>63 != 0,
		off:       int64((l0 & 0x7FFFFFFFFFFFFFFF) >> 9),
		start:     int64((l0&0x1FF)<<43 | l1>>21),
		count:     int64(l1 & 0x1FFFFF),
	}
}

func (f *FS) extents(in *inode) ([]extent, error) {
	var out []extent
	switch in.format {
	case fmtExtents:
		// compared by division: a 64-bit count times 16 wraps around to a small number
		if in.nexts < 0 || in.nexts > int64(len(in.fork))/16 {
			return nil, errors.New("xfs: extent list does not fit in the inode")
		}
		for i := int64(0); i < in.nexts; i++ {
			out = append(out, unpack(in.fork[i*16:]))
		}
	case fmtBtree:
		if len(in.fork) < 4 {
			return nil, errors.New("xfs: short B+tree root")
		}
		be := binary.BigEndian
		level, num := int(be.Uint16(in.fork[0:])), int(be.Uint16(in.fork[2:]))
		if level < 1 || level > maxDepth {
			return nil, fmt.Errorf("xfs: B+tree of %d levels", level)
		}
		max := (len(in.fork) - 4) / 16
		if num > max {
			return nil, errors.New("xfs: B+tree root claims too many records")
		}
		ptrs := in.fork[4+max*8:]
		nodes := 0
		for i := 0; i < num; i++ {
			if err := f.walkBmbt(be.Uint64(ptrs[i*8:]), level-1, &out, &nodes); err != nil {
				return nil, err
			}
		}
	default:
		return nil, fmt.Errorf("xfs: unexpected fork format %d", in.format)
	}
	if len(out) > maxExtents {
		return nil, errors.New("xfs: file has too many extents")
	}
	for _, e := range out {
		if err := f.checkExtent(e); err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].off < out[j].off })
	return out, nil
}

// checkExtent refuses an extent whose byte positions would not fit in an int64 when multiplied by the block size: the
// fields are 54 and 21 bits wide, the arithmetic of ReadAt is not checked for overflow.
func (f *FS) checkExtent(e extent) error {
	lim := int64(maxFileSize) / f.blockSize
	if e.off < 0 || e.start < 0 || e.count < 0 || e.off > lim || e.start > lim || e.count > lim || e.off+e.count > lim {
		return fmt.Errorf("xfs: extent out of range (offset %d, start %d, %d blocks)", e.off, e.start, e.count)
	}
	return nil
}

// walkBmbt reads one block of a B+tree of extents (long-format pointers), recursing to its children.
func (f *FS) walkBmbt(fsb uint64, level int, out *[]extent, nodes *int) error {
	if *nodes++; *nodes > maxNodes {
		return errors.New("xfs: extent B+tree is too large")
	}
	buf := make([]byte, f.blockSize)
	if err := f.readAt(buf, f.fsblockOffset(fsb)); err != nil {
		return err
	}
	be := binary.BigEndian
	switch m := string(buf[0:4]); m {
	case "BMAP", "BMA3":
	default:
		return fmt.Errorf("xfs: bad extent B+tree block (magic %q)", m)
	}
	hdr := 24
	if f.v5 {
		hdr = 72
	}
	num := int(be.Uint16(buf[6:]))
	if int(be.Uint16(buf[4:])) != level {
		return errors.New("xfs: B+tree level mismatch")
	}
	if level == 0 {
		if hdr+num*16 > len(buf) {
			return errors.New("xfs: B+tree leaf overflows its block")
		}
		if len(*out)+num > maxExtents {
			return errors.New("xfs: file has too many extents")
		}
		for i := 0; i < num; i++ {
			*out = append(*out, unpack(buf[hdr+i*16:]))
		}
		return nil
	}
	max := (len(buf) - hdr) / 16
	if num > max {
		return errors.New("xfs: B+tree node overflows its block")
	}
	ptrs := buf[hdr+max*8:]
	for i := 0; i < num; i++ {
		if err := f.walkBmbt(be.Uint64(ptrs[i*8:]), level-1, out, nodes); err != nil {
			return err
		}
	}
	return nil
}

// reader reads a file's bytes.
type reader struct {
	f    *FS
	size int64
	ext  []extent
}

// ReadAt implements io.ReaderAt; holes and unwritten extents read as zeros.
func (r *reader) ReadAt(p []byte, off int64) (int, error) {
	if off >= r.size {
		return 0, io.EOF
	}
	want, short := p, false
	if int64(len(want)) > r.size-off {
		want, short = want[:r.size-off], true
	}
	bs := r.f.blockSize
	n := 0
	for n < len(want) {
		pos := off + int64(n)
		fb := pos / bs
		inBlock := pos % bs
		i := sort.Search(len(r.ext), func(i int) bool { return r.ext[i].off+r.ext[i].count > fb })
		if i < len(r.ext) && r.ext[i].off <= fb && !r.ext[i].unwritten {
			e := r.ext[i]
			run := min(int64(len(want)-n), (e.off+e.count-fb)*bs-inBlock)
			if err := r.f.readAt(want[n:n+int(run)], r.f.fsblockOffset(uint64(e.start+fb-e.off))+inBlock); err != nil {
				return n, err
			}
			n += int(run)
			continue
		}
		hole := min(int64(len(want)-n), bs-inBlock)
		if i < len(r.ext) && r.ext[i].off <= fb { // unwritten: zeros to the end of the extent
			hole = min(int64(len(want)-n), (r.ext[i].off+r.ext[i].count-fb)*bs-inBlock)
		} else if i < len(r.ext) {
			hole = min(int64(len(want)-n), r.ext[i].off*bs-pos) // up to the next extent
		}
		if hole <= 0 { // an extent map that does not move forward: refuse it rather than spin
			return n, errors.New("xfs: corrupt extent map")
		}
		clear(want[n : n+int(hole)])
		n += int(hole)
	}
	if short {
		return n, io.EOF
	}
	return n, nil
}

// File is a regular file.
type File struct{ *reader }

// Size is the file's length in bytes.
func (f *File) Size() int64 { return f.size }

// Reader returns a sequential reader over the whole file.
func (f *File) Reader() io.Reader { return io.NewSectionReader(f.reader, 0, f.size) }

func (f *FS) content(in *inode) (*reader, error) {
	ext, err := f.extents(in)
	if err != nil {
		return nil, err
	}
	return &reader{f: f, size: in.size, ext: ext}, nil
}

type dirent struct {
	name string
	ino  uint64
}

// dir returns the entries of a directory in any of its layouts.
func (f *FS) dir(in *inode) ([]dirent, error) {
	if in.format == fmtLocal {
		return f.shortformDir(in.fork[:min(int64(len(in.fork)), in.size)])
	}
	if in.size > maxDirSize {
		return nil, errors.New("xfs: directory is too large")
	}
	ext, err := f.extents(in)
	if err != nil {
		return nil, err
	}
	dirBlk := f.blockSize << f.dirBlkLog
	var out []dirent
	for _, e := range ext {
		if e.off*f.blockSize >= dirLeafOffset { // the hash index, not entries
			continue
		}
		if e.count > maxDirSize/f.blockSize {
			return nil, errors.New("xfs: directory extent is too large")
		}
		buf := make([]byte, e.count*f.blockSize)
		if err := f.readAt(buf, f.fsblockOffset(uint64(e.start))); err != nil {
			return nil, err
		}
		for o := int64(0); o+dirBlk <= int64(len(buf)); o += dirBlk {
			ents, err := f.dataBlock(buf[o : o+dirBlk])
			if err != nil {
				return nil, err
			}
			out = append(out, ents...)
		}
	}
	return out, nil
}

func (f *FS) shortformDir(d []byte) ([]dirent, error) {
	if len(d) < 6 {
		return nil, errors.New("xfs: short directory")
	}
	count, i8 := int(d[0]), int(d[1])
	ino := 4
	if i8 > 0 {
		count, ino = i8, 8
	}
	o := 2 + ino // past the header and the parent's inode number
	var out []dirent
	for i := 0; i < count; i++ {
		if o+3 > len(d) {
			return nil, errors.New("xfs: corrupt short-form directory")
		}
		nl := int(d[o])
		o += 3 // length and the 2-byte offset
		if o+nl > len(d) {
			return nil, errors.New("xfs: corrupt short-form directory")
		}
		name := string(d[o : o+nl])
		o += nl
		if f.ftype {
			o++
		}
		if o+ino > len(d) {
			return nil, errors.New("xfs: corrupt short-form directory")
		}
		var n uint64
		if ino == 4 {
			n = uint64(binary.BigEndian.Uint32(d[o:]))
		} else {
			n = binary.BigEndian.Uint64(d[o:])
		}
		o += ino
		out = append(out, dirent{name, n})
	}
	return out, nil
}

// dataBlock reads the entries of one directory block (data or single-block layout).
func (f *FS) dataBlock(b []byte) ([]dirent, error) {
	be := binary.BigEndian
	hdr, limit := 0, len(b)
	switch string(b[0:4]) {
	case "XDB3": // v5 single-block directory: entries, then the hash index and a tail
		hdr = 64
		limit = f.blockTail(b)
	case "XD2B":
		hdr = 16
		limit = f.blockTail(b)
	case "XDD3":
		hdr = 64
	case "XD2D":
		hdr = 16
	default:
		return nil, fmt.Errorf("xfs: bad directory block (magic %q)", b[0:4])
	}
	if limit < hdr || limit > len(b) {
		return nil, errors.New("xfs: corrupt directory block")
	}
	var out []dirent
	for o := hdr; o+9 <= limit; { // 9: an entry's name length is the byte after its inode number
		if be.Uint16(b[o:]) == 0xffff { // unused space
			n := int(be.Uint16(b[o+2:]))
			if n < 8 || n%8 != 0 || o+n > limit {
				return nil, errors.New("xfs: corrupt directory block")
			}
			o += n
			continue
		}
		ino := be.Uint64(b[o:])
		nl := int(b[o+8])
		size := 8 + 1 + nl + 2 // inode, length, name, tag
		if f.ftype {
			size++
		}
		size = (size + 7) &^ 7
		if o+size > limit {
			return nil, errors.New("xfs: corrupt directory entry")
		}
		out = append(out, dirent{string(b[o+9 : o+9+nl]), ino})
		o += size
	}
	return out, nil
}

// blockTail returns where the entries of a single-block directory end: before its leaf (hash) entries and tail.
func (f *FS) blockTail(b []byte) int {
	count := int(binary.BigEndian.Uint32(b[len(b)-8:]))
	return len(b) - 8 - count*8
}

// resolve finds the inode of p, following symbolic links.
func (f *FS) resolve(p string, follow bool) (uint64, *inode, error) {
	cur := f.rootIno
	parts := split(p)
	links := 0
	var parents []uint64
	for len(parts) > 0 {
		in, err := f.inode(cur)
		if err != nil {
			return 0, nil, err
		}
		if in.mode&modeType != modeDir {
			return 0, nil, fmt.Errorf("%w: %s is not a directory", ErrNotFound, p)
		}
		name := parts[0]
		parts = parts[1:]
		switch name {
		case ".":
			continue
		case "..":
			if n := len(parents); n > 0 {
				cur, parents = parents[n-1], parents[:n-1]
			}
			continue
		}
		ents, err := f.dir(in)
		if err != nil {
			return 0, nil, err
		}
		next := uint64(0)
		for _, e := range ents {
			if e.name == name {
				next = e.ino
				break
			}
		}
		if next == 0 {
			return 0, nil, fmt.Errorf("%w: %s", ErrNotFound, p)
		}
		nin, err := f.inode(next)
		if err != nil {
			return 0, nil, err
		}
		if nin.mode&modeType == modeSymlink && (follow || len(parts) > 0) {
			if links++; links > maxSymlinks {
				return 0, nil, fmt.Errorf("xfs: too many symbolic links in %s", p)
			}
			target, err := f.readLink(nin)
			if err != nil {
				return 0, nil, err
			}
			if strings.HasPrefix(target, "/") {
				cur, parents = f.rootIno, nil
			}
			parts = append(split(target), parts...)
			continue
		}
		parents = append(parents, cur)
		cur = next
		if len(parts) == 0 {
			return cur, nin, nil
		}
	}
	in, err := f.inode(cur)
	return cur, in, err
}

func split(p string) []string {
	var out []string
	for _, s := range strings.Split(p, "/") {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func (f *FS) readLink(in *inode) (string, error) {
	if in.size > 4096 {
		return "", errors.New("xfs: symbolic link target is too long")
	}
	if in.format == fmtLocal {
		return string(in.fork[:min(int64(len(in.fork)), in.size)]), nil
	}
	r, err := f.content(in)
	if err != nil {
		return "", err
	}
	buf := make([]byte, in.size)
	if _, err := r.ReadAt(buf, 0); err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if f.v5 && len(buf) >= 56 && bytes.HasPrefix(buf, []byte("XSLM")) { // the remote target has a header in version 5
		n := int(binary.BigEndian.Uint32(buf[8:]))
		if 56+n > len(buf) {
			return "", errors.New("xfs: corrupt symbolic link")
		}
		return string(buf[56 : 56+n]), nil
	}
	return string(buf), nil
}

// ReadDir lists the names in directory p.
func (f *FS) ReadDir(p string) ([]string, error) {
	_, in, err := f.resolve(path.Clean("/"+p), true)
	if err != nil {
		return nil, err
	}
	if in.mode&modeType != modeDir {
		return nil, fmt.Errorf("%w: %s is not a directory", ErrNotFound, p)
	}
	ents, err := f.dir(in)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		if e.name != "." && e.name != ".." {
			names = append(names, e.name)
		}
	}
	sort.Strings(names)
	return names, nil
}

// Open opens the regular file at p, following symbolic links.
func (f *FS) Open(p string) (*File, error) {
	_, in, err := f.resolve(path.Clean("/"+p), true)
	if err != nil {
		return nil, err
	}
	if in.mode&modeType != modeRegular {
		return nil, fmt.Errorf("xfs: %s is not a regular file", p)
	}
	r, err := f.content(in)
	if err != nil {
		return nil, err
	}
	return &File{r}, nil
}

// Exists reports whether p exists.
func (f *FS) Exists(p string) bool {
	_, _, err := f.resolve(path.Clean("/"+p), true)
	return err == nil
}
