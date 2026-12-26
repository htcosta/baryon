package vm

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/htcosta/bunk/internal/instance"
)

func (e *env) addVNC(t *testing.T, name string, vnc bool) {
	t.Helper()
	e.add(t, name, false, false)
	inst, _ := e.m.store.Get(name)
	inst.VNC = vnc
	if err := e.m.store.Save(inst); err != nil {
		t.Fatal(err)
	}
}

func TestInstanceWithVNCGetsADisplayAndASocket(t *testing.T) {
	e := newEnv(t, "")
	e.addVNC(t, "web1", true)
	if err := e.m.Start(context.Background(), "web1"); err != nil {
		t.Fatal(err)
	}
	want := "-vnc unix:" + filepath.Join(e.runtime, "instances", "web1", "vnc.sock") + " -device VGA"
	if !strings.Contains(e.fakeLogText(), want) {
		t.Errorf("qemu arguments lack %q:\n%s", want, e.fakeLogText())
	}
	conn, err := e.m.DialVNC(context.Background(), "web1")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	banner := make([]byte, 12)
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(conn, banner); err != nil || string(banner) != "RFB 003.008\n" {
		t.Fatalf("banner %q, %v", banner, err)
	}
}

func TestInstanceWithoutVNCHasNoDisplay(t *testing.T) {
	e := newEnv(t, "")
	e.addVNC(t, "web1", false)
	e.m.Start(context.Background(), "web1")
	if strings.Contains(e.fakeLogText(), "-vnc") || strings.Contains(e.fakeLogText(), "VGA") {
		t.Errorf("a display was attached:\n%s", e.fakeLogText())
	}
	if _, err := e.m.DialVNC(context.Background(), "web1"); !errors.Is(err, ErrNoVNC) || !strings.Contains(err.Error(), "vnc: true") {
		t.Errorf("got %v", err)
	}
}

func TestDialVNCRefusals(t *testing.T) {
	e := newEnv(t, "")
	e.addVNC(t, "web1", true)
	if _, err := e.m.DialVNC(context.Background(), "web1"); !errors.Is(err, ErrNotRunning) {
		t.Errorf("stopped: %v", err)
	}
	if _, err := e.m.DialVNC(context.Background(), "nope"); !errors.Is(err, instance.ErrNotFound) {
		t.Errorf("unknown: %v", err)
	}
}

func TestVNCSocketGoesWithTheInstance(t *testing.T) {
	e := newEnv(t, "")
	e.addVNC(t, "web1", true)
	ctx := context.Background()
	e.m.Start(ctx, "web1")
	e.m.Stop(ctx, "web1", false)
	if _, err := os.Stat(filepath.Join(e.runtime, "instances", "web1", "vnc.sock")); err == nil {
		t.Error("the socket outlived the instance")
	}
	if _, err := e.m.DialVNC(ctx, "web1"); !errors.Is(err, ErrNotRunning) {
		t.Errorf("after stop: %v", err)
	}
}

func TestTogglingVNCNeedsARestart(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "web1", false, false)
	ctx := context.Background()
	e.m.Start(ctx, "web1")
	spec := instance.Spec{Name: "web1", Kind: instance.KindVM, Image: "x", CPUs: 1, Memory: 128 * instance.MiB, Clone: instance.CloneFull, VNC: true}
	res, err := e.m.Update(ctx, "web1", spec, false)
	if err != nil || len(res.Changed) != 1 || res.Changed[0] != "vnc" || !res.RestartRequired {
		t.Fatalf("got %+v %v", res, err)
	}
}
