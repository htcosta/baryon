package vm

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/htcosta/baryon/internal/caller"
	"github.com/htcosta/baryon/internal/disk"
	"github.com/htcosta/baryon/internal/instance"
)

// windowEnv is a manager whose "desktop sessions" are in a directory of the test, and whose way of running QEMU as the user is
// recorded instead of done (a test does not run as root and cannot become somebody else).
type windowEnv struct {
	*env
	sessions string
	ranAs    *windowUser
	tapOwner map[string][2]uint32
}

func newWindowEnv(t *testing.T) *windowEnv {
	t.Helper()
	w := &windowEnv{env: newEnv(t, ""), sessions: shortDir(t), tapOwner: map[string][2]uint32{}}
	w.m.cfg.UserRuntimeRoot = w.sessions
	w.m.testRunAs = func(cmd *exec.Cmd, u *windowUser) error { w.ranAs = u; return nil }
	w.m.cfg.SetTapOwner = func(tap string, uid, gid uint32) error { w.tapOwner[tap] = [2]uint32{uid, gid}; return nil }
	return w
}

// login makes the current user "logged in to a Wayland desktop": a socket in their runtime directory.
func (w *windowEnv) login(t *testing.T, display string) {
	t.Helper()
	dir := filepath.Join(w.sessions, strconv.Itoa(os.Getuid()))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Join(dir, display))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
}

// addWindowVM stores a VM with a window that belongs to the current user.
func (w *windowEnv) addWindowVM(t *testing.T, name string) {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	inst := &instance.Instance{
		Spec:     instance.Spec{Name: name, Kind: instance.KindVM, Image: "x", CPUs: 1, Memory: 128 * instance.MiB, Clone: instance.CloneFull, Display: instance.DisplayWindow},
		MAC:      "52:54:00:00:00:09",
		OwnerUID: uint32(os.Getuid()), OwnerGID: uint32(os.Getgid()),
	}
	_ = u
	if err := w.m.store.Create(inst); err != nil {
		t.Fatal(err)
	}
	dir, _ := w.m.store.Dir(name)
	if err := os.WriteFile(filepath.Join(dir, "disk.qcow2"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAWindowVMStartsAsItsOwnerInTheirDesktopSession(t *testing.T) {
	w := newWindowEnv(t)
	w.login(t, "wayland-1")
	w.addWindowVM(t, "win1")
	if err := w.m.Start(context.Background(), "win1"); err != nil {
		t.Fatal(err)
	}
	if w.ranAs == nil || w.ranAs.uid != uint32(os.Getuid()) || w.ranAs.display != "wayland-1" {
		t.Fatalf("QEMU would run as %+v", w.ranAs)
	}
	env := strings.Join(w.ranAs.env(), " ")
	for _, want := range []string{"WAYLAND_DISPLAY=wayland-1", "XDG_RUNTIME_DIR=" + filepath.Join(w.sessions, strconv.Itoa(os.Getuid())), "GDK_BACKEND=wayland"} {
		if !strings.Contains(env, want) {
			t.Errorf("QEMU's environment lacks %q: %s", want, env)
		}
	}
	for _, leaked := range []string{"BARYON_FAKE", "TOKEN", "SSH_"} {
		if strings.Contains(env, leaked) {
			t.Errorf("the daemon's environment leaks into QEMU's: %s", env)
		}
	}
	if log := w.fakeLogText(); !strings.Contains(log, "-display gtk") || !strings.Contains(log, "usb-tablet") {
		t.Errorf("QEMU was not given a window:\n%s", log)
	}
}

// Before QEMU starts as the user, its files (the disk, the variable store, the seed) and its runtime directory (the sockets it will
// make) are the user's.
func TestTheFilesOfAWindowVMAreGivenToItsOwnerBeforeQEMUStarts(t *testing.T) {
	w := newWindowEnv(t)
	w.login(t, "wayland-1")
	w.addWindowVM(t, "win1")
	var given []string
	w.m.testLchown = func(path string, uid, gid int) error {
		if uid != os.Getuid() || gid != os.Getgid() {
			t.Errorf("%s was given to %d:%d", path, uid, gid)
		}
		given = append(given, path)
		return nil
	}
	if err := w.m.Start(context.Background(), "win1"); err != nil {
		t.Fatal(err)
	}
	dir, _ := w.m.store.Dir("win1")
	list := strings.Join(given, "\n")
	for _, want := range []string{filepath.Join(dir, "disk.qcow2"), w.m.runtimeDir("win1")} {
		if !strings.Contains(list, want) {
			t.Errorf("%s was not given to the owner; given:\n%s", want, list)
		}
	}
	// a VM without a window keeps its files as the daemon's
	w.add(t, "plain1", false, false)
	given = nil
	if err := w.m.Start(context.Background(), "plain1"); err != nil {
		t.Fatal(err)
	}
	if len(given) != 0 {
		t.Errorf("the files of a VM without a window were given away: %v", given)
	}
}

func TestAWindowVMCannotStartWithoutADesktopSessionAndLaunchesNothing(t *testing.T) {
	w := newWindowEnv(t)
	w.addWindowVM(t, "win1") // nobody is logged in
	err := w.m.Start(context.Background(), "win1")
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "desktop session was not found") || !strings.Contains(err.Error(), "log in to the desktop") {
		t.Fatalf("got %v", err)
	}
	if w.fakeLogText() != "" {
		t.Errorf("QEMU was launched without a session:\n%s", w.fakeLogText())
	}
	if w.m.isRunning("win1") {
		t.Error("the instance is marked as running")
	}
}

func TestOnlyASocketCountsAsADesktopSession(t *testing.T) {
	w := newWindowEnv(t)
	dir := filepath.Join(w.sessions, strconv.Itoa(os.Getuid()))
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(dir, "wayland-0"), nil, 0o600)             // a plain file
	lock, err := net.Listen("unix", filepath.Join(dir, "wayland-1.lock")) // even a socket by that name is the lock a compositor keeps
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	w.addWindowVM(t, "win1")
	if err := w.m.Start(context.Background(), "win1"); err == nil || !strings.Contains(err.Error(), "desktop session was not found") {
		t.Errorf("a file that is not a socket was taken for a session: %v", err)
	}
}

func TestAVMWithoutAWindowIsNotRunAsAnybodyElse(t *testing.T) {
	w := newWindowEnv(t)
	w.login(t, "wayland-1")
	w.add(t, "plain1", false, false)
	if err := w.m.Start(context.Background(), "plain1"); err != nil {
		t.Fatal(err)
	}
	if w.ranAs != nil {
		t.Errorf("a VM without a window was run as %+v", w.ranAs)
	}
	if strings.Contains(w.fakeLogText(), "-display gtk") {
		t.Error("a VM without a window was given one")
	}
}

func TestOnlyAUserCanOwnAWindow(t *testing.T) {
	for name, ctx := range map[string]context.Context{
		"no identity": context.Background(),
		"root":        caller.With(context.Background(), caller.Identity{UID: 0, GID: 0}),
	} {
		if _, err := ownerOf(ctx); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "not with sudo") {
			t.Errorf("%s: %v", name, err)
		}
	}
	id, err := ownerOf(caller.With(context.Background(), caller.Identity{UID: 1000, GID: 100}))
	if err != nil || id.UID != 1000 || id.GID != 100 {
		t.Errorf("a user: %+v %v", id, err)
	}
}

