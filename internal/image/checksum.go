package image

import (
	"bufio"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"
)

var hexLen = map[string]int{"sha256": 64, "sha512": 128}

// bsdLine matches "SHA256 (file) = hex", the BSD tag format (`sha256sum --tag`).
var bsdLine = regexp.MustCompile(`^(?i)(SHA256|SHA512) \((.+)\) = ([0-9a-fA-F]+)$`)

// ParseChecksum finds the checksum of file in a published checksum list.
// It understands the GNU "hex  file" format (Debian and AlmaLinux publish this) and the
// BSD "SHA256 (file) = hex" format; other lines, such as comments and PGP armor, are ignored.
// The file name must match exactly, so "x-latest.qcow2" never picks up "x-ext4-latest.qcow2".
func ParseChecksum(r io.Reader, typ, file string) (string, error) {
	want, ok := hexLen[typ]
	if !ok {
		return "", fmt.Errorf("unsupported checksum type %q", typ)
	}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		var sum, name string
		if m := bsdLine.FindStringSubmatch(line); m != nil {
			if !strings.EqualFold(m[1], typ) {
				continue
			}
			sum, name = m[3], m[2]
		} else if f := strings.Fields(line); len(f) == 2 {
			sum, name = f[0], strings.TrimPrefix(f[1], "*")
		} else {
			continue
		}
		if path.Base(name) != file || len(sum) != want || !isHex(sum) {
			continue
		}
		return strings.ToLower(sum), nil
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("no %s checksum for %q in checksum file", typ, file)
}

func isHex(s string) bool {
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return false
		}
	}
	return true
}
