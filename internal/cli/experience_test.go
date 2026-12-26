package cli

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/bunk/internal/client"
	"github.com/htcosta/bunk/internal/instance"
	"github.com/htcosta/bunk/internal/ui"
	"github.com/htcosta/bunk/internal/vm"
)

// term runs bunk as if on a terminal with colour, answering any question with stdin, and returns what a person would
// see with the escape codes taken out.
func term(t *testing.T, sock, stdin string, args ...string) (out, errOut string, err error) {
	t.Helper()
	r := runOpts(t, Options{Terminal: true, Stdin: strings.NewReader(stdin)}, append([]string{"--socket", sock, "--color", "always"}, args...)...)
	return ui.StripANSI(r.out), ui.StripANSI(r.errOut), r.err
}

func TestNothingIsDressedWhenOutputIsNotATerminal(t *testing.T) {
	sock, _ := daemon(t)
	var all strings.Builder
	for _, args := range [][]string{
		{"launch", "web1", "--image", "debian-13"}, {"list"}, {"list", "-o", "wide"}, {"info", "web1"}, {"stop", "web1"}, {"status"}, {"examples"}, {"--help"},
	} {
		r := cmd(t, sock, args...)
		all.WriteString(r.out + r.errOut)
	}
	for _, bad := range []string{"\x1b", "✔", "✘", "●", "○", "⠋", "→"} {
		if strings.Contains(all.String(), bad) {
			t.Errorf("plain output contains %q:\n%s", bad, all.String())
		}
	}
}

func TestColourCanBeForcedOrRefused(t *testing.T) {
	sock, _ := daemon(t)
	cmd(t, sock, "launch", "web1", "--image", "debian-13")
	if r := cmd(t, sock, "--color", "always", "list"); !strings.Contains(r.out, "\x1b[32mrunning") {
		t.Errorf("--color always on a pipe: %q", r.out)
	}
	if r := cmd(t, sock, "--color", "never", "list"); strings.Contains(r.out, "\x1b") {
		t.Errorf("--color never: %q", r.out)
	}
}

func TestListOnATerminalShowsStateWithADotAndAGuideWhenEmpty(t *testing.T) {
	sock, _ := daemon(t)
	out, _, err := term(t, sock, "", "list")
	if err != nil || !strings.Contains(out, "No instances yet") || !strings.Contains(out, "bunk launch web1") {
		t.Errorf("empty list: %q %v", out, err)
	}
	cmd(t, sock, "launch", "web1", "--image", "debian-13", "--memory", "2GiB")
	cmd(t, sock, "launch", "old", "--image", "debian-13", "--no-start")
	out, _, _ = term(t, sock, "", "list")
	for _, want := range []string{"● running", "○ stopped", "NAME", "AGE"} {
		if !strings.Contains(out, want) {
			t.Errorf("list lacks %q:\n%s", want, out)
		}
	}
}

func TestLaunchOnATerminalShowsEachStepAndWhatToDoNext(t *testing.T) {
	sock, b := daemon(t)
	out, _, err := term(t, sock, "", "launch", "web1", "--image", "debian-13")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"✔ web1 created", "✔ web1 started", "✔ web1 is up", "bunk ssh web1", "bunk console web1"} {
		if !strings.Contains(out, want) {
			t.Errorf("launch output lacks %q:\n%s", want, out)
		}
	}
	if calls := b.CallsSnapshot(); len(calls) != 2 {
		t.Errorf("calls = %v: waiting only looks, it changes nothing", calls)
	}
}

