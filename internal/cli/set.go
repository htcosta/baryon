package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/htcosta/bunk/internal/instance"
)

func (a *app) setCmd() *cobra.Command {
	var (
		cpus      int
		memory    string
		diskSize  string
		maxCPUs   int
		maxMemory string
	)
	cmd := &cobra.Command{
		Use:   "set NAME [--cpus N] [--memory SIZE] [--disk SIZE]",
		Short: "Change the resources of an instance, live where that is possible",
		Long: "Change the CPUs, memory or disk of an instance. On a running VM (the default q35 machine, not a microVM) more\n" +
			"memory and a bigger disk take effect at once: the guest's kernel brings the new memory online by itself,\n" +
			"and a bigger disk is seen as a bigger device (growing the partition and file system on it\n" +
			"is the guest's job, e.g. growpart and resize2fs). A running container's CPU and memory limits change live too.\n" +
			"CPUs, fewer of them or less memory, and anything for a microVM, apply at the next start; a disk can never\n" +
			"shrink. Memory is added in blocks of 128 MiB. How far a VM can grow without a restart is --max-memory (default\n" +
			"four times the memory); --max-cpus lets a guest whose kernel takes hot-added CPUs have them live (Debian 13's\n" +
			"does not). Both apply at the next start.\n" +
			"The same changes can be made declaratively with bunk apply.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			f := cmd.Flags()
			if !f.Changed("cpus") && !f.Changed("memory") && !f.Changed("disk") && !f.Changed("max-cpus") && !f.Changed("max-memory") {
				return errors.New("nothing to change: give --cpus, --memory, --disk, --max-cpus or --max-memory")
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			info, err := c.Get(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			spec := info.Spec
			if f.Changed("cpus") {
				spec.CPUs = cpus
			}
			for flag, dst := range map[string]*instance.Size{"memory": &spec.Memory, "disk": &spec.Disk, "max-memory": &spec.MaxMemory} {
				if !f.Changed(flag) {
					continue
				}
				v := map[string]string{"memory": memory, "disk": diskSize, "max-memory": maxMemory}[flag]
				if *dst, err = instance.ParseSize(v); err != nil {
					return fmt.Errorf("--%s: %w", flag, err)
				}
			}
			if f.Changed("max-cpus") {
				spec.MaxCPUs = maxCPUs
			}
			res, err := c.Update(cmd.Context(), spec, false)
			if err != nil {
				return err
			}
			if len(res.Changed) == 0 {
				fmt.Fprintf(a.Stdout, "%s: unchanged\n", args[0])
				return nil
			}
			msg := "changed " + strings.Join(res.Changed, ", ")
			if len(res.Applied) > 0 {
				msg += "; in effect now: " + strings.Join(res.Applied, ", ")
			}
			if res.RestartRequired {
				msg += "; the rest applies at the next start"
			}
			fmt.Fprintf(a.Stdout, "%s: %s\n", args[0], msg)
			return nil
		},
	}
	f := cmd.Flags()
	f.IntVar(&cpus, "cpus", 0, "number of CPUs")
	f.StringVar(&memory, "memory", "", "memory, e.g. 4GiB")
	f.StringVar(&diskSize, "disk", "", "disk size, e.g. 50GiB (bigger only)")
	f.IntVar(&maxCPUs, "max-cpus", 0, "how many CPUs the VM can be given without a restart (at the next start)")
	f.StringVar(&maxMemory, "max-memory", "", "how much memory the VM can be given without a restart (at the next start)")
	return cmd
}
