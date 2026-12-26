package image

import (
	"os"
	"strings"
	"testing"
)

const (
	h256 = "d41d8cd98f00b204e9800998ecf8427ed41d8cd98f00b204e9800998ecf8427e"
	h512 = h256 + h256
)

func TestParseChecksum(t *testing.T) {
	tests := []struct {
		name, typ, file, in, want, wantErr string
	}{
		{"gnu (debian)", "sha512", "d.qcow2", h512 + "  d.qcow2\n" + h512[:128-1] + "x  other\n", h512, ""},
		{"gnu binary marker", "sha256", "d.qcow2", h256 + " *d.qcow2\n", h256, ""},
		{"gnu with ./ prefix", "sha256", "d.qcow2", h256 + "  ./d.qcow2\n", h256, ""},
		{"bsd tag format with armor and comments", "sha256", "A.qcow2",
			"-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA256\n\n# A.qcow2: 123 bytes\nSHA256 (A.qcow2) = " + h256 + "\n-----BEGIN PGP SIGNATURE-----\nabc\n", h256, ""},
		{"uppercase hex is normalized", "sha256", "d", strings.ToUpper(h256) + "  d\n", h256, ""},
		{"wrong type is skipped", "sha512", "d", "SHA256 (d) = " + h256 + "\n", "", "no sha512 checksum"},
		{"wrong length is skipped", "sha256", "d", h256[:60] + "  d\n", "", "no sha256 checksum"},
		{"non-hex is skipped", "sha256", "d", strings.Repeat("z", 64) + "  d\n", "", "no sha256 checksum"},
		{"missing file", "sha256", "d", h256 + "  e\n", "", "no sha256 checksum"},
		{"unsupported type", "md5", "d", "", "", "unsupported checksum type"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseChecksum(strings.NewReader(tc.in), tc.typ, tc.file)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// The fixtures are the real files published by the upstreams (see testdata/).
func TestParseChecksumRealUpstreamFiles(t *testing.T) {
	tests := []struct{ fixture, typ, file, want string }{
		{"almalinux-10-CHECKSUM.txt", "sha256", "AlmaLinux-10-GenericCloud-latest.x86_64.qcow2",
			"b8efabfc602bc911b9345a004906b4bcc42e8ef164f9f207076ccd3305020c78"},
		// Same file list, similarly named neighbour: must not be confused with the one above.
		{"almalinux-10-CHECKSUM.txt", "sha256", "AlmaLinux-10-GenericCloud-ext4-latest.x86_64.qcow2",
			"14a4d63c3e374de054b86c78bf50e5c097c7c58b60585690d0b2ff86430bd457"},
		{"debian-13-SHA512SUMS.txt", "sha512", "debian-13-genericcloud-amd64.qcow2", ""},
	}
	for _, tc := range tests {
		t.Run(tc.fixture+"/"+tc.file, func(t *testing.T) {
			f, err := os.Open("testdata/" + tc.fixture)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			got, err := ParseChecksum(f, tc.typ, tc.file)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want != "" && got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
			if len(got) != hexLen[tc.typ] {
				t.Errorf("checksum %q has the wrong length", got)
			}
		})
	}
}
