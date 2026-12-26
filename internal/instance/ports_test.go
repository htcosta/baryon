package instance

import (
	"strings"
	"testing"
)

func TestParsePort(t *testing.T) {
	for in, want := range map[string]PortMap{
		"8080:80":            {"127.0.0.1", 8080, 80, "tcp"},
		"0.0.0.0:2222:22":    {"0.0.0.0", 2222, 22, "tcp"},
		"5353:53/udp":        {"127.0.0.1", 5353, 53, "udp"},
		"10.1.2.3:80:80/tcp": {"10.1.2.3", 80, 80, "tcp"},
	} {
		got, err := ParsePort(in)
		if err != nil || got != want {
			t.Errorf("%s = %+v, %v; want %+v", in, got, err, want)
		}
		if again, err := ParsePort(got.String()); err != nil || again != got {
			t.Errorf("%s: String() %q does not read back: %+v, %v", in, got.String(), again, err)
		}
	}
}

func TestParsePortRefusals(t *testing.T) {
	for _, in := range []string{"", "80", "a:b", "0:80", "80:0", "70000:80", "8080:80/sctp", "::1:80:80", "1.2.3:80:80", "1.2.3.4:5:6:7", "300.1.1.1:80:80", "-1:80"} {
		if _, err := ParsePort(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestPortsAreValidatedWithTheSpec(t *testing.T) {
	ok := Spec{Name: "web", Image: "debian-13", Ports: []string{"8080:80", "8443:443", "5353:53/udp", "5353:53"}}.WithDefaults()
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid: %v", err)
	}
	for name, ports := range map[string][]string{
		"junk":               {"nope"},
		"the same host port": {"8080:80", "8080:81"},
		"wildcard overlaps":  {"0.0.0.0:8080:80", "127.0.0.1:8080:81"},
	} {
		s := Spec{Name: "web", Image: "debian-13", Ports: ports}.WithDefaults()
		if err := s.Validate(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	c := Spec{Name: "c1", Kind: KindContainer, Image: "alpine:3", Ports: []string{"nope"}}.WithDefaults()
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "port") {
		t.Errorf("container ports are validated too: %v", err)
	}
}
