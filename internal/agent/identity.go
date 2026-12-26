package agent

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	passwdFile = "/etc/passwd"
	groupFile  = "/etc/group"
)

// identity is who a command runs as.
type identity struct {
	uid, gid uint32
	groups   []uint32 // supplementary groups, including gid
	name     string
	home     string
	shell    string
}

// idBits is how many bits a user or group id may have: 31, so that it is never negative as an int (which is how chown takes it, and on
// a 32-bit system an int has 31 bits besides its sign). The id 4294967295 means "no id" and none above 2147483647 is a real one; an
// entry that has one is skipped, as a damaged one is, and an id given on the command line is not a number.
const idBits = 31

type passwdEntry struct {
	name       string
	uid, gid   uint32
	home       string
	shell      string
	validShell bool
}

// readPasswd returns the entries of a passwd file. A line that is not in the format is skipped.
func readPasswd(path string) []passwdEntry {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []passwdEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		p := strings.Split(sc.Text(), ":")
		if len(p) < 7 || strings.HasPrefix(p[0], "#") {
			continue
		}
		uid, err1 := strconv.ParseUint(p[2], 10, idBits)
		gid, err2 := strconv.ParseUint(p[3], 10, idBits)
		if err1 != nil || err2 != nil {
			continue
		}
		e := passwdEntry{name: p[0], uid: uint32(uid), gid: uint32(gid), home: p[5], shell: p[6]}
		if filepath.IsAbs(e.shell) {
			if st, err := os.Stat(e.shell); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
				e.validShell = true
			}
		}
		out = append(out, e)
	}
	return out
}

type groupEntry struct {
	name    string
	gid     uint32
	members []string
}

func readGroups(path string) []groupEntry {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []groupEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		p := strings.Split(sc.Text(), ":")
		if len(p) < 4 || strings.HasPrefix(p[0], "#") {
			continue
		}
		gid, err := strconv.ParseUint(p[2], 10, idBits)
		if err != nil {
			continue
		}
		g := groupEntry{name: p[0], gid: uint32(gid)}
		if p[3] != "" {
			g.members = strings.Split(p[3], ",")
		}
		out = append(out, g)
	}
	return out
}

func numeric(s string) (uint32, bool) {
	n, err := strconv.ParseUint(s, 10, idBits)
	return uint32(n), err == nil
}

// resolveUser turns USER[:GROUP] into an identity using the guest's passwd and group files. Without
// an explicit group the user's primary group and the groups that list the user as a member apply; with
// one, only that group does (the same as docker).
func resolveUser(spec, passwd, group string) (*identity, error) {
	userPart, groupPart, hasGroup := strings.Cut(spec, ":")
	entries := readPasswd(passwd)
	var ent *passwdEntry
	for i := range entries {
		e := &entries[i]
		if uid, isNum := numeric(userPart); (isNum && e.uid == uid) || (!isNum && e.name == userPart) {
			ent = e
			break
		}
	}
	id := &identity{home: "/", shell: "/bin/sh", name: userPart}
	switch {
	case ent != nil:
		id.uid, id.gid, id.name, id.home = ent.uid, ent.gid, ent.name, ent.home
		if ent.validShell {
			id.shell = ent.shell
		}
	case func() bool { _, ok := numeric(userPart); return ok }():
		id.uid, _ = numeric(userPart)
		if !hasGroup {
			return nil, fmt.Errorf("uid %s has no entry in %s: give its group too (%s:GID)", userPart, passwd, userPart)
		}
	default:
		return nil, fmt.Errorf("unknown user %q", userPart)
	}

	groups := readGroups(group)
	if hasGroup {
		if gid, ok := numeric(groupPart); ok {
			id.gid = gid
		} else {
			found := false
			for _, g := range groups {
				if g.name == groupPart {
					id.gid, found = g.gid, true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("unknown group %q", groupPart)
			}
		}
		id.groups = []uint32{id.gid}
		return id, nil
	}
	id.groups = []uint32{id.gid}
	for _, g := range groups {
		for _, m := range g.members {
			if m == id.name && g.gid != id.gid {
				id.groups = append(id.groups, g.gid)
				break
			}
		}
	}
	return id, nil
}
