package vm

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The test binary doubles as a fake QEMU: when BARYON_FAKE_QEMU is set it speaks QMP on the
// socket named by -qmp instead of running tests. BARYON_FAKE_MODE selects a behaviour:
//
//	(empty)            power down gracefully on system_powerdown
//	ignore-powerdown   acknowledge system_powerdown but keep running
//	crash              exit with status 3 shortly after the monitor is connected
//	guest-shutdown     emit SHUTDOWN and exit 0 shortly after the monitor is connected
//	eject-fails        reject blockdev-remove-medium
//	empty-drive        blockdev-remove-medium says the drive has no medium
//	fail-start         print an error and exit 1 before opening any socket
//
// BARYON_FAKE_LOG names a file that receives the arguments and every command received.
const leaderExitsEnv = "BARYON_TEST_LEADER_EXITS"

func init() {
	if os.Getenv(leaderExitsEnv) == "1" {
		runtime.LockOSThread() // keeps TestMain on the process's first thread
	}
}

// leaderExits ends the process's first thread alone, and the process a second later.
func leaderExits() {
	go func() {
		time.Sleep(time.Second)
		os.Exit(0)
	}()
	syscall.Syscall(syscall.SYS_EXIT, 0, 0, 0)
}

func TestMain(m *testing.M) {
	if os.Getenv(leaderExitsEnv) == "1" {
		leaderExits()
	}
	if os.Getenv("BARYON_FAKE_QEMU") == "1" {
		runFakeQEMU()
		return
	}
	os.Exit(m.Run())
}

