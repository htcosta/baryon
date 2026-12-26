package xfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
	"time"
)

func TestExtentRecordsUnpack(t *testing.T) {
	// startoff 5 (54 bits), startblock 0x1234567 (52 bits), blockcount 7 (21 bits), written.
	pack := func(unwritten bool, off, start, count uint64) []byte {
		var l0, l1 uint64
		if unwritten {
			l0 = 1 << 63
		}
		l0 |= off << 9
		l0 |= start >> 43
		l1 = (start&(1<<43-1))<<21 | count
		b := make([]byte, 16)
		binary.BigEndian.PutUint64(b, l0)
		binary.BigEndian.PutUint64(b[8:], l1)
		return b
	}
	for _, c := range []struct {
		unwritten         bool
		off, start, count uint64
	}{
		{false, 5, 0x1234567, 7}, {true, 0, 1, 1}, {false, 1<<40 + 3, 1<<50 + 9, 1<<21 - 1}, {false, 0, 0, 0},
	} {
		e := unpack(pack(c.unwritten, c.off, c.start, c.count))
		if e.unwritten != c.unwritten || uint64(e.off) != c.off || uint64(e.start) != c.start || uint64(e.count) != c.count {
			t.Errorf("%+v unpacked as %+v", c, e)
		}
	}
}

func TestFsBlockNumbersGoThroughTheAllocationGroups(t *testing.T) {
	f := &FS{blockSize: 4096, agBlocks: 100000, agBlkLog: 17} // 2^17 > 100000: the AG number sits above bit 17
	if got := f.fsblockOffset(1<<17 | 5); got != (100000+5)*4096 {
		t.Errorf("AG 1 block 5 at %d", got)
	}
	if got := f.fsblockOffset(7); got != 7*4096 {
		t.Errorf("AG 0 block 7 at %d", got)
	}
}

func shortform(ftype bool, i8 bool, entries map[string]uint64, order []string) []byte {
	ino := 4
	hdr := []byte{byte(len(entries)), 0}
	if i8 {
		hdr = []byte{0, byte(len(entries))}
		ino = 8
	}
	b := append(hdr, make([]byte, ino)...) // the parent
	off := uint16(48)
	for _, name := range order {
		b = append(b, byte(len(name)), byte(off>>8), byte(off))
		b = append(b, name...)
		if ftype {
			b = append(b, 1)
		}
		n := make([]byte, ino)
		if ino == 4 {
			binary.BigEndian.PutUint32(n, uint32(entries[name]))
		} else {
			binary.BigEndian.PutUint64(n, entries[name])
		}
		b = append(b, n...)
		off += 16
	}
	return b
}

func TestShortFormDirectories(t *testing.T) {
	want := map[string]uint64{"vmlinuz-5.14.0": 131, "initramfs-5.14.0.img": 132, "efi": 99}
	order := []string{"efi", "initramfs-5.14.0.img", "vmlinuz-5.14.0"}
	for _, c := range []struct{ ftype, i8 bool }{{true, false}, {false, false}, {true, true}, {false, true}} {
		f := &FS{ftype: c.ftype}
		got, err := f.shortformDir(shortform(c.ftype, c.i8, want, order))
		if err != nil || len(got) != 3 {
			t.Fatalf("%+v: %v, %v", c, got, err)
		}
		for _, e := range got {
			if want[e.name] != e.ino {
				t.Errorf("%+v: %s = %d, want %d", c, e.name, e.ino, want[e.name])
			}
		}
	}
	f := &FS{ftype: true}
	if _, err := f.shortformDir([]byte{3, 0, 0, 0, 0, 0, 5}); err == nil {
		t.Error("a truncated directory accepted")
	}
}

// dataEntry encodes one directory entry as XFS lays it out in a data block.
func dataEntry(ftype bool, ino uint64, name string) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, ino)
	b = append(b, byte(len(name)))
	b = append(b, name...)
	if ftype {
		b = append(b, 1)
	}
	for (len(b)+2)%8 != 0 {
		b = append(b, 0)
	}
	return append(b, 0, 0) // the tag
}

func unused(n int) []byte {
	b := make([]byte, n)
	b[0], b[1] = 0xff, 0xff
	binary.BigEndian.PutUint16(b[2:], uint16(n))
	return b
}

