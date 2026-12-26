package instance

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Size is a byte count that reads and writes as "2GiB" in YAML. Units are binary:
// B, KiB, MiB, GiB, TiB (K, M, G, T are accepted as shorthand).
type Size int64

const (
	KiB Size = 1 << (10 * (iota + 1))
	MiB
	GiB
	TiB
)

var units = []struct {
	suffix string
	mult   Size
}{
	{"TiB", TiB}, {"GiB", GiB}, {"MiB", MiB}, {"KiB", KiB},
	{"T", TiB}, {"G", GiB}, {"M", MiB}, {"K", KiB}, {"B", 1},
}

// ParseSize parses "512MiB", "2 GiB", "20G" or a plain number of bytes.
func ParseSize(s string) (Size, error) {
	orig := s
	s = strings.TrimSpace(s)
	mult := Size(1)
	for _, u := range units {
		if rest, ok := strings.CutSuffix(s, u.suffix); ok {
			s, mult = strings.TrimSpace(rest), u.mult
			break
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid size %q (examples: 512MiB, 2GiB, 20G)", orig)
	}
	if n != 0 && int64(mult) > (1<<62)/n {
		return 0, fmt.Errorf("size %q is too large", orig)
	}
	return Size(n) * mult, nil
}

// String formats the size with the largest unit that divides it exactly.
func (s Size) String() string {
	for _, u := range []struct {
		suffix string
		mult   Size
	}{{"TiB", TiB}, {"GiB", GiB}, {"MiB", MiB}, {"KiB", KiB}} {
		if s >= u.mult && s%u.mult == 0 {
			return fmt.Sprintf("%d%s", s/u.mult, u.suffix)
		}
	}
	return fmt.Sprintf("%dB", int64(s))
}

// MiB returns the size in whole mebibytes, rounded up.
func (s Size) MiB() int { return int((s + MiB - 1) / MiB) }

func (s Size) MarshalYAML() (any, error) { return s.String(), nil }

func (s *Size) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: size must be a scalar like 2GiB", n.Line)
	}
	v, err := ParseSize(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*s = v
	return nil
}

// MarshalJSON writes the size as a string such as "2GiB", the same notation as in YAML.
func (s Size) MarshalJSON() ([]byte, error) { return json.Marshal(s.String()) }

// UnmarshalJSON accepts "2GiB" or a plain number of bytes.
func (s *Size) UnmarshalJSON(b []byte) error {
	if string(b) == "null" { // by convention null leaves the value as it is
		return nil
	}
	var str string
	if err := json.Unmarshal(b, &str); err != nil {
		var n int64
		if err := json.Unmarshal(b, &n); err != nil {
			return fmt.Errorf("size must be a string like \"2GiB\" or a number of bytes")
		}
		if n < 0 {
			return fmt.Errorf("size must not be negative")
		}
		*s = Size(n)
		return nil
	}
	v, err := ParseSize(str)
	if err != nil {
		return err
	}
	*s = v
	return nil
}
