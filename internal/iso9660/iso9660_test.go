package iso9660

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

var stamp = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func memFile(name string, data []byte) File {
	return File{Name: name, Size: int64(len(data)), Open: func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }}
}

// read is a reader written from the standard, not from the writer: it finds the descriptor with the
// given type, reads its root directory and returns every file by name. joliet selects the
// supplementary descriptor and UCS-2 names.
func read(t *testing.T, img []byte, joliet bool) (label string, files map[string][]byte) {
	t.Helper()
	if len(img)%sector != 0 {
		t.Fatalf("size %d is not a whole number of sectors", len(img))
	}
	var vd []byte
	for lba := 16; ; lba++ {
		d := img[lba*sector : (lba+1)*sector]
		if string(d[1:6]) != "CD001" || d[6] != 1 {
			t.Fatalf("sector %d is not a volume descriptor", lba)
		}
		if d[0] == 255 {
			break
		}
		if (joliet && d[0] == 2) || (!joliet && d[0] == 1) {
			vd = d
		}
	}
	if vd == nil {
		t.Fatalf("no descriptor (joliet=%v)", joliet)
	}
	le, be := binary.LittleEndian, binary.BigEndian
	if le.Uint32(vd[80:]) != be.Uint32(vd[84:]) || int(le.Uint32(vd[80:]))*sector != len(img) {
		t.Errorf("volume space size %d/%d for an image of %d bytes", le.Uint32(vd[80:]), be.Uint32(vd[84:]), len(img))
	}
	if le.Uint16(vd[128:]) != 2048 || be.Uint16(vd[130:]) != 2048 {
		t.Errorf("block size is not 2048 in both orders")
	}
	if joliet {
		label = decodeUCS2(vd[40:72])
	} else {
		label = string(vd[40:72])
	}
	label = strings.TrimRight(label, " ")

	root := vd[156:190]
	lba, size := le.Uint32(root[2:]), le.Uint32(root[10:])
	if lba != be.Uint32(root[6:]) || size != be.Uint32(root[14:]) {
		t.Errorf("root record's both-endian fields disagree")
	}
	dir := img[int(lba)*sector : int(lba)*sector+int(size)]
	files = map[string][]byte{}
	for off := 0; off < len(dir); {
		n := int(dir[off])
		if n == 0 { // padding to the next sector
			off = (off/sector + 1) * sector
			continue
		}
		if n%2 != 0 || off+n > len(dir) || (off/sector) != ((off+n-1)/sector) {
			t.Fatalf("bad record length %d at %d", n, off)
		}
		r := dir[off : off+n]
		idLen := int(r[32])
		id := r[33 : 33+idLen]
		if !(idLen == 1 && (id[0] == 0 || id[0] == 1)) {
			name := string(id)
			if joliet {
				name = decodeUCS2(id)
			} else {
				name = strings.TrimSuffix(name, ";1")
			}
			fl, fs := le.Uint32(r[2:]), le.Uint32(r[10:])
			if fs != be.Uint32(r[14:]) || fl != be.Uint32(r[6:]) {
				t.Errorf("%s: both-endian fields disagree", name)
			}
			if r[25]&2 != 0 {
				t.Fatalf("%s: a directory in a flat image", name)
			}
			files[name] = img[int(fl)*sector : int(fl)*sector+int(fs)]
		}
		off += n
	}
	// The path tables name the root, and agree with each other.
	l, m := le.Uint32(vd[140:]), be.Uint32(vd[148:])
	if le.Uint32(img[int(l)*sector+2:]) != lba || be.Uint32(img[int(m)*sector+2:]) != lba {
		t.Errorf("path tables do not point at the root directory")
	}
	return label, files
}

func decodeUCS2(b []byte) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.BigEndian.Uint16(b[2*i:])
	}
	return string(utf16.Decode(u))
}

