package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"github.com/htcosta/baryon/internal/image"
	"github.com/htcosta/baryon/internal/instance"
	"github.com/htcosta/baryon/internal/ui"
)

// These commands work on the image store directly, not through the daemon, so the user
// needs write access to the storage directory.
func (a *app) imageCmd() *cobra.Command {
	c := &cobra.Command{Use: "image", Short: "Manage golden images"}
	c.AddCommand(a.imageListCmd(), a.imagePullCmd(), a.imageRemoveCmd(), a.imagePruneCmd())
	return c
}

func (a *app) imageListCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List images in the local store",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			metas, err := (&image.Store{Root: cfg.Storage.Path}).List()
			if err != nil {
				return err
			}
			if metas == nil {
				metas = []image.Meta{}
			}
			switch output {
			case "table":
				u := a.ui(a.Stdout)
				var rows [][]string
				for _, m := range metas {
					kernel := "-" // what a microVM would boot
					if m.Boot != nil {
						kernel = m.Boot.Version
					}
					rows = append(rows, []string{u.Cyan(m.Name), m.Tag, humanSize(m.Size), kernel, m.FetchedAt.Format(time.DateTime)})
				}
				return u.Table(a.Stdout, []string{"NAME", "TAG", "SIZE", "KERNEL", "FETCHED"}, rows)
			case "json":
				enc := json.NewEncoder(a.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(metas)
			case "yaml":
				out, err := yaml.Marshal(metas)
				if err != nil {
					return err
				}
				_, err = a.Stdout.Write(out)
				return err
			}
			return fmt.Errorf("unknown output format %q (use table, json or yaml)", output)
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "table", "output format: table, json or yaml")
	return cmd
}

func (a *app) imagePullCmd() *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:   "pull [name...]",
		Short: "Download and verify images from the configured sources",
		Long: "Download the named images (or every configured source with --all), verify them against the\n" +
			"published checksum and store them. Images that are already up to date are skipped.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if all == (len(args) > 0) {
				return errors.New("give image names to pull, or --all")
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			names := args
			if all {
				for _, s := range cfg.Images.Sources {
					names = append(names, s.Name)
				}
			}
			store := &image.Store{Root: cfg.Storage.Path}
			var errs []error
			for _, name := range slices.Compact(slices.Clone(names)) {
				src, ok := cfg.Source(name)
				if !ok {
					errs = append(errs, fmt.Errorf("no image source %q in the configuration", name))
					continue
				}
				us, uo := a.ui(a.Stderr), a.ui(a.Stdout)
				progress, logf := a.progress(name), a.logf
				var bar *ui.Bar
				if us.Rich { // a bar that the log lines make room for, instead of a line per ten percent
					bar = us.NewBar(a.Stderr, name)
					progress = bar.Update
					logf = func(format string, args ...any) {
						bar.Clear()
						fmt.Fprintf(a.Stderr, "%s\n", us.Dim(fmt.Sprintf(format, args...)))
					}
					fmt.Fprintf(a.Stderr, "%s\n", us.Dim(name+": checking upstream"))
				} else {
					fmt.Fprintf(a.Stderr, "%s: checking upstream\n", name)
				}
				m, err := store.Pull(cmd.Context(), src, image.PullOptions{HTTP: a.HTTP, Progress: progress, Logf: logf, QemuImg: cfg.QEMU.Img})
				if bar != nil {
					bar.Clear()
				}
				if err != nil {
					errs = append(errs, err)
					continue
				}
				if uo.Rich {
					fmt.Fprintln(a.Stdout, uo.Result(ui.Good, m.Name, m.Tag+"  "+humanSize(m.Size)))
				} else {
					fmt.Fprintf(a.Stdout, "%s %s %s\n", m.Name, m.Tag, humanSize(m.Size))
				}
			}
			return errors.Join(errs...)
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "pull every configured image source")
	return cmd
}

func (a *app) logf(format string, args ...any) { fmt.Fprintf(a.Stderr, format+"\n", args...) }

