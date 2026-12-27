#!/bin/sh
# Install baryon as systemd services, or remove it again.
#
#   sudo packaging/install.sh [--user-mode] [--binary PATH] [--bindir DIR | --prefix DIR] [--add-user USER] [--no-start]
#   sudo packaging/install.sh --uninstall [--purge] [--yes]
#
# There are two ways to run baryon, and a host has one of them:
#
#   the default       one daemon that is root's, for a server: the unit baryon.service, the configuration in /etc/baryon/
#                     config.yaml (written if there is none: the built-in defaults, to edit), and the `baryon` group, whose
#                     members may use the daemon's socket. --add-user adds to that group.
#   --user-mode       each user runs their own daemon (baryon.socket, a user unit, enabled for everyone), and root runs only
#                     the small network helper (baryon-netd.socket). It writes /etc/baryon/networks.yaml if there is none
#                     (one network, for the group wheel) and lets logged-in users open /dev/vhost-vsock. --add-user adds
#                     the user to the network's users (when it writes that file) and to the kvm group.
#
# It installs the binary (default: ./bin/bn, from `mise run build`) and the units, and starts them. Run it again to
# upgrade: the binary and units are replaced, the configuration never is, and the way baryon was installed is kept.
#
# Where the binary goes: --bindir DIR (or --prefix DIR, meaning DIR/bin) if given; otherwise where an earlier install
# put it; otherwise /usr/local/bin if that can be written to, else /opt/baryon/bin, else /var/lib/baryon/bin. So it also
# installs on an immutable OS (a read-only /usr: Fedora Atomic/CoreOS, bootc, Flatcar, MicroOS ...), where only /etc,
# /var and usually /opt are writable. Nothing outside those, /usr/local and /etc is ever touched, and a binary installed
# outside the usual PATH gets /etc/profile.d/baryon.sh so that `bn` is found at the next login.
# DESTDIR=/some/dir stages everything below that directory and touches neither the system's users, devices nor systemd.
set -eu
umask 022 # users must be able to read the units and run the binary, whatever root's umask is

bindir=
binary=
add_user=
start=1
uninstall=0
purge=0
yes=0
user_mode=0
here=$(cd "$(dirname "$0")" && pwd)

usage() { awk 'NR>1 && /^#/ {sub(/^# ?/,""); print; next} NR>1 {exit}' "$0"; }
die() { echo "install.sh: $*" >&2; exit 1; }

while [ $# -gt 0 ]; do
	case $1 in
	--user-mode) user_mode=1; shift ;;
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
unitdir=$dest/etc/systemd/system
userunitdir=$dest/etc/systemd/user
unit=$unitdir/baryon.service
netdunit=$unitdir/baryon-netd.service
confdir=$dest/etc/baryon
policy=$confdir/networks.yaml
statedir=$dest/var/lib/baryon
profile=$dest/etc/profile.d/baryon.sh
udevrule=$dest/etc/udev/rules.d/60-baryon.rules
modload=$dest/etc/modules-load.d/baryon.conf
rundir=${BARYON_RUNDIR:-$dest/run/baryon} # where the daemon keeps one directory with a pid file for each running guest

if [ -z "$dest" ] && [ "$(id -u)" -ne 0 ]; then
	die "run as root (sudo $0 ...)"
fi

# can_write DIR: a file can be created in DIR, or in the nearest directory above it that exists (DIR would be made
# there). An actual attempt, because a read-only mount or an immutable /usr says no only when written to.
can_write() {
	d=$1
	while [ ! -d "$d" ]; do d=$(dirname "$d"); done
	probe="$d/.baryon-probe.$$"
	if touch "$probe" 2>/dev/null; then rm -f "$probe"; return 0; fi
	return 1
}

# Where an earlier install put the binary: the units say.
installed_bindir=
if [ -f "$unit" ]; then
	installed_bindir=$(sed -n 's|^ExecStart=\(.*\)/bn daemon$|\1|p' "$unit" | head -n 1)
