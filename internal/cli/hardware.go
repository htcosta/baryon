package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/htcosta/baryon/internal/client"
	"github.com/htcosta/baryon/internal/instance"
)

// change reads an instance's spec, lets edit change it, sends it back as an update and says what happened.
func (a *app) change(ctx context.Context, name string, edit func(*instance.Spec) error) error {
	c, err := a.client()
	if err != nil {
		return err
	}
	info, err := c.Get(ctx, name)
	if err != nil {
		return err
	}
	spec := info.Spec
	spec.Disks, spec.NICs = slices.Clone(spec.Disks), slices.Clone(spec.NICs)
	if err := edit(&spec); err != nil {
		return err
	}
	return a.sendUpdate(ctx, c, name, spec)
}

func (a *app) sendUpdate(ctx context.Context, c *client.Client, name string, spec instance.Spec) error {
	res, err := c.Update(ctx, spec, false)
	if err != nil {
		return err
	}
	if len(res.Changed) == 0 {
		fmt.Fprintf(a.Stdout, "%s: unchanged\n", name)
		return nil
	}
	msg := "changed " + strings.Join(res.Changed, ", ")
	if len(res.Applied) > 0 {
		msg += "; in effect now: " + strings.Join(res.Applied, ", ")
	}
	if res.RestartRequired {
		msg += "; the rest applies at the next start"
	}
	fmt.Fprintf(a.Stdout, "%s: %s\n", name, msg)
	return nil
}

func (a *app) diskCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "disk",
		Short: "Add, remove and list the extra disks of a VM",
		Long: "Extra disks are virtio disks besides the system disk. On a running VM (the default q35 machine) they are added\n" +
			"and removed live; the guest sees a new disk with the serial you named, as /dev/disk/by-id/virtio-NAME. Removing\n" +
			"one asks the guest to let go of it, so unmount it first; its data stays in the file (and comes back when you add\n" +
			"a disk of that name again). A microVM, or a VM that is not running, gets the change at its next start.",
	}
	var size, path, format string
	var readOnly bool
	add := &cobra.Command{
		Use:   "add NAME DISK (--size SIZE | --path FILE [--format raw|qcow2]) [--read-only]",
		Short: "Add a disk: a new empty one of a size, or an existing image or device",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			d := instance.Disk{Name: args[1], Path: path, Format: format, ReadOnly: readOnly}
			if cmd.Flags().Changed("size") {
				var err error
				if d.Size, err = instance.ParseSize(size); err != nil {
					return fmt.Errorf("--size: %w", err)
				}
			}
			return a.change(cmd.Context(), args[0], func(s *instance.Spec) error {
				if _, had := s.DiskByName(d.Name); had {
					return fmt.Errorf("%s already has a disk called %q (to make it bigger: bn disk grow)", args[0], d.Name)
				}
				s.Disks = append(s.Disks, d)
				return nil
			})
		},
	}
	add.Flags().StringVar(&size, "size", "", "make a new empty disk of this size, e.g. 50GiB")
	add.Flags().StringVar(&path, "path", "", "attach this existing image or block device instead (never deleted by baryon)")
	add.Flags().StringVar(&format, "format", "", "format of the --path file: raw (the default) or qcow2; a qcow2 image must not have a backing file")
	add.Flags().BoolVar(&readOnly, "read-only", false, "present the disk read-only (with --path)")

	grow := &cobra.Command{
		Use:   "grow NAME DISK SIZE",
		Short: "Make an extra disk bigger (the guest sees it at once on a running VM)",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			n, err := instance.ParseSize(args[2])
			if err != nil {
				return err
			}
			return a.change(cmd.Context(), args[0], func(s *instance.Spec) error {
				for i := range s.Disks {
					if s.Disks[i].Name == args[1] {
						if s.Disks[i].Path != "" {
							return fmt.Errorf("%q is an existing image or device: resize it yourself (qemu-img resize)", args[1])
						}
						s.Disks[i].Size = n
						return nil
					}
				}
				return fmt.Errorf("%s has no extra disk called %q", args[0], args[1])
			})
		},
	}
	rm := &cobra.Command{
		Use:     "rm NAME DISK",
		Aliases: []string{"remove"},
		Short:   "Detach a disk (its data stays in the file)",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.change(cmd.Context(), args[0], func(s *instance.Spec) error {
				before := len(s.Disks)
				s.Disks = slices.DeleteFunc(s.Disks, func(d instance.Disk) bool { return d.Name == args[1] })
				if len(s.Disks) == before {
					return fmt.Errorf("%s has no extra disk called %q", args[0], args[1])
				}
				return nil
			})
		},
	}
	list := &cobra.Command{
		Use:   "list NAME",
		Short: "List the extra disks of an instance",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := a.client()
			if err != nil {
				return err
			}
			info, err := cl.Get(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			u := a.ui(a.Stdout)
			var rows [][]string
			for _, d := range info.Disks {
				src, size, mode := "baryon", d.Size.String(), "rw"
				if d.Path != "" {
					src, size = d.Path, "-"
				}
				if d.ReadOnly {
					mode = "ro"
				}
				rows = append(rows, []string{u.Cyan(d.Name), size, src, mode})
			}
			return u.Table(a.Stdout, []string{"DISK", "SIZE", "SOURCE", "MODE"}, rows)
		},
	}
	c.AddCommand(add, grow, rm, list)
	return c
}

