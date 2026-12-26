package agent

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeIDFiles(t *testing.T) (passwd, group string) {
	t.Helper()
	dir := t.TempDir()
	passwd = filepath.Join(dir, "passwd")
	group = filepath.Join(dir, "group")
	os.WriteFile(passwd, []byte(strings.Join([]string{
		"root:x:0:0:root:/root:/bin/sh",
		"deploy:x:1000:1000:Deploy:/home/deploy:/bin/sh",
		"svc:x:1500:1500::/srv/svc:/usr/sbin/nologin-that-does-not-exist",
		"# a comment",
		"broken line",
	}, "\n")), 0o644)
	os.WriteFile(group, []byte(strings.Join([]string{
		"root:x:0:",
		"deploy:x:1000:",
		"docker:x:998:deploy,someone",
		"adm:x:4:svc",
		"wheel:x:10:deploy",
	}, "\n")), 0o644)
	return
}

func TestUserByNameAndByNumber(t *testing.T) {
	passwd, group := writeIDFiles(t)
	for _, spec := range []string{"deploy", "1000"} {
		id, err := resolveUser(spec, passwd, group)
		if err != nil {
			t.Fatalf("%s: %v", spec, err)
		}
		if id.uid != 1000 || id.gid != 1000 || id.name != "deploy" || id.home != "/home/deploy" || id.shell != "/bin/sh" {
			t.Errorf("%s: %+v", spec, id)
		}
		if want := []uint32{1000, 998, 10}; !slices.Equal(id.groups, want) {
			t.Errorf("%s: groups %v, want %v (primary, then the groups listing the user)", spec, id.groups, want)
		}
	}
}

func TestAnExplicitGroupReplacesTheUsersGroups(t *testing.T) {
	passwd, group := writeIDFiles(t)
	for spec, want := range map[string]uint32{"deploy:docker": 998, "deploy:4": 4, "1000:0": 0} {
		id, err := resolveUser(spec, passwd, group)
		if err != nil {
			t.Fatalf("%s: %v", spec, err)
		}
		if id.gid != want || !slices.Equal(id.groups, []uint32{want}) {
			t.Errorf("%s: gid %d groups %v, want only %d", spec, id.gid, id.groups, want)
		}
	}
}

func TestAShellThatDoesNotExistFallsBackToSh(t *testing.T) {
	passwd, group := writeIDFiles(t)
	id, err := resolveUser("svc", passwd, group)
	if err != nil || id.shell != "/bin/sh" || id.home != "/srv/svc" {
		t.Fatalf("%+v, %v", id, err)
	}
}

func TestUnknownUsersAndGroupsAreRefusedWithAReason(t *testing.T) {
	passwd, group := writeIDFiles(t)
	for spec, want := range map[string]string{
		"nobody-here":    "unknown user",
		"deploy:nogroup": "unknown group",
		"4242":           "no entry",
		"4242:50":        "", // a numeric user without an entry is fine when the group is given
	} {
		_, err := resolveUser(spec, passwd, group)
		switch {
		case want == "" && err != nil:
			t.Errorf("%s: %v", spec, err)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("%s: err = %v, want %q", spec, err, want)
		}
	}
}

func TestMissingFilesMeanUnknownUser(t *testing.T) {
	if _, err := resolveUser("deploy", "/nonexistent/passwd", "/nonexistent/group"); err == nil {
		t.Fatal("expected an error")
	}
}

func TestUserSyntaxIsCheckedBeforeAnythingIsLookedUp(t *testing.T) {
	for _, bad := range []string{":x", "a:", "a:b:c", "a b", "a\nb", strings.Repeat("a", 200)} {
		r := Request{Version: Version, User: bad}
		if err := r.Validate(); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for _, ok := range []string{"", "root", "1000", "1000:1000", "deploy:docker"} {
		r := Request{Version: Version, User: ok}
		if err := r.Validate(); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
}

// The agent runs as root in a guest, which a test does not; running as the test's own user still
// exercises the identity the command gets (environment, working directory, terminal ownership, the
// credential switch to the same ids).
func TestACommandRunsWithTheIdentityOfItsUser(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	home := t.TempDir()
	dir := t.TempDir()
	passwd, group := filepath.Join(dir, "passwd"), filepath.Join(dir, "group")
	os.WriteFile(passwd, []byte(fmt.Sprintf("tester:x:%s:%s::%s:/bin/sh\n", me.Uid, me.Gid, home)), 0o644)
	os.WriteFile(group, []byte(fmt.Sprintf("tgroup:x:%s:tester\n", me.Gid)), 0o644)
	dial := testServer(t, &Server{PasswdFile: passwd, GroupFile: group})

	r := run(t, dial, Request{User: "tester", Argv: []string{"sh", "-c", `echo "$USER|$LOGNAME|$HOME|$SHELL|$(id -u)|$(pwd)"`}}, IO{})
	if r.runErr != nil || r.exit.Code != 0 {
		t.Fatalf("%+v", r)
	}
	parts := strings.Split(strings.TrimSpace(r.out), "|")
	if len(parts) != 6 || parts[0] != "tester" || parts[1] != "tester" || parts[2] != home || parts[3] != "/bin/sh" || parts[4] != me.Uid || filepath.Base(parts[5]) != filepath.Base(home) {
		t.Fatalf("got %q", r.out)
	}

	// An unknown user is reported like a command that cannot be run, not as a protocol failure.
	r = run(t, dial, Request{User: "nobody-here", Argv: []string{"true"}}, IO{})
	if r.runErr != nil || r.exit.Code == 0 || !strings.Contains(r.err, "unknown user") {
		t.Fatalf("unknown user: %+v", r)
	}
}

// An id is a 31-bit number. One above that is not a real id (4294967295 means "none"), and converted to int it could turn negative,
// which chown reads as "leave it as it is".
func TestIdsAreLimitedToThirtyOneBits(t *testing.T) {
	dir := t.TempDir()
	passwd, group := filepath.Join(dir, "passwd"), filepath.Join(dir, "group")
	os.WriteFile(passwd, []byte(strings.Join([]string{
		"top:x:2147483647:2147483647::/home/top:/bin/sh",
		"toohigh:x:2147483648:1000::/home/th:/bin/sh",
		"nobody2:x:4294967295:4294967295::/:/bin/sh",
		"badgid:x:1234:2147483648::/home/bg:/bin/sh",
	}, "\n")), 0o644)
	os.WriteFile(group, []byte("top:x:2147483647:\nhigh:x:2147483648:top\n"), 0o644)

	id, err := resolveUser("top", passwd, group)
	if err != nil || id.uid != 2147483647 || id.gid != 2147483647 {
		t.Fatalf("the largest id: %+v %v", id, err)
	}
	for _, spec := range []string{"toohigh", "2147483648", "nobody2", "4294967295", "badgid", "top:2147483648"} {
		if id, err := resolveUser(spec, passwd, group); err == nil {
			t.Errorf("%q was accepted as %+v", spec, id)
		}
	}
	if slices.Contains(id.groups, 2147483648) {
		t.Errorf("a group above the range was taken: %v", id.groups)
	}
}
