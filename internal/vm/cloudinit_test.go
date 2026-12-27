package vm

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/instance"
)

const testKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHeyKLWHP3cOBRUqtuhn0i3wg9cgZWrLcVbBmb25qQbT me@laptop"

// addWithCloudInit stores an instance with cloud-init data.
func (e *env) addWithCloudInit(t *testing.T, name string, ci *instance.CloudInit) string {
	t.Helper()
	inst := &instance.Instance{
		Spec: instance.Spec{Name: name, Kind: instance.KindVM, Image: "x", CPUs: 1, Memory: 128 * instance.MiB, Clone: instance.CloneFull, CloudInit: ci},
		MAC:  "52:54:00:00:00:01", CreatedAt: time.Now().UTC().Truncate(time.Second),
	}
	if err := e.m.store.Create(inst); err != nil {
		t.Fatal(err)
	}
	dir, _ := e.m.store.Dir(name)
	if err := os.WriteFile(filepath.Join(dir, "disk.qcow2"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func withVVFAT(e *env, has bool, calls *atomic.Int32) {
	e.m.cfg.HasVVFAT = func(context.Context) (bool, error) {
		calls.Add(1)
		return has, nil
	}
}

func TestStartWithCloudInitAttachesTheSeed(t *testing.T) {
	e := newEnv(t, "")
	var calls atomic.Int32
	withVVFAT(e, true, &calls)
	dir := e.addWithCloudInit(t, "web1", &instance.CloudInit{UserData: "#cloud-config\nhostname: x\n", SSHKeys: []string{testKey}})
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	seed := filepath.Join(dir, "seed")
	if want := "-blockdev driver=vvfat,node-name=seed,label=cidata,read-only=on,dir=" + seed; !strings.Contains(e.fakeLogText(), want) {
		t.Errorf("qemu arguments lack %q:\n%s", want, e.fakeLogText())
	}
	for _, f := range []string{"user-data", "meta-data"} {
		if _, err := os.Stat(filepath.Join(seed, f)); err != nil {
			t.Errorf("seed lacks %s: %v", f, err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(seed, "meta-data")); !strings.Contains(string(b), "local-hostname: web1") || !strings.Contains(string(b), testKey) {
		t.Errorf("meta-data = %s", b)
	}
}

func TestStartWithoutCloudInitHasNoSeedAndNeverAsksQEMU(t *testing.T) {
	e := newEnv(t, "")
	var calls atomic.Int32
	withVVFAT(e, false, &calls) // would refuse, but must not be consulted
	e.add(t, "web1", false, false)
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(e.fakeLogText(), "vvfat") || calls.Load() != 0 {
		t.Errorf("a seed was attached or QEMU was probed (%d calls):\n%s", calls.Load(), e.fakeLogText())
	}
}

func TestAQEMUWithoutVVFATGetsTheSeedAsAnISO(t *testing.T) {
	e := newEnv(t, "")
	var calls atomic.Int32
	withVVFAT(e, false, &calls)
	dir := e.addWithCloudInit(t, "web1", &instance.CloudInit{UserData: "#cloud-config\nhostname: x\n", SSHKeys: []string{"ssh-ed25519 AAAA me"}})
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatalf("a QEMU without vvfat must still start the instance: %v", err)
	}
	log := e.fakeLogText()
	iso := filepath.Join(dir, "seed.iso")
	if !strings.Contains(log, "file="+iso) || strings.Contains(log, "driver=vvfat") {
		t.Fatalf("QEMU was not given the ISO instead of the directory:\n%s", log)
	}
	st, err := os.Stat(iso)
	if err != nil || st.Mode().Perm() != 0o600 || st.Size()%2048 != 0 || st.Size() < 25*2048 {
		t.Fatalf("seed.iso: %v, %v: it may hold secrets, so it is private", st, err)
	}
	img, _ := os.ReadFile(iso)
	for _, want := range []string{"CIDATA", "#cloud-config", "ssh-ed25519 AAAA me", "local-hostname: web1"} {
		if !bytes.Contains(img, []byte(want)) && !bytes.Contains(img, ucs2(want)) {
			t.Errorf("the image does not contain %q", want)
		}
	}
	// A stopped and restarted instance gets a fresh image of its current seed.
	e.m.Stop(context.Background(), "web1", false)
	os.WriteFile(filepath.Join(dir, "seed.iso"), []byte("stale"), 0o600)
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(iso); st.Size() < 25*2048 {
		t.Error("the image was not rebuilt at the next start")
	}
}

func ucs2(s string) []byte {
	var b []byte
	for _, r := range s {
		b = append(b, 0, byte(r))
	}
	return b
}

func TestVVFATIsProbedOnceButAFailedProbeIsRetried(t *testing.T) {
	e := newEnv(t, "")
	var calls atomic.Int32
	e.m.cfg.HasVVFAT = func(context.Context) (bool, error) {
		if calls.Add(1) == 1 {
			return false, errors.New("qemu: exec format error")
		}
		return true, nil
	}
	e.addWithCloudInit(t, "a", &instance.CloudInit{})
	e.addWithCloudInit(t, "b", &instance.CloudInit{})
	if err := e.m.Start(context.Background(), "a"); err == nil || !strings.Contains(err.Error(), "exec format error") {
		t.Fatalf("first start: %v", err)
	}
	for _, n := range []string{"a", "b"} {
		if err := e.m.Start(context.Background(), n); err != nil {
			t.Fatalf("start %s: %v", n, err)
		}
	}
	if calls.Load() != 2 {
		t.Errorf("probed %d times, want 2 (one failure, one success remembered)", calls.Load())
	}
}

func TestTheSeedIsRebuiltOnEveryStart(t *testing.T) {
	e := newEnv(t, "")
	var calls atomic.Int32
	withVVFAT(e, true, &calls)
	dir := e.addWithCloudInit(t, "web1", &instance.CloudInit{UserData: "#cloud-config\nhostname: x\n"})
	ctx := context.Background()
	e.m.Start(ctx, "web1")
	if _, err := e.m.Stop(ctx, "web1", false); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(dir, "seed", "user-data")) // damaged or removed meanwhile
	if err := e.m.Start(ctx, "web1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "seed", "user-data")); err != nil {
		t.Errorf("seed not rebuilt: %v", err)
	}
}
