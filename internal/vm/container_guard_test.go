package vm

import (
	"context"
	"errors"
	"testing"

	"github.com/htcosta/baryon/internal/instance"
)

// Containers share the instance store with VMs but have their own manager; the VM manager must
// neither list them nor try to run them under QEMU.
func TestVMManagerLeavesContainersAlone(t *testing.T) {
	e := newEnv(t, "")
	e.add(t, "vm1", false, false)
	if err := e.m.store.Create(&instance.Instance{Spec: instance.Spec{Name: "db1", Kind: instance.KindContainer, Image: "alpine:3", Autostart: true}}); err != nil {
		t.Fatal(err)
	}
	l, err := e.m.List()
	if err != nil || len(l) != 1 || l[0].Name != "vm1" {
		t.Fatalf("list: %v, %v", l, err)
	}
	if err := e.m.Start(context.Background(), "db1"); !errors.Is(err, ErrInvalid) {
		t.Errorf("start: %v", err)
	}
	if _, err := e.m.Create(context.Background(), instance.Spec{Name: "db2", Kind: instance.KindContainer, Image: "alpine:3"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("create: %v", err)
	}
	e.m.StartAutostart(context.Background()) // must skip db1 instead of starting QEMU for it
	if st := e.state(t, "vm1"); st != StateStopped {
		t.Errorf("vm1 = %s", st)
	}
}
