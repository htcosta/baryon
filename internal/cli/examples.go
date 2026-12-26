package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

// recipes are what `bunk examples` prints: a title and the commands under it, with # comments.
var recipes = []struct {
	title string
	lines []string
}{
	{"A VM from a cloud image", []string{
		"bunk image pull debian-13",
		"bunk launch web1 --image debian-13 --cpus 2 --memory 2GiB --ssh-key ~/.ssh/id_ed25519.pub",
		"bunk ssh web1                       # the address and the user are looked up for you",
		"bunk wait --ssh web1                # in scripts: block until it answers",
	}},
	{"Run commands in a guest without ssh", []string{
		"bunk launch web2 --image debian-13 --agent --ssh-key ~/.ssh/id_ed25519.pub   # needs: sudo modprobe vhost_vsock",
		"bunk exec --wait 5m web2 uname -a   # the first boot installs the agent",
		"bunk exec web2                      # a login shell; exit with 'exit'",
	}},
	{"Copy and paste between the host and a desktop guest", []string{
		"bunk clipboard send web2            # your clipboard's text is now on the guest's",
		"bunk clipboard get web2             # and the other way round (--stdout to look first)",
	}},
	{"A container", []string{
		"bunk launch db1 --container --image docker.io/library/postgres:17 -e POSTGRES_PASSWORD=x -p 5432:5432",
		"bunk logs -f db1",
		"bunk exec db1 psql -U postgres",
	}},
	{"Install an operating system from an ISO", []string{
		"bunk launch win1 --iso ~/win11.iso --disk 80GiB --cpus 4 --memory 8GiB --secure-boot --tpm",
		"bunk console win1 --web             # a URL for noVNC in a browser",
		"bunk iso attach win1 ~/virtio-win.iso",
	}},
	{"Change a running VM", []string{
		"bunk set web1 --memory 4GiB --disk 40GiB   # live; growing the filesystem is the guest's job",
		"bunk disk add web1 data --size 20GiB",
		"bunk nic add web1 --network lab",
	}},
	{"Snapshots", []string{
		"bunk snapshot create web1 before-upgrade   # a running VM keeps its memory too",
		"bunk snapshot restore web1 before-upgrade",
	}},
	{"Declare what should exist", []string{
		"bunk export web1 web2 > vms.yaml",
		"bunk apply -f vms.yaml --dry-run",
		"bunk apply -f vms.yaml",
	}},
	{"See what is going on", []string{
		"bunk status                         # daemon, instances, networks, what is wrong with the host",
		"bunk top                            # live CPU, memory, disk and network",
		"bunk logs web1                      # the VM's console log",
		"bunk doctor                         # what this host lacks, and the command that fixes it",
	}},
}

func (a *app) examplesCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "examples",
		Short: "Copy-and-paste recipes for common jobs",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			u := a.ui(a.Stdout)
			var b strings.Builder
			for n, r := range recipes {
				if n > 0 {
					b.WriteString("\n")
				}
				fmt.Fprintf(&b, "%s\n", u.Bold(r.title))
				for _, l := range r.lines {
					cmdText, comment, found := strings.Cut(l, "#")
					cmdText = strings.TrimRight(cmdText, " ")
					if found {
						fmt.Fprintf(&b, "  %s  %s\n", u.Cyan(cmdText), u.Dim("#"+comment))
					} else {
						fmt.Fprintf(&b, "  %s\n", u.Cyan(cmdText))
					}
				}
			}
			fmt.Fprint(a.Stdout, b.String())
		},
	}
}