func TestLaunchWaitsForAnAddressWhenAsked(t *testing.T) {
	old := waitEvery
	waitEvery = 5 * time.Millisecond
	defer func() { waitEvery = old }()
	sock, b := daemon(t)
	go func() {
		for b.CallsSnapshot() == nil || len(b.CallsSnapshot()) < 2 {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(30 * time.Millisecond)
		b.SetIP("web1", "10.88.0.2")
	}()
	r := cmd(t, sock, "launch", "web1", "--image", "debian-13", "--network", "default", "--wait")
	if r.err != nil || !strings.Contains(r.out, "web1: is up at 10.88.0.2") {
		t.Errorf("out = %q err = %v", r.out, r.err)
	}
}

func TestInfoIsReadableOnATerminalAndTheRecordOtherwise(t *testing.T) {
	sock, _ := daemon(t)
	cmd(t, sock, "launch", "web1", "--image", "debian-13", "--cpus", "2", "--memory", "2GiB", "--agent", "--secure-boot", "--tpm")
	b := cmd(t, sock, "info", "web1")
	if !strings.Contains(b.out, "name: web1") {
		t.Errorf("a pipe gets yaml: %q", b.out)
	}
	out, _, err := term(t, sock, "", "info", "web1")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"web1", "● running", "vm · debian-13", "2 CPU", "2GiB", "secure boot", "TPM 2.0", "guest agent", "bunk console web1", "bunk exec web1"} {
		if !strings.Contains(out, want) {
			t.Errorf("description lacks %q:\n%s", want, out)
		}
	}
	if r := runOpts(t, Options{Terminal: true}, "--socket", sock, "info", "web1", "-o", "yaml"); !strings.Contains(r.out, "name: web1") {
		t.Errorf("-o yaml on a terminal: %q", r.out)
	}
}

func TestDeleteAsksOnATerminalAndNeverOtherwise(t *testing.T) {
	sock, _ := daemon(t)
	for _, n := range []string{"a", "b", "c"} {
		cmd(t, sock, "launch", n, "--image", "debian-13", "--no-start")
	}
	c := client.New(sock)
	exists := func(n string) bool { _, err := c.Get(context.Background(), n); return err == nil }

	out, _, _ := term(t, sock, "n\n", "delete", "a")
	if !exists("a") || !strings.Contains(out, "[y/N]") || !strings.Contains(out, "Nothing deleted") {
		t.Errorf("a refused delete: a exists %v\n%s", exists("a"), out)
	}
	if _, _, err := term(t, sock, "y\n", "delete", "a"); err != nil || exists("a") {
		t.Errorf("a confirmed delete: err %v, a exists %v", err, exists("a"))
	}
	if out, _, _ := term(t, sock, "", "delete", "--yes", "b"); exists("b") || strings.Contains(out, "[y/N]") {
		t.Errorf("--yes must not ask: %q", out)
	}
	if r := cmd(t, sock, "delete", "c"); r.err != nil || exists("c") || strings.Contains(r.out, "[y/N]") {
		t.Errorf("a script is never asked: %+v", r)
	}
}

func TestErrorsSayWhatToDoAndHaveTheirOwnExitStatus(t *testing.T) {
	sock, _ := daemon(t)

	_, a := build(Options{Stderr: &strings.Builder{}, Stdout: &strings.Builder{}})
	var buf strings.Builder
	a.Stderr = &buf
	if code := a.report(errors.New("plain failure")); code != 1 || !strings.Contains(buf.String(), "plain failure") {
		t.Errorf("plain: %d %q", code, buf.String())
	}

	r := runOpts(t, Options{}, "--socket", "/nonexistent/bunk.sock", "list")
	if !strings.Contains(r.errOut, "the bunk daemon is not running") || !strings.Contains(r.errOut, "systemctl start bunk") || !strings.Contains(r.errOut, "bunk:") {
		t.Errorf("no daemon:\n%s", r.errOut)
	}

	cases := []struct {
		err  error
		code int
		hint string
	}{
		{&client.UnreachableError{Err: errors.New("dial unix /x: connect: no such file or directory")}, 4, "systemctl start bunk"},
		{&client.UnreachableError{Err: &net.OpError{Op: "dial", Err: errors.New("permission denied")}}, 4, ""},
		{&client.Error{Status: 404, Message: "no such instance"}, 3, "bunk list"},
		{errors.New("cannot set up guest memory 'pc.ram': Cannot allocate memory"), 1, "bunk set NAME --memory"},
		{errors.New("open /dev/vhost-vsock: no such file"), 1, "modprobe vhost_vsock"},
		{withHint(&client.Error{Status: 404, Message: "x"}, "my hint"), 3, "my hint"},
		{errors.New(`unknown command "frobnicate" for "bunk"`), 2, "--help"},
	}
	for _, tc := range cases {
		_, hint, code := explain(tc.err)
		if code != tc.code || !strings.Contains(hint, tc.hint) {
			t.Errorf("%v: code %d hint %q, want %d and %q", tc.err, code, hint, tc.code, tc.hint)
		}
	}

	// A command over several instances reports each failure on its own, and the worst status wins.
	buf.Reset()
	r = runOpts(t, Options{}, "--socket", sock, "start", "nope1", "nope2")
	if strings.Count(r.errOut, "bunk:") != 2 || !strings.Contains(r.errOut, "nope1") || !strings.Contains(r.errOut, "nope2") {
		t.Errorf("two failures:\n%s", r.errOut)
	}
}

