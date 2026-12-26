package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func (a *app) snapshotCmd() *cobra.Command {
	c := &cobra.Command{
		Use:     "snapshot",
		Aliases: []string{"snap"},
		Short:   "Take, list, restore and delete snapshots of a VM",
		Long: "A snapshot is a point an instance can go back to, kept inside its qcow2 disks. Taken while the VM runs, it\n" +
			"includes the guest's memory and device state, so restoring it resumes the guest exactly where it was (the guest\n" +
			"pauses for the time it takes to write the memory). Taken while it is stopped, it is the disks only, and restoring\n" +
			"it boots from them. Every disk, the extra ones too, is covered, so every disk must be qcow2: a raw image or device\n" +
			"attached with --path cannot be snapshotted. A snapshot with memory can only be restored on the same hardware\n" +
			"(the same disks); use --disk-only to go back to its disks only, which needs the VM stopped. Not for containers.",
	}
	var comment string
	create := &cobra.Command{
		Use:   "create NAME SNAPSHOT [--comment TEXT]",
		Short: "Take a snapshot",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := a.client()
			if err != nil {
				return err
			}
			s, err := cl.SnapshotCreate(cmd.Context(), args[0], args[1], comment)
			if err != nil {
				return err
			}
			kind := "disks"
			if s.Memory {
				kind = "disks and memory"
			}
			fmt.Fprintf(a.Stdout, "%s: snapshot %s taken (%s)\n", args[0], s.Name, kind)
			return nil
		},
	}
	create.Flags().StringVar(&comment, "comment", "", "a note to keep with the snapshot")
	var diskOnly bool
	restore := &cobra.Command{
		Use:   "restore NAME SNAPSHOT [--disk-only]",
		Short: "Go back to a snapshot",
		Long: "Go back to a snapshot. If it holds memory (it was taken while the VM ran) the guest resumes where it was: a running VM is\n" +
			"switched to it in place, a stopped one is started from it. With --disk-only only the disks go back, and the VM must be\n" +
			"stopped; it then boots from them.",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := a.client()
			if err != nil {
				return err
			}
			if err := cl.SnapshotRestore(cmd.Context(), args[0], args[1], diskOnly); err != nil {
				return err
			}
			fmt.Fprintf(a.Stdout, "%s: restored %s\n", args[0], args[1])
			return nil
		},
	}
	restore.Flags().BoolVar(&diskOnly, "disk-only", false, "restore only the disks (the VM must be stopped)")
	del := &cobra.Command{
		Use:     "delete NAME SNAPSHOT",
		Aliases: []string{"rm"},
		Short:   "Delete a snapshot",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := a.client()
			if err != nil {
				return err
			}
			if err := cl.SnapshotDelete(cmd.Context(), args[0], args[1]); err != nil {
				return err
			}
			fmt.Fprintf(a.Stdout, "%s: snapshot %s deleted\n", args[0], args[1])
			return nil
		},
	}
	list := &cobra.Command{
		Use:   "list NAME",
		Short: "List the snapshots of an instance",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := a.client()
			if err != nil {
				return err
			}
			snaps, err := cl.Snapshots(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			u := a.ui(a.Stdout)
			var rows [][]string
			for _, s := range snaps {
				mem := "no"
				if s.Memory {
					mem = "yes"
				}
				rows = append(rows, []string{u.Cyan(s.Name), s.Created.Local().Format(time.DateTime), mem, strings.Join(s.Disks, ","), s.Comment})
			}
			return u.Table(a.Stdout, []string{"SNAPSHOT", "TAKEN", "MEMORY", "DISKS", "COMMENT"}, rows)
		},
	}
	c.AddCommand(create, list, restore, del)
	return c
}
