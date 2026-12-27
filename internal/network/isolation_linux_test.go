package network

import (
	"net/netip"
	"testing"

	"github.com/google/nftables/expr"
	"github.com/htcosta/baryon/internal/config"
)

func natRule(bridge, subnet string, isolated bool) NATRule {
	return NATRule{Subnet: netip.MustParsePrefix(subnet), Bridge: bridge, Isolated: isolated}
}

// verdictOf is the last expression of a rule: accept or drop.
func verdictOf(t *testing.T, r []expr.Any) expr.VerdictKind {
	t.Helper()
	v, ok := r[len(r)-1].(*expr.Verdict)
	if !ok {
		t.Fatalf("a rule does not end in a verdict: %#v", r[len(r)-1])
	}
	return v.Kind
}

func TestNoIsolationMeansNoRulesAtAll(t *testing.T) {
	in, fwd := isolationRules([]NATRule{natRule("baryon0", "10.88.0.0/24", false), natRule("baryon1", "10.89.0.0/24", false)})
	if len(in)+len(fwd) != 0 {
		t.Errorf("networks that are not isolated got %d input and %d forward rules", len(in), len(fwd))
	}
}

func TestAnIsolatedNetworkAcceptsOnlyWhatGuestsNeedFromTheHostAndDropsTheRest(t *testing.T) {
	in, fwd := isolationRules([]NATRule{natRule("baryon0", "10.88.0.0/24", true)})
	if len(in) != 6 || len(fwd) != 0 {
		t.Fatalf("%d input and %d forward rules, want 6 and 0 (replies, dhcp, dns udp, dns tcp, ping, drop; one network crosses nothing)", len(in), len(fwd))
	}
	for i, r := range in[:5] {
		if verdictOf(t, r) != expr.VerdictAccept {
			t.Errorf("input rule %d must accept", i)
		}
	}
	if verdictOf(t, in[5]) != expr.VerdictDrop {
		t.Error("the last input rule must drop everything else coming in from the bridge")
	}
	if len(in[5]) != 3 { // iifname load, compare, verdict: nothing else narrows the drop
		t.Errorf("the final drop has %d expressions: it must match every packet from the bridge", len(in[5]))
	}
	for i, r := range in {
		cmp, ok := r[1].(*expr.Cmp)
		if !ok || string(cmp.Data) != "baryon0\x00" {
			t.Errorf("input rule %d does not start by matching the bridge: %#v", i, r[:2])
		}
	}
}

func TestIsolationCutsTheBridgesFromEachOtherBothWaysOnceEach(t *testing.T) {
	_, fwd := isolationRules([]NATRule{natRule("baryon0", "10.88.0.0/24", true), natRule("baryon1", "10.89.0.0/24", true), natRule("baryon2", "10.90.0.0/24", false)})
	// pairs: 0<->1, 0<->2, 1<->2, each in both directions, none twice
	if len(fwd) != 6 {
		t.Fatalf("%d forward rules, want 6", len(fwd))
	}
	seen := map[string]bool{}
	for _, r := range fwd {
		if verdictOf(t, r) != expr.VerdictDrop {
			t.Error("a forward rule that does not drop")
		}
		from, to := string(r[1].(*expr.Cmp).Data), string(r[3].(*expr.Cmp).Data)
		if from == to {
			t.Errorf("a rule from %q to itself: guests of one network would lose each other", from)
		}
		if seen[from+">"+to] {
			t.Errorf("%q to %q twice", from, to)
		}
		seen[from+">"+to] = true
	}
}

func TestOnlyTheIsolatedNetworkIsCutOffFromTheOthers(t *testing.T) {
	in, fwd := isolationRules([]NATRule{natRule("baryon0", "10.88.0.0/24", true), natRule("baryon1", "10.89.0.0/24", false)})
	if len(in) != 6 {
		t.Errorf("%d input rules: the other network is not isolated and gets none", len(in))
	}
	if len(fwd) != 2 {
		t.Errorf("%d forward rules, want 2 (baryon0 to baryon1 and back)", len(fwd))
	}
}

func TestTheIsolatedSettingReachesTheHost(t *testing.T) {
	n := natNet
	n.Isolated = true
	h := newHarness(t, map[string]config.Network{"default": n})
	h.Start()
	if len(h.host.nat) != 1 || !h.host.nat[0].Isolated {
		t.Errorf("nat = %+v: the network's isolated setting did not reach the firewall rules", h.host.nat)
	}
}