func TestTheRootHelpIsGroupedAndHidesWhatIsNotForPeople(t *testing.T) {
	r := run(t, Options{}, "--help")
	for _, want := range []string{"Everyday", "Change", "Host", "launch", "ssh", "snapshot", "doctor", "--color"} {
		if !strings.Contains(r.out, want) {
			t.Errorf("help lacks %q:\n%s", want, r.out)
		}
	}
	for _, hidden := range []string{"agent ", "completion"} {
		if strings.Contains(r.out, hidden) {
			t.Errorf("help shows %q:\n%s", hidden, r.out)
		}
	}
	if i, j := strings.Index(r.out, "launch"), strings.Index(r.out, "snapshot"); i < 0 || j < 0 || i > j {
		t.Error("Everyday must come before Change")
	}
	if r := run(t, Options{}, "launch", "--help"); !strings.Contains(r.out, "--image") {
		t.Errorf("a command's own help is cobra's: %q", r.out)
	}
}

func TestEveryCommandIsInAGroup(t *testing.T) {
	root := NewRoot(Options{})
	for _, c := range root.Commands() {
		if c.GroupID == "" && !c.Hidden && c.Name() != "help" {
			t.Errorf("%s is in no help group, so it would not be listed", c.Name())
		}
	}
}

func TestExamplesAreRecipesForRealCommands(t *testing.T) {
	r := run(t, Options{}, "examples")
	root := NewRoot(Options{})
	for _, line := range strings.Split(r.out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "bunk ") {
			continue
		}
		fields := strings.Fields(strings.SplitN(line, "#", 2)[0])
		if c, _, err := root.Find(fields[1:]); err != nil || c == root {
			t.Errorf("example %q does not name a command", line)
		}
	}
	if !strings.Contains(r.out, "bunk ssh") {
		t.Error("examples should show ssh")
	}
}

func TestSSHFindsTheAddressAndTheUser(t *testing.T) {
	sock, b := daemon(t)
	cmd(t, sock, "launch", "web1", "--image", "debian-13")
	cmd(t, sock, "launch", "alma", "--image", "almalinux-9")
	b.SetIP("web1", "10.88.0.2")
	b.SetIP("alma", "10.88.0.3")
	var got []string
	run := func(args ...string) error {
		got = nil
		r := runOpts(t, Options{SSHPath: "/fake/ssh", Exec: func(path string, argv []string) error { got = argv; return nil }}, append([]string{"--socket", sock}, args...)...)
		return r.err
	}
	if err := run("ssh", "web1"); err != nil {
		t.Fatal(err)
	}
	line := strings.Join(got, " ")
	if !strings.Contains(line, "debian@10.88.0.2") || !strings.Contains(line, "StrictHostKeyChecking=no") {
		t.Errorf("ssh line = %q", line)
	}
	run("ssh", "alma", "--user", "root", "-i", "/k", "--strict", "--", "uptime", "-p")
	line = strings.Join(got, " ")
	if !strings.Contains(line, "-i /k root@10.88.0.3 uptime -p") || strings.Contains(line, "StrictHostKeyChecking") {
		t.Errorf("ssh line = %q", line)
	}
}

