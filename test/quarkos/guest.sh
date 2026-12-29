#!/usr/bin/env bash
# Runs inside the quarkos machine that host.sh boots, as root, from baryon-e2e.service: installs baryon in the mode the host
# asks for, runs the end-to-end tests, checks what the host looks like afterwards, uninstalls, and runs the integration and
# privileged tests. All output goes to the port host.sh reads. A skipped test is a failed one.
set -euo pipefail

port=/dev/virtio-ports/org.baryon.e2e
udevadm wait --timeout=60 "$port"
exec > >(cat >"$port") 2>&1
writer=$!

failed=()
sampler=
finish() {
	local status=$?
	[ -z "$sampler" ] || kill "$sampler" 2>/dev/null || true
	[ "$status" = 0 ] || failed+=("guest.sh stopped early, exit status $status")
	echo
	if [ "${#failed[@]}" = 0 ]; then
		echo "E2E-RESULT: PASS"
	else
		printf 'FAILED: %s\n' "${failed[@]}"
		echo "E2E-RESULT: FAIL"
	fi
	exec >&- 2>&-
	wait "$writer"
}
trap finish EXIT
# a system service has none, and bn and the tests look for it
export HOME=/root

payload=/usr/libexec/baryon-e2e
data=/var/lib/baryon-e2e
mode=$(cat "$CREDENTIALS_DIRECTORY/e2e.mode")
install_sh=$payload/package/install.sh

step() { echo; echo "=== $*"; }
check() {
	local what=$1
	shift
	if "$@"; then
		echo "ok: $what"
	else
		echo "FAILED: $what"
		failed+=("$what")
	fi
}

# run_tests NAME COMMAND...: a test binary with -test.v; it fails if the binary does, skips anything or runs nothing.
run_tests() {
	local name=$1 log
	shift
	log=$data/$name.log
	step "tests: $name"
	"$@" 2>&1 | tee "$log" || failed+=("$name")
	! grep -q -- '--- SKIP' "$log" || failed+=("$name skipped a test")
	grep -q '^=== RUN' "$log" || failed+=("$name ran no test")
}

step "host"
# shellcheck source=/dev/null
(. /etc/os-release && echo "$PRETTY_NAME")
uname -r
podman --version
qemu-system-x86_64 --version | head -n 1
echo "SELinux: $(getenforce)"
if [ -e /dev/kvm ]; then echo "/dev/kvm: yes, guests are accelerated"; else echo "/dev/kvm: no, guests run under emulation"; fi
nm-online -q --timeout=120
# on some runners a guest takes many times as long to boot: keep saying what was busy
while sleep 60; do
	echo "load $(cut -d' ' -f1-3 /proc/loadavg), busiest: $(ps -eo pcpu=,comm= --sort=-pcpu | head -n 3 | tr -s ' \n' ' ')"
done &
sampler=$!

install -d -m 0755 "$data"
cp -R "$payload/data/." "$data/"
chmod -R a+rX "$data"

# the admin's own bridge, for the bridged network
ip link add e2elan type bridge
ip addr add 192.168.77.1/24 dev e2elan
ip link set e2elan up

# uid 1000 is the user the Podman link test takes a rootless container to belong to
useradd -m -u 1000 tester
uid=$(id -u tester)
home=$(getent passwd tester | cut -d: -f6)
# In the user's own manager, over its bus: the pipes for the output cannot be handed across "systemd-run -M tester@".
as_tester() {
	runuser -u tester -- env HOME="$home" XDG_RUNTIME_DIR="/run/user/$uid" DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$uid/bus" \
		systemd-run --user --wait --pipe --quiet --working-directory="$home" -E PATH="$PATH" "$@"
}

# quarkos refuses every image it has no rule for. This allows the tests' registry, as docs/install.md tells an admin or a user to.
image_policy() {
	python3 -I -c 'import json, sys
p = json.load(open("/etc/containers/policy.json"))
p["transports"]["docker"]["quay.io/libpod"] = [{"type": "insecureAcceptAnything"}]
json.dump(p, sys.stdout, indent=4)'
}
policy=$(image_policy)

daemon_config() {
	cat <<-EOF
		daemon:
		  stop_timeout: 60s
		images:
		  sources:
		    - name: debian-13
		      url: https://cloud.debian.org/images/cloud/trixie/latest/debian-13-genericcloud-amd64.qcow2
		      checksum_url: https://cloud.debian.org/images/cloud/trixie/latest/SHA512SUMS
		      checksum_type: sha512
		    - name: almalinux-9
		      url: https://repo.almalinux.org/almalinux/9/cloud/x86_64/images/AlmaLinux-9-GenericCloud-latest.x86_64.qcow2
		      checksum_url: https://repo.almalinux.org/almalinux/9/cloud/x86_64/images/CHECKSUM
		      checksum_type: sha256
		    - name: local256
		      url: https://127.0.0.1:8443/local256.qcow2
		      checksum_url: https://127.0.0.1:8443/SHA256SUMS
		      checksum_type: sha256
		    - name: local512
		      url: https://127.0.0.1:8443/local512.qcow2
		      checksum_url: https://127.0.0.1:8443/SHA512SUMS
		      checksum_type: sha512
		    - name: localbad
		      url: https://127.0.0.1:8443/localbad.qcow2
		      checksum_url: https://127.0.0.1:8443/SHA256SUMS
		      checksum_type: sha256
	EOF
}

