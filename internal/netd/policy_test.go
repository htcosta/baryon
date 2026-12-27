package netd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const goodPolicy = `
firewall: auto
networks:
  default:
    mode: nat
    bridge: baryon0
    subnet: 10.10.0.0/24
    isolated: true
    users: [alice, "1001", "@lab"]
  lan:
    mode: bridged
    bridge: br0
    users: [bob]
limits: {taps_per_user: 4, links_per_user: 8}
`

type fakeAccounts struct {
	uids   map[string]uint32
	gids   map[string]uint32
	member map[uint32][]uint32
}

func (a fakeAccounts) UID(n string) (uint32, bool)  { v, ok := a.uids[n]; return v, ok }
func (a fakeAccounts) GID(n string) (uint32, bool)  { v, ok := a.gids[n]; return v, ok }
func (a fakeAccounts) GroupIDs(uid uint32) []uint32 { return a.member[uid] }

var accounts = fakeAccounts{
	uids:   map[string]uint32{"alice": 1000, "bob": 1002, "carol": 1003},
	gids:   map[string]uint32{"lab": 500},
	member: map[uint32][]uint32{1003: {500}},
}

func TestParsePolicy(t *testing.T) {
	p, err := ParsePolicy([]byte(goodPolicy))
	if err != nil {
		t.Fatal(err)
	}
	if p.Networks["default"].Gateway().String() != "10.10.0.1" || p.Limits.TapsPerUser != 4 || !p.Networks["default"].Isolated {
		t.Errorf("%+v", p)
	}
	p, err = ParsePolicy([]byte("networks:\n  a: {mode: nat, bridge: b0, subnet: 10.1.0.0/24, users: [x]}\n"))
	if err != nil || p.Limits.TapsPerUser != 32 || p.Limits.LinksPerUser != 64 || p.Firewall != "auto" {
		t.Errorf("defaults: %+v %v", p, err)
	}
	if p, err = ParsePolicy(nil); err != nil || len(p.Networks) != 0 {
		t.Errorf("an empty policy offers nothing: %+v %v", p, err)
	}
}

func TestPolicyRefusals(t *testing.T) {
	net := func(s string) string { return "networks:\n" + s }
	for name, tc := range map[string]struct{ in, want string }{
		"unknown key":      {"netwroks: {}\n", "netwroks"},
		"no users":         {net("  a: {mode: nat, bridge: b0, subnet: 10.1.0.0/24, users: []}\n"), "users is empty"},
		"bad user":         {net("  a: {mode: nat, bridge: b0, subnet: 10.1.0.0/24, users: ['Al ice']}\n"), "not a user name"},
		"bad group":        {net("  a: {mode: nat, bridge: b0, subnet: 10.1.0.0/24, users: ['@']}\n"), "not a user name"},
		"same bridge":      {net("  a: {mode: nat, bridge: b0, subnet: 10.1.0.0/24, users: [x]}\n  b: {mode: nat, bridge: b0, subnet: 10.2.0.0/24, users: [x]}\n"), "same bridge"},
		"overlap":          {net("  a: {mode: nat, bridge: b0, subnet: 10.1.0.0/24, users: [x]}\n  b: {mode: nat, bridge: b1, subnet: 10.1.0.0/25, users: [x]}\n"), "overlaps"},
		"bridged subnet":   {net("  a: {mode: bridged, bridge: b0, subnet: 10.1.0.0/24, users: [x]}\n"), "subnet is not allowed"},
		"nat no subnet":    {net("  a: {mode: nat, bridge: b0, users: [x]}\n"), "IPv4 CIDR"},
		"bad bridge name":  {net("  a: {mode: nat, bridge: 'a/b', subnet: 10.1.0.0/24, users: [x]}\n"), "not a valid interface name"},
		"bad firewall":     {"firewall: maybe\n", "firewall must be"},
		"zero limit":       {"limits: {taps_per_user: 0, links_per_user: 1}\n", "limits must be"},
		"user in the file": {net("  a: {mode: nat, bridge: b0, subnet: 10.1.0.0/24, users: [x], domain: evil.example}\n"), "domain"},
	} {
		if _, err := ParsePolicy([]byte(tc.in)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
	}
}

func TestWhoMayUseANetwork(t *testing.T) {
	p, _ := ParsePolicy([]byte(goodPolicy))
	for _, tc := range []struct {
		net  string
		c    Cred
		want bool
		why  string
	}{
		{"default", Cred{UID: 1000, GID: 1000}, true, "by name"},
		{"default", Cred{UID: 1001, GID: 1001}, true, "by uid"},
		{"default", Cred{UID: 1003, GID: 1003}, true, "by a supplementary group"},
		{"default", Cred{UID: 1004, GID: 500}, true, "by the primary group"},
		{"default", Cred{UID: 1002, GID: 1002}, false, "bob is not on default"},
		{"default", Cred{UID: 1004, GID: 1004}, false, "somebody else"},
		{"default", Cred{UID: 0, GID: 0}, true, "root may use anything"},
		{"lan", Cred{UID: 1002, GID: 1002}, true, "bob on lan"},
		{"lan", Cred{UID: 1000, GID: 1000}, false, "alice is not on lan"},
		{"nope", Cred{UID: 1000, GID: 1000}, false, "no such network"},
		{"nope", Cred{UID: 0, GID: 0}, false, "no such network, even for root"},
	} {
		if got := p.Allowed(tc.net, tc.c, accounts); got != tc.want {
			t.Errorf("%s on %s (%s): %v, want %v", tc.c, tc.net, tc.why, got, tc.want)
		}
	}
	// a name that does not exist on this host matches nobody
	p2, _ := ParsePolicy([]byte("networks:\n  a: {mode: nat, bridge: b0, subnet: 10.1.0.0/24, users: [ghost, '@nogroup']}\n"))
	if p2.Allowed("a", Cred{UID: 1000, GID: 1000}, accounts) {
		t.Error("a user or group that is not on the host must match nobody")
	}
}

func (c Cred) String() string { return fmt.Sprintf("uid %d", c.UID) }

// The policy decides what root does for whom: it is read only from a file nobody else could have written.
func TestLoadPolicyRefusesAFileThatIsNotRoots(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "networks.yaml")
	os.WriteFile(f, []byte(goodPolicy), 0o644)
	_, err := LoadPolicy(f)
	if os.Geteuid() != 0 {
		if err == nil || !strings.Contains(err.Error(), "owned by root") {
			t.Fatalf("a file of a user: %v", err)
		}
		return
	}
	// as root: the directory of a test is root's, the file is, and its mode decides
	os.Chmod(dir, 0o755)
	if _, err := LoadPolicy(f); err != nil {
		t.Fatalf("a good policy: %v", err)
	}
	os.Chmod(f, 0o664)
	if _, err := LoadPolicy(f); err == nil || !strings.Contains(err.Error(), "writable") {
		t.Errorf("a group-writable file: %v", err)
	}
	os.Chmod(f, 0o644)
	os.Chmod(dir, 0o777)
	if _, err := LoadPolicy(f); err == nil || !strings.Contains(err.Error(), "writable") {
		t.Errorf("a directory others can write: %v", err)
	}
}
