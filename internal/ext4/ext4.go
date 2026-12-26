// Package ext4 reads files out of an ext2/3/4 file system image, read-only. It exists so image
// import can take the kernel and initrd out of a cloud image without root, loop devices or libguestfs.
//
// Only what cloud images use is supported: extent-mapped files, with or without 64-bit and flex_bg.
// Anything else (inline data, compression, encryption, block-mapped files) is reported as an error
// rather than read wrongly.
package ext4

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
)

const (
	magic       = 0xEF53
	rootInode   = 2
	maxSymlinks = 8
	maxDirSize  = 64 << 20 // a directory larger than this is not one we want to read into memory
	maxDepth    = 5        // extent tree depth the format allows
	maxNodes    = 4096     // blocks of an extent tree that one file may have: a real tree has a handful
	maxExtents  = 1 << 18  // extents of one file

	incompatCompression = 0x0001
	incompatFiletype    = 0x0002
	incompatExtents     = 0x0040
	incompat64bit       = 0x0080
	incompatFlexBG      = 0x0200
	incompatEncrypt     = 0x10000
	incompatInlineData  = 0x8000
	// supportedIncompat is what we understand; recover (0x4) and others that change layout are refused.
	supportedIncompat = incompatFiletype | incompatExtents | incompat64bit | incompatFlexBG | 0x4 | 0x40 | 0x100 /*mmp*/ | 0x400 /*ea_inode*/ | 0x2000 /*csum_seed*/ | 0x20000 /*casefold*/

	inodeExtents = 0x80000
	inodeInline  = 0x10000000

	modeType    = 0xF000
	modeDir     = 0x4000
	modeRegular = 0x8000
	modeSymlink = 0xA000
)

// ErrNotExt4 means the data is not an ext2/3/4 file system.
var ErrNotExt4 = errors.New("not an ext2/3/4 file system")

// ErrNotFound is returned for a path that does not exist.
var ErrNotFound = errors.New("no such file or directory")

// FS is an opened file system.
type FS struct {
	r           io.ReaderAt
	base        int64 // byte offset of the file system in r
	blockSize   int64
	inodeSize   int64
	perGroup    int64
	firstData   int64
	descSize    int64
	is64        bool
	groups      int64
	blocks      int64
	label       string
	groupTables int64 // block of the group descriptor table
}

// Open reads the superblock of the file system that starts at byte offset base of r.
func Open(r io.ReaderAt, base int64) (*FS, error) {
	sb := make([]byte, 1024)
	if _, err := r.ReadAt(sb, base+1024); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotExt4, err)
	}
	if binary.LittleEndian.Uint16(sb[0x38:]) != magic {
		return nil, ErrNotExt4
	}
	le := binary.LittleEndian
	logBlock := le.Uint32(sb[0x18:])
	if logBlock > 6 {
		return nil, fmt.Errorf("%w: block size 2^%d is not valid", ErrNotExt4, 10+logBlock)
	}
	f := &FS{
		r: r, base: base,
		blockSize: 1024 << logBlock,
		perGroup:  int64(le.Uint32(sb[0x28:])),
		firstData: int64(le.Uint32(sb[0x14:])),
		inodeSize: 128,
		descSize:  32,
		blocks:    int64(le.Uint32(sb[0x4:])),
	}
	if le.Uint32(sb[0x4C:]) >= 1 { // revision 1 and later have a variable inode size
		f.inodeSize = int64(le.Uint16(sb[0x58:]))
	}
	incompat := le.Uint32(sb[0x60:])
	if incompat&incompatCompression != 0 || incompat&incompatEncrypt != 0 || incompat&incompatInlineData != 0 {
		return nil, errors.New("ext4: compressed, encrypted or inline-data file systems are not supported")
	}
	if unknown := incompat &^ supportedIncompat; unknown != 0 {
		return nil, fmt.Errorf("ext4: unsupported incompatible features 0x%x", unknown)
	}
	if incompat&incompat64bit != 0 {
		f.is64 = true
		f.descSize = int64(le.Uint16(sb[0xFE:]))
		f.blocks |= int64(le.Uint32(sb[0x150:])) << 32
		if f.descSize < 64 {
			return nil, fmt.Errorf("ext4: group descriptor size %d is not valid", f.descSize)
		}
	}
	if f.perGroup == 0 || f.inodeSize < 128 || f.inodeSize > f.blockSize {
		return nil, fmt.Errorf("%w: inconsistent superblock", ErrNotExt4)
	}
	blocksPerGroup := int64(le.Uint32(sb[0x20:]))
	if blocksPerGroup == 0 {
		return nil, fmt.Errorf("%w: inconsistent superblock", ErrNotExt4)
	}
	f.groups = (f.blocks - f.firstData + blocksPerGroup - 1) / blocksPerGroup
	f.groupTables = f.firstData + 1
	f.label = strings.TrimRight(string(sb[0x78:0x88]), "\x00")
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

