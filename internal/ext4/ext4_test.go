package ext4

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/htcosta/baryon/internal/ext4/ext4test"
)

func fixture(t *testing.T) (*FS, []byte) {
	t.Helper()
	b := ext4test.New(t)
	boot := b.Dir(2, "boot")
	big := bytes.Repeat([]byte("0123456789abcdef"), 300) // spans several blocks
	b.File(boot, "vmlinuz-6.1", big)
	b.File(boot, "initrd.img-6.1", []byte("initrd"))
	b.File(boot, "empty", nil)
	b.Symlink(2, "vmlinuz", "boot/vmlinuz-6.1")
	b.Symlink(2, "abs", "/boot/initrd.img-6.1")
	b.Symlink(2, "loop", "loop")
	etc := b.Dir(2, "etc")
	b.File(etc, "fstab", []byte("x"))
	f, err := Open(bytes.NewReader(b.Bytes()), 0)
	if err != nil {
		t.Fatal(err)
	}
	return f, big
}

func TestReadsFilesAndDirectories(t *testing.T) {
	f, big := fixture(t)
	names, err := f.ReadDir("/boot")
	if err != nil {
		t.Fatal(err)
	}
	if got := len(names); got != 3 || names[0] != "empty" || names[1] != "initrd.img-6.1" || names[2] != "vmlinuz-6.1" {
		t.Fatalf("names = %v", names)
	}
	file, err := f.Open("/boot/vmlinuz-6.1")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(file.Reader())
	if !bytes.Equal(got, big) || file.Size() != int64(len(big)) {
		t.Fatalf("content differs: %d bytes, want %d", len(got), len(big))
	}
	if f.Label() != "testfs" {
		t.Fatalf("label = %q", f.Label())
	}
}

func TestReadAtAnOffsetAcrossBlocks(t *testing.T) {
	f, big := fixture(t)
	file, _ := f.Open("/boot/vmlinuz-6.1")
	buf := make([]byte, 2000)
	n, err := file.ReadAt(buf, 700)
	if err != nil || n != 2000 || !bytes.Equal(buf, big[700:2700]) {
		t.Fatalf("n=%d err=%v", n, err)
	}
	n, err = file.ReadAt(buf, int64(len(big))-10)
	if n != 10 || !errors.Is(err, io.EOF) {
		t.Fatalf("read past the end: n=%d err=%v", n, err)
	}
}

func TestSymlinksAreFollowed(t *testing.T) {
	f, big := fixture(t)
	for _, p := range []string{"/vmlinuz", "/boot/../vmlinuz"} {
		file, err := f.Open(p)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		got, _ := io.ReadAll(file.Reader())
		if !bytes.Equal(got, big) {
			t.Fatalf("%s: wrong content", p)
		}
	}
	if file, err := f.Open("/abs"); err != nil || file.Size() != 6 { // absolute target
		t.Fatalf("absolute link: %v", err)
	}
	if _, err := f.Open("/loop"); err == nil {
		t.Fatal("a symlink loop must not hang or succeed")
	}
}

func TestMissingAndWrongKinds(t *testing.T) {
	f, _ := fixture(t)
	if _, err := f.Open("/boot/nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if _, err := f.Open("/boot"); err == nil {
		t.Fatal("a directory is not a file")
	}
	if _, err := f.ReadDir("/boot/vmlinuz-6.1"); err == nil {
		t.Fatal("a file is not a directory")
	}
	if _, err := f.Open("/etc/fstab/x"); err == nil {
		t.Fatal("a path through a file must fail")
	}
	if !f.Exists("/etc") || f.Exists("/usr") {
		t.Fatal("Exists is wrong")
	}
	empty, err := f.Open("/boot/empty")
	if err != nil || empty.Size() != 0 {
		t.Fatalf("empty file: %v", err)
	}
}

func TestRejectsWhatIsNotExt4(t *testing.T) {
	if _, err := Open(bytes.NewReader(make([]byte, 4096)), 0); !errors.Is(err, ErrNotExt4) {
		t.Fatalf("zeros: %v", err)
	}
	if _, err := Open(bytes.NewReader(nil), 0); !errors.Is(err, ErrNotExt4) {
		t.Fatalf("empty: %v", err)
	}
	img := ext4test.New(t).Bytes()
	binary.LittleEndian.PutUint32(img[1024+0x60:], 0x2|0x40|0x10) // meta_bg
	if _, err := Open(bytes.NewReader(img), 0); err == nil {
		t.Fatal("an unsupported layout must be refused, not misread")
	}
}

