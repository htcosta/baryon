package firewall

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// host is a quarkos root in a directory, with an nft that records what it is asked.
type host struct {
	Firewall
	calls   []string
	stopped bool   // the firewall is not running
	live    string // what the input chain lists
	refuse  string // the arguments of the nft command that fails
}

func newHost(t *testing.T) *host {
	t.Helper()
	h := &host{}
	h.Root = t.TempDir()
	h.Run = func(_ context.Context, name string, args ...string) (string, error) {
		cmd := strings.Join(append([]string{name}, args...), " ")
		cmd = strings.ReplaceAll(cmd, h.Root, "")
		h.calls = append(h.calls, cmd)
		if cmd == h.refuse {
			return "syntax error", errors.New("exit status 1")
		}
		if args[0] == "list" {
			if h.stopped {
				return "No such file or directory", errors.New("exit status 1")
			}
			return h.live, nil
		}
		return "", nil
	}
	if err := os.MkdirAll(filepath.Join(h.Root, "etc/nftables"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.Root+Base, []byte("table inet quarkos {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *host) set(t *testing.T, bridges ...string) bool {
	t.Helper()
	changed, err := h.Set(context.Background(), bridges)
	if err != nil {
		t.Fatal(err)
	}
	return changed
}

func (h *host) file() string {
	b, _ := os.ReadFile(h.Root + File)
	return string(b)
}

const list, check, load = "nft list chain inet quarkos input", "nft -c -f " + Main, "nft -f " + Main

func TestRulesOpenOnlyDHCPDNSAndPingForTheBridges(t *testing.T) {
	got := Render([]string{"baryon1", "baryon0", "baryon1"})
	const set = `iifname { "baryon0", "baryon1" } `
	for _, want := range []string{set + "udp dport { 53, 67 }", set + "tcp dport 53", set + "icmp type echo-request"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	if n := strings.Count(got, "accept"); n != 3 {
		t.Errorf("%d rules that accept:\n%s", n, got)
	}
	if Render(nil) != "" {
		t.Error("rules without bridges")
	}
}

func TestSetWritesChecksAndLoadsThenDoesNothingWhenNothingChanged(t *testing.T) {
	h := newHost(t)
	if !h.set(t, "baryon0") || h.file() != Render([]string{"baryon0"}) {
		t.Fatalf("file %q", h.file())
	}
	if !slices.Equal(h.calls, []string{list, check, load}) {
		t.Fatalf("calls %q", h.calls)
	}
	if st, err := os.Stat(h.Root + File); err != nil || st.Mode().Perm() != 0o644 {
		t.Errorf("mode %v %v", st, err)
	}

	h.calls, h.live = nil, `iifname "baryon0" udp dport 53 accept comment "baryon: DHCP and DNS for guests"`
	if h.set(t, "baryon0") || !slices.Equal(h.calls, []string{list}) {
		t.Fatalf("calls %q", h.calls)
	}
	// The file is there but the running firewall does not have it (a load that failed): load it.
	h.calls, h.live = nil, ""
	if !h.set(t, "baryon0") || !slices.Equal(h.calls, []string{list, check, load}) {
		t.Fatalf("calls %q", h.calls)
	}
}

func TestSetWithoutBridgesRemovesTheRules(t *testing.T) {
	h := newHost(t)
	h.set(t, "baryon0")
	h.calls = nil
	if !h.set(t) || h.file() != "" || !slices.Equal(h.calls, []string{list, check, load}) {
		t.Fatalf("file %q, calls %q", h.file(), h.calls)
	}
	h.calls = nil
	if h.set(t) || !slices.Equal(h.calls, []string{list}) {
		t.Fatalf("calls %q", h.calls)
	}
}

func TestAStoppedFirewallIsNotStarted(t *testing.T) {
	h := newHost(t)
	h.stopped = true
	if !h.set(t, "baryon0") || h.file() == "" || !slices.Equal(h.calls, []string{list}) {
		t.Fatalf("file %q, calls %q", h.file(), h.calls)
	}
}

func TestARefusedRulesetIsPutBackAsItWas(t *testing.T) {
	for _, refuse := range []string{check, load} {
		h := newHost(t)
		h.set(t, "baryon0")
		before := h.file()
		h.refuse = refuse
		_, err := h.Set(context.Background(), []string{"baryon0", "baryon1"})
		if err == nil || !strings.Contains(err.Error(), "syntax error") || h.file() != before {
			t.Errorf("%s refused: %v, file %q", refuse, err, h.file())
		}
		if left, _ := os.ReadDir(filepath.Dir(h.Root + File)); len(left) != 1 {
			t.Errorf("%s refused: left %v", refuse, left)
		}
	}
}

func TestAHostWithoutTheQuarkosFirewallIsLeftAlone(t *testing.T) {
	h := newHost(t)
	if err := os.Remove(h.Root + Base); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Set(context.Background(), []string{"baryon0"}); !errors.Is(err, ErrNotQuarkos) || h.file() != "" || h.calls != nil {
		t.Fatalf("%v, file %q, calls %q", err, h.file(), h.calls)
	}
}