step "install, $mode mode"
if [ "$mode" = user ]; then
	"$install_sh" --user-mode --add-user tester
	check "the policy install.sh writes names the user" grep -q '"tester"' /etc/baryon/networks.yaml
	cat >/etc/baryon/networks.yaml <<-'EOF'
		networks:
		  default: {mode: nat, subnet: 10.87.0.0/24, bridge: baryon0, users: ["@wheel", "tester"]}
		  walled: {mode: nat, subnet: 10.89.7.0/24, bridge: baryon1, isolated: true, users: ["tester"]}
		  lan: {mode: bridged, bridge: e2elan, users: ["tester"]}
		  private: {mode: nat, subnet: 10.89.8.0/24, bridge: baryon2, users: ["other"]}
	EOF
	systemctl try-restart baryon-netd.service
	runuser -u tester -- mkdir -p "$home/.config/baryon"
	daemon_config | runuser -u tester -- tee "$home/.config/baryon/config.yaml" >/dev/null
	loginctl enable-linger tester
	systemctl start "user@$uid.service"
	as_tester systemctl --user daemon-reload
	as_tester systemctl --user start baryon.socket
	as_tester systemctl --user enable --now podman.socket
	runuser -u tester -- mkdir -p "$home/.config/containers"
	printf '%s\n' "$policy" | runuser -u tester -- tee "$home/.config/containers/policy.json" >/dev/null
else
	install -d -m 0755 /etc/baryon
	{
		daemon_config
		cat <<-'EOF'
			networks:
			  default: {mode: nat, subnet: 10.87.0.0/24, bridge: baryon0}
			  walled: {mode: nat, subnet: 10.89.7.0/24, bridge: baryon1, isolated: true}
			  lan: {mode: bridged, bridge: e2elan}
		EOF
	} >/etc/baryon/config.yaml
	"$install_sh"
	systemctl start podman.socket
	printf '%s\n' "$policy" >/etc/containers/policy.json
fi

# /usr/local/bin cannot be written to on quarkos: install.sh puts bn elsewhere and adds that to the PATH of a login
if [ -f /etc/profile.d/baryon.sh ]; then
	# shellcheck source=/dev/null
	. /etc/profile.d/baryon.sh
fi
bn=$(command -v bn)
echo "bn is $bn"

# as the user who has the daemon: tester, or root for the system daemon
bn_() { if [ "$mode" = user ]; then as_tester "$bn" "$@"; else "$bn" "$@"; fi; }

e2e_env=(E2E_MODE="$mode" E2E_DATA="$data")
e2e=("$payload/tests/e2e.test" -test.v -test.timeout=140m)
if [ "$mode" = user ]; then
	run_tests e2e as_tester env "${e2e_env[@]}" "${e2e[@]}"
else
	cd /root
	run_tests e2e env "${e2e_env[@]}" "${e2e[@]}"
fi

step "the host after the tests"
avc_free() {
	local denied
	# permissive=1 is a permissive domain (quarkos's bootupd) saying what it would have refused: nothing was. The other is
	# quarkos refusing user namespaces on purpose: its image loader, Glycin, tries bwrap for a window and goes on without.
	# The last is Fedora's: systemd 262 mislabels its hostname hint, which hostnamed then may not remove, when something
	# happens to set a hostname (fedora-selinux/selinux-policy#3561; drop it once that is fixed).
	denied=$(journalctl -b -o cat --grep='avc: +denied' |
		grep -v -e 'permissive=1' -e 'comm="bwrap" .*tclass=user_namespace' \
			-e '{ unlink } .*comm="systemd-hostnam" name="default-hostname" .*:init_var_run_t:' || true)
	[ -z "$denied" ] || { echo "$denied"; return 1; }
}
firewall_in_place() {
	local table
	table=$(nft list table inet quarkos) && [[ $table == *'policy drop'* && $table == *'comment "baryon'* ]]
}
check "SELinux is enforcing" test "$(getenforce)" = Enforcing
check "no SELinux denial" avc_free
check "the image's firewall is on" systemctl is-active --quiet nftables.service
check "the firewall still drops, and has baryon's rules" firewall_in_place
systemctl reload nftables.service
check "baryon's rules survive a reload of the firewall" firewall_in_place
if [ "$mode" = user ]; then
	check "the network helper is running" systemctl is-active --quiet baryon-netd.service
	check "the user's daemon socket is listening" as_tester systemctl --user is-active --quiet baryon.socket
else
	check "the daemon is running" systemctl is-active --quiet baryon.service
fi

