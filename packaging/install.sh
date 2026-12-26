#!/bin/sh
# Install bunk as a systemd service, or remove it again.
#
#   sudo packaging/install.sh [--binary PATH] [--bindir DIR | --prefix DIR] [--add-user USER] [--no-start]
#   sudo packaging/install.sh --uninstall [--purge] [--yes]
#
# It installs the binary (default: ./bin/bunk, from `mise run build`), creates the `bunk` group whose members may use
# the daemon's socket, writes /etc/bunk/config.yaml if there is none (the built-in defaults, to edit), installs the
# unit and starts it. Run again to upgrade: the binary and unit are replaced, the configuration never is.
#
# Where the binary goes: --bindir DIR (or --prefix DIR, meaning DIR/bin) if given; otherwise where an earlier install
# put it; otherwise /usr/local/bin if that can be written to, else /opt/bunk/bin, else /var/lib/bunk/bin. So it also
# installs on an immutable OS (a read-only /usr: Fedora Atomic/CoreOS, Flatcar, MicroOS ...), where only /etc, /var and
# usually /opt are writable. Nothing outside those, /usr/local and /etc is ever touched, and a binary installed
# outside the usual PATH gets /etc/profile.d/bunk.sh so that `bunk` is found at the next login.
# DESTDIR=/some/dir stages everything below that directory and touches neither the system's users nor systemd.
set -eu

bindir=
binary=
add_user=
start=1
uninstall=0
purge=0
yes=0
here=$(cd "$(dirname "$0")" && pwd)

usage() { awk 'NR>1 && /^#/ {sub(/^# ?/,""); print; next} NR>1 {exit}' "$0"; }
die() { echo "install.sh: $*" >&2; exit 1; }

while [ $# -gt 0 ]; do
	case $1 in
	--binary) [ $# -ge 2 ] || die "--binary needs a path"; binary=$2; shift 2 ;;
	--prefix) [ $# -ge 2 ] || die "--prefix needs a directory"; bindir=$2/bin; shift 2 ;;
	--bindir) [ $# -ge 2 ] || die "--bindir needs a directory"; bindir=$2; shift 2 ;;
	--add-user) [ $# -ge 2 ] || die "--add-user needs a user name"; add_user=$2; shift 2 ;;
	--no-start) start=0; shift ;;
	--uninstall) uninstall=1; shift ;;
	--purge) purge=1; shift ;;
	--yes) yes=1; shift ;;
	-h | --help) usage; exit 0 ;;
	*) usage >&2; die "unknown option $1" ;;
	esac
done

dest=${DESTDIR:-}
unit=$dest/etc/systemd/system/bunk.service
confdir=$dest/etc/bunk
statedir=$dest/var/lib/bunk
profile=$dest/etc/profile.d/bunk.sh
rundir=${BUNK_RUNDIR:-$dest/run/bunk} # where the daemon keeps one directory with a pid file for each running guest

if [ -z "$dest" ] && [ "$(id -u)" -ne 0 ]; then
	die "run as root (sudo $0 ...)"
fi

# can_write DIR: a file can be created in DIR, or in the nearest directory above it that exists (DIR would be made
# there). An actual attempt, because a read-only mount or an immutable /usr says no only when written to.
can_write() {
	d=$1
	while [ ! -d "$d" ]; do d=$(dirname "$d"); done
	probe="$d/.bunk-probe.$$"
	if touch "$probe" 2>/dev/null; then rm -f "$probe"; return 0; fi
	return 1
}

# Where an earlier install put the binary: the unit says.
installed_bindir=
if [ -f "$unit" ]; then
	installed_bindir=$(sed -n 's|^ExecStart=\(.*\)/bunk daemon$|\1|p' "$unit" | head -n 1)
fi

if [ -z "$bindir" ]; then
	if [ -n "$installed_bindir" ]; then
		bindir=$installed_bindir
	elif [ -n "$dest" ]; then
		bindir=/usr/local/bin # staging: nothing to probe
	else
		for c in /usr/local/bin /opt/bunk/bin /var/lib/bunk/bin; do
			if can_write "$c"; then bindir=$c; break; fi
		done
		[ -n "$bindir" ] || die "found nowhere to put the binary (tried /usr/local/bin, /opt/bunk/bin, /var/lib/bunk/bin): pass --bindir DIR"
		[ "$bindir" = /usr/local/bin ] || [ "$uninstall" = 1 ] || echo "/usr/local/bin cannot be written to (an immutable OS?): installing into $bindir"
	fi