elif [ -f "$netdunit" ]; then
	installed_bindir=$(sed -n 's|^ExecStart=\(.*\)/bn netd$|\1|p' "$netdunit" | head -n 1)
fi

if [ "$uninstall" = 0 ]; then
	# The two would fight over the bridges and NAT rules, and `bn` would not know whose daemon to talk to.
	if [ "$user_mode" = 1 ] && [ -f "$unit" ]; then
		die "the system daemon is installed here, and a host has one of the two: remove it first (--uninstall, which keeps its data)"
	fi
	if [ "$user_mode" = 0 ] && [ -f "$netdunit" ]; then
		user_mode=1
		echo "upgrading the user mode that is installed here"
	fi
fi

if [ -z "$bindir" ]; then
	if [ -n "$installed_bindir" ]; then
		bindir=$installed_bindir
	elif [ -n "$dest" ]; then
		bindir=/usr/local/bin # staging: nothing to probe
	else
		for c in /usr/local/bin /opt/baryon/bin /var/lib/baryon/bin; do
			if can_write "$c"; then bindir=$c; break; fi
		done
		[ -n "$bindir" ] || die "found nowhere to put the binary (tried /usr/local/bin, /opt/baryon/bin, /var/lib/baryon/bin): pass --bindir DIR"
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
		printf 'Delete %s and %s, including every instance disk and image of the system daemon? Type "delete" to confirm: ' "$confdir" "$statedir"
		read -r answer || die "--purge needs a confirmation: answer it, or pass --yes; nothing was removed"
		[ "$answer" = delete ] || die "not confirmed; nothing was removed"
	fi
	if systemd; then
		if [ -f "$unit" ]; then systemctl disable --now baryon.service 2>/dev/null || true; fi
		if [ -f "$netdunit" ]; then
			systemctl --global disable baryon.socket 2>/dev/null || true
			systemctl disable --now baryon-netd.socket 2>/dev/null || true
			systemctl stop baryon-netd.service 2>/dev/null || true
		fi
	fi
	if [ "$purge" = 1 ]; then
		# Stopping the daemon stops its guests, unless daemon.keep_instances leaves them running (or the stop failed): their
		# disks must not be deleted from under a running QEMU.
		guests=$(live_guests | tr '\n' ' ')
		[ -z "$guests" ] || die "these guests are still running: ${guests}stop them first (bn stop NAME), or purge would delete their disks; the daemon is stopped, nothing was removed"
	fi
	was_user_mode=0
	[ -f "$netdunit" ] && was_user_mode=1
	if [ -f "$dest/etc/nftables/user.d/baryon.nft" ]; then
		rm -f "$dest/etc/nftables/user.d/baryon.nft"
		if systemd && nft list table inet quarkos >/dev/null 2>&1; then
			nft -f /etc/sysconfig/nftables.conf || echo "could not reload the firewall: systemctl reload nftables"
		fi
	fi
	# The binary is where the unit says it is, or where a fresh install would have put it.
	rm -f "$unit" "$profile" "$dest${installed_bindir:-$bindir}/bn"
	if [ -z "$dest" ] && command -v semanage >/dev/null 2>&1; then
		semanage fcontext -d "${installed_bindir:-$bindir}/bn" 2>/dev/null || true
	fi
	if [ "$was_user_mode" = 1 ]; then
		rm -f "$netdunit" "$unitdir/baryon-netd.socket" "$userunitdir/baryon.socket" "$userunitdir/baryon.service" "$udevrule" "$modload"
	fi
	if systemd; then systemctl daemon-reload || true; fi
	if [ "$purge" = 1 ]; then
		rm -rf "$confdir" "$statedir"
	else
		echo "kept $confdir and $statedir (instances, images, configuration); --purge removes them"
	fi
	if [ "$was_user_mode" = 1 ]; then
		echo "what is in users' home directories was not touched (~/.local/share/baryon, ~/.config/baryon)"
		echo "a user who is logged in may still run a daemon: systemctl --user stop baryon.socket baryon.service"
		echo "the bridges and NAT rules of the networks stay until the next boot"
	fi
	echo "baryon removed"
	exit 0
