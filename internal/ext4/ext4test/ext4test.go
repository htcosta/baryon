// Package ext4test builds tiny ext4 file systems in memory, for tests of code that reads them.
//
// The layout is the smallest a reader has to understand: 1 KiB blocks, one block group, 256-byte
// inodes, extent-mapped files and one-block directories. It is enough to exercise what the reader
// parses; real cloud images are covered by the integration tests.
package ext4test

import (
	"encoding/binary"
	"testing"
)

const (
	// Block is the block size of the images built here.
	Block = 1024
	// Root is the inode number of the root directory.
	Root = 2

	inodeSize = 256
	itableBl  = 3
	itableN   = 8 // blocks of inode table
	dataBl    = itableBl + itableN
	// Blocks is the size of every image in blocks.
	Blocks = 256

	incompatFiletype = 0x0002
	incompatExtents  = 0x0040
	inodeExtents     = 0x80000
	modeDir          = 0x4000
	modeRegular      = 0x8000
	modeSymlink      = 0xA000
)

// Image is a file system under construction.
type Image struct {
	t      *testing.T
	img    []byte
	nextIn uint32
	nextBl int64
	dirs   map[uint32][]entry
}

type entry struct {
	name string
	ino  uint32
	kind byte
}

// New starts an empty file system containing only the root directory.
func New(t *testing.T) *Image {
	t.Helper()
	b := &Image{t: t, img: make([]byte, Blocks*Block), nextIn: 11, nextBl: dataBl, dirs: map[uint32][]entry{Root: nil}}
	le := binary.LittleEndian
	sb := b.img[1024:]
	le.PutUint32(sb[0x0:], itableN*Block/inodeSize) // inodes
	le.PutUint32(sb[0x4:], Blocks)
	le.PutUint32(sb[0x14:], 1) // first data block
	le.PutUint32(sb[0x20:], Blocks)
	le.PutUint32(sb[0x28:], itableN*Block/inodeSize)
	le.PutUint16(sb[0x38:], 0xEF53)
	le.PutUint32(sb[0x4C:], 1)
	le.PutUint16(sb[0x58:], inodeSize)
	le.PutUint32(sb[0x60:], incompatFiletype|incompatExtents)
	copy(sb[0x78:], "testfs")
	le.PutUint32(b.img[2*Block+8:], itableBl) // group descriptor: where the inode table is
	return b
}

func (b *Image) alloc(n int) int64 {
	b.t.Helper()
	s := b.nextBl
	b.nextBl += int64(n)
	if b.nextBl > Blocks {
		b.t.Fatal("ext4test: image full")
	}
	return s
}

func (b *Image) putInode(ino uint32, mode uint16, size int, flags uint32, block []byte) {
	off := itableBl*Block + int(ino-1)*inodeSize
	raw := b.img[off : off+inodeSize]
	le := binary.LittleEndian
	le.PutUint16(raw[0:], mode)
	le.PutUint32(raw[4:], uint32(size))
	le.PutUint32(raw[0x20:], flags)
	copy(raw[0x28:], block)
}

// extents encodes leaf extents ({file block, length, disk block}) as an inode's i_block.
func extents(list ...[3]int64) []byte {
	b := make([]byte, 60)
	le := binary.LittleEndian
	le.PutUint16(b[0:], 0xF30A)
	le.PutUint16(b[2:], uint16(len(list)))
	le.PutUint16(b[4:], 4)
	for i, e := range list {
		x := b[12+12*i:]
		le.PutUint32(x[0:], uint32(e[0]))
		le.PutUint16(x[4:], uint16(e[1]))
		le.PutUint16(x[6:], uint16(e[2]>>32))
		le.PutUint32(x[8:], uint32(e[2]))
	}
	return b
}

// File adds a regular file to the directory with inode parent and returns its inode.
func (b *Image) File(parent uint32, name string, data []byte) uint32 {
	b.t.Helper()
	ino := b.nextIn
	b.nextIn++
	blocks := (len(data) + Block - 1) / Block
	blk := extents()
	if blocks > 0 {
		start := b.alloc(blocks)
		copy(b.img[start*Block:], data)
		blk = extents([3]int64{0, int64(blocks), start})
	}
	b.putInode(ino, modeRegular|0o644, len(data), inodeExtents, blk)
	b.dirs[parent] = append(b.dirs[parent], entry{name, ino, 1})
	return ino
}

// Dir adds a directory and returns its inode.
func (b *Image) Dir(parent uint32, name string) uint32 {
	ino := b.nextIn
	b.nextIn++
	b.dirs[ino] = nil
	b.dirs[parent] = append(b.dirs[parent], entry{name, ino, 2})
	return ino
}

// Symlink adds a symbolic link (a short one, kept in the inode).
func (b *Image) Symlink(parent uint32, name, target string) {
	ino := b.nextIn
	b.nextIn++
	var blk [60]byte
	copy(blk[:], target)
	b.putInode(ino, modeSymlink|0o777, len(target), 0, blk[:])
	b.dirs[parent] = append(b.dirs[parent], entry{name, ino, 7})
}

// Bytes finishes the directories and returns the file system.
func (b *Image) Bytes() []byte {
	b.t.Helper()
	for ino, ents := range b.dirs {
		all := append([]entry{{".", ino, 2}, {"..", Root, 2}}, ents...)
		start := b.alloc(1)
		blk := b.img[start*Block : (start+1)*Block]
		off := 0
		for i, e := range all {
			rec := (8 + len(e.name) + 3) &^ 3
			if i == len(all)-1 {
				rec = Block - off
			}
			binary.LittleEndian.PutUint32(blk[off:], e.ino)
			binary.LittleEndian.PutUint16(blk[off+4:], uint16(rec))
			blk[off+6] = byte(len(e.name))
			blk[off+7] = e.kind
			copy(blk[off+8:], e.name)
			off += rec
		}
		b.putInode(ino, modeDir|0o755, Block, inodeExtents, extents([3]int64{0, 1, start}))
	}
	return b.img
}

// Inode returns the raw bytes of an inode inside an image made by Bytes, for a test that forges what a hostile image
// would hold. Changes to the slice change the image.
func Inode(img []byte, ino uint32) []byte {
	off := itableBl*Block + int(ino-1)*inodeSize
	return img[off : off+inodeSize]
}