if [ "$mode" = user ]; then
	step "guests stop at logout, unless the user lingers"
	# baryon names its QEMU processes after their guests
	has_guest() { pgrep -u tester -x baryon-linger1 >/dev/null; }
	no_guest() { ! has_guest; }
	login() { systemd-run --quiet --unit=e2e-login -p User=tester -p PAMName=login /usr/bin/sleep infinity; }
	logout() { systemctl stop e2e-login.service; }
	gone_after_logout() {
		for _ in $(seq 60); do
			no_guest && return 0
			sleep 2
		done
		return 1
	}
	check "launch a guest" bn_ launch linger1 --image debian-13 --cpus 1 --memory 1GiB
	login
	logout
	sleep 30
	check "a lingering user's guest runs on after logout" has_guest
	login
	loginctl disable-linger tester
	sleep 15
	check "the guest runs while the user is logged in" has_guest
	logout
	check "the guest stops when a user who does not linger logs out" gone_after_logout
	loginctl enable-linger tester
	systemctl start "user@$uid.service"
	as_tester systemctl --user start baryon.socket podman.socket
	check "delete the guest" bn_ delete linger1 --yes
fi

step "images for the integration tests"
bn_ image pull debian-13
bn_ image pull almalinux-9
if [ "$mode" = user ]; then images=$home/.local/share/baryon/images; else images=/var/lib/baryon/images; fi
keep_image() {
	local dirs=("$images/$1"/*/)
	mkdir -p "$data/golden"
	cp -R --sparse=always "${dirs[0]}" "$data/golden/$1"
}
keep_image debian-13
keep_image almalinux-9

step "uninstall"
if [ "$mode" = user ]; then as_tester systemctl --user stop baryon.socket baryon.service; fi
"$install_sh" --uninstall --purge --yes
removed() {
	local f
	for f in "$bn" /etc/profile.d/baryon.sh /etc/baryon /etc/nftables/user.d/baryon.nft /etc/systemd/system/baryon.service \
		/etc/systemd/system/baryon-netd.service /etc/systemd/system/baryon-netd.socket \
		/etc/systemd/user/baryon.service /etc/systemd/user/baryon.socket; do
		[ ! -e "$f" ] || { echo "still there: $f"; return 1; }
	done
}
firewall_closed() {
	local table
	table=$(nft list table inet quarkos) && [[ $table != *'comment "baryon'* ]]
}
check "uninstall removes what install added" removed
check "uninstall closes the firewall again" firewall_closed

# The integration and privileged tests make bridges and NAT of their own, so they run with no daemon installed.
export TMPDIR=/var/tmp
cd "$payload/tests"
if [ "$mode" = user ]; then
	podman_env=(BARYON_PODMAN_SOCKET="unix:///run/user/$uid/podman/podman.sock" BARYON_ITEST_SHARED_PIDNS=1 BARYON_ITEST_ROOTLESS=1)
else
	podman_env=(BARYON_PODMAN_SOCKET=unix:///run/podman/podman.sock BARYON_ITEST_SHARED_PIDNS=1)
fi
run_tests podman env "${podman_env[@]}" ./podman.test -test.v -test.timeout=20m -test.run '^TestRealPodman'
run_tests netd-podman env "${podman_env[@]}" "$payload/tests/netd.test" -test.v -test.timeout=10m -test.run '^TestRealPodman'

if [ "$mode" = user ]; then
	# VMs, QEMU and images: once is enough, they do not depend on how baryon was installed
	ovmf=$data/ovmf
	mkdir -p "$ovmf"
	ln -s /usr/share/edk2/ovmf/OVMF_CODE.secboot.fd "$ovmf/OVMF_CODE_4M.secboot.fd"
	ln -s /usr/share/edk2/ovmf/OVMF_VARS.fd "$ovmf/OVMF_VARS_4M.fd"
	ln -s /usr/share/edk2/ovmf/OVMF_VARS.secboot.fd "$ovmf/OVMF_VARS_4M.ms.fd"
	debian=$data/golden/debian-13
	vm_env=(
		BARYON_QEMU=/usr/bin/qemu-system-x86_64 BARYON_QEMU_IMG=/usr/bin/qemu-img
		BARYON_GOLDEN="$debian/disk.qcow2" BARYON_KERNEL="$debian/vmlinuz" BARYON_INITRD="$debian/initrd.img"
		BARYON_ALMA="$data/golden/almalinux-9/disk.qcow2" BARYON_ISO="$data/alpine.iso"
		BARYON_AGENT_BIN="$payload/package/bin/bn" BARYON_OVMF_DIR="$ovmf" BARYON_SWTPM=/usr/bin/swtpm
	)
	run_tests image env "${vm_env[@]}" ./image.test -test.v -test.timeout=20m -test.run '^TestReal'
	run_tests qemu env "${vm_env[@]}" ./qemu.test -test.v -test.timeout=40m -test.run '^(TestBootMicroVM|TestISOBootsOnce)$'
	run_tests vm env "${vm_env[@]}" ./vm.test -test.v -test.timeout=100m -test.run '^TestReal'
else
	run_tests network ./network.test -test.v -test.timeout=10m -test.run '^TestSysHost'
	run_tests netd "$payload/tests/netd.test" -test.v -test.timeout=10m -test.run '^TestHelper'
fi

step "after all tests"
check "no SELinux denial" avc_free