func TestDataBlocksAndSingleBlockDirectories(t *testing.T) {
	f := &FS{ftype: true, v5: true}
	body := append(dataEntry(true, 128, "."), dataEntry(true, 64, "..")...)
	body = append(body, unused(24)...)
	body = append(body, dataEntry(true, 200, "vmlinuz-5.14.0-503.el9.x86_64")...)

	// A data block of a leaf or node directory: entries to the end of the block.
	data := make([]byte, 4096)
	copy(data, "XDD3")
	copy(data[64:], body)
	copy(data[64+len(body):], unused(len(data)-64-len(body)))
	got, err := f.dataBlock(data)
	if err != nil || len(got) != 3 || got[2].name != "vmlinuz-5.14.0-503.el9.x86_64" || got[2].ino != 200 {
		t.Fatalf("data block: %+v, %v", got, err)
	}

	// A single-block directory: the same entries, then two leaf (hash) entries and the tail, which are not entries.
	blk := make([]byte, 4096)
	copy(blk, "XDB3")
	copy(blk[64:], body)
	tail := len(blk) - 8
	binary.BigEndian.PutUint32(blk[tail:], 2) // two leaf entries
	leaf := tail - 16
	copy(blk[64+len(body):leaf], unused(leaf-64-len(body)))
	got, err = f.dataBlock(blk)
	if err != nil || len(got) != 3 {
		t.Fatalf("block directory: %+v, %v", got, err)
	}

	bad := make([]byte, 4096)
	copy(bad, "NOPE")
	if _, err := f.dataBlock(bad); err == nil {
		t.Error("a block that is not a directory block")
	}
	corrupt := append([]byte(nil), data...)
	copy(corrupt[64:], unused(8)[:2])
	binary.BigEndian.PutUint16(corrupt[66:], 3) // an unused run that is not a multiple of 8
	if _, err := f.dataBlock(corrupt); err == nil {
		t.Error("a corrupt run of unused space")
	}
}

func TestReadingAFileWithHolesAndUnwrittenExtents(t *testing.T) {
	const bs = 512
	disk := make([]byte, 16*bs)
	copy(disk[2*bs:], bytes.Repeat([]byte{'A'}, bs))   // block 2: file block 0
	copy(disk[5*bs:], bytes.Repeat([]byte{'B'}, 2*bs)) // blocks 5-6: file blocks 3-4
	for i := 8 * bs; i < 9*bs; i++ {
		disk[i] = 'X' // block 8: an unwritten extent, which must read as zeros whatever is on disk
	}
	f := &FS{r: bytes.NewReader(disk), blockSize: bs, agBlocks: 1 << 20, agBlkLog: 20}
	r := &reader{f: f, size: 7 * bs, ext: []extent{{off: 0, start: 2, count: 1}, {off: 3, start: 5, count: 2}, {off: 6, start: 8, count: 1, unwritten: true}}}
	got, err := io.ReadAll(io.NewSectionReader(r, 0, r.size))
	if err != nil || len(got) != 7*bs {
		t.Fatalf("%d bytes, %v", len(got), err)
	}
	want := bytes.Repeat([]byte{'A'}, bs)
	want = append(want, make([]byte, 2*bs)...) // blocks 1-2: a hole
	want = append(want, bytes.Repeat([]byte{'B'}, 2*bs)...)
	want = append(want, make([]byte, 2*bs)...) // block 5: a hole; block 6: unwritten
	if !bytes.Equal(got, want) {
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("first difference at byte %d (%q, want %q)", i, got[i], want[i])
			}
		}
	}
	// A read in the middle that crosses an extent boundary.
	buf := make([]byte, 600)
	if n, err := r.ReadAt(buf, 3*bs-100); err != nil || n != 600 || !bytes.Equal(buf, append(make([]byte, 100), bytes.Repeat([]byte{'B'}, 500)...)) {
		t.Errorf("crossing read: n=%d err=%v", n, err)
	}
	if _, err := r.ReadAt(buf, r.size); !errors.Is(err, io.EOF) {
		t.Errorf("read at the end: %v", err)
	}
}

func superblock() []byte {
	sb := make([]byte, 512)
	be := binary.BigEndian
	be.PutUint32(sb[0:], magicSB)
	be.PutUint32(sb[4:], 4096)
	be.PutUint64(sb[56:], 128)
	be.PutUint32(sb[84:], 65536)
	be.PutUint16(sb[100:], 5)
	be.PutUint16(sb[104:], 512)
	sb[123] = 3 // inodes per block: 8
	sb[124] = 16
	copy(sb[108:], "boot")
	be.PutUint32(sb[216:], incompatFtype)
	return sb
}

