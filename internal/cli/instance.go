package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"github.com/htcosta/bunk/internal/client"
	"github.com/htcosta/bunk/internal/instance"
	"github.com/htcosta/bunk/internal/ui"
	"github.com/htcosta/bunk/internal/vm"
)

func (a *app) client() (*client.Client, error) {
	cfg, err := a.loadConfig()
	if err != nil {
		return nil, err
	}
	return client.New(cfg.Daemon.Socket), nil
}

func (a *app) launchCmd() *cobra.Command {
	var (
		image, iso, kernel, initrd, cmdline, netName string
		userData, networkConfig                      string
		sshKeys                                      []string
		memory, diskSize, firmware                   string
		cpus                                         int
		linked, microvm, autostart, noStart, agent   bool
		container, secureBoot, tpm, wait, window     bool
		env, ports, volumes                          []string
	)
	cmd := &cobra.Command{
		Use:   "launch NAME",
		Short: "Create an instance and start it",
		Long: "Create a VM, microVM or container and start it.\n\n" +
			"From a golden image:  bunk launch web1 --image debian-13 --cpus 2 --memory 2GiB\n" +
			"From an install ISO:  bunk launch inst1 --iso /isos/debian.iso --disk 20GiB\n" +
			"The ISO is detached automatically after the first reboot or shutdown of the guest.\n\n" +
			"A container (on the host's Podman or Docker; --image is an OCI image reference, and --cpus and\n" +
			"--memory are limits that default to none):\n" +
			"  bunk launch db1 --container --image docker.io/library/postgres:17 -e POSTGRES_PASSWORD=x\n" +
			"  bunk launch c1 --container --image alpine:3 -- sleep 3600     # what follows -- replaces the image's command",
		Args: func(cmd *cobra.Command, args []string) error {
			n := len(args)
			if dash := cmd.ArgsLenAtDash(); dash >= 0 {
				n = dash // what follows -- is a container's command
			}
			if n != 1 {
				return fmt.Errorf("accepts 1 arg(s), received %d (a container's command goes after --)", n)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			var command []string
			if dash := cmd.ArgsLenAtDash(); dash >= 0 {
				args, command = args[:dash], args[dash:]
			}
			spec := instance.Spec{
				Command: command, Env: env,
				Name: args[0], Image: image, CPUs: cpus, Kernel: kernel, Initrd: initrd, Cmdline: cmdline, Autostart: autostart, Network: netName, Ports: ports, Volumes: volumes, Agent: agent, Firmware: firmware, SecureBoot: secureBoot, TPM: tpm,
			}
			if window {
				spec.Display = instance.DisplayWindow
			}
			var err error
			if memory != "" {
				if spec.Memory, err = instance.ParseSize(memory); err != nil {
					return fmt.Errorf("--memory: %w", err)
				}
			}
			if diskSize != "" {
				if spec.Disk, err = instance.ParseSize(diskSize); err != nil {
					return fmt.Errorf("--disk: %w", err)
				}
			}
			switch {
			case container && microvm:
				return fmt.Errorf("--container and --microvm are exclusive")
			case container:
				spec.Kind = instance.KindContainer
			case microvm:
				spec.Kind = instance.KindMicroVM
			}
			if linked {
				spec.Clone = instance.CloneLinked
			}
			// The daemon runs elsewhere, so paths must not depend on this process's directory.
			for _, p := range []*string{&iso, &kernel, &initrd} {
				if *p != "" {
					if *p, err = filepath.Abs(*p); err != nil {
						return err
					}
				}
			}
			spec.ISO, spec.Kernel, spec.Initrd = iso, kernel, initrd
			if spec.CloudInit, err = cloudInitFromFlags(userData, networkConfig, sshKeys); err != nil {
				return err
			}

			c, err := a.client()
			if err != nil {
				return err
			}
			u := a.ui(a.Stdout)
			t := u.Start(a.Stdout, "creating "+spec.Name)
			if _, err := c.Create(cmd.Context(), spec); err != nil {
				t.Abort()
				return err
			}
			t.Finish(u.Result(ui.Good, spec.Name, "created"))
			if iso != "" && !window {
				fmt.Fprintf(a.Stderr, "hint: this installer has no screen. For a graphical one: bunk delete %s, then launch it again with --window\n", spec.Name)
			}
			if noStart {
				return nil
			}
			t = u.Start(a.Stdout, "starting "+spec.Name)
			if _, err := c.Start(cmd.Context(), spec.Name); err != nil {
				t.Abort()
				return startFailure(spec, err)
			}
			t.Finish(u.Result(ui.Good, spec.Name, "started"))
			if !wait && !(a.interactive() && !cmd.Flags().Changed("wait")) {
				return nil
			}
			t = u.Start(a.Stdout, "waiting for "+spec.Name+" to get an address")
			up, err := waitUntilReachable(cmd.Context(), c, spec.Name, false, 90*time.Second)
			if err != nil {
				t.Finish(u.Result(ui.Warning, spec.Name, "has no address yet: the guest may still be booting"))
			} else {
				t.Finish(u.Result(ui.Good, spec.Name, "is up"+upAt(u, up)))
			}
			if u.Rich {
				a.launchHints(u, spec)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&image, "image", "", "golden image to clone the disk from (see: bunk image list); for a container, the OCI image reference")
	f.StringVar(&firmware, "firmware", "", "uefi or bios (default: uefi when the host has OVMF, else bios); cannot be changed later")
	f.BoolVar(&wait, "wait", false, "wait until the instance has an address (the default on a terminal)")
	f.BoolVar(&container, "container", false, "run a container on the host's Podman or Docker instead of a VM")
	f.StringArrayVarP(&env, "env", "e", nil, "environment variable for a container, KEY=value; repeatable")
	f.StringVar(&iso, "iso", "", "install from this ISO onto an empty disk (VMs only)")
	f.IntVar(&cpus, "cpus", 0, "number of vCPUs (default 1)")
	f.StringVar(&memory, "memory", "", "memory, e.g. 512MiB or 2GiB (default 1GiB)")
	f.StringVar(&diskSize, "disk", "", "disk size, e.g. 20GiB: grows a cloned disk, or sizes the empty disk of an ISO install (default 10GiB)")
	f.BoolVar(&linked, "linked", false, "make the disk a qcow2 overlay on the golden image: instant and small, but the image must stay in place")
	f.BoolVar(&microvm, "microvm", false, "use QEMU's minimal microvm machine (boots the image's own kernel unless --kernel is given)")
	f.StringVar(&kernel, "kernel", "", "kernel for direct boot (microVMs); default: the one taken out of the image")
	f.StringVar(&initrd, "initrd", "", "initrd for direct boot (microVMs); default: the image's")
	f.StringVar(&cmdline, "cmdline", "", "kernel command line (microVMs); default: console=ttyS0 and the image's root partition")
	f.StringVar(&netName, "network", "", `network to join (see: bunk network list); "user" is QEMU's built-in networking, which needs no setup (default "default")`)
	f.StringVar(&userData, "user-data", "", "cloud-init user-data file (a #cloud-config document or a script)")
	f.StringVar(&networkConfig, "network-config", "", "cloud-init network-config file (netplan-style v2); by default the guest uses DHCP")
	f.StringArrayVar(&sshKeys, "ssh-key", nil, "SSH public key (the key itself, or a file of keys such as ~/.ssh/id_ed25519.pub) for the image's default user; repeatable")
	f.StringArrayVarP(&ports, "publish", "p", nil, "publish a port on the host: [HOSTIP:]HOSTPORT:GUESTPORT[/tcp|udp], e.g. 8080:80; the host address defaults to 127.0.0.1; repeatable")
	f.StringArrayVarP(&volumes, "volume", "v", nil, "containers: mount a host path or volume, SOURCE:TARGET[:ro][,z|Z]; repeatable")
	f.BoolVar(&secureBoot, "secure-boot", false, "boot with UEFI Secure Boot enforced (signed bootloaders and kernels only; fixed at creation)")
	f.BoolVar(&window, "window", false, "show the VM's screen in a window on your desktop (QEMU runs as you; a full clone; fixed at creation)")
	f.BoolVar(&tpm, "tpm", false, "give the VM a TPM 2.0, emulated by swtpm (Windows 11 needs one)")
	f.BoolVar(&autostart, "autostart", false, "start this instance when the daemon starts")
	f.BoolVar(&agent, "agent", false, "install the bunk guest agent through cloud-init, for 'bunk exec' (needs vhost_vsock on the host; the guest needs cloud-init and systemd)")
	f.BoolVar(&noStart, "no-start", false, "create the instance but do not start it")
	return cmd
}

func (a *app) listCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List instances",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			all, err := c.List(cmd.Context())
			if err != nil {
				return err
			}
			if all == nil {
				all = []*vm.Info{}
			}
			switch output {
			case "table", "wide":
				return a.listTable(all, output == "wide")
			case "json":
				return a.printJSON(all)
			case "yaml":
				return a.printYAML(all)
			}
			return fmt.Errorf("unknown output format %q (use table, wide, json or yaml)", output)
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "table", "output format: table, wide (adds the source), json or yaml")
	return cmd
}

func (a *app) listTable(all []*vm.Info, wide bool) error {
	u := a.ui(a.Stdout)
	if len(all) == 0 && u.Rich {
		fmt.Fprintln(a.Stdout, u.Dim("No instances yet. Try: bunk launch web1 --image debian-13   (bunk image pull debian-13 first)"))
		return nil
	}
	header := []string{"NAME", "KIND", "STATE", "NETWORK", "IP"}
	if wide {
		header = append(header, "SOURCE")
	}
	header = append(header, "CPUS", "MEMORY", "DISK", "AGE")
	now := time.Now()
	var rows [][]string
	for _, i := range all {
		cpus, mem := limits(i)
		disk := "-"
		if i.Disk != 0 {
			disk = i.Disk.String()
		}
		row := []string{u.Cyan(i.Name), string(i.Kind), u.State(string(i.State)), dash(i.Network), cyanUnlessDash(u, i.IP)}
		if wide {
			row = append(row, dash(sourceOf(i)))
		}
		age := "-"
		if !i.CreatedAt.IsZero() {
			age = ui.Age(int64(now.Sub(i.CreatedAt).Seconds()))
		}
		rows = append(rows, append(row, cpus, mem, disk, age))
	}
	return u.Table(a.Stdout, header, rows)
}

// cyanUnlessDash colours a value to copy, but not the dash that stands for none.
func cyanUnlessDash(u ui.UI, s string) string {
	if s == "" {
		return "-"
	}
	return u.Cyan(s)
}

// launchHints says what to do with an instance that has just come up.
func (a *app) launchHints(u ui.UI, spec instance.Spec) {
	hint := func(what, cmd string) {
		fmt.Fprintf(a.Stdout, "  %s %s\n", u.Dim(fmt.Sprintf("%-9s", what+":")), u.Cyan(cmd))
	}
	fmt.Fprintln(a.Stdout)
	if spec.Kind == instance.KindContainer {
		hint("logs", "bunk logs "+spec.Name)
		hint("shell", "bunk exec "+spec.Name+" sh")
		return
	}
	if spec.ISO == "" {
		hint("ssh", "bunk ssh "+spec.Name)
	}
	hint("console", "bunk console "+spec.Name)
	if spec.Agent {
		hint("exec", "bunk exec --wait 5m "+spec.Name+" uname -a")
	}
}

// cloudInitFromFlags reads the files here, in the caller's context: the daemon may run as another
// user and could not read them. It returns nil when no cloud-init flag was given.
func cloudInitFromFlags(userData, networkConfig string, keys []string) (*instance.CloudInit, error) {
	if userData == "" && networkConfig == "" && len(keys) == 0 {
		return nil, nil
	}
	ci := &instance.CloudInit{}
	for _, f := range []struct {
		flag, path string
		dst        *string
	}{{"--user-data", userData, &ci.UserData}, {"--network-config", networkConfig, &ci.NetworkConfig}} {
		if f.path == "" {
			continue
		}
		b, err := os.ReadFile(f.path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f.flag, err)
		}
		*f.dst = string(b)
	}
	for _, k := range keys {
		b, err := os.ReadFile(k)
		if err != nil && !strings.ContainsAny(k, " \t") && (strings.ContainsRune(k, '/') || strings.HasPrefix(k, "~")) {
			// A path, not a key: a key line has spaces. Saying so beats "not an OpenSSH public key line".
			return nil, fmt.Errorf("--ssh-key %s: %w (create a key with: ssh-keygen -t ed25519)", k, errors.Unwrap(err))
		}
		if err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
					ci.SSHKeys = append(ci.SSHKeys, line)
				}
			}
			continue
		}
		ci.SSHKeys = append(ci.SSHKeys, strings.TrimSpace(k))
	}
	return ci, nil
}