type inode struct {
	mode  uint16
	size  int64
	flags uint32
	block [60]byte
}

func (f *FS) inode(n uint32) (*inode, error) {
	if n == 0 {
		return nil, errors.New("ext4: inode 0")
	}
	group := int64(n-1) / f.perGroup
	idx := int64(n-1) % f.perGroup
	if group >= f.groups {
		return nil, fmt.Errorf("ext4: inode %d is outside the file system", n)
	}
	desc := make([]byte, f.descSize)
	if err := f.readAt(desc, f.groupTables*f.blockSize+group*f.descSize); err != nil {
		return nil, fmt.Errorf("ext4: read group descriptor: %w", err)
	}
	table := int64(binary.LittleEndian.Uint32(desc[8:]))
	if f.is64 {
		table |= int64(binary.LittleEndian.Uint32(desc[0x28:])) << 32
	}
	raw := make([]byte, f.inodeSize)
	if err := f.readAt(raw, table*f.blockSize+idx*f.inodeSize); err != nil {
		return nil, fmt.Errorf("ext4: read inode %d: %w", n, err)
	}
	le := binary.LittleEndian
	in := &inode{
		mode:  le.Uint16(raw[0:]),
		size:  int64(le.Uint32(raw[4:])) | int64(le.Uint32(raw[0x6C:]))<<32,
		flags: le.Uint32(raw[0x20:]),
	}
	copy(in.block[:], raw[0x28:0x28+60])
	if in.flags&inodeInline != 0 {
		return nil, errors.New("ext4: inline data is not supported")
	}
	if in.size < 0 { // the high half of the size has its top bit set: not a size any file has
		return nil, fmt.Errorf("ext4: inode %d has a negative size", n)
	}
	return in, nil
}

// extent maps a run of file blocks to disk blocks; a nil run (start 0, hole) reads as zeros.
type extent struct {
	file   int64 // first file block
	length int64
	disk   int64 // first disk block
}

func (f *FS) extents(in *inode) ([]extent, error) {
	if in.flags&inodeExtents == 0 {
		return nil, errors.New("ext4: file is block-mapped, which is not supported")
	}
	var out []extent
	nodes := 0
	// walk reads one node. A tree is finite only if each child is one level below its parent, which the headers say but
	// do not guarantee: a block that points at itself has to end the walk, and so does a tree that fans out into the
	// same blocks over and over (a few thousand blocks and extents are far more than a kernel image needs).
	var walk func(node []byte, expect int) error
	walk = func(node []byte, expect int) error {
		le := binary.LittleEndian
		if len(node) < 12 || le.Uint16(node[0:]) != 0xF30A {
			return errors.New("ext4: bad extent header")
		}
		entries := int(le.Uint16(node[2:]))
		level := int(le.Uint16(node[6:]))
		if level > maxDepth || 12+12*entries > len(node) || (expect >= 0 && level != expect) {
			return errors.New("ext4: bad extent tree")
		}
		if nodes++; nodes > maxNodes {
			return errors.New("ext4: extent tree is too large")
		}
		for i := 0; i < entries; i++ {
			e := node[12+12*i:]
			if level == 0 {
				length := int64(le.Uint16(e[4:]))
				if length > 32768 { // an uninitialised extent reads as zeros, which a hole does
					continue
				}
				if len(out) >= maxExtents {
					return errors.New("ext4: file has too many extents")
				}
				out = append(out, extent{
					file:   int64(le.Uint32(e[0:])),
					length: length,
					disk:   int64(le.Uint32(e[8:])) | int64(le.Uint16(e[6:]))<<32,
				})
				continue
			}
			child := int64(le.Uint32(e[4:])) | int64(le.Uint16(e[8:]))<<32
			buf := make([]byte, f.blockSize)
			if err := f.readAt(buf, child*f.blockSize); err != nil {
				return fmt.Errorf("ext4: read extent block: %w", err)
			}
			if err := walk(buf, level-1); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(in.block[:], -1); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].file < out[j].file })
	return out, nil
}

