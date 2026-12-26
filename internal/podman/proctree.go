package podman

import (
	"os"
	"strconv"
	"strings"
)

// descendants returns pid followed by every process below it, found by reading the parent pid of every
// process under procDir. A process that exits while this reads is simply missing.
func descendants(procDir string, pid int) []int {
	children := map[int][]int{}
	ents, err := os.ReadDir(procDir)
	if err != nil {
		return []int{pid}
	}
	for _, e := range ents {
		p, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile(procDir + "/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		// "pid (comm) S ppid ...": comm may hold spaces and parentheses, so parse after the last ')'.
		s := string(b)
		i := strings.LastIndexByte(s, ')')
		if i < 0 {
			continue
		}
		f := strings.Fields(s[i+1:])
		if len(f) < 2 {
			continue
		}
		if pp, err := strconv.Atoi(f[1]); err == nil {
			children[pp] = append(children[pp], p)
		}
	}
	out := []int{pid}
	for i := 0; i < len(out); i++ {
		out = append(out, children[out[i]]...)
	}
	return out
}
