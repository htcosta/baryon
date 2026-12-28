//go:build e2e

package e2e

import (
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const outbound = `python3 -c 'import urllib.request; urllib.request.urlopen("https://deb.debian.org/debian/", timeout=30)'`

func testNetwork(t *testing.T) {
	ensureImage(t, "debian-13")
	cleanup(t, "netvm", "netmicro", "netctr", "walledvm", "lanvm", "uservm")

	bn(t, "launch", "netvm", "--image", "debian-13", "--agent", "--publish", "8082:8000", "-p", "9999:9999/udp")
	bn(t, "launch", "netmicro", "--microvm", "--image", "debian-13", "--agent", "--network", "default")
	bn(t, "launch", "netctr", "--container", "--image", busybox, "--network", "default", "--", "sh", "-c",
		"mkdir -p /www && echo netctr > /www/name && exec httpd -f -p 80 -h /www")
	waitAgent(t, "netvm")
	waitAgent(t, "netmicro")
	for _, name := range []string{"netvm", "netmicro"} {
		guest(t, name, "systemd-run --collect --unit=e2e-web python3 -m http.server 8000 -d /etc")
	}

	t.Run("vm, microvm and container share a network", func(t *testing.T) {
		t.Cleanup(func() {
			if t.Failed() {
				t.Log(guest(t, "netvm", "resolvectl status || cat /etc/resolv.conf"))
			}
		})
		for _, to := range []string{"netmicro", "netctr"} {
			guestEventually(t, time.Minute, "netvm", "ping -c1 -W2 "+to)
		}
		for _, to := range []string{"netvm", "netctr"} {
			guestEventually(t, time.Minute, "netmicro", "ping -c1 -W2 "+to)
		}
		guestEventually(t, time.Minute, "netvm", `[ "$(python3 -c 'import urllib.request; print(urllib.request.urlopen("http://netctr/name", timeout=10).read().decode().strip())')" = netctr ]`)
		// over TCP, not ping: whether a container may ping is up to the host's containers.conf, not to baryon
		for _, to := range []string{"netvm", "netmicro"} {
			guestEventually(t, time.Minute, "netctr", "wget -q -O - http://"+to+":8000/hostname | grep -x "+to)
		}
		contains(t, "names resolve", guest(t, "netvm", "getent hosts netmicro netctr"), "10.87.0.", "netmicro", "netctr")
		contains(t, "network list", bn(t, "network", "list"), "default", "3")
	})

	t.Run("outbound", func(t *testing.T) {
		guestEventually(t, 2*time.Minute, "netvm", outbound)
		guestEventually(t, 2*time.Minute, "netmicro", outbound)
		guestEventually(t, 2*time.Minute, "netctr", "wget -q -O /dev/null http://deb.debian.org/debian/")
	})

	t.Run("published ports", func(t *testing.T) {
		if got := strings.TrimSpace(httpGet(t, "http://127.0.0.1:8082/hostname")); got != "netvm" {
			t.Errorf("the published port of the VM serves %q", got)
		}
		guest(t, "netvm", `systemd-run --collect --unit=e2e-udp python3 -c 'import socket
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.bind(("", 9999))
while True:
    d, a = s.recvfrom(100)
    s.sendto(b"echo " + d, a)'`)
		eventually(t, time.Minute, "a published UDP port", func() error {
			c, err := net.Dial("udp", "127.0.0.1:9999")
			if err != nil {
				return err
			}
			defer c.Close()
			c.SetDeadline(time.Now().Add(2 * time.Second))
			if _, err := c.Write([]byte("hi")); err != nil {
				return err
			}
			buf := make([]byte, 100)
			n, err := c.Read(buf)
			if err != nil {
				return err
			}
			if string(buf[:n]) != "echo hi" {
				return errText("answered " + string(buf[:n]))
			}
			return nil
		})
	})

	// A small runner cannot boot the next guest in time with the earlier ones still running; cleanup deletes them all.
	halt("netmicro", "netctr")

	t.Run("isolated network", func(t *testing.T) {
		bn(t, "launch", "walledvm", "--image", "debian-13", "--agent", "--network", "walled")
		waitAgent(t, "walledvm")
		walled, shared := info(t, "walledvm").IP, info(t, "netvm").IP
		if !strings.HasPrefix(walled, "10.89.7.") {
			t.Fatalf("address on the walled network: %q", walled)
		}
		guestEventually(t, 2*time.Minute, "walledvm", outbound)
		guest(t, "walledvm", "! ping -c2 -W2 "+shared)
		guest(t, "netvm", "! ping -c2 -W2 "+walled)
	})

	halt("netvm", "walledvm")

	t.Run("bridged network", func(t *testing.T) {
		cfg := write(t, filepath.Join(scratch(t), "network-config"), `version: 2
ethernets:
  lan0:
    match: {name: "en*"}
    addresses: [192.168.77.10/24]
    routes: [{to: default, via: 192.168.77.1}]
`)
		bn(t, "launch", "lanvm", "--image", "debian-13", "--agent", "--network", "lan", "--network-config", cfg)
		waitAgent(t, "lanvm")
		contains(t, "the static address", guest(t, "lanvm", "ip -4 addr"), "192.168.77.10/24")
		eventually(t, time.Minute, "ssh on the bridge from the host", func() error {
			c, err := net.DialTimeout("tcp", "192.168.77.10:22", 3*time.Second)
			if err != nil {
				return err
			}
			return c.Close()
		})
	})

	halt("lanvm")

	t.Run("user network", func(t *testing.T) {
		key := sshKey(t)
		bn(t, "launch", "uservm", "--image", "debian-13", "--agent", "--network", "user", "--publish", "2222:22", "--ssh-key", key+".pub")
		waitAgent(t, "uservm")
		guestEventually(t, 2*time.Minute, "uservm", outbound)
		bn(t, "wait", "uservm", "--ssh", "--timeout", "5m")
		if got := bn(t, "ssh", "-i", key, "uservm", "--", "hostname"); got != "uservm\n" {
			t.Errorf("ssh over the published port: %q", got)
		}
	})

	t.Run("refusals", func(t *testing.T) {
		bnFail(t, "nosuch", "launch", "refused", "--image", "debian-13", "--network", "nosuch")
		if userMode { // "private" is in the helper's policy for another user only
			bnFail(t, "private", "launch", "refused", "--image", "debian-13", "--network", "private")
		}
		cleanup(t, "refused")
	})
}

// halt stops guests a test is done with; one that never started is no error here.
func halt(names ...string) {
	for _, n := range names {
		exec.Command("bn", "stop", "--force", n).Run()
	}
}