// progress reports a download roughly every 10 percent, or every 64 MiB when the size is unknown.
func (a *app) progress(name string) func(done, total int64) {
	var next int64
	return func(done, total int64) {
		step := int64(64 << 20)
		if total > 0 {
			step = max(total/10, 1)
		}
		if done >= next {
			next = done + step
			if total > 0 {
				fmt.Fprintf(a.Stderr, "%s: %d%% (%s of %s)\n", name, done*100/total, humanSize(done), humanSize(total))
			} else {
				fmt.Fprintf(a.Stderr, "%s: %s\n", name, humanSize(done))
			}
		}
	}
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// linkedUse returns what depends on stored images: the linked clones of instances (their disks are overlays on
// the golden image), found by reading the instance records from the storage directory.
func linkedUse(root string) (image.InUse, error) {
	all, err := (&instance.Store{Root: root}).List()
	if err != nil {
		return nil, fmt.Errorf("read the instances (an image cannot be removed blind): %w", err)
	}
	used := map[image.Ref]bool{}
	for _, i := range all {
		if i.Image != "" && i.Clone == instance.CloneLinked {
			used[image.Ref{Name: i.Image, Tag: i.ImageTag}] = true
		}
	}
	return func(r image.Ref) bool { return used[r] }, nil
}

func (a *app) imageRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "rm NAME[@TAG]...",
		Aliases: []string{"remove"},
		Short:   "Delete images from the local store",
		Long: "Delete a version of an image (NAME@TAG, a unique prefix of the tag is enough) or, with just NAME, every\n" +
			"version of it. A version that a linked clone is based on is kept: its instance would not boot without it.\n" +
			"Full clones are independent copies and do not count. Run bn image list to see names and tags.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			inUse, err := linkedUse(cfg.Storage.Path)
			if err != nil {
				return err
			}
			store := &image.Store{Root: cfg.Storage.Path}
			var errs []error
			for _, arg := range args {
				ref, err := image.ParseRef(arg)
				if err != nil {
					errs = append(errs, err)
					continue
				}
				removed, kept, err := store.Remove(ref, inUse)
				for _, r := range removed {
					fmt.Fprintf(a.Stdout, "removed %s\n", r)
				}
				for _, r := range kept {
					fmt.Fprintf(a.Stdout, "kept %s (a linked clone is based on it)\n", r)
				}
				if err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", arg, err))
				}
			}
			return errors.Join(errs...)
		},
	}
}

func (a *app) imagePruneCmd() *cobra.Command {
	var keep int
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "prune",
		Short: "Delete old image versions and abandoned downloads",
		Long: "Every bn image pull that finds a newer upstream image adds a version and keeps the old one. prune removes\n" +
			"all but the newest --keep versions of each image (default 1), except versions a linked clone is based on,\n" +
			"and the partial downloads nobody is writing to.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			inUse, err := linkedUse(cfg.Storage.Path)
			if err != nil {
				return err
			}
			res, err := (&image.Store{Root: cfg.Storage.Path}).Prune(keep, inUse, dryRun)
			if res != nil {
				verb := "removed"
				if dryRun {
					verb = "would remove"
				}
				for _, r := range res.Removed {
					fmt.Fprintf(a.Stdout, "%s %s\n", verb, r)
				}
				for _, p := range res.Partials {
					fmt.Fprintf(a.Stdout, "%s partial download %s\n", verb, filepath.Base(p))
				}
				for _, r := range res.Kept {
					fmt.Fprintf(a.Stdout, "kept %s (a linked clone is based on it)\n", r)
				}
				fmt.Fprintf(a.Stdout, "%s %s\n", map[bool]string{false: "freed", true: "would free"}[dryRun], humanSize(res.Freed))
			}
			return err
		},
	}
	cmd.Flags().IntVar(&keep, "keep", 1, "versions of each image to keep")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "show what would be removed without removing it")
	return cmd
}