func runFakeQEMU() {
	args := os.Args[1:]
	var qmpPath, serialPath, pidfile string
	for i, a := range args {
		if i+1 >= len(args) {
			break
		}
		v := args[i+1]
		switch a {
		case "-qmp":
			qmpPath = strings.TrimPrefix(v, "unix:")
			qmpPath, _, _ = strings.Cut(qmpPath, ",server")
		case "-chardev":
			if _, rest, ok := strings.Cut(v, "path="); ok {
				serialPath, _, _ = strings.Cut(rest, ",server")
			}
		case "-pidfile":
			pidfile = v
		}
	}
	// What a QEMU started with these arguments would report about its CPUs and memory, so hot-add can be tested.
	cpusOnline, cpusMax, memBase, memPlugged, dimms := 1, 1, int64(128<<20), int64(0), []string{}
	peripherals := map[string]bool{} // ids of the devices plugged in while running
	var jobID, jobErr string         // the one job a snapshot command leaves, until it is dismissed
	for i, a := range args {
		if i+1 >= len(args) {
			break
		}
		switch a {
		case "-smp":
			cpusOnline, cpusMax = 0, 0
			for _, kv := range strings.Split(args[i+1], ",") {
				k, v, ok := strings.Cut(kv, "=")
				n, _ := strconv.Atoi(v)
				switch {
				case !ok:
					cpusOnline, cpusMax = atoiOr(kv, 1), atoiOr(kv, 1)
				case k == "cpus":
					cpusOnline = n
				case k == "maxcpus":
					cpusMax = n
				}
			}
			if cpusMax < cpusOnline {
				cpusMax = cpusOnline
			}
		case "-m":
			first, _, _ := strings.Cut(args[i+1], ",")
			first = strings.TrimPrefix(first, "size=")
			memBase = int64(atoiOr(strings.TrimSuffix(first, "M"), 128)) << 20
		}
	}
	mode := os.Getenv("BARYON_FAKE_MODE")
	record := func(format string, a ...any) {
		if f := os.Getenv("BARYON_FAKE_LOG"); f != "" {
			if fh, err := os.OpenFile(f, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
				fmt.Fprintf(fh, format+"\n", a...)
				fh.Close()
			}
		}
	}
	record("args: %s", strings.Join(args, " "))

	if mode == "fail-start" {
		fmt.Fprintln(os.Stderr, "fake qemu: could not initialize kvm: no such device")
		os.Exit(1)
	}
	if pidfile != "" {
		os.WriteFile(pidfile, []byte(fmt.Sprint(os.Getpid())), 0o644)
	}
	if serialPath != "" {
		if l, err := net.Listen("unix", serialPath); err == nil {
			go func() {
				for {
					c, err := l.Accept()
					if err != nil {
						return
					}
					go func() {
						// a terminal-like guest: a banner, then whatever it is sent comes back as "echo: ..."
						c.Write([]byte("fake qemu console\r\n"))
						buf := make([]byte, 512)
						for {
							n, err := c.Read(buf)
							if err != nil {
								return
							}
							c.Write(append([]byte("echo: "), buf[:n]...))
						}
					}()
				}
			}()
		}
	}
	l, err := net.Listen("unix", qmpPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake qemu: listen:", err)
		os.Exit(1)
	}
	// QEMU takes one monitor connection at a time, and another once that one is closed: a restarted
	// daemon reconnects to a QEMU it did not start.
	for first := true; ; first = false {
		conn, err := l.Accept()
		if err != nil {
			os.Exit(1)
		}
		enc := json.NewEncoder(conn)
		event := func(name string) {
			enc.Encode(map[string]any{"event": name, "data": map[string]any{"guest": true},
				"timestamp": map[string]any{"seconds": time.Now().Unix(), "microseconds": 0}})
		}
		conn.Write([]byte(`{"QMP":{"version":{"qemu":{"micro":0,"minor":0,"major":99},"package":""},"capabilities":[]}}` + "\n"))

		if first {
			switch mode {
			case "crash":
				go func() { time.Sleep(300 * time.Millisecond); os.Exit(3) }()
			case "guest-shutdown":
				go func() {
					time.Sleep(300 * time.Millisecond)
					event("SHUTDOWN")
					time.Sleep(50 * time.Millisecond)
					os.Exit(0)
				}()
			}

		}
		sc := bufio.NewScanner(conn)
		for sc.Scan() {
			var req struct {
				Execute   string `json:"execute"`
				Arguments struct {
					Filename string `json:"filename"`
					Driver   string `json:"driver"`
					ID       string `json:"id"`
					Size     int64  `json:"size"`
					Bus      string `json:"bus"`
					Path     string `json:"path"`
					JobID    string `json:"job-id"`
					Tag      string `json:"tag"`
				} `json:"arguments"`
				ID any `json:"id"`
			}
			json.Unmarshal(sc.Bytes(), &req)
			record("cmd: %s", req.Execute)
			if req.Execute == "blockdev-change-medium" {
				record("medium: %s", req.Arguments.Filename)
			}
			reply := func(v any) {
				m := map[string]any{"return": v}
				if req.ID != nil {
					m["id"] = req.ID
				}
				enc.Encode(m)
			}
			switch req.Execute {
			case "qmp_capabilities", "blockdev-open-tray", "blockdev-change-medium":
				reply(map[string]any{})
			case "query-cpus-fast":
				out := make([]map[string]any, cpusOnline)
				for i := range out {
					out[i] = map[string]any{"cpu-index": i}
				}
				reply(out)
			case "query-hotpluggable-cpus":
				out := make([]map[string]any, 0, cpusMax)
				for i := 0; i < cpusMax; i++ {
					e := map[string]any{"type": "max-x86_64-cpu", "vcpus-count": 1, "props": map[string]any{"socket-id": 0, "core-id": i, "thread-id": 0}}
					if i < cpusOnline {
						e["qom-path"] = fmt.Sprintf("/machine/unattached/device[%d]", i)
					}
					out = append(out, e)
				}
				reply(out)
			case "query-memory-size-summary":
				reply(map[string]any{"base-memory": memBase, "plugged-memory": memPlugged})
			case "query-memory-devices":
				out := make([]map[string]any, 0, len(dimms))
				for _, id := range dimms {
					out = append(out, map[string]any{"type": "dimm", "data": map[string]any{"id": id}})
				}
				reply(out)
			case "object-add":
				if mode == "memory-breaks" {
					enc.Encode(map[string]any{"error": map[string]any{"class": "GenericError", "desc": "cannot allocate the memory backend"}, "id": req.ID})
					continue
				}
				if mode == "no-dimm-room" {
					enc.Encode(map[string]any{"error": map[string]any{"class": "GenericError", "desc": "memory size exceeds the maxmem option"}, "id": req.ID})
					continue
				}
				memPlugged += req.Arguments.Size
				reply(map[string]any{})
			case "object-del":
				reply(map[string]any{})
			case "block_resize":
				reply(map[string]any{})
			case "device_add":
				switch req.Arguments.Driver {
				case "max-x86_64-cpu":
					cpusOnline++
				case "pc-dimm":
					dimms = append(dimms, req.Arguments.ID)
				case "virtio-blk-pci", "virtio-net-pci":
					if mode == "hotplug-full" {
						enc.Encode(map[string]any{"error": map[string]any{"class": "GenericError", "desc": "Bus '" + req.Arguments.Bus + "' does not support hotplugging"}, "id": req.ID})
						continue
					}
					peripherals[req.Arguments.ID] = true
				}
				reply(map[string]any{})
			case "snapshot-save", "snapshot-load", "snapshot-delete":
				jobID, jobErr = req.Arguments.JobID, ""
				if mode == "snapshot-fails" {
					jobErr = "Device 'pflash1' is writable but does not support snapshots"
				}
				reply(map[string]any{})
			case "query-jobs":
				out := []map[string]any{}
				if jobID != "" {
					j := map[string]any{"id": jobID, "status": "concluded"}
					if jobErr != "" {
						j["error"] = jobErr
					}
					out = append(out, j)
				}
				reply(out)
			case "job-dismiss":
				jobID = ""
				reply(map[string]any{})
			case "cont":
				reply(map[string]any{})
			case "device_del":
				if mode != "stuck-unplug" { // a guest that lets go
					delete(peripherals, req.Arguments.ID)
				}
				reply(map[string]any{})
			case "qom-list":
				out := []map[string]any{}
				for id := range peripherals {
					out = append(out, map[string]any{"name": id, "type": "child<virtio-pci>"})
				}
				reply(out)
			case "blockdev-add", "blockdev-del", "netdev_add", "netdev_del":
				reply(map[string]any{})
			case "query-blockstats":
				reply([]map[string]any{
					{"device": "disk0", "stats": map[string]any{"rd_bytes": 4096, "wr_bytes": 8192}},
					{"device": "cd0", "stats": map[string]any{"rd_bytes": 1, "wr_bytes": 0}},
				})
			case "query-status":
				reply(map[string]any{"status": "running", "running": true})
			case "system_reset":
				reply(map[string]any{})
				event("RESET")
			case "blockdev-remove-medium":
				if mode == "empty-drive" {
					enc.Encode(map[string]any{"error": map[string]any{"class": "GenericError", "desc": "Device 'cdrom0' has no medium"}, "id": req.ID})
					continue
				}
				if mode == "eject-fails" {
					m := map[string]any{"error": map[string]any{"class": "GenericError", "desc": "medium is locked"}}
					if req.ID != nil {
						m["id"] = req.ID
					}
					enc.Encode(m)
					continue
				}
				reply(map[string]any{})
			case "system_powerdown":
				reply(map[string]any{})
				if mode != "ignore-powerdown" {
					event("SHUTDOWN")
					time.Sleep(50 * time.Millisecond)
					conn.Close()
					os.Exit(0)
				}
			default:
				enc.Encode(map[string]any{"error": map[string]any{"class": "CommandNotFound", "desc": req.Execute}, "id": req.ID})
			}
		}
	}
}

// shortDir returns a temp directory whose path is short enough for unix sockets.
func shortDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if len(d) < 60 {
		return d
	}
	d, err := os.MkdirTemp("/dev/shm", "bnvm")
	if err != nil {
		t.Skipf("no short temp dir for unix sockets: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func atoiOr(s string, def int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
		return n
	}
	return def
}