func TestFileSystemAtAnOffset(t *testing.T) {
	b := ext4test.New(t)
	b.File(2, "a", []byte("hi"))
	img := append(make([]byte, 5000), b.Bytes()...)
	f, err := Open(bytes.NewReader(img), 5000)
	if err != nil {
		t.Fatal(err)
	}
	file, err := f.Open("/a")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(file.Reader())
	if string(got) != "hi" {
		t.Fatalf("got %q", got)
	}
}

func TestACorruptDirectoryIsAnErrorNotAHang(t *testing.T) {
	b := ext4test.New(t)
	b.File(2, "a", []byte("hi"))
	img := b.Bytes()
	// Break the first record length of every directory block ("." entries are what identify them).
	for blk := 0; blk < ext4test.Blocks; blk++ {
		off := blk * ext4test.Block
		if binary.LittleEndian.Uint32(img[off:]) == 2 && img[off+6] == 1 && img[off+8] == '.' {
			binary.LittleEndian.PutUint16(img[off+4:], 3)
		}
	}
	f, err := Open(bytes.NewReader(img), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.ReadDir("/"); err == nil {
		t.Fatal("corrupt directory accepted")
	}
}

// putHeader writes an extent node header (and returns the entries area): the magic, how many entries, how deep.
func putHeader(node []byte, entries, level int) []byte {
	le := binary.LittleEndian
	le.PutUint16(node[0:], 0xF30A)
	le.PutUint16(node[2:], uint16(entries))
	le.PutUint16(node[6:], uint16(level))
	return node[12:]
}

// putIndex writes the i-th index entry of a node: the block it leads to.
func putIndex(entries []byte, i int, block int64) {
	e := entries[12*i:]
	binary.LittleEndian.PutUint32(e[4:], uint32(block))
	binary.LittleEndian.PutUint16(e[8:], uint16(block>>32))
}

// An extent tree whose block points at itself would be walked for ever, then crash the process with a stack overflow
// that cannot be recovered. This is the case of `bn image pull` reading an image from a hostile source.
func TestAnExtentTreeThatPointsAtItselfIsAnErrorNotAStackOverflow(t *testing.T) {
	b := ext4test.New(t)
	ino := b.File(2, "loop", make([]byte, ext4test.Block))
	img := b.Bytes()
	raw := ext4test.Inode(img, ino)
	blk := int64(binary.LittleEndian.Uint32(raw[0x28+12+8:])) // the block that holds the file's data
	node := img[blk*ext4test.Block : (blk+1)*ext4test.Block]
	clear(node)
	putIndex(putHeader(node, 1, 1), 0, blk) // a level-1 node whose only child is itself
	root := raw[0x28 : 0x28+60]
	clear(root)
	putIndex(putHeader(root, 1, 2), 0, blk)
	f, err := Open(bytes.NewReader(img), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Open("/loop"); err == nil {
		t.Fatal("a tree that does not descend was accepted")
	}
}

// A tree that fans out into the same blocks again and again is finite but enormous.
func TestAnExtentTreeThatFansOutIsRefused(t *testing.T) {
	b := ext4test.New(t)
	ino := b.File(2, "fan", make([]byte, 3*ext4test.Block))
	img := b.Bytes()
	raw := ext4test.Inode(img, ino)
	leafBlk := int64(binary.LittleEndian.Uint32(raw[0x28+12+8:]))
	aBlk, bBlk := leafBlk+1, leafBlk+2 // two more blocks of the file's own data
	block := func(n int64) []byte { return img[n*ext4test.Block : (n+1)*ext4test.Block] }
	clear(block(leafBlk))
	putHeader(block(leafBlk), 0, 0) // a leaf with no extents: the walk is what is being measured
	const per = 84                  // entries that fit in a block
	bNode := putHeader(block(bBlk), per, 1)
	aNode := putHeader(block(aBlk), per, 2)
	for i := 0; i < per; i++ {
		putIndex(bNode, i, leafBlk)
		putIndex(aNode, i, bBlk)
	}
	root := raw[0x28 : 0x28+60]
	clear(root)
	rootEntries := putHeader(root, 4, 3)
	for i := 0; i < 4; i++ {
		putIndex(rootEntries, i, aBlk)
	}
	f, err := Open(bytes.NewReader(img), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Open("/fan"); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("want the tree refused as too large, got %v", err)
	}
}

func TestAnInodeWithANegativeSizeIsRefused(t *testing.T) {
	b := ext4test.New(t)
	ino := b.File(2, "neg", []byte("x"))
	img := b.Bytes()
	binary.LittleEndian.PutUint32(ext4test.Inode(img, ino)[0x6C:], 0x80000000) // the size's high half, top bit set
	f, err := Open(bytes.NewReader(img), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Open("/neg"); err == nil || !strings.Contains(err.Error(), "negative size") {
		t.Fatalf("want a refusal, got %v", err)
	}
}
