package cli

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/htcosta/baryon/internal/activation"
	"github.com/htcosta/baryon/internal/api"
	"github.com/htcosta/baryon/internal/backend"
	"github.com/htcosta/baryon/internal/config"
	"github.com/htcosta/baryon/internal/container"
	"github.com/htcosta/baryon/internal/disk"
	"github.com/htcosta/baryon/internal/firewall"
	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/netd"
	"github.com/htcosta/baryon/internal/network"
	"github.com/htcosta/baryon/internal/qemu"
	"github.com/htcosta/baryon/internal/vm"
)

// shutdownMargin is what the daemon allows itself beyond a guest's stop timeout to finish stopping everything.
const shutdownMargin = 20 * time.Second

// dialHelper connects to the network helper and makes netCfg use it: the networks are the helper's (with the domain and resolvers the
// user's own configuration gives them), and so are the devices and the DHCP and DNS sockets. Without a helper there are no networks,
// which is no error: it returns nil.
func dialHelper(cfg *config.Config, netCfg *network.Config, logf func(string, ...any)) (*netd.Client, error) {
	netCfg.Networks = map[string]config.Network{}
	if _, err := os.Stat(cfg.Daemon.Helper); err != nil {
		return nil, fmt.Errorf("the network helper is not there (%s)", cfg.Daemon.Helper)
	}
	c, err := netd.Dial(cfg.Daemon.Helper)
	if err != nil {
		return nil, err
	}
	infos, err := c.Networks()
	if err != nil {
		c.Close()
		return nil, err
	}
	netCfg.Networks = userNetworks(infos, cfg.Networks, logf)
	host := c.Host()
	netCfg.Host, netCfg.ListenDHCP, netCfg.ListenDNS = host, host.ListenDHCP, host.ListenDNS
	return c, nil
}

// userNetworks are the networks of the helper that this user may use, each with the domain and resolvers the user's own configuration
// gives it. A network the user's file names that the helper does not offer is said so and left out.
func userNetworks(infos []netd.NetworkInfo, own map[string]config.Network, logf func(string, ...any)) map[string]config.Network {
	out := map[string]config.Network{}
	for _, i := range infos {
		n := config.Network{Mode: i.Mode, Subnet: i.Subnet, Bridge: i.Bridge, Isolated: i.Isolated}
		if o, ok := own[i.Name]; ok && i.Mode == config.ModeNAT {
			n.Domain, n.DNS = o.Domain, o.DNS
		}
		out[i.Name] = n
	}
	for name := range own {
		if _, ok := out[name]; !ok {
			logf("network %s is in your configuration but the helper does not offer it to you: ignored", name)
		}
	}
	return out
}

