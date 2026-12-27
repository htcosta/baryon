package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/htcosta/baryon/internal/client"
	"github.com/htcosta/baryon/internal/vm"
)

// topRow is one instance's use over the time between two readings.
type topRow struct {
	Name     string   `json:"name"`
	Kind     string   `json:"kind"`
	State    vm.State `json:"state"`
	CPUs     int      `json:"cpus,omitempty"`
	CPU      float64  `json:"cpu_percent"` // of one CPU: 100 is a full core, 200 two
	MemBytes uint64   `json:"mem_bytes"`
	MemLimit uint64   `json:"mem_limit"`
	DiskRead float64  `json:"disk_read_bps"`
	DiskWrt  float64  `json:"disk_write_bps"`
	NetRx    float64  `json:"net_rx_bps"`
	NetTx    float64  `json:"net_tx_bps"`
	NetKnown bool     `json:"net_known"`
	IP       string   `json:"ip,omitempty"`
}

// topRows turns two readings into rates. An instance that was not running at either reading, or whose counters went
// backwards (it restarted in between), shows no rates rather than a nonsense one.
func topRows(prev, cur []vm.Stat) []topRow {
	before := make(map[string]vm.Stat, len(prev))
	for _, p := range prev {
		before[p.Name] = p
	}
	rows := make([]topRow, 0, len(cur))
	for _, c := range cur {
		r := topRow{Name: c.Name, Kind: c.Kind, State: c.State, CPUs: c.CPUs, MemBytes: c.MemBytes, MemLimit: c.MemLimit, NetKnown: c.NetKnown, IP: c.IP}
		p, ok := before[c.Name]
		dt := c.At.Sub(p.At).Seconds()
		if ok && dt > 0 && p.State == vm.StateRunning && c.State == vm.StateRunning && c.CPUNanos >= p.CPUNanos {
			r.CPU = float64(c.CPUNanos-p.CPUNanos) / 1e9 / dt * 100
			rate := func(now, was uint64) float64 {
				if now < was {
					return 0
				}
				return float64(now-was) / dt
			}
			r.DiskRead, r.DiskWrt = rate(c.DiskRead, p.DiskRead), rate(c.DiskWrite, p.DiskWrite)
			r.NetRx, r.NetTx = rate(c.NetRx, p.NetRx), rate(c.NetTx, p.NetTx)
		}
		rows = append(rows, r)
	}
	return rows
}

func sortRows(rows []topRow, by string) {
	sort.SliceStable(rows, func(i, j int) bool {
		switch by {
		case "cpu":
			if rows[i].CPU != rows[j].CPU {
				return rows[i].CPU > rows[j].CPU
			}
		case "mem":
			if rows[i].MemBytes != rows[j].MemBytes {
				return rows[i].MemBytes > rows[j].MemBytes
			}
		}
		return rows[i].Name < rows[j].Name
	})
}

func rateStr(b float64) string {
	if b < 1 {
		return "0"
	}
	return humanSize(int64(b)) + "/s"
}

func renderTop(w interface{ Write([]byte) (int, error) }, rows []topRow) error {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tKIND\tSTATE\tCPU\tMEMORY\tDISK R/W\tNET RX/TX\tIP")
	var running int
	var cpu float64
	var mem uint64
	for _, r := range rows {
		cpuS, memS, disk, net := "-", "-", "-", "-"
		if r.State == vm.StateRunning {
			running++
			cpu += r.CPU
			mem += r.MemBytes
			cpuS = fmt.Sprintf("%.1f%%", r.CPU)
			memS = humanSize(int64(r.MemBytes))
			if r.MemLimit > 0 {
				memS += " / " + humanSize(int64(r.MemLimit))
			}
			disk = rateStr(r.DiskRead) + " / " + rateStr(r.DiskWrt)
			if r.NetKnown {
				net = rateStr(r.NetRx) + " / " + rateStr(r.NetTx)
			}
		}
		ip := r.IP
		if ip == "" {
			ip = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Name, r.Kind, r.State, cpuS, memS, disk, net, ip)
	}
	fmt.Fprintf(tw, "\t\t\t\t\t\t\t\n%d of %d running\t\t\t%.1f%%\t%s\t\t\t\n", running, len(rows), cpu, humanSize(int64(mem)))
	return tw.Flush()
}

func (a *app) topCmd() *cobra.Command {
	var (
		interval time.Duration
		once     bool
		asJSON   bool
		sortBy   string
	)
	cmd := &cobra.Command{
		Use:   "top",
		Short: "Show what the instances use, like top or kubectl top",
		Long: "Show CPU, memory, disk and network use of every VM, microVM and container, refreshed every --interval until\n" +
			"you press Ctrl-C. CPU is percent of one core (200% is two busy cores). A VM's memory is what QEMU holds on\n" +
			"the host, not what the guest thinks it uses; disk and network are what the guest read, wrote, received and sent.\n" +
			"Network is unknown for VMs on the 'user' network. With --once (or when output is not a terminal) it takes two\n" +
			"readings --interval apart, prints one table and exits; --json prints that as data.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if sortBy != "cpu" && sortBy != "mem" && sortBy != "name" {
				return fmt.Errorf("--sort must be cpu, mem or name, got %q", sortBy)
			}
			if interval < 200*time.Millisecond {
				return fmt.Errorf("--interval must be at least 200ms, got %s", interval)
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			live := !once && !asJSON && isTerminal(a.Stdout)
			return a.runTop(cmd.Context(), c, interval, live, asJSON, sortBy)
		},
	}
	f := cmd.Flags()
	f.DurationVar(&interval, "interval", 2*time.Second, "time between readings")
	f.BoolVar(&once, "once", false, "print one table and exit")
	f.BoolVar(&asJSON, "json", false, "print one reading as JSON and exit")
	f.StringVar(&sortBy, "sort", "cpu", "order by cpu, mem or name")
	return cmd
}

func (a *app) runTop(ctx context.Context, c *client.Client, interval time.Duration, live, asJSON bool, sortBy string) error {
	prev, err := c.Stats(ctx)
	if err != nil {
		return err
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
		cur, err := c.Stats(ctx)
		if err != nil {
			return err
		}
		rows := topRows(prev, cur)
		sortRows(rows, sortBy)
		prev = cur
		if asJSON {
			enc := json.NewEncoder(a.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(rows)
		}
		if live {
			fmt.Fprint(a.Stdout, "\x1b[H\x1b[2J") // home, clear
			fmt.Fprintf(a.Stdout, "bn top - every %s - Ctrl-C to quit\n\n", interval)
		}
		if err := renderTop(a.Stdout, rows); err != nil {
			return err
		}
		if !live {
			return nil
		}
	}
}