func build(t *testing.T, label string, files ...File) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := Write(&b, files, label, stamp); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestBothTreesHoldTheSameFiles(t *testing.T) {
	data := map[string][]byte{
		"user-data":      []byte("#cloud-config\n{}\n"),
		"meta-data":      []byte("instance-id: web1-1\nlocal-hostname: web1\n"),
		"network-config": []byte("version: 2\n"),
		"vendor-data":    []byte("#!/bin/sh\necho hi\n"),
		"baryon-agent":   bytes.Repeat([]byte{0xAB}, 3*sector+17), // not a whole number of sectors
		"empty":          nil,
	}
	var files []File
	for n, d := range data {
		files = append(files, memFile(n, d))
	}
	img := build(t, "cidata", files...)

	label, jol := read(t, img, true)
	if label != "cidata" {
		t.Errorf("joliet label = %q", label)
	}
	plabel, prim := read(t, img, false)
	if plabel != "CIDATA" {
		t.Errorf("primary label = %q", plabel)
	}
	for name, want := range data {
		if got := jol[name]; !bytes.Equal(got, want) {
			t.Errorf("joliet %s: %d bytes, want %d", name, len(got), len(want))
		}
	}
	if len(jol) != len(data) || len(prim) != len(data) {
		t.Errorf("joliet has %d files, primary %d, want %d", len(jol), len(prim), len(data))
	}
	if !bytes.Equal(prim["USER_DAT."], data["user-data"]) || !bytes.Equal(prim["BARYON_A."], data["baryon-agent"]) {
		t.Errorf("primary names: %v", keys(prim))
	}
}

func keys(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestShadowNamesAreUniqueAndValid(t *testing.T) {
	img := build(t, "x", memFile("user-data", []byte("a")), memFile("user_data", []byte("b")), memFile("user.data", []byte("c")),
		memFile("a-very-long-file-name.with.dots.and.more", []byte("d")))
	_, prim := read(t, img, false)
	if len(prim) != 4 {
		t.Fatalf("primary tree has %v: two names collapsed into one", keys(prim))
	}
	for name := range prim {
		base, ext, _ := strings.Cut(name, ".")
		if len(base) > 8 || len(ext) > 3 || strings.ToUpper(name) != name {
			t.Errorf("%q is not a valid 8.3 name", name)
		}
	}
}

func TestADirectoryLargerThanASectorKeepsRecordsWhole(t *testing.T) {
	var files []File
	want := map[string][]byte{}
	for i := 0; i < 120; i++ { // 120 records of about 70 bytes need several sectors
		n := fmt.Sprintf("a-rather-long-file-name-number-%03d.yaml", i)
		d := []byte(n)
		files = append(files, memFile(n, d))
		want[n] = d
	}
	_, jol := read(t, build(t, "cidata", files...), true)
	if len(jol) != 120 {
		t.Fatalf("read back %d files", len(jol))
	}
	for n, d := range want {
		if !bytes.Equal(jol[n], d) {
			t.Fatalf("%s differs", n)
		}
	}
}

func TestSameInputsGiveTheSameBytes(t *testing.T) {
	f := []File{memFile("meta-data", []byte("x")), memFile("user-data", []byte("y"))}
	if !bytes.Equal(build(t, "cidata", f...), build(t, "cidata", f...)) {
		t.Fatal("the image is not reproducible")
	}
}

func TestRefusals(t *testing.T) {
	for name, files := range map[string][]File{
		"slash":      {memFile("a/b", nil)},
		"semicolon":  {memFile("a;1", nil)},
		"dots":       {memFile("..", nil)},
		"too long":   {memFile(strings.Repeat("a", 65), nil)},
		"duplicates": {memFile("a", nil), memFile("a", nil)},
		"control":    {memFile("a\nb", nil)},
	} {
		if err := Write(io.Discard, files, "cidata", stamp); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	for _, label := range []string{"", strings.Repeat("a", 17), "café"} {
		if err := Write(io.Discard, nil, label, stamp); err == nil {
			t.Errorf("label %q accepted", label)
		}
	}
}

func TestAFileThatChangesSizeWhileWrittenIsAnError(t *testing.T) {
	f := File{Name: "x", Size: 10, Open: func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("only 4")), nil }}
	if err := Write(io.Discard, []File{f}, "cidata", stamp); err == nil {
		t.Fatal("a short file went unnoticed")
	}
	long := File{Name: "x", Size: 2, Open: func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("way too long")), nil }}
	if err := Write(io.Discard, []File{long}, "cidata", stamp); err == nil {
		t.Fatal("a file that grew went unnoticed")
	}
}

func TestFromDirFollowsLinksAndRefusesSubdirectories(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "binary")
	os.WriteFile(target, []byte("payload"), 0o755)
	os.WriteFile(filepath.Join(dir, "meta-data"), []byte("m"), 0o600)
	os.Symlink(target, filepath.Join(dir, "baryon-agent"))
	files, err := FromDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, got := read(t, build(t, "cidata", files...), true)
	if string(got["baryon-agent"]) != "payload" || string(got["meta-data"]) != "m" {
		t.Errorf("got %v", got)
	}
	os.Mkdir(filepath.Join(dir, "sub"), 0o755)
	if _, err := FromDir(dir); err == nil {
		t.Error("a subdirectory was accepted")
	}
}
