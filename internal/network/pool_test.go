package network

import (
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
)

func mustPool(t *testing.T, cidr, path string) *Pool {
	t.Helper()
	p, err := OpenPool(netip.MustParsePrefix(cidr), path)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAllocateHandsOutLowestFreeHostAddress(t *testing.T) {
	p := mustPool(t, "10.87.0.0/24", "")
	if p.Gateway().String() != "10.87.0.1" {
		t.Fatalf("gateway = %s", p.Gateway())
	}
	for i, want := range []string{"10.87.0.2", "10.87.0.3", "10.87.0.4"} {
		l, err := p.Allocate(string(rune('a'+i)), "52:54:00:00:00:0"+string(rune('1'+i)))
		if err != nil {
			t.Fatal(err)
		}
		if l.Addr.String() != want {
			t.Errorf("lease %d = %s, want %s", i, l.Addr, want)
		}
	}
	// A released address is reused first.
	if err := p.Release("b"); err != nil {
		t.Fatal(err)
	}
	l, err := p.Allocate("d", "52:54:00:00:00:09")
	if err != nil || l.Addr.String() != "10.87.0.3" {
		t.Fatalf("got %v, %v; want 10.87.0.3", l, err)
	}
}

func TestAllocateIsIdempotentAndFollowsMACChanges(t *testing.T) {
	p := mustPool(t, "10.87.0.0/24", "")
	first, _ := p.Allocate("web", "52:54:00:00:00:01")
	again, err := p.Allocate("web", "52:54:00:00:00:01")
	if err != nil || again != first {
		t.Fatalf("second allocate = %v, %v; want %v", again, err, first)
	}
	changed, err := p.Allocate("web", "52:54:00:00:00:02")
	if err != nil || changed.Addr != first.Addr || changed.MAC != "52:54:00:00:00:02" {
		t.Fatalf("after mac change = %v, %v", changed, err)
	}
	if _, ok := p.ByMAC("52:54:00:00:00:01"); ok {
		t.Error("the old mac still resolves")
	}
}

func TestAllocateRefusesADuplicateMAC(t *testing.T) {
	p := mustPool(t, "10.87.0.0/24", "")
	p.Allocate("a", "52:54:00:00:00:01")
	if _, err := p.Allocate("b", "52:54:00:00:00:01"); !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if _, ok := p.ByName("b"); ok {
		t.Error("a failed allocation left a lease behind")
	}
}

func TestPoolExhaustionNeverUsesNetworkGatewayOrBroadcast(t *testing.T) {
	p := mustPool(t, "10.0.0.0/29", "") // .0 network, .1 gateway, .7 broadcast: .2-.6 are free
	var got []string
	for i := 0; i < 5; i++ {
		l, err := p.Allocate(string(rune('a'+i)), "52:54:00:00:00:0"+string(rune('1'+i)))
		if err != nil {
			t.Fatalf("allocation %d: %v", i, err)
		}
		got = append(got, l.Addr.String())
	}
	want := []string{"10.0.0.2", "10.0.0.3", "10.0.0.4", "10.0.0.5", "10.0.0.6"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("addresses = %v, want %v", got, want)
		}
	}
	if _, err := p.Allocate("f", "52:54:00:00:00:0f"); !errors.Is(err, ErrExhausted) {
		t.Fatalf("err = %v, want ErrExhausted", err)
	}
}

func TestBroadcast(t *testing.T) {
	for cidr, want := range map[string]string{
		"10.87.0.0/24": "10.87.0.255", "10.0.0.0/16": "10.0.255.255", "192.168.1.8/29": "192.168.1.15", "10.0.0.0/8": "10.255.255.255",
	} {
		if got := broadcast(netip.MustParsePrefix(cidr)); got.String() != want {
			t.Errorf("broadcast(%s) = %s, want %s", cidr, got, want)
		}
	}
}

func TestPoolPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "net", "leases.yaml")
	os.MkdirAll(filepath.Dir(path), 0o750)
	p := mustPool(t, "10.87.0.0/24", path)
	p.Allocate("web", "52:54:00:00:00:01")
	p.Allocate("db", "52:54:00:00:00:02")
	p.Release("web")

	q := mustPool(t, "10.87.0.0/24", path)
	got := q.Leases()
	if len(got) != 1 || got[0].Name != "db" || got[0].Addr.String() != "10.87.0.3" {
		t.Fatalf("reloaded leases = %+v", got)
	}
	if l, _ := q.Allocate("new", "52:54:00:00:00:03"); l.Addr.String() != "10.87.0.2" {
		t.Errorf("freed address was not reused after a reload: %s", l.Addr)
	}
}

func TestFailedSaveRollsBack(t *testing.T) {
	dir := t.TempDir()
	p := mustPool(t, "10.87.0.0/24", filepath.Join(dir, "gone", "leases.yaml")) // directory does not exist
	if _, err := p.Allocate("web", "52:54:00:00:00:01"); err == nil {
		t.Fatal("allocate succeeded although the lease could not be saved")
	}
	if _, ok := p.ByName("web"); ok {
		t.Error("lease kept in memory although it was not saved")
	}
}

func TestOpenPoolRejectsBadInput(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.yaml")
	for name, c := range map[string]struct{ cidr, file string }{
		"too small":      {"10.0.0.0/30", ""},
		"host bits":      {"10.0.0.1/24", ""},
		"ipv6":           {"fd00::/64", ""},
		"unknown field":  {"10.0.0.0/24", "leases: []\nbogus: 1\n"},
		"outside subnet": {"10.0.0.0/24", "leases:\n- {name: a, mac: x, address: 192.168.0.5}\n"},
		"gateway lease":  {"10.0.0.0/24", "leases:\n- {name: a, mac: x, address: 10.0.0.1}\n"},
		"duplicate name": {"10.0.0.0/24", "leases:\n- {name: a, mac: x, address: 10.0.0.2}\n- {name: a, mac: y, address: 10.0.0.3}\n"},
	} {
		path := ""
		if c.file != "" {
			path = bad
			os.WriteFile(bad, []byte(c.file), 0o600)
		}
		if _, err := OpenPool(netip.MustParsePrefix(c.cidr), path); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