func TestCreatingAWindowVMRecordsWhoMadeIt(t *testing.T) {
	e := newEnv(t, "")
	// a stand-in for qemu-img that only makes the empty disk file: this test is about who owns the VM, not about the disk
	img := filepath.Join(t.TempDir(), "qemu-img")
	if err := os.WriteFile(img, []byte("#!/bin/sh\n[ \"$1\" = create ] && : > \"$4\"\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.m.cfg.QEMUImg = disk.QemuImg{Bin: img}
	iso := filepath.Join(t.TempDir(), "install.iso")
	os.WriteFile(iso, []byte("iso"), 0o644)
	spec := instance.Spec{Name: "inst1", ISO: iso, Disk: 64 * instance.MiB, Display: instance.DisplayWindow}
	if _, err := e.m.Create(context.Background(), spec); !errors.Is(err, ErrInvalid) {
		t.Fatalf("with no caller: %v", err)
	}
	if _, err := e.m.store.Get("inst1"); err == nil {
		t.Error("a refused VM was stored")
	}
	inst, err := e.m.Create(caller.With(context.Background(), caller.Identity{UID: 1234, GID: 4321}), spec)
	if err != nil || inst.OwnerUID != 1234 || inst.OwnerGID != 4321 {
		t.Fatalf("%+v, %v", inst, err)
	}
	// and the owner is not something a request can say
	other := spec
	other.Name = "inst2"
	if got, _ := e.m.Create(caller.With(context.Background(), caller.Identity{UID: 77, GID: 77}), other); got == nil || got.OwnerUID != 77 {
		t.Errorf("the owner is the caller: %+v", got)
	}
}

func TestTheDisplayOfAnInstanceCannotBeChanged(t *testing.T) {
	w := newWindowEnv(t)
	w.addWindowVM(t, "win1")
	spec := same("win1")
	spec.Display = instance.DisplayWindow
	spec.CPUs = 2 // something that can change, with the same display
	if _, err := update(t, w.env, spec, false); err != nil {
		t.Errorf("an update that leaves the display as it is: %v", err)
	}
	w.add(t, "plain1", false, false)
	spec = same("plain1")
	spec.Display = instance.DisplayWindow
	if _, err := update(t, w.env, spec, false); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "display") {
		t.Errorf("giving a VM a window afterwards: %v", err)
	}
}

func TestTheTapsOfAWindowVMBelongToItsOwner(t *testing.T) {
	w := newWindowEnv(t)
	w.addWindowVM(t, "win1")
	w.add(t, "plain1", false, false)
	if err := w.m.ownTap("win1", "tapwin"); err != nil {
		t.Fatal(err)
	}
	if err := w.m.ownTap("plain1", "tapplain"); err != nil {
		t.Fatal(err)
	}
	if got, ok := w.tapOwner["tapwin"]; !ok || got != [2]uint32{uint32(os.Getuid()), uint32(os.Getgid())} {
		t.Errorf("tapwin = %v %v", got, ok)
	}
	if _, ok := w.tapOwner["tapplain"]; ok {
		t.Error("the tap of a VM without a window was given to somebody")
	}
	w.m.cfg.SetTapOwner = func(string, uint32, uint32) error { return errors.New("no such tap") }
	if err := w.m.ownTap("win1", "tapwin"); err == nil || !strings.Contains(err.Error(), "may open") && !strings.Contains(err.Error(), "network interface") {
		t.Errorf("a failure was not passed on: %v", err)
	}
}

func TestGiveToChangesEverythingBelowTheRootAndFollowsNoLink(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(outside, []byte("x"), 0o600)
	os.MkdirAll(filepath.Join(root, "sub"), 0o700)
	os.WriteFile(filepath.Join(root, "disk.qcow2"), nil, 0o600)
	os.WriteFile(filepath.Join(root, "sub", "nvram.fd"), nil, 0o600)
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	var seen []string
	w := &windowUser{uid: 1000, gid: 100, name: "dev"}
	if err := giveTo(w, root, func(path string, uid, gid int) error {
		if uid != 1000 || gid != 100 {
			t.Errorf("%s was given to %d:%d", path, uid, gid)
		}
		seen = append(seen, strings.TrimPrefix(path, root))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(seen, ",")
	for _, want := range []string{",/disk.qcow2", "/sub", "/sub/nvram.fd", "/link"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q was not given: %s", want, got)
		}
	}
	if strings.Contains(got, "secret") {
		t.Errorf("the file a link points to was followed: %s", got)
	}
}

func TestTheAgentIsCopiedForAWindowVMToItsOwnDirectory(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(t.TempDir(), "baryon")
	os.WriteFile(src, []byte("agent"), 0o700)
	dst, err := agentCopy(dir, src)
	if err != nil || filepath.Dir(dst) != dir {
		t.Fatalf("%q %v", dst, err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "agent" {
		t.Errorf("the copy holds %q", b)
	}
	if fi, _ := os.Stat(dst); fi.Mode().Perm() != 0o755 {
		t.Errorf("mode %v", fi.Mode())
	}
}

// The agent binary the daemon keeps is in a directory the user cannot enter; their QEMU presents the seed to the guest, so the seed
// must link to a copy in the instance's own directory.
func TestAWindowVMGetsItsOwnCopyOfTheAgentInItsSeed(t *testing.T) {
	w := newWindowEnv(t)
	binary := withAgent(t, w.env)
	w.m.testNoVsock = true
	w.login(t, "wayland-1")
	dir := w.addAgent(t, "win1", nil)
	inst, _ := w.m.store.Get("win1")
	inst.Display, inst.OwnerUID, inst.OwnerGID = instance.DisplayWindow, uint32(os.Getuid()), uint32(os.Getgid())
	if err := w.m.store.Save(inst); err != nil {
		t.Fatal(err)
	}
	if err := w.m.Start(context.Background(), "win1"); err != nil {
		t.Fatal(err)
	}
	link, err := os.Readlink(filepath.Join(dir, "seed", "baryon-agent"))
	if err != nil {
		t.Fatalf("the seed has no agent link: %v", err)
	}
	if link == binary || filepath.Dir(link) != dir {
		t.Errorf("the seed links to %q: the daemon's own %q, not a copy in %q", link, binary, dir)
	}
	// a VM without a window keeps linking to the daemon's copy
	w2 := newEnv(t, "")
	binary2 := withAgent(t, w2)
	w2.m.testNoVsock = true
	dir2 := w2.addAgent(t, "web1", nil)
	if err := w2.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	if l, _ := os.Readlink(filepath.Join(dir2, "seed", "baryon-agent")); l != binary2 {
		t.Errorf("a plain VM's seed links to %q, want %q", l, binary2)
	}
}