// dash shows an empty value as "-" in a table.
func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func (a *app) infoCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:               "info NAME",
		Short:             "Show everything about one instance",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: a.completeFirst(nil),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			info, err := c.Get(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			u := a.ui(a.Stdout)
			if output == "" { // a person gets the readable form, a pipe the record
				output = "yaml"
				if u.Rich {
					output = "text"
				}
			}
			switch output {
			case "text":
				_, err := fmt.Fprint(a.Stdout, describe(u, info, time.Now()))
				return err
			case "yaml":
				return a.printYAML(info)
			case "json":
				return a.printJSON(info)
			}
			return fmt.Errorf("unknown output format %q (use text, yaml or json)", output)
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "", "output format: text, yaml or json (default: text on a terminal, yaml otherwise)")
	return cmd
}

func (a *app) printJSON(v any) error {
	enc := json.NewEncoder(a.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func (a *app) printYAML(v any) error {
	// Go through JSON so the keys are the API's, not the Go field names.
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	var generic any
	if err := json.Unmarshal(b, &generic); err != nil {
		return err
	}
	out, err := yaml.Marshal(generic)
	if err != nil {
		return err
	}
	_, err = a.Stdout.Write(out)
	return err
}

// forEach runs fn for every name and reports all failures at the end instead of stopping at the first.
func forEach(names []string, fn func(name string) error) error {
	var errs []error
	for _, n := range names {
		if err := fn(n); err != nil {
			if !strings.Contains(err.Error(), n) { // "instance not found: web1" already says whose
				err = fmt.Errorf("%s: %w", n, err)
			}
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (a *app) startCmd() *cobra.Command {
	return &cobra.Command{
		Use:               "start NAME...",
		Short:             "Start instances",
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: a.completeInstances(func(i *vm.Info) bool { return i.State != vm.StateRunning }),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			u := a.ui(a.Stdout)
			return forEach(args, func(n string) error {
				t := u.Start(a.Stdout, "starting "+n)
				if _, err := c.Start(cmd.Context(), n); err != nil {
					t.Abort()
					return err
				}
				t.Finish(u.Result(ui.Good, n, "started"))
				return nil
			})
		},
	}
}

func (a *app) stopCmd() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "stop NAME...",
		Short: "Stop instances",
		Long: "Ask the guest to power down and wait for it; a guest that ignores the request is killed after\n" +
			"a grace period. With --force the instance is killed at once, like pulling the plug.",
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: a.completeInstances(func(i *vm.Info) bool { return i.State == vm.StateRunning }),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			u := a.ui(a.Stdout)
			return forEach(args, func(n string) error {
				t := u.Start(a.Stdout, "stopping "+n+" (asking the guest to power down)")
				killed, err := c.Stop(cmd.Context(), n, force)
				if err != nil {
					t.Abort()
					return err
				}
				if killed && !force {
					t.Finish(u.Result(ui.Warning, n, "stopped (killed: the guest did not shut down in time)"))
				} else {
					t.Finish(u.Result(ui.Good, n, "stopped"))
				}
				return nil
			})
		},
	}
	cmd.Flags().BoolVarP(&force, "force", "f", false, "kill the instance immediately")
	return cmd
}

func (a *app) deleteCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:               "delete NAME...",
		Aliases:           []string{"rm"},
		Short:             "Delete stopped instances and their disks",
		Long:              "Delete stopped instances and their disks. On a terminal it asks first; --yes does not, and scripts are never asked.",
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: a.completeInstances(func(i *vm.Info) bool { return i.State != vm.StateRunning }),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			u := a.ui(a.Stdout)
			if !yes && a.interactive() {
				fmt.Fprintf(a.Stdout, "Delete %s and their disks? This cannot be undone. %s ", u.Bold(strings.Join(args, ", ")), u.Dim("[y/N]"))
				answer, _ := bufio.NewReader(a.Stdin).ReadString('\n')
				if answer = strings.ToLower(strings.TrimSpace(answer)); answer != "y" && answer != "yes" {
					fmt.Fprintln(a.Stdout, u.Dim("Nothing deleted."))
					return nil
				}
			}
			return forEach(args, func(n string) error {
				if err := c.Delete(cmd.Context(), n); err != nil {
					return err
				}
				fmt.Fprintln(a.Stdout, u.Result(ui.Good, n, "deleted"))
				return nil
			})
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask for confirmation")
	return cmd
}

