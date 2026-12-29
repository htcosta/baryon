//go:build e2e

package e2e

import (
	"testing"
	"time"
)

// testRootOnly is what differs when the daemon is the system's: there is no desktop, and Podman is the root's.
func testRootOnly(t *testing.T) {
	ensureImage(t, "debian-13")

	t.Run("no window", func(t *testing.T) {
		cleanup(t, "rootwin")
		bnFail(t, "desktop session", "launch", "rootwin", "--image", "debian-13", "--window")
	})

	// Rootful Podman's default network is 10.88.0.0/16, so baryon's is outside it (10.87.0.0/24): a container that was given no
	// --network has to keep working next to baryon's bridge.
	t.Run("a container on Podman's own network", func(t *testing.T) {
		cleanup(t, "onshared", "onpodman")
		bn(t, "launch", "onshared", "--image", "debian-13", "--agent")
		waitAgent(t, "onshared")
		bn(t, "launch", "onpodman", "--container", "--image", busybox, "--publish", "8084:80", "--", "sh", "-c",
			"mkdir -p /www && echo podman > /www/name && exec httpd -f -p 80 -h /www")
		httpGet(t, "http://127.0.0.1:8084/name")
		guestEventually(t, time.Minute, "onpodman", "wget -q -O /dev/null http://deb.debian.org/debian/")
		guestEventually(t, time.Minute, "onshared", outbound)
	})
}