func (a *app) daemonCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "daemon",
		Short: "Run the baryon daemon",
		Long: "Run the daemon that owns all instances. It listens on the unix socket from the configuration\n" +
			"(mode 0660, group daemon.group; with no group, mode 0600 for its owner alone), starts instances marked autostart, and on SIGINT or SIGTERM\n" +
			"shuts every running VM and container down gracefully before it exits (each gets daemon.stop_timeout, at most\n" +
			"a minute, before it is killed), unless daemon.keep_instances is set: then they keep running, and the next\n" +
			"daemon takes them over, as it does after a crash.\n\n" +
			"It needs access to /dev/kvm for hardware acceleration; without it guests run under software\n" +
			"emulation, which works but is slow. Run it as root (e.g. from systemd) for a host that several\n" +
			"people use, or as yourself: then its socket, storage and configuration are in your own XDG directories\n" +
			"($XDG_RUNTIME_DIR/baryon/baryon.sock, ~/.local/share/baryon, ~/.config/baryon/config.yaml), guests run as you,\n" +
			"and baryon networks come from the network helper (bn netd), without which only user networking works. You need\n" +
			"access to /dev/kvm (the kvm group). Started by a systemd socket unit, it serves the socket it was handed.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			logger := log.New(a.Stderr, "baryond: ", log.LstdFlags)
			// Taken before anything runs another program, which must not inherit the socket or the variables that announce it.
			activated, err := activation.Listener(cfg.Daemon.Socket)
			if err != nil {
				return err
			}

			// One daemon per host, decided before anything is touched: a second one would find the first one's
			// bridge, NAT rules and socket "stale", and take them down with the guests' network.
			// A daemon with no group is the user's own: nothing of it is anybody else's business.
			dirMode := os.FileMode(0o755)
			if cfg.Daemon.Group == "" {
				dirMode = 0o700
			}
			if err := os.MkdirAll(filepath.Dir(cfg.Daemon.Socket), dirMode); err != nil {
				return err
			}
			release, err := lockDaemon(filepath.Dir(cfg.Daemon.Socket))
			if err != nil {
				return err
			}
			defer release()

			if err := os.MkdirAll(cfg.Storage.Path, dirMode); err != nil {
				return err
			}
			netCfg := network.Config{Networks: cfg.Networks, Dir: cfg.Storage.Path, Logf: logger.Printf}
			if os.Geteuid() != 0 {
				// A daemon of a user makes no bridge and no tap itself: the helper does, for the networks of its policy that this user may use.
				helper, err := dialHelper(cfg, &netCfg, logger.Printf)
				if err != nil {
					logger.Printf("no baryon networks: %v (--network user still works)", err)
				} else if helper != nil {
					defer helper.Close()
				}
			}
			nets := network.New(netCfg)
			nets.Start()
			defer func() { // after the guests are stopped: their taps go with them
				if cfg.Daemon.KeepInstances {
					nets.Leave() // the guests run on, so their bridge, taps and NAT stay
				} else {
					nets.Close()
				}
			}()
			if cfg.Firewall != "off" {
				natBridges := func() []string { // the bridges baryon made and runs DHCP and DNS on; a bridged one is the admin's own
					var out []string
					for _, s := range nets.Statuses() {
						if s.Up && s.Mode == config.ModeNAT {
							out = append(out, s.Bridge)
						}
					}
					return out
				}
				setFirewall(logger.Printf, natBridges())
				defer func() {
					if !cfg.Daemon.KeepInstances { // guests that keep running still need it
						setFirewall(logger.Printf, nil)
					}
				}()
			}
			fw := qemu.Firmware{Code: cfg.QEMU.Firmware.Code, Vars: cfg.QEMU.Firmware.Vars, SecureVars: cfg.QEMU.Firmware.SecureVars}
			if fw.Code == "" {
				var found bool
				if fw, found = qemu.FindFirmware(qemu.DataDirs(cfg.QEMU.ExtraArgs)...); found {
					logger.Printf("UEFI firmware: %s (SMM: %v, Secure Boot ready: %v)", fw.Code, fw.SMM(), fw.SecureBootReady())
				} else {
					logger.Printf("no UEFI firmware (OVMF) found: new VMs boot with BIOS (see qemu.firmware in the configuration)")
				}
			} else if !fw.Usable() {
				logger.Printf("qemu.firmware names files that do not exist (%s, %s): new VMs boot with BIOS", fw.Code, fw.Vars)
				fw = qemu.Firmware{}
			}
			setTapOwner := network.SetTapOwner
			if os.Geteuid() != 0 { // a user's daemon makes no taps, and could not give one away
				setTapOwner = nil
			}
			mgr := vm.New(vm.Config{
				StopGrace:   cfg.Daemon.StopTimeout,
				Firmware:    fw,
				SwtpmBin:    cfg.QEMU.Swtpm,
				Networks:    nets,
				StorageRoot: cfg.Storage.Path,
				RuntimeDir:  filepath.Dir(cfg.Daemon.Socket),
				QEMUBin:     cfg.QEMU.Binary,
				QEMUImg:     disk.QemuImg{Bin: cfg.QEMU.Img},
				QEMUArgs:    cfg.QEMU.ExtraArgs,
				Accel:       cfg.QEMU.Accel,
				AgentBinary: func() (string, error) { return prepareAgentBinary(cfg.Storage.Path) },
				SetTapOwner: setTapOwner,
				Logf:        logger.Printf,
			})

			containers := container.New(container.Config{StopGrace: cfg.Daemon.StopTimeout, StorageRoot: cfg.Storage.Path, Socket: cfg.Podman.Socket, Networks: nets, Logf: logger.Printf})
			router := &backend.Router{VMs: mgr, Containers: containers, Store: &instance.Store{Root: cfg.Storage.Path}, Nets: nets, Logf: logger.Printf, KeepVMs: cfg.Daemon.KeepInstances}

			var l net.Listener = activated // systemd's: left in place, so that the next command starts a daemon again
			if activated == nil {
				if l, err = api.Listen(cfg.Daemon.Socket, cfg.Daemon.Group); err != nil {
					return err
				}
				defer os.Remove(cfg.Daemon.Socket)
			}
			logger.Printf("version %s listening on %s (storage %s)", a.Version, cfg.Daemon.Socket, cfg.Storage.Path)

			if names := router.Adopt(cmd.Context()); len(names) > 0 {
				logger.Printf("took over %d running instance(s): %s", len(names), strings.Join(names, ", "))
			}
			if all, err := mgr.List(); err == nil { // an unreadable instance directory must not release addresses
				nets.Prune(func(name string) bool {
					for _, i := range all {
						if i.Name == name {
							return true
						}
					}
					return false
				})
			}

			srv := &api.Server{Backend: router, Authorize: api.GroupAuthorizer(cfg.Daemon.Group), Version: a.Version, Logf: logger.Printf}
			go router.StartAutostart(cmd.Context())

			err = srv.Serve(cmd.Context(), l)

			if cfg.Daemon.KeepInstances {
				logger.Printf("shutting down: leaving running instances running")
			} else {
				logger.Printf("shutting down: stopping running instances")
			}
			ctx, cancel := context.WithTimeout(context.Background(), cfg.Daemon.StopTimeout+shutdownMargin)
			defer cancel()
			router.Close(ctx)
			logger.Printf("bye")
			if err != nil {
				return fmt.Errorf("serve: %w", err)
			}
			return nil
		},
	}
}

// setFirewall opens the quarkos firewall for DHCP, DNS and ping on bridges, or closes it again when there are none. A failure
// is logged and not fatal: everything but the guests' addresses and names works without it.
func setFirewall(logf func(string, ...any), bridges []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	switch changed, err := (&firewall.Firewall{}).Set(ctx, bridges); {
	case errors.Is(err, firewall.ErrNotQuarkos):
		if len(bridges) > 0 {
			logf("firewall: %v: baryon supports quarkos only; let DHCP and DNS in from %s yourself", err, strings.Join(bridges, ", "))
		}
	case err != nil:
		logf("firewall: %v", err)
	case changed && len(bridges) > 0:
		logf("firewall: %s can reach DHCP, DNS and ping (%s)", strings.Join(bridges, ", "), firewall.File)
	case changed:
		logf("firewall: removed %s", firewall.File)
	}
}