func (a *app) eventsCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "events",
		Short: "Stream instance events until interrupted",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if output != "text" && output != "json" {
				return fmt.Errorf("unknown output format %q (use text or json)", output)
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			s, err := c.Events(cmd.Context())
			if err != nil {
				return err
			}
			enc := json.NewEncoder(a.Stdout)
			u := a.ui(a.Stdout)
			for e := range s.C {
				if output == "json" {
					enc.Encode(e)
					continue
				}
				line := fmt.Sprintf("%s %s %s", u.Dim(e.Time.Local().Format(time.TimeOnly)), u.Cyan(e.Instance), eventType(u, e.Type))
				if e.Detail != "" {
					line += " " + u.Dim(e.Detail)
				}
				fmt.Fprintln(a.Stdout, line)
			}
			if cmd.Context().Err() != nil {
				return nil // interrupted: the normal way to end
			}
			if err := s.Err(); err != nil {
				return err
			}
			return errors.New("the daemon closed the connection")
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "text", "output format: text or json")
	return cmd
}

// limits shows cpus and memory; a container's zero is "no limit", not a count.
func limits(i *vm.Info) (cpus, mem string) {
	cpus, mem = "-", "-"
	if i.CPUs != 0 {
		cpus = strconv.Itoa(i.CPUs)
	}
	if i.Memory != 0 {
		mem = i.Memory.String()
	}
	return cpus, mem
}

// eventType colours what happened: coming up is green, a crash red, going away yellow.
func eventType(u ui.UI, t string) string {
	switch t {
	case "started", "adopted":
		return u.Green(t)
	case "crashed":
		return u.Red(t)
	case "stopped":
		return u.Yellow(t)
	}
	return t
}