func (a *app) nicCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "nic",
		Short: "Add and remove the extra network interfaces of a VM",
		Long: "An extra interface joins another network (one per network; \"user\" is QEMU's built-in networking). On a running\n" +
			"VM (the default q35 machine) it is added and removed live and the guest sees a new network card; removing one\n" +
			"asks the guest to let go of it and gives its address back. A microVM, or a VM that is not running, gets the\n" +
			"change at its next start. The guest has to configure the new interface itself (DHCP does it on most images).",
	}
	var network string
	add := &cobra.Command{
		Use:   "add NAME --network NET",
		Short: "Add an interface on a network",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if network == "" {
				return errors.New("--network is required")
			}
			return a.change(cmd.Context(), args[0], func(s *instance.Spec) error {
				if (s.Network == network && network != "user") || slices.ContainsFunc(s.NICs, func(n instance.NIC) bool { return n.Network == network }) {
					return fmt.Errorf("%s already has an interface on %q", args[0], network)
				}
				s.NICs = append(s.NICs, instance.NIC{Network: network})
				return nil
			})
		},
	}
	add.Flags().StringVar(&network, "network", "", "the network to join")
	rm := &cobra.Command{
		Use:     "rm NAME --network NET",
		Aliases: []string{"remove"},
		Short:   "Remove the extra interface on a network",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if network == "" {
				return errors.New("--network is required")
			}
			return a.change(cmd.Context(), args[0], func(s *instance.Spec) error {
				before := len(s.NICs)
				s.NICs = slices.DeleteFunc(s.NICs, func(n instance.NIC) bool { return n.Network == network })
				if len(s.NICs) == before {
					return fmt.Errorf("%s has no extra interface on %q (the one on its own network, %q, cannot be removed)", args[0], network, s.Network)
				}
				return nil
			})
		},
	}
	rm.Flags().StringVar(&network, "network", "", "the network of the interface to remove")
	list := &cobra.Command{
		Use:   "list NAME",
		Short: "List the interfaces of an instance",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := a.client()
			if err != nil {
				return err
			}
			info, err := cl.Get(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			u := a.ui(a.Stdout)
			rows := [][]string{{u.Cyan(info.Network), info.MAC, "yes"}}
			for _, n := range info.NICs {
				rows = append(rows, []string{u.Cyan(n.Network), n.MAC, "no"})
			}
			return u.Table(a.Stdout, []string{"NETWORK", "MAC", "PRIMARY"}, rows)
		},
	}
	c.AddCommand(add, rm, list)
	return c
}
