package cli

import (
	"context"
	"encoding/json"
	"net/netip"
	"strings"
	"testing"

	"github.com/htcosta/baryon/internal/client"
	"github.com/htcosta/baryon/internal/network"
)

func TestLaunchOnANetwork(t *testing.T) {
	sock, _ := daemon(t)
	if r := cmd(t, sock, "launch", "web1", "--image", "debian-13", "--network", "lab"); r.err != nil {
		t.Fatal(r.err)
	}
	info, err := client.New(sock).Get(context.Background(), "web1")
	if err != nil || info.Network != "lab" {
		t.Fatalf("network = %q, err %v", info.Network, err)
	}
	if r := cmd(t, sock, "launch", "web2", "--image", "debian-13", "--network", "Not Valid"); r.err == nil || !strings.Contains(r.err.Error(), "network") {
		t.Errorf("a bad network name must be refused, got %v", r.err)
	}
}

func TestListShowsNetworkAndAddress(t *testing.T) {
	sock, _ := daemon(t)
	cmd(t, sock, "launch", "web1", "--image", "debian-13", "--network", "lab")
	r := cmd(t, sock, "list")
	header, row, _ := strings.Cut(r.out, "\n")
	for _, want := range []string{"NETWORK", "IP"} {
		if !strings.Contains(header, want) {
			t.Errorf("header lacks %q: %q", want, header)
		}
	}
	if f := strings.Fields(row); len(f) < 5 || f[3] != "lab" || f[4] != "-" {
		t.Errorf("row = %q (an instance without an address shows a dash)", row)
	}
}

func TestNetworkList(t *testing.T) {
	sock, b := daemon(t)
	if r := cmd(t, sock, "network", "list", "-o", "json"); strings.TrimSpace(r.out) != "[]" {
		t.Errorf("no networks: %q", r.out)
	}
	b.NetStatus = []network.Status{
		{Name: "default", Mode: "nat", Bridge: "baryon0", Subnet: "10.87.0.0/24", Gateway: "10.87.0.1", Domain: "baryon.internal", Up: true,
			Leases: []network.Lease{{Name: "web1", MAC: "52:54:00:00:00:01", Addr: netip.MustParseAddr("10.87.0.2")}}},
		{Name: "lan", Mode: "bridged", Bridge: "br0", Up: false, Error: "bridge br0: Link not found"},
	}

	r := cmd(t, sock, "network", "ls")
	if r.err != nil {
		t.Fatal(r.err)
	}
	lines := strings.Split(strings.TrimSpace(r.out), "\n")
	if len(lines) != 3 {
		t.Fatalf("table:\n%s", r.out)
	}
	if f := strings.Fields(lines[1]); f[0] != "default" || f[6] != "up" || f[7] != "1" {
		t.Errorf("default row = %q", lines[1])
	}
	if !strings.Contains(lines[2], "down: bridge br0: Link not found") || !strings.Contains(lines[2], "-") {
		t.Errorf("lan row = %q", lines[2])
	}

	var got []network.Status
	if r := cmd(t, sock, "network", "list", "-o", "json"); json.Unmarshal([]byte(r.out), &got) != nil || len(got) != 2 || got[0].Leases[0].Addr.String() != "10.87.0.2" {
		t.Errorf("json round trip: %q", r.out)
	}
	if r := cmd(t, sock, "network", "list", "-o", "yaml"); !strings.Contains(r.out, "name: default") {
		t.Errorf("yaml = %q", r.out)
	}
	if r := cmd(t, sock, "network", "list", "-o", "xml"); r.err == nil {
		t.Error("unknown format must fail")
	}
}
