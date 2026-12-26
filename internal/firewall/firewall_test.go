package firewall

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeHost answers commands from a table and records every one, in order.
type fakeHost struct {
	mu    sync.Mutex
	calls []string
	reply func(cmd string) (string, error)
}

func (h *fakeHost) run(_ context.Context, name string, args ...string) (string, error) {
	cmd := name + " " + strings.Join(args, " ")
	h.mu.Lock()
	h.calls = append(h.calls, cmd)
	h.mu.Unlock()
	return h.reply(cmd)
}

func (h *fakeHost) did(prefix string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, c := range h.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

var errNo = errors.New("exit status 1")

func TestNothingActiveMeansNothingIsDone(t *testing.T) {
	h := &fakeHost{reply: func(string) (string, error) { return "", errors.New("not found") }}
	f := &Firewall{Run: h.run}
	changed, err := f.Open(context.Background(), "bunk0")
	if err != nil || len(changed) != 0 {
		t.Fatalf("%v, %v", changed, err)
	}
	for _, c := range h.calls {
		if strings.Contains(c, "change-interface") || strings.Contains(c, "allow") || strings.Contains(c, "-I ") {
			t.Errorf("changed a firewall that is not active: %s", c)
		}
	}
}

func TestFirewalldGetsTheBridgeInTheTrustedZoneOnceAndNotPermanently(t *testing.T) {
	inZone := false
	h := &fakeHost{reply: func(cmd string) (string, error) {
		switch cmd {
		case "firewall-cmd --state":
			return "running\n", nil
		case "firewall-cmd --zone=trusted --query-interface=bunk0":
			if inZone {
				return "yes\n", nil
			}
			return "no\n", errNo
		case "firewall-cmd --zone=trusted --change-interface=bunk0":
			inZone = true
			return "success\n", nil
		}
		return "", errNo
	}}
	f := &Firewall{Run: h.run, Logf: t.Logf}
	changed, err := f.Open(context.Background(), "bunk0")
	if err != nil || len(changed) != 1 || changed[0] != Firewalld {
		t.Fatalf("%v, %v", changed, err)
	}
	if changed, _ := f.Open(context.Background(), "bunk0"); len(changed) != 0 {
		t.Errorf("a second Open changed %v", changed)
	}
	if h.did("firewall-cmd --permanent") != 0 || strings.Contains(strings.Join(h.calls, "\n"), "--permanent") {
		t.Error("a permanent change was made: the bridge only exists while the daemon runs")
	}
	f.Close(context.Background(), "bunk0")
	if h.did("firewall-cmd --zone=trusted --remove-interface=bunk0") != 1 {
		t.Errorf("Close did not undo it: %v", h.calls)
	}
}

func TestUFWGetsAnInAndARouteRuleUnlessThereIsOneAlready(t *testing.T) {
	status := "Status: active\n"
	h := &fakeHost{reply: func(cmd string) (string, error) {
		switch {
		case cmd == "ufw status":
			return status, nil
		case strings.HasPrefix(cmd, "ufw allow in on bunk0"), strings.HasPrefix(cmd, "ufw route allow in on bunk0"):
			status += "Anywhere on bunk0             ALLOW       Anywhere\n"
			return "Rule added\n", nil
		}
		return "", errNo
	}}
	f := &Firewall{Run: h.run}
	changed, err := f.Open(context.Background(), "bunk0")
	if err != nil || len(changed) != 1 || changed[0] != UFW {
		t.Fatalf("%v, %v", changed, err)
	}
	if h.did("ufw allow in on bunk0 comment bunk") != 1 || h.did("ufw route allow in on bunk0 comment bunk") != 1 {
		t.Errorf("calls: %v", h.calls)
	}
	before := len(h.calls)
	f.Open(context.Background(), "bunk0")
	for _, c := range h.calls[before:] {
		if strings.Contains(c, "allow") {
			t.Errorf("a rule that exists was added again: %s", c)
		}
	}
	f.Close(context.Background(), "bunk0")
	if h.did("ufw delete") != 0 {
		t.Error("ufw rules are the admin's to remove")
	}
}

func TestDockerGetsRulesInItsUserChainAndTakesThemBack(t *testing.T) {
	present := map[string]bool{}
	h := &fakeHost{reply: func(cmd string) (string, error) {
		switch {
		case cmd == "iptables -S DOCKER-USER":
			return "-N DOCKER-USER\n-A DOCKER-USER -j RETURN\n", nil
		case strings.HasPrefix(cmd, "iptables -C DOCKER-USER "):
			if present[strings.TrimPrefix(cmd, "iptables -C DOCKER-USER ")] {
				return "", nil
			}
			return "", errNo
		case strings.HasPrefix(cmd, "iptables -I DOCKER-USER "):
			present[strings.TrimPrefix(cmd, "iptables -I DOCKER-USER ")] = true
			return "", nil
		case strings.HasPrefix(cmd, "iptables -D DOCKER-USER "):
			delete(present, strings.TrimPrefix(cmd, "iptables -D DOCKER-USER "))
			return "", nil
		}
		return "", errNo
	}}
	f := &Firewall{Run: h.run}
	changed, err := f.Open(context.Background(), "bunk0")
	if err != nil || len(changed) != 1 || changed[0] != Docker || len(present) != 2 {
		t.Fatalf("%v, %v, rules %v", changed, err, present)
	}
	if !present["-i bunk0 -j ACCEPT"] || !present["-o bunk0 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT"] {
		t.Errorf("rules: %v", present)
	}
	if changed, _ := f.Open(context.Background(), "bunk0"); len(changed) != 0 || len(present) != 2 {
		t.Errorf("a second Open added rules again: %v %v", changed, present)
	}
	f.Close(context.Background(), "bunk0")
	if len(present) != 0 {
		t.Errorf("rules left after Close: %v", present)
	}
}

func TestAFailureIsReportedButTheOtherFirewallsAreStillDone(t *testing.T) {
	h := &fakeHost{reply: func(cmd string) (string, error) {
		switch {
		case cmd == "firewall-cmd --state":
			return "running\n", nil
		case strings.Contains(cmd, "query-interface"):
			return "no\n", errNo
		case strings.Contains(cmd, "change-interface"):
			return "Error: COMMAND_FAILED", errors.New("exit status 252")
		case cmd == "iptables -S DOCKER-USER":
			return "-N DOCKER-USER\n", nil
		case strings.HasPrefix(cmd, "iptables -C"):
			return "", errNo
		case strings.HasPrefix(cmd, "iptables -I"):
			return "", nil
		}
		return "", errNo
	}}
	f := &Firewall{Run: h.run}
	changed, err := f.Open(context.Background(), "bunk0")
	if err == nil || !strings.Contains(err.Error(), "trusted zone") {
		t.Fatalf("err = %v", err)
	}
	if len(changed) != 1 || changed[0] != Docker {
		t.Errorf("the working backend was skipped: %v", changed)
	}
}

func TestKeepPutsBackWhatAReloadForgotAndStopsWithItsContext(t *testing.T) {
	var mu sync.Mutex
	inZone := true
	h := &fakeHost{reply: func(cmd string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		switch cmd {
		case "firewall-cmd --state":
			return "running\n", nil
		case "firewall-cmd --zone=trusted --query-interface=bunk0":
			if inZone {
				return "yes\n", nil
			}
			return "no\n", errNo
		case "firewall-cmd --zone=trusted --change-interface=bunk0":
			inZone = true
			return "success\n", nil
		}
		return "", errNo
	}}
	f := &Firewall{Run: h.run}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.Keep(ctx, func() []string { return []string{"bunk0"} }, 20*time.Millisecond); close(done) }()
	time.Sleep(60 * time.Millisecond)
	mu.Lock()
	inZone = false // firewall-cmd --reload
	mu.Unlock()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		ok := inZone
		mu.Unlock()
		if ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	restored := inZone
	mu.Unlock()
	if !restored {
		t.Error("the zone binding was not put back after a reload")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Keep ignored its context")
	}
}

// ufw and firewall-cmd answer in the language of the host; the daemon reads "Status: active", so it asks in C.
func TestCommandsAreRunInTheCLocaleWhateverTheHostSpeaks(t *testing.T) {
	t.Setenv("LC_ALL", "nl_NL.UTF-8")
	t.Setenv("LANGUAGE", "nl")
	out, err := SysRunner(context.Background(), "sh", "-c", `printf '%s %s' "$LC_ALL" "$LANGUAGE"`)
	if err != nil || out != "C C" {
		t.Errorf("the command saw LC_ALL and LANGUAGE %q (%v), want \"C C\"", out, err)
	}
}
