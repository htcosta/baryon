package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/spf13/cobra"

	"github.com/htcosta/bunk/internal/client"
	"github.com/htcosta/bunk/internal/instance"
	"github.com/htcosta/bunk/internal/manifest"
)

func (a *app) applyCmd() *cobra.Command {
	var files []string
	var dryRun, noStart, prune bool
	cmd := &cobra.Command{
		Use:   "apply -f FILE|DIR|-",
		Short: "Make instances match what the manifests declare",
		Long: "Create the instances that do not exist and update the ones that do, so they match the manifests.\n" +
			"Running it again with the same files changes nothing.\n\n" +
			"A manifest is YAML with one instance per document (separate them with ---); the fields are the\n" +
			"ones `bunk export` prints, plus an optional `state: running|stopped`:\n\n" +
			"  name: web1\n  image: debian-13\n  cpus: 2\n  memory: 2GiB\n  network: default\n  state: running\n" +
			"  cloud_init:\n    ssh_keys: [ssh-ed25519 AAAA... me@laptop]\n\n" +
			"New instances are started unless the state says stopped (or --no-start). Existing ones keep their\n" +
			"state unless the manifest sets one. Changes to cpus, memory, kernel, initrd, cmdline and cloud_init\n" +
			"of a running instance apply at its next start; network changes need it stopped. What an instance\n" +
			"was created from (kind, image, iso, and clone or disk when you set them) cannot change: delete and\n" +
			"recreate it. -f can be given several times; a directory means its *.yaml and *.yml files.\n\n" +
			"With --prune, instances that an earlier apply created (they are marked managed) and that no manifest\n" +
			"mentions any more are stopped and deleted, disk included. The manifests you give are taken as the\n" +
			"whole set, so pass every file; instances made with launch are never pruned, and nothing is pruned\n" +
			"if any instance failed to apply.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(files) == 0 {
				return errors.New("no manifest given (use -f FILE, -f DIR or -f - for stdin)")
			}
			rs, err := manifest.Load(files, a.Stdin)
			if err != nil {
				return err // applying only the good part of what the user wrote would surprise them
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			if prune && len(rs) == 0 {
				return errors.New("--prune with no instances in the manifests would delete everything that apply made: refusing")
			}
			failed := 0
			for _, r := range rs {
				r.Spec.Managed = true // a new instance is made by apply; one that exists keeps what it has
				msg, err := a.applyOne(cmd.Context(), c, r, dryRun, noStart)
				if err != nil {
					failed++
					fmt.Fprintf(a.Stderr, "%s: %v\n", r.Spec.Name, err)
					continue
				}
				fmt.Fprintf(a.Stdout, "%s: %s\n", r.Spec.Name, msg)
			}
			if failed > 0 {
				if prune {
					fmt.Fprintln(a.Stderr, "not pruning: some instances failed")
				}
				return fmt.Errorf("%d of %d instances failed", failed, len(rs))
			}
			if prune {
				return a.pruneUnlisted(cmd.Context(), c, rs, dryRun)
			}
			return nil
		},
	}
	cmd.Flags().StringArrayVarP(&files, "filename", "f", nil, "manifest file, directory, or - for stdin (repeatable)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "show what would change without changing anything")
	cmd.Flags().BoolVar(&prune, "prune", false, "delete instances an earlier apply created that no manifest mentions")
	cmd.Flags().BoolVar(&noStart, "no-start", false, "do not start instances this run creates")
	return cmd
}

// pruneUnlisted deletes the instances apply made that the manifests no longer declare.
func (a *app) pruneUnlisted(ctx context.Context, c *client.Client, rs []manifest.Resource, dryRun bool) error {
	declared := make(map[string]bool, len(rs))
	for _, r := range rs {
		declared[r.Spec.Name] = true
	}
	all, err := c.List(ctx)
	if err != nil {
		return err
	}
	failed := 0
	for _, i := range all {
		if !i.Managed || declared[i.Name] {
			continue
		}
		if dryRun {
			fmt.Fprintf(a.Stdout, "%s: would delete (no longer in the manifests)\n", i.Name)
			continue
		}
		if i.State == "running" {
			if _, err := c.Stop(ctx, i.Name, false); err != nil {
				failed++
				fmt.Fprintf(a.Stderr, "%s: %v\n", i.Name, err)
				continue
			}
		}
		if err := c.Delete(ctx, i.Name); err != nil {
			failed++
			fmt.Fprintf(a.Stderr, "%s: %v\n", i.Name, err)
			continue
		}
		fmt.Fprintf(a.Stdout, "%s: deleted (no longer in the manifests)\n", i.Name)
	}
	if failed > 0 {
		return fmt.Errorf("%d instances could not be pruned", failed)
	}
	return nil
}

// applyOne brings one instance to the declared state and describes what it did.
func (a *app) applyOne(ctx context.Context, c *client.Client, r manifest.Resource, dryRun, noStart bool) (string, error) {
	name := r.Spec.Name
	would := func(verb string) string {
		if dryRun {
			return "would " + verb
		}
		return verb
	}
	var parts []string

	actual, err := c.Get(ctx, name)
	var ce *client.Error
	switch {
	case errors.As(err, &ce) && ce.Status == http.StatusNotFound:
		parts = append(parts, would("create"))
		if !dryRun {
			if _, err := c.Create(ctx, r.Spec); err != nil {
				return "", err
			}
		}
		if r.State != manifest.StateStopped && !noStart {
			if !dryRun {
				if _, err := c.Start(ctx, name); err != nil {
					return "", fmt.Errorf("created, but did not start (bunk start %s to retry): %w", name, err)
				}
			}
			parts = append(parts, would("start"))
		}
		return strings.Join(parts, ", "), nil
	case err != nil:
		return "", err
	}

	res, err := c.Update(ctx, r.Spec, dryRun)
	if err != nil {
		return "", err
	}
	state := actual.State
	if len(res.Changed) > 0 {
		s := would("update") + " " + strings.Join(res.Changed, ", ")
		if res.RestartRequired {
			s += " (restart to apply)"
		}
		parts = append(parts, s)
	}
	switch {
	case r.State == manifest.StateRunning && state != "running":
		if !dryRun {
			if _, err := c.Start(ctx, name); err != nil {
				return "", err
			}
		}
		parts = append(parts, would("start"))
	case r.State == manifest.StateStopped && state == "running":
		if !dryRun {
			if _, err := c.Stop(ctx, name, false); err != nil {
				return "", err
			}
		}
		parts = append(parts, would("stop"))
	}
	if len(parts) == 0 {
		return "unchanged", nil
	}
	return strings.Join(parts, ", "), nil
}

func (a *app) exportCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "export NAME...",
		Short: "Print instances as a manifest that bunk apply accepts",
		Long:  "Print the definition of instances as manifest documents, e.g. to keep them in version control:\n  bunk export web1 web2 > vms.yaml",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			var specs []instance.Spec
			for _, n := range args {
				info, err := c.Get(cmd.Context(), n)
				if err != nil {
					return fmt.Errorf("%s: %w", n, err)
				}
				specs = append(specs, info.Spec)
			}
			out, err := manifest.Marshal(specs)
			if err != nil {
				return err
			}
			_, err = a.Stdout.Write(out)
			return err
		},
	}
}