func TestOpenReadsTheSuperblockAndRefusesWhatItDoesNotKnow(t *testing.T) {
	f, err := Open(bytes.NewReader(superblock()), 0)
	if err != nil || f.blockSize != 4096 || f.rootIno != 128 || !f.v5 || !f.ftype || f.Label() != "boot" || f.agBlkShift != 19 {
		t.Fatalf("%+v, %v", f, err)
	}
	if _, err := Open(bytes.NewReader(make([]byte, 512)), 0); !errors.Is(err, ErrNotXFS) {
		t.Errorf("zeros: %v", err)
	}
	if _, err := Open(bytes.NewReader(nil), 0); !errors.Is(err, ErrNotXFS) {
		t.Errorf("empty: %v", err)
	}
	sb := superblock()
	binary.BigEndian.PutUint32(sb[216:], 0x4000) // an incompatible feature from the future
	if _, err := Open(bytes.NewReader(sb), 0); err == nil {
		t.Error("an unknown incompatible feature was accepted: it could be read wrongly")
	}
	sb = superblock()
	binary.BigEndian.PutUint16(sb[100:], 3)
	if _, err := Open(bytes.NewReader(sb), 0); err == nil {
		t.Error("version 3 accepted")
	}
	sb = superblock()
	binary.BigEndian.PutUint32(sb[4:], 3000) // not a power of two
	if _, err := Open(bytes.NewReader(sb), 0); err == nil {
		t.Error("an impossible block size accepted")
	}
	// At an offset inside a bigger image.
	img := append(make([]byte, 1<<20), superblock()...)
	if _, err := Open(bytes.NewReader(img), 1<<20); err != nil {
		t.Errorf("at an offset: %v", err)
	}
}

// The fields of an extent are 54 and 21 bits wide; multiplied by the block size they can wrap around. A forged offset of
// 1<<52 with 4 KiB blocks wraps to zero, which made ReadAt spin for ever.
func TestAnExtentOutOfRangeIsRefused(t *testing.T) {
	f := &FS{blockSize: 4096}
	for name, e := range map[string]extent{
		"offset that wraps": {off: 1 << 52, start: 1, count: 1},
		"start that wraps":  {off: 0, start: 1 << 52, count: 1},
		"negative":          {off: -1, start: 0, count: 1},
		"too many blocks":   {off: 0, start: 0, count: 1 << 50},
	} {
		if err := f.checkExtent(e); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := f.checkExtent(extent{off: 10, start: 100, count: 8}); err != nil {
		t.Errorf("an ordinary extent: %v", err)
	}
}

func TestReadAtDoesNotSpinOnAnExtentMapThatDoesNotMoveForward(t *testing.T) {
	f := &FS{r: bytes.NewReader(make([]byte, 1<<20)), blockSize: 4096, agBlocks: 1 << 20, agBlkLog: 20}
	r := &reader{f: f, size: 1 << 20, ext: []extent{{off: 1 << 52, start: 1, count: 1}}} // as if checkExtent had been bypassed
	done := make(chan error, 1)
	go func() { _, err := r.ReadAt(make([]byte, 4096), 0); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("want an error for a corrupt extent map")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ReadAt did not return")
	}
}

func TestAnExtentCountThatWrapsWhenMultipliedIsRefused(t *testing.T) {
	f := &FS{blockSize: 4096}
	in := &inode{format: fmtExtents, nexts: 1 << 60, fork: make([]byte, 16)} // 1<<60 * 16 wraps to 0
	if _, err := f.extents(in); err == nil {
		t.Error("a count that wraps to zero when multiplied by 16 was accepted")
	}
}

// A directory entry's name length is the byte after its inode number: an entry that starts in the last eight bytes of a
// block has no such byte, and reading it panicked.
func TestADirectoryBlockEndingInsideAnEntryIsNotAPanic(t *testing.T) {
	f := &FS{}
	b := make([]byte, 24)
	copy(b, "XD2D") // a 16-byte header, then 8 bytes: room for an inode number and nothing else
	binary.BigEndian.PutUint64(b[16:], 77)
	got, err := f.dataBlock(b)
	if err != nil || len(got) != 0 {
		t.Errorf("got %+v, %v: the 8 bytes cannot hold an entry and must be skipped", got, err)
	}
}

func TestExtentsReadFromAnInodeAreCheckedBeforeTheyAreUsed(t *testing.T) {
	f := &FS{blockSize: 4096}
	rec := make([]byte, 16)
	binary.BigEndian.PutUint64(rec[0:], uint64(1<<52)<<9) // startoff 1<<52, startblock 0
	binary.BigEndian.PutUint64(rec[8:], 1)                // blockcount 1
	in := &inode{format: fmtExtents, nexts: 1, fork: rec}
	if _, err := f.extents(in); err == nil {
		t.Error("an extent whose byte offset wraps around was accepted")
	}
}