func TestSSHRefusesWhatCannotBeReachedAndSaysWhatToDo(t *testing.T) {
	sock, _ := daemon(t)
	cmd(t, sock, "launch", "off", "--image", "debian-13", "--no-start")
	cmd(t, sock, "launch", "noaddr", "--image", "debian-13", "--network", "user")
	cmd(t, sock, "launch", "c1", "--container", "--image", "alpine:3")
	cmd(t, sock, "launch", "fwd", "--image", "debian-13", "--network", "user", "-p", "2222:22")
	for name, want := range map[string]string{"off": "bunk start off", "noaddr": "-p 2222:22", "c1": "bunk exec c1 sh"} {
		r := cmd(t, sock, "ssh", name)
		_, hint, _ := explain(r.err)
		if r.err == nil || !strings.Contains(hint, want) {
			t.Errorf("ssh %s: err %v hint %q, want %q", name, r.err, hint, want)
		}
	}
	var got []string
	r := runOpts(t, Options{SSHPath: "/fake/ssh", Exec: func(path string, argv []string) error { got = argv; return nil }}, "--socket", sock, "ssh", "fwd")
	if r.err != nil || !strings.Contains(strings.Join(got, " "), "-p 2222 debian@127.0.0.1") {
		t.Errorf("a published port is used: err %v, argv %v", r.err, got)
	}
	t.Setenv("PATH", t.TempDir()) // no ssh anywhere
	r = runOpts(t, Options{}, "--socket", sock, "ssh", "fwd")
	if _, hint, _ := explain(r.err); r.err == nil || !strings.Contains(hint, "OpenSSH client") {
		t.Errorf("no ssh program: err %v hint %q", r.err, hint)
	}
}

func TestWaitReturnsWhenTheInstanceHasAnAddressAndFailsWhenItNeverDoes(t *testing.T) {
	old := waitEvery
	waitEvery = 5 * time.Millisecond
	defer func() { waitEvery = old }()
	sock, b := daemon(t)
	cmd(t, sock, "launch", "web1", "--image", "debian-13", "--network", "default")
	r := cmd(t, sock, "wait", "web1", "--timeout", "50ms")
	if r.err == nil || !strings.Contains(r.err.Error(), "was not up after") {
		t.Errorf("no address: %v", r.err)
	}
	go func() { time.Sleep(30 * time.Millisecond); b.SetIP("web1", "10.88.0.9") }()
	r = cmd(t, sock, "wait", "web1", "--timeout", "5s")
	if r.err != nil || !strings.Contains(r.out, "web1: is up at 10.88.0.9") {
		t.Errorf("out %q err %v", r.out, r.err)
	}
	cmd(t, sock, "launch", "off", "--image", "debian-13", "--no-start")
	// Long enough for one poll even on a loaded runner: a deadline that passes during the first request leaves nothing to hint from.
	if r := cmd(t, sock, "wait", "off", "--timeout", "500ms"); r.err == nil {
		t.Error("a stopped instance is never up")
	} else if _, hint, _ := explain(r.err); !strings.Contains(hint, "bunk start off") {
		t.Errorf("hint = %q", hint)
	}
}

