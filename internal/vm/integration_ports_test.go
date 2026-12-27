//go:build integration

package vm

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/htcosta/baryon/internal/instance"
)

// TestRealQEMUListensOnAPublishedPort starts a real guest on the user network with a published port and
// connects to the host side: it is QEMU's slirp that accepts, which proves the hostfwd option was understood.
// What the guest answers is not the point (it has no service on that port), only that the host port exists
// while the guest runs and is gone afterwards.
func TestRealQEMUListensOnAPublishedPort(t *testing.T) {
	m, storage := realManager(t)
	goldenWithKernel(t, storage, "debian-13", needEnv(t, "BARYON_GOLDEN"), needEnv(t, "BARYON_QEMU_IMG"))
	port := freePort(t)
	ctx := context.Background()
	if _, err := m.Create(ctx, instance.Spec{Name: "pub1", Kind: instance.KindMicroVM, Image: "debian-13", Clone: instance.CloneLinked,
		CPUs: 2, Memory: instance.GiB, Network: "user", Ports: []string{fmt.Sprintf("%d:22", port)}}); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx, "pub1"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "QEMU to listen on the published port", func() bool {
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
		if err == nil {
			c.Close()
		}
		return err == nil
	})
	if _, err := m.Stop(ctx, "pub1", true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the port to close with the guest", func() bool {
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
		if err == nil {
			c.Close()
		}
		return err != nil
	})
}
