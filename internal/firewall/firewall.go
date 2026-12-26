// Package firewall lets a bunk bridge through the host's firewall. bunk's own nftables table only masquerades; the
// firewalls that workstations run (firewalld, ufw) and Docker's forwarding policy sit in other tables, where a
// drop is final, and they drop what a guest needs: DHCP and DNS to the host, and traffic forwarded out.
// bunk therefore asks them to trust its bridge. It does this through their own command line tools, the supported
// interface of each, and never edits their files.
package firewall

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Runner runs a command and returns its combined output.
type Runner func(ctx context.Context, name string, args ...string) (string, error)

// SysRunner runs real commands.
func SysRunner(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	// The answers are read as text ("Status: active", "running", "yes"): in another language they would not match, the
	// firewall would count as not active and the guests would silently get no network.
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LANGUAGE=C")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// Backend names.
const (
	Firewalld = "firewalld"
	UFW       = "ufw"
	Docker    = "docker"
)

// Firewall opens bridges in whichever of the firewalls are active.
type Firewall struct {
	Run  Runner
	Logf func(format string, args ...any)

	mu    sync.Mutex
	added map[string]map[string]bool // bridge -> backends this process added it to, to take out again
}

func (f *Firewall) run(ctx context.Context, name string, args ...string) (string, error) {
	r := f.Run
	if r == nil {
		r = SysRunner
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return r(cctx, name, args...)
}

func (f *Firewall) logf(format string, args ...any) {
	if f.Logf != nil {
		f.Logf(format, args...)
	}
}

// Active says which firewalls are in force on this host. A tool that is not installed, or cannot be asked (not
// root), counts as not active: the check is whether it is known to be, never a guess that it is.
func (f *Firewall) Active(ctx context.Context) []string {
	var out []string
	if o, err := f.run(ctx, "firewall-cmd", "--state"); err == nil && strings.TrimSpace(o) == "running" {
		out = append(out, Firewalld)
	}
	if o, err := f.run(ctx, "ufw", "status"); err == nil && strings.Contains(o, "Status: active") {
		out = append(out, UFW)
	}
	// Docker puts its forwarding policy in iptables and leaves a chain, DOCKER-USER, for the admin's own rules.
	if _, err := f.run(ctx, "iptables", "-S", "DOCKER-USER"); err == nil {
		out = append(out, Docker)
	}
	return out
}

// Open makes the bridge trusted in every active firewall, and returns what it changed or checked. It is
// idempotent and cheap, so it is also what keeps the state right when a firewall reloads or restarts.
func (f *Firewall) Open(ctx context.Context, bridge string) (changed []string, err error) {
	var errs []string
	note := func(backend string, did bool, err error) {
		switch {
		case err != nil:
			errs = append(errs, fmt.Sprintf("%s: %v", backend, err))
		case did:
			changed = append(changed, backend)
			f.mu.Lock()
			if f.added == nil {
				f.added = map[string]map[string]bool{}
			}
			if f.added[bridge] == nil {
				f.added[bridge] = map[string]bool{}
			}
			f.added[bridge][backend] = true
			f.mu.Unlock()
		}
	}
	for _, b := range f.Active(ctx) {
		switch b {
		case Firewalld:
			did, err := f.openFirewalld(ctx, bridge)
			note(b, did, err)
		case UFW:
			did, err := f.openUFW(ctx, bridge)
			note(b, did, err)
		case Docker:
			did, err := f.openDocker(ctx, bridge)
			note(b, did, err)
		}
	}
	if len(errs) > 0 {
		return changed, fmt.Errorf("opening %s in the firewall: %s", bridge, strings.Join(errs, "; "))
	}
	return changed, nil
}

// Close takes back what Open added that is not permanent: the firewalld zone binding and Docker's rules. ufw's
// rules are the admin's to keep or remove (they were added with the comment "bunk").
func (f *Firewall) Close(ctx context.Context, bridge string) {
	f.mu.Lock()
	backends := f.added[bridge]
	delete(f.added, bridge)
	f.mu.Unlock()
	for backend := range backends {
		switch backend {
		case Firewalld:
			f.run(ctx, "firewall-cmd", "--zone=trusted", "--remove-interface="+bridge)
		case Docker:
			for _, rule := range dockerRules(bridge) {
				f.run(ctx, "iptables", append([]string{"-D", "DOCKER-USER"}, rule...)...)
			}
		}
	}
}

func (f *Firewall) openFirewalld(ctx context.Context, bridge string) (bool, error) {
	if o, err := f.run(ctx, "firewall-cmd", "--zone=trusted", "--query-interface="+bridge); err == nil && strings.TrimSpace(o) == "yes" {
		return false, nil
	}
	// Runtime only: the bridge belongs to the daemon's lifetime, and a permanent entry would outlive it. A reload
	// forgets this, which is why the daemon repeats Open while it runs.
	if o, err := f.run(ctx, "firewall-cmd", "--zone=trusted", "--change-interface="+bridge); err != nil {
		return false, fmt.Errorf("put %s in the trusted zone: %v: %s", bridge, err, strings.TrimSpace(o))
	}
	f.logf("firewalld: %s is now in the trusted zone (runtime only)", bridge)
	return true, nil
}

func (f *Firewall) openUFW(ctx context.Context, bridge string) (bool, error) {
	o, err := f.run(ctx, "ufw", "status")
	if err != nil {
		return false, err
	}
	if strings.Contains(o, " on "+bridge+" ") || strings.Contains(o, " on "+bridge+"\n") || strings.Contains(o, "on "+bridge+" ") {
		return false, nil // a rule for the interface exists, whoever added it
	}
	for _, args := range [][]string{
		{"allow", "in", "on", bridge, "comment", "bunk"},
		{"route", "allow", "in", "on", bridge, "comment", "bunk"},
	} {
		if o, err := f.run(ctx, "ufw", args...); err != nil {
			return false, fmt.Errorf("ufw %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(o))
		}
	}
	f.logf("ufw: allowed traffic in on %s and forwarded from it (rules commented \"bunk\"; they stay until you remove them)", bridge)
	return true, nil
}

// dockerRules are the rules (without the chain) that let a bridge's guests send and receive: everything from it,
// and the replies to it. Bridged frames between guests on it pass through the same chain when br_netfilter is loaded.
func dockerRules(bridge string) [][]string {
	return [][]string{
		{"-i", bridge, "-j", "ACCEPT"},
		{"-o", bridge, "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT"},
	}
}

func (f *Firewall) openDocker(ctx context.Context, bridge string) (bool, error) {
	did := false
	for _, rule := range dockerRules(bridge) {
		if _, err := f.run(ctx, "iptables", append([]string{"-C", "DOCKER-USER"}, rule...)...); err == nil {
			continue
		}
		if o, err := f.run(ctx, "iptables", append([]string{"-I", "DOCKER-USER"}, rule...)...); err != nil {
			return did, fmt.Errorf("iptables -I DOCKER-USER %s: %v: %s", strings.Join(rule, " "), err, strings.TrimSpace(o))
		}
		did = true
	}
	if did {
		f.logf("docker: allowed %s in the DOCKER-USER chain (Docker's own rules would drop its traffic)", bridge)
	}
	return did, nil
}

// Keep calls Open for the bridges bridges() returns, now and then every interval until ctx ends. A firewall that
// reloads, or Docker restarting, forgets what was added at runtime; this puts it back. Failures are logged once
// per change of message, not every round.
func (f *Firewall) Keep(ctx context.Context, bridges func() []string, interval time.Duration) {
	last := ""
	for {
		var msgs []string
		for _, b := range bridges() {
			if _, err := f.Open(ctx, b); err != nil {
				msgs = append(msgs, err.Error())
			}
		}
		if msg := strings.Join(msgs, "; "); msg != last {
			if msg != "" {
				f.logf("firewall: %s", msg)
			}
			last = msg
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}