func TestWaitSSHNeedsThePortToAnswer(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skip(err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	i := &vm.Info{Instance: &instance.Instance{}, State: vm.StateRunning}
	i.Network = "user"
	i.Ports = []string{"127.0.0.1:" + strconv.Itoa(port) + ":22"}
	if !reachable(i, true) {
		t.Error("a listening port is reachable")
	}
	l.Close()
	if reachable(i, true) {
		t.Error("a closed port is not")
	}
	if !reachable(i, false) {
		t.Error("without --ssh, a forwarded port is enough")
	}
}

func TestStatusSummarisesTheDaemonInstancesAndNetworks(t *testing.T) {
	sock, b := daemon(t)
	cmd(t, sock, "launch", "web1", "--image", "debian-13")
	cmd(t, sock, "launch", "old", "--image", "debian-13", "--no-start")
	b.NetStatus = nil
	r := cmd(t, sock, "status")
	for _, want := range []string{"Daemon", "running", "Instances", "1 running", "1 stopped", "Host"} {
		if !strings.Contains(r.out, want) {
			t.Errorf("status lacks %q:\n%s", want, r.out)
		}
	}
	r = runOpts(t, Options{}, "--socket", "/nonexistent/x.sock", "status")
	if r.err == nil || !strings.Contains(r.out, "not running") {
		t.Errorf("no daemon: out %q err %v", r.out, r.err)
	}
}

func TestShellCompletionOffersInstancesByState(t *testing.T) {
	sock, _ := daemon(t)
	cmd(t, sock, "launch", "up1", "--image", "debian-13")
	cmd(t, sock, "launch", "down1", "--image", "debian-13", "--no-start")
	complete := func(args ...string) string {
		r := runOpts(t, Options{}, append([]string{"--socket", sock, "__complete"}, args...)...)
		return r.out
	}
	if out := complete("start", ""); !strings.Contains(out, "down1") || strings.Contains(out, "up1") {
		t.Errorf("start completes stopped instances only: %q", out)
	}
	if out := complete("stop", ""); !strings.Contains(out, "up1") || strings.Contains(out, "down1") {
		t.Errorf("stop completes running instances only: %q", out)
	}
	if out := complete("info", ""); !strings.Contains(out, "up1") || !strings.Contains(out, "down1") {
		t.Errorf("info completes all: %q", out)
	}
	if out := complete("info", "up1", ""); strings.Contains(out, "down1") {
		t.Errorf("info takes one name: %q", out)
	}
}

func TestAFailedStartNamesTheRealCauseFirst(t *testing.T) {
	spec := instance.Spec{Name: "big", Memory: 64 * instance.GiB}
	err := startFailure(spec, errors.New("start big: qemu-system-x86_64: cannot set up guest memory 'pc.ram': Cannot allocate memory"))
	msg, hint, code := explain(err)
	if code != 1 || !strings.Contains(msg, "the host has no room for 64GiB of memory") ||
		!strings.Contains(hint, "bunk set big --memory 1GiB") || !strings.Contains(hint, "bunk delete big") {
		t.Errorf("memory: %q / %q", msg, hint)
	}
	var buf strings.Builder
	_, a := build(Options{Stdout: &buf, Stderr: &buf})
	a.report(err)
	if !strings.Contains(buf.String(), "Cannot allocate memory") || !strings.Contains(buf.String(), "the host has no room") {
		t.Errorf("the raw cause stays under the explanation:\n%s", buf.String())
	}

	_, hint, _ = explain(startFailure(spec, errors.New("open /dev/vhost-vsock: no such file")))
	if !strings.Contains(hint, "modprobe vhost_vsock") || !strings.Contains(hint, "bunk start big") {
		t.Errorf("a known cause keeps its own advice and adds the retry: %q", hint)
	}
	_, hint, _ = explain(startFailure(spec, errors.New("something new")))
	if strings.Contains(hint, "modprobe") || !strings.Contains(hint, "try again with: bunk start big") {
		t.Errorf("an unknown cause gets the retry and the cleanup only: %q", hint)
	}
}

func TestInfoShowsWhatWaitsForARestart(t *testing.T) {
	u := ui.UI{}
	i := &vm.Info{Instance: &instance.Instance{Spec: instance.Spec{Name: "web1", Kind: instance.KindVM}}, State: vm.StateRunning, Pending: []string{"cpus", "ports"}}
	if out := describe(u, i, time.Now()); !strings.Contains(out, "Pending    ! cpus, ports: applies at the next start") {
		t.Errorf("description:\n%s", out)
	}
	i.Pending = nil
	if out := describe(u, i, time.Now()); strings.Contains(out, "Pending") {
		t.Errorf("nothing pending, nothing shown:\n%s", out)
	}
}