fi

# systemd() is true only when there is a real system to manage: not when staging into DESTDIR.
systemd() { [ -z "$dest" ] && command -v systemctl >/dev/null 2>&1; }

# live_guests prints the names of the guests whose QEMU is still alive, from the pid files the daemon keeps.
live_guests() {
	for f in "$rundir"/instances/*/pid; do
		[ -f "$f" ] || continue
		pid=$(cat "$f" 2>/dev/null || true)
		if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then basename "$(dirname "$f")"; fi
	done
}

if [ "$uninstall" = 1 ]; then
	# What can refuse comes first, so that a refusal leaves the installation as it was.
	if [ "$purge" = 1 ] && [ "$yes" != 1 ]; then
		printf 'Delete %s and %s, including every instance disk and image? Type "delete" to confirm: ' "$confdir" "$statedir"
		read -r answer || die "--purge needs a confirmation: answer it, or pass --yes; nothing was removed"
		[ "$answer" = delete ] || die "not confirmed; nothing was removed"
	fi
	if systemd; then
		systemctl disable --now bunk.service 2>/dev/null || true
	fi
	if [ "$purge" = 1 ]; then
		# Stopping the daemon stops its guests, unless daemon.keep_instances leaves them running (or the stop failed): their
		# disks must not be deleted from under a running QEMU.
		guests=$(live_guests | tr '\n' ' ')
		[ -z "$guests" ] || die "these guests are still running: ${guests}stop them first (bunk stop NAME), or purge would delete their disks; the daemon is stopped, nothing was removed"
	fi
	# The binary is where the unit says it is, or where a fresh install would have put it.
	rm -f "$unit" "$profile" "$dest${installed_bindir:-$bindir}/bunk"
	if systemd; then systemctl daemon-reload || true; fi
	if [ "$purge" = 1 ]; then
		rm -rf "$confdir" "$statedir"
	else
		echo "kept $confdir and $statedir (instances, images, configuration); --purge removes them"
	fi
	echo "bunk removed"
	exit 0
fi

if [ -z "$binary" ]; then
	for c in "$here/../bin/bunk" ./bin/bunk; do
		[ -x "$c" ] && { binary=$c; break; }
	done
fi
[ -n "$binary" ] && [ -x "$binary" ] || die "no bunk binary: build it (mise run build) or pass --binary PATH"

can_write "$dest/etc" || die "/etc cannot be written to: bunk needs its configuration and its systemd unit there"
mkdir -p "$dest$bindir" "$confdir" "$statedir" "$(dirname "$unit")" || die "cannot create $bindir: pass --bindir DIR for a directory that can be written to"
chmod 0750 "$statedir"
# Replace the binary by renaming a copy over it: a running daemon keeps its old inode, so upgrading in place is safe.
install -m 0755 "$binary" "$dest$bindir/bunk.new"
# Run the new binary before it replaces the old one: the wrong architecture, or a noexec mount, would otherwise leave an
# upgraded host with a binary that does not start (and a daemon that cannot be restarted).
if ! "$dest$bindir/bunk.new" version >/dev/null 2>&1; then
	rm -f "$dest$bindir/bunk.new"
	die "$binary does not run on this host (the wrong architecture? a noexec mount?): the installed bunk, if any, was left as it was"
fi
mv -f "$dest$bindir/bunk.new" "$dest$bindir/bunk"
if [ -z "$dest" ] && command -v getenforce >/dev/null 2>&1 && [ "$(getenforce)" = Enforcing ]; then
	# The label decides whether systemd may run it; a binary copied in from elsewhere can carry the wrong one.
	restorecon -F "$bindir/bunk" 2>/dev/null || true
fi

# Before anything depends on it: some places (a noexec /var or /opt, an SELinux label) refuse to run programs.
"$dest$bindir/bunk" version >/dev/null 2>&1 ||
	die "$dest$bindir/bunk does not run (a noexec mount? SELinux?): pass --bindir DIR for a place programs may run from"

# Running it from this shell proves little: systemd starts the daemon from its own security context, and SELinux
# may let root run a file that init may not (a binary under /var/lib is var_lib_t, not bin_t). Ask systemd.
if systemd && [ -d /run/systemd/system ]; then
	runs_under_systemd() { systemd-run --quiet --wait --collect --pipe "$bindir/bunk" version >/dev/null 2>&1; }
	if ! runs_under_systemd; then
		if command -v getenforce >/dev/null 2>&1 && [ "$(getenforce)" = Enforcing ]; then
			echo "systemd may not run $bindir/bunk (SELinux): labelling it as bin_t"
			# the one file, not the directory: /usr/local/bin holds other people's programs
			if command -v semanage >/dev/null 2>&1; then
				semanage fcontext -a -t bin_t "$bindir/bunk" 2>/dev/null || semanage fcontext -m -t bin_t "$bindir/bunk" 2>/dev/null || true
				restorecon -F "$bindir/bunk" 2>/dev/null || true
			fi
			runs_under_systemd || chcon -t bin_t "$bindir/bunk" 2>/dev/null || true
		fi
		runs_under_systemd || die "systemd cannot run $bindir/bunk ($(findmnt -no OPTIONS -T "$bindir" 2>/dev/null | tr ',' '\n' | grep -x noexec >/dev/null && echo "$bindir is on a noexec mount" || echo "SELinux or another policy?")): pass --bindir DIR for a place programs may run from; the reason is in: journalctl -n 20"
	fi
fi

if [ ! -e "$confdir/config.yaml" ]; then
	"$dest$bindir/bunk" config show --defaults >"$confdir/config.yaml.new"
	mv "$confdir/config.yaml.new" "$confdir/config.yaml"
	chmod 0644 "$confdir/config.yaml"
	echo "wrote $confdir/config.yaml (the defaults: edit it, e.g. networks and image sources)"
else
	echo "kept your $confdir/config.yaml"
fi

sed "s|@BINDIR@|$bindir|g" "$here/bunk.service" >"$unit.new"
chmod 0644 "$unit.new"
mv "$unit.new" "$unit"

case $bindir in
/usr/local/bin | /usr/bin | /bin | /usr/sbin | /sbin) rm -f "$profile" ;;
*)
	# Outside the usual PATH, so a shell would not find `bunk`.
	mkdir -p "$(dirname "$profile")"
	# shellcheck disable=SC2016 # the $PATH is for the profile that is written, not for this script
	printf '# written by the bunk install script\ncase ":$PATH:" in *":%s:"*) ;; *) PATH="$PATH:%s"; export PATH ;; esac\n' "$bindir" "$bindir" >"$profile"
	echo "wrote $profile so that 'bunk' is on the PATH at the next login (until then: $bindir/bunk)"
	;;
esac

if [ -z "$dest" ]; then
	getent group bunk >/dev/null 2>&1 || groupadd --system bunk
	if [ -n "$add_user" ]; then
		id "$add_user" >/dev/null 2>&1 || die "no such user: $add_user"
		usermod -aG bunk "$add_user"
		echo "added $add_user to the bunk group (they must log in again for it to apply)"
	fi
fi

if systemd; then
	systemctl daemon-reload
	if [ "$start" = 1 ]; then
		systemctl enable bunk.service
		# restart, not start: an upgrade must run the new binary. (With guests running, KillMode=process and
		# the daemon's own shutdown decide what happens to them: see the unit and daemon.keep_instances.)
		systemctl restart bunk.service
		echo "bunk is running: systemctl status bunk"
	else
		echo "installed; start it with: systemctl enable --now bunk"
	fi
fi

echo "installed $dest$bindir/bunk and $unit"
if [ -z "$dest" ]; then
	if [ -z "$add_user" ]; then
		echo "to use it without sudo: usermod -aG bunk YOUR_USER (then log in again)"
	fi
	# Say what this host lacks; never fatal.
	"$bindir/bunk" doctor 2>/dev/null || true
fi