// reader reads a file's bytes.
type reader struct {
	f    *FS
	size int64
	ext  []extent
}

func (f *FS) content(in *inode) (*reader, error) {
	ext, err := f.extents(in)
	if err != nil {
		return nil, err
	}
	return &reader{f: f, size: in.size, ext: ext}, nil
}

// ReadAt implements io.ReaderAt.
func (r *reader) ReadAt(p []byte, off int64) (int, error) {
	if off >= r.size {
		return 0, io.EOF
	}
	want := p
	short := false
	if int64(len(want)) > r.size-off {
		want, short = want[:r.size-off], true
	}
	bs := r.f.blockSize
	n := 0
	for n < len(want) {
		pos := off + int64(n)
		fb := pos / bs
		inBlock := pos % bs
		chunk := min(int64(len(want)-n), bs-inBlock)
		i := sort.Search(len(r.ext), func(i int) bool { return r.ext[i].file+r.ext[i].length > fb })
		if i < len(r.ext) && r.ext[i].file <= fb {
			// Read as much of this extent as the request covers in one go.
			e := r.ext[i]
			run := min(int64(len(want)-n), (e.file+e.length-fb)*bs-inBlock)
			if err := r.f.readAt(want[n:n+int(run)], (e.disk+fb-e.file)*bs+inBlock); err != nil {
				return n, err
			}
			n += int(run)
			continue
		}
		clear(want[n : n+int(chunk)]) // a hole
		n += int(chunk)
	}
	if short {
		return n, io.EOF
	}
	return n, nil
}

// File is a regular file.
type File struct {
	*reader
}

// Size is the file's length in bytes.
func (f *File) Size() int64 { return f.size }

// Reader returns a sequential reader over the whole file.
func (f *File) Reader() io.Reader { return io.NewSectionReader(f.reader, 0, f.size) }

type dirent struct {
	name  string
	inode uint32
}

func (f *FS) dir(in *inode) ([]dirent, error) {
	if in.size > maxDirSize {
		return nil, errors.New("ext4: directory is too large")
	}
	r, err := f.content(in)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, in.size)
	if _, err := r.ReadAt(buf, 0); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	var out []dirent
	// Directories are a sequence of blocks, each filled by its own run of entries. Hash-tree
	// directories keep their index inside entries that look empty (inode 0), so a linear
	// walk of every block finds all names.
	for blk := int64(0); blk*f.blockSize < int64(len(buf)); blk++ {
		b := buf[blk*f.blockSize : min((blk+1)*f.blockSize, int64(len(buf)))]
		for off := 0; off+8 <= len(b); {
			ino := binary.LittleEndian.Uint32(b[off:])
			recLen := int(binary.LittleEndian.Uint16(b[off+4:]))
			nameLen := int(b[off+6])
			if recLen < 8 || recLen%4 != 0 || off+recLen > len(b) || 8+nameLen > recLen {
				return nil, errors.New("ext4: corrupt directory")
			}
			if ino != 0 {
				out = append(out, dirent{name: string(b[off+8 : off+8+nameLen]), inode: ino})
			}
			off += recLen
		}
	}
	return out, nil
}

// resolve finds the inode of p, following symbolic links (also the last one when follow is set).
func (f *FS) resolve(p string, follow bool) (uint32, *inode, error) {
	cur := uint32(rootInode)
	parts := split(p)
	links := 0
	var parents []uint32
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
		next := uint32(0)
		for _, e := range ents {
			if e.name == name {
				next = e.inode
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
				return 0, nil, fmt.Errorf("ext4: too many symbolic links in %s", p)
			}
			target, err := f.readLink(nin)
			if err != nil {
				return 0, nil, err
			}
			if strings.HasPrefix(target, "/") {
				cur, parents = rootInode, nil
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
	if in.size < 60 && in.flags&inodeExtents == 0 { // a fast symlink keeps its target in the inode
		return string(in.block[:in.size]), nil
	}
	if in.size > 4096 {
		return "", errors.New("ext4: symbolic link target is too long")
	}
	r, err := f.content(in)
	if err != nil {
		return "", err
	}
	buf := make([]byte, in.size)
	if _, err := r.ReadAt(buf, 0); err != nil && !errors.Is(err, io.EOF) {
		return "", err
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
		return nil, fmt.Errorf("ext4: %s is not a regular file", p)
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
