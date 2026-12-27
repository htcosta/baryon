package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/vm"
)

var t0 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func running(name string, at time.Duration, cpuNs, disk, net uint64) vm.Stat {
	return vm.Stat{Name: name, Kind: "vm", State: vm.StateRunning, CPUs: 2, CPUNanos: cpuNs, MemBytes: 200 << 20, MemLimit: 1 << 30,
		DiskRead: disk, DiskWrite: disk * 2, NetRx: net, NetTx: net, NetKnown: true, At: t0.Add(at)}
}

func TestTopRowsAreRatesBetweenTwoReadings(t *testing.T) {
	prev := []vm.Stat{running("a", 0, 10e9, 1000, 100)}
	cur := []vm.Stat{running("a", 2*time.Second, 13e9, 5000, 300)} // 3 s of CPU in 2 s
	r := topRows(prev, cur)[0]
	if r.CPU != 150 || r.DiskRead != 2000 || r.DiskWrt != 4000 || r.NetRx != 100 || r.NetTx != 100 {
		t.Errorf("row = %+v", r)
	}
}

func TestTopShowsNoRatesWhereTheyWouldBeNonsense(t *testing.T) {
	prev := []vm.Stat{running("a", 0, 10e9, 9000, 900), {Name: "b", State: vm.StateStopped, At: t0}}
	cur := []vm.Stat{
		running("a", time.Second, 1e9, 100, 10), // restarted: every counter went backwards
		running("b", time.Second, 5e9, 100, 10), // was stopped at the first reading
		running("c", time.Second, 5e9, 100, 10), // did not exist
	}
	for _, r := range topRows(prev, cur) {
		if r.CPU != 0 || r.DiskRead != 0 || r.NetRx != 0 {
			t.Errorf("%s: %+v: a rate from counters that cannot be compared", r.Name, r)
		}
	}
}

func TestTopSortOrders(t *testing.T) {
	rows := []topRow{{Name: "b", CPU: 10, MemBytes: 5}, {Name: "a", CPU: 50, MemBytes: 1}, {Name: "c", CPU: 50, MemBytes: 9}}
	order := func(by string) string {
		r := append([]topRow(nil), rows...)
		sortRows(r, by)
		return r[0].Name + r[1].Name + r[2].Name
	}
	if order("cpu") != "acb" || order("mem") != "cba" || order("name") != "abc" {
		t.Errorf("cpu %s mem %s name %s", order("cpu"), order("mem"), order("name"))
	}
}

func TestTopTableLooksRight(t *testing.T) {
	var b bytes.Buffer
	rows := []topRow{
		{Name: "web1", Kind: "vm", State: vm.StateRunning, CPU: 35.5, MemBytes: 200 << 20, MemLimit: 1 << 30, DiskRead: 2048, NetKnown: true, NetRx: 1 << 20, IP: "10.88.0.2"},
		{Name: "db1", Kind: "container", State: vm.StateStopped},
	}
	if err := renderTop(&b, rows); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{"NAME", "35.5%", "200.0 MiB / 1.0 GiB", "2.0 KiB/s", "1.0 MiB/s", "10.88.0.2", "1 of 2 running"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "db1") || strings.Count(out, "-") < 4 {
		t.Errorf("a stopped instance shows dashes:\n%s", out)
	}
}

func TestTopOnceThroughTheDaemon(t *testing.T) {
	sock, _ := daemon(t)
	applied(t, sock, "-f", writeManifest(t, "name: web1\nimage: debian-13\ncpus: 2\nmemory: 1GiB\n---\nname: db1\nimage: debian-13\nstate: stopped\n"))
	r := cmd(t, sock, "top", "--once", "--interval", "200ms")
	if r.err != nil || !strings.Contains(r.out, "web1") || !strings.Contains(r.out, "db1") || !strings.Contains(r.out, "1 of 2 running") {
		t.Fatalf("%q %v", r.out, r.err)
	}
	r = cmd(t, sock, "top", "--json", "--interval", "200ms")
	if r.err != nil {
		t.Fatal(r.err)
	}
	var rows []topRow
	if err := json.Unmarshal([]byte(r.out), &rows); err != nil || len(rows) != 2 {
		t.Fatalf("%q %v", r.out, err)
	}
	// The fake backend's counters advance one second of CPU per second of time: a full core.
	if rows[0].Name != "web1" || rows[0].CPU != 100 || rows[0].DiskRead != 1<<20 {
		t.Errorf("web1 = %+v", rows[0])
	}
	if r := cmd(t, sock, "top", "--sort", "fastest"); r.err == nil {
		t.Error("an unknown sort")
	}
	if r := cmd(t, sock, "top", "--interval", "1ms"); r.err == nil {
		t.Error("a busy loop of an interval")
	}
}