fi

if [ -z "$binary" ]; then
	for c in "$here/../bin/bn" ./bin/bn; do
		[ -x "$c" ] && { binary=$c; break; }
	done
fi
[ -n "$binary" ] && [ -x "$binary" ] || die "no baryon binary: build it (mise run build) or pass --binary PATH"
if [ -z "$dest" ] && [ -n "$add_user" ]; then
	id "$add_user" >/dev/null 2>&1 || die "no such user: $add_user"
fi

can_write "$dest/etc" || die "/etc cannot be written to: baryon needs its configuration and its systemd units there"
mkdir -p "$dest$bindir" "$confdir" "$unitdir" || die "cannot create $bindir: pass --bindir DIR for a directory that can be written to"
if [ "$user_mode" = 0 ]; then
	mkdir -p "$statedir"
	chmod 0750 "$statedir"
else
	case $bindir in
	/var/lib/baryon/*)
		# left behind by a system daemon: opening it would show its disks to everybody
		[ -z "$(find "$statedir" -maxdepth 0 ! -perm -001 2>/dev/null)" ] ||
			die "users cannot run a binary below $statedir, which is closed to them: pass --bindir DIR"
		;;
	esac
fi
# Replace the binary by renaming a copy over it: a running daemon keeps its old inode, so upgrading in place is safe.
install -m 0755 "$binary" "$dest$bindir/bn.new"
# Run the new binary before it replaces the old one: the wrong architecture, or a noexec mount, would otherwise leave an
# upgraded host with a binary that does not start (and a daemon that cannot be restarted).
if ! "$dest$bindir/bn.new" version >/dev/null 2>&1; then
	rm -f "$dest$bindir/bn.new"
	die "$binary does not run on this host (the wrong architecture? a noexec mount?): the installed baryon, if any, was left as it was"
fi
mv -f "$dest$bindir/bn.new" "$dest$bindir/bn"
if [ -z "$dest" ] && command -v getenforce >/dev/null 2>&1 && [ "$(getenforce)" = Enforcing ]; then
	# The label decides whether systemd may run it; a binary copied in from elsewhere can carry the wrong one.
	restorecon -F "$bindir/bn" 2>/dev/null || true
	# Outside the system's program directories it gets a label init may not run (var_lib_t under /var/lib). Label it now:
	# finding out by asking systemd would leave a denial in the journal. The one file, not the directory.
	case $(stat -c %C "$bindir/bn") in
	*:bin_t:*) ;;
	*)
		echo "labelling $bindir/bn as bin_t, so that systemd may run it (SELinux)"
		if command -v semanage >/dev/null 2>&1; then
			semanage fcontext -a -t bin_t "$bindir/bn" 2>/dev/null || semanage fcontext -m -t bin_t "$bindir/bn" 2>/dev/null || true
			restorecon -F "$bindir/bn" 2>/dev/null || true
		fi
		case $(stat -c %C "$bindir/bn") in
		*:bin_t:*) ;;
		*) chcon -t bin_t "$bindir/bn" 2>/dev/null || true ;;
		esac
		;;
	esac
fi

# Before anything depends on it: some places (a noexec /var or /opt, an SELinux label) refuse to run programs.
"$dest$bindir/bn" version >/dev/null 2>&1 ||
	die "$dest$bindir/bn does not run (a noexec mount? SELinux?): pass --bindir DIR for a place programs may run from"

# Running it from this shell proves little: systemd starts the daemon from its own security context, and SELinux
# may let root run a file that init may not (a binary under /var/lib is var_lib_t, not bin_t). Ask systemd.
if systemd && [ -d /run/systemd/system ]; then
	runs_under_systemd() { systemd-run --quiet --wait --collect --pipe "$bindir/bn" version >/dev/null 2>&1; }
	runs_under_systemd || die "systemd cannot run $bindir/bn ($(findmnt -no OPTIONS -T "$bindir" 2>/dev/null | tr ',' '\n' | grep -x noexec >/dev/null && echo "$bindir is on a noexec mount" || echo "SELinux or another policy?")): pass --bindir DIR for a place programs may run from; the reason is in: journalctl -n 20"
fi

# put_unit SOURCE TARGET: a unit with the place of the binary filled in, put there whole.
put_unit() {
	mkdir -p "$(dirname "$2")"
	sed "s|@BINDIR@|$bindir|g" "$1" >"$2.new"
	chmod 0644 "$2.new"
	mv "$2.new" "$2"
}

# baryon's firewall rules are one file of quarkos's; the helper's sandbox may write that directory and nothing else of /etc.
if [ -f "$dest/etc/nftables/quarkos.nft" ]; then
	install -d -m 0755 "$dest/etc/nftables/user.d"
elif [ -z "$dest" ]; then
	echo "this is not quarkos, the only system baryon supports: if a firewall runs here, let DHCP and DNS in from baryon's bridges yourself"
fi

if [ "$user_mode" = 0 ]; then
	if [ ! -e "$confdir/config.yaml" ]; then
		"$dest$bindir/bn" config show --defaults >"$confdir/config.yaml.new"
		mv "$confdir/config.yaml.new" "$confdir/config.yaml"
		chmod 0644 "$confdir/config.yaml"
		echo "wrote $confdir/config.yaml (the defaults: edit it, e.g. networks and image sources)"
	else
		echo "kept your $confdir/config.yaml"
	fi
	put_unit "$here/baryon.service" "$unit"
else
	if [ ! -e "$policy" ]; then
		users='"@wheel"'
		if [ -n "$add_user" ]; then users="$users, \"$add_user\""; fi
		cat >"$policy.new" <<EOF
# Which users may use which network of the network helper (bn netd). Written by the baryon install script; yours to edit.
# users: names, uids or @group (as /etc/passwd and /etc/group have them; somebody from LDAP or systemd-homed by uid).
# After a change: sudo systemctl try-restart baryon-netd, and each user: systemctl --user try-restart baryon
networks:
  default:
    mode: nat
    subnet: 10.88.0.0/24
    bridge: baryon0
    users: [$users]
EOF
		# the helper refuses a policy that others than root can write, or a directory they can change
		chmod 0644 "$policy.new"
		mv "$policy.new" "$policy"
		chmod 0755 "$confdir"
		echo "wrote $policy (the network 'default', for $users)"
		# /etc/group and not getent: the helper is a static binary and reads that file, not NSS
		if [ -z "$dest" ] && [ -z "$add_user" ] && ! grep -q '^wheel:' /etc/group 2>/dev/null; then
			echo "this host has no group 'wheel' in /etc/group: add yourself to users in $policy (--add-user does it on a first install)"
		fi
	else
		echo "kept your $policy"
		if [ -n "$add_user" ]; then echo "add $add_user to the users of a network in $policy if their groups do not"; fi
	fi
	put_unit "$here/baryon-netd.service" "$netdunit"
	put_unit "$here/baryon-netd.socket" "$unitdir/baryon-netd.socket"
	put_unit "$here/user/baryon.service" "$userunitdir/baryon.service"
	put_unit "$here/user/baryon.socket" "$userunitdir/baryon.socket"

	# vsock is how baryon talks to a VM's agent. The module is not loaded by itself, and the device is often root's alone.
	mkdir -p "$(dirname "$modload")"
	printf '# written by the baryon install script\nvhost_vsock\n' >"$modload"
	if [ -z "$dest" ]; then modprobe vhost_vsock 2>/dev/null || echo "could not load vhost_vsock: VMs have no agent (bn exec, cp) until it is"; fi
	# A rule is only needed where the device is not open to everybody already, and must not narrow one that is.
	if [ -n "$dest" ] || [ -e "$udevrule" ] || [ "$(stat -c %a /dev/vhost-vsock 2>/dev/null || echo 0)" != 666 ]; then
		mkdir -p "$(dirname "$udevrule")"
		printf '# written by the baryon install script: whoever is logged in at the machine, and the kvm group, may use vsock\nKERNEL=="vhost-vsock", GROUP="kvm", MODE="0660", TAG+="uaccess", OPTIONS+="static_node=vhost-vsock"\n' >"$udevrule"
		if [ -z "$dest" ] && command -v udevadm >/dev/null 2>&1; then
			udevadm control --reload 2>/dev/null || true
			udevadm trigger --name-match=vhost-vsock 2>/dev/null || true
		fi
	fi
fi

case $bindir in
/usr/local/bin | /usr/bin | /bin | /usr/sbin | /sbin) rm -f "$profile" ;;
*)
	# Outside the usual PATH, so a shell would not find `bn`.
	mkdir -p "$(dirname "$profile")"
	# shellcheck disable=SC2016 # the $PATH is for the profile that is written, not for this script
	printf '# written by the baryon install script\ncase ":$PATH:" in *":%s:"*) ;; *) PATH="$PATH:%s"; export PATH ;; esac\n' "$bindir" "$bindir" >"$profile"
	echo "wrote $profile so that 'bn' is on the PATH at the next login (until then: $bindir/bn)"
	;;
esac

if [ -z "$dest" ]; then
	if [ "$user_mode" = 0 ]; then
		getent group baryon >/dev/null 2>&1 || groupadd --system baryon
		if [ -n "$add_user" ]; then
			usermod -aG baryon "$add_user"
			echo "added $add_user to the baryon group (they must log in again for it to apply)"
		fi
	elif [ -n "$add_user" ] && getent group kvm >/dev/null 2>&1; then
		if usermod -aG kvm "$add_user"; then
			echo "added $add_user to the kvm group (they must log in again for it to apply)"
		else
			echo "could not add $add_user to the kvm group: do it by hand if bn doctor says /dev/kvm is closed to them"
		fi
	fi
fi

if systemd; then
	systemctl daemon-reload
	if [ "$user_mode" = 0 ]; then
		if [ "$start" = 1 ]; then
			systemctl enable baryon.service
			# restart, not start: an upgrade must run the new binary. (With guests running, KillMode=process and
			# the daemon's own shutdown decide what happens to them: see the unit and daemon.keep_instances.)
			systemctl restart baryon.service
			echo "baryon is running: systemctl status baryon"
		else
			echo "installed; start it with: systemctl enable --now baryon"
		fi
	else
		systemctl --global enable baryon.socket
		if [ "$start" = 1 ]; then
			systemctl enable baryon-netd.socket
			# a helper that failed too often (a broken policy) stays failed until this
			systemctl reset-failed baryon-netd.service baryon-netd.socket 2>/dev/null || true
			systemctl start baryon-netd.socket
			systemctl try-restart baryon-netd.service # an upgrade: the helper that runs must be the new one
			echo "the network helper starts when it is first asked: systemctl status baryon-netd.socket"
		else
			echo "installed; start the helper's socket with: systemctl enable --now baryon-netd.socket"
		fi
	fi
fi

if [ "$user_mode" = 0 ]; then
	echo "installed $dest$bindir/bn and $unit"
else
	echo "installed $dest$bindir/bn, the helper's units in $unitdir and the user units in $userunitdir"
fi
if [ -z "$dest" ]; then
	if [ "$user_mode" = 0 ]; then
		if [ -z "$add_user" ]; then
			echo "to use it without sudo: usermod -aG baryon YOUR_USER (then log in again)"
		fi
		# Say what this host lacks; never fatal.
		"$bindir/bn" doctor 2>/dev/null || true
	else
		cat <<EOF

As the user who will use baryon (not root), in a session that is logged in:
    systemctl --user daemon-reload
    systemctl --user start baryon.socket          # later logins start it by themselves
    systemctl --user try-restart baryon.service   # after an upgrade (it stops guests, unless daemon.keep_instances)
    systemctl --user enable baryon.service        # if autostart instances should start without a first baryon command
    systemctl --user enable --now podman.socket # for containers
    loginctl enable-linger                      # if guests should run while you are logged out
    $bindir/bn doctor
EOF
	fi
fi
