// Package firewall lets the guests of baryon's networks reach what baryon serves them on the host, through the quarkos
// firewall. The input chain of quarkos's table "inet quarkos" drops what no rule of its own accepts (an accept in another table
// cannot undo that), and it includes every file of /etc/nftables/user.d: baryon keeps one file there, so its rules are loaded
// again whenever the firewall is.
package firewall

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const (
	Base = "/etc/nftables/quarkos.nft"       // the ruleset of quarkos: a host without it is not one baryon knows
	Main = "/etc/sysconfig/nftables.conf"    // what nftables.service loads
	File = "/etc/nftables/user.d/baryon.nft" // baryon's rules, part of the input chain
	mark = `comment "baryon`                 // what its rules look like in a listing
)

// ErrNotQuarkos is what Set returns where there is no quarkos firewall to open.
var ErrNotQuarkos = errors.New("no quarkos firewall (" + Base + ")")

// Runner runs one command and returns its combined output.
type Runner func(ctx context.Context, name string, args ...string) (string, error)

// SysRunner runs the command on this host, in the C locale so that what it prints can be read whatever the admin's language is.
func SysRunner(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// Firewall manages baryon's file. The zero value is the host's.
type Firewall struct {
	Run  Runner // nil: SysRunner
	Root string // put in front of every path; for tests
}

// Render is the content of File for the bridges: DHCP, DNS and ping, and nothing else of the host. The names have been
// checked to be interface names (config.ValidateNetwork), which have nothing nftables reads as syntax or wildcard.
func Render(bridges []string) string {
	names := slices.Compact(slices.Sorted(slices.Values(bridges)))
	if len(names) == 0 {
		return ""
	}
	set := `iifname { "` + strings.Join(names, `", "`) + `" }`
	return "# Written by baryon, and replaced when its networks change: put rules of your own in another file.\n" +
		set + ` udp dport { 53, 67 } counter accept comment "baryon: DHCP and DNS for guests"` + "\n" +
		set + ` tcp dport 53 counter accept comment "baryon: DNS for guests"` + "\n" +
		set + ` icmp type echo-request counter accept comment "baryon: ping from guests"` + "\n"
}

// Set makes baryon's rules be exactly those for bridges, and loads them if the firewall is running; no bridges removes them.
// A ruleset that nft refuses is not left behind. It reports whether anything changed.
func (f *Firewall) Set(ctx context.Context, bridges []string) (bool, error) {
	run := f.Run
	if run == nil {
		run = SysRunner
	}
	if _, err := os.Stat(f.Root + Base); errors.Is(err, fs.ErrNotExist) {
		return false, ErrNotQuarkos
	} else if err != nil {
		return false, err
	}
	path, want := f.Root+File, Render(bridges)
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	live, err := run(ctx, "nft", "list", "chain", "inet", "quarkos", "input")
	running := err == nil // not running: nothing to load, and loading would start a firewall the admin stopped
	if string(old) == want && (!running || want == "" || strings.Contains(live, mark)) {
		return false, nil
	}
	if err := put(path, want); err != nil {
		return false, err
	}
	if !running {
		return true, nil
	}
	for _, args := range [][]string{{"-c", "-f", f.Root + Main}, {"-f", f.Root + Main}} {
		if out, err := run(ctx, "nft", args...); err != nil {
			return false, errors.Join(fmt.Errorf("nft %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(out)), put(path, string(old)))
		}
	}
	return true, nil
}

// put replaces the file in one step, or removes it when there is nothing to put in it.
func put(path, content string) error {
	if content == "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".baryon-*") // nftables includes *.nft only
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.WriteString(content)
	if err := errors.Join(err, tmp.Chmod(0o644), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
