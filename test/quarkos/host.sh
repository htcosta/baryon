#!/usr/bin/env bash
# End-to-end tests of baryon on one quarkos channel, installed in one mode: check the image's signature, add baryon and the
# tests to it, install it to a disk the way quarkos installs itself, boot that and read what guest.sh reports.
#
#   test/quarkos/host.sh stable|testing user|root
#
# For a runner of .github/workflows/quarkos.yml: it needs sudo, /dev/kvm, Podman, skopeo, QEMU, OVMF, the tools of
# mise.toml and about 40 GB free under WORK.
set -euo pipefail

usage() { echo "usage: $0 stable|testing user|root" >&2; exit 2; }
channel=${1:-}
mode=${2:-}
case $channel in
stable) key=quarkos-cosign.pub ;;
testing) key=quarkos-cosign-testing.pub ;;
*) usage ;;
esac
case $mode in
user | root) ;;
*) usage ;;
esac

here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../.." && pwd)
work=${WORK:-/mnt/baryon-e2e}
code=${OVMF_CODE:-/usr/share/OVMF/OVMF_CODE_4M.secboot.fd}
vars=${OVMF_VARS:-/usr/share/OVMF/OVMF_VARS_4M.ms.fd}
summary=${GITHUB_STEP_SUMMARY:-/dev/null}
image=ghcr.io/htcosta/quarkos
overlay=localhost/quarkos-baryon-e2e:latest

say() { printf '%s\n' "$*" | tee -a "$summary"; }

[ -w /dev/kvm ] || { echo "no /dev/kvm that this user may open" >&2; exit 1; }
sudo install -d -o "$(id -u)" -g "$(id -g)" "$work"
ctx=$work/context
payload=$ctx/payload
logs=$work/logs
rm -rf "$ctx" "$logs"
mkdir -p "$payload/tests" "$payload/data/pki" "$logs"
cd "$repo"

say "runner CPU: $(lscpu | sed -n 's/^Model name: *//p')"

echo "::group::The image of the channel"
digest=$(skopeo inspect --format '{{.Digest}}' "docker://$image:$channel")
release=$(skopeo inspect --format '{{index .Labels "org.opencontainers.image.version"}}' "docker://$image@$digest")
mise exec -- cosign verify --key "$here/keys/$key" --insecure-ignore-tlog=true "$image@$digest" >/dev/null
say "quarkos $channel, $mode mode: release $release, \`$image@$digest\`, signature verified"
echo "::endgroup::"

echo "::group::baryon and its tests"
VERSION=0.0.0-quarkos DIST="$work/dist" mise run package amd64
tar -xzf "$work/dist/baryon-0.0.0-quarkos-linux-amd64.tar.gz" -C "$work/dist"
mv "$work/dist/baryon-0.0.0-quarkos-linux-amd64" "$payload/package"
compile() { CGO_ENABLED=0 mise exec -- go test -c -tags "$1" -o "$payload/tests/$2.test" "$3"; }
compile e2e e2e ./test/e2e
for p in vm qemu image podman; do
	compile integration "$p" "./internal/$p"
done
compile integration,privileged netd ./internal/netd
compile privileged network ./internal/network
cp "$here/guest.sh" "$payload/guest.sh"

curl -fsSL -o "$payload/data/alpine.iso" https://dl-cdn.alpinelinux.org/alpine/v3.25/releases/x86_64/alpine-virt-3.25.1-x86_64.iso
echo "898a1dbca84095f8d154feb34c190d2e7d0c158057bf4013b41b666212d57352  $payload/data/alpine.iso" | sha256sum -c -

# A CA and a server certificate for 127.0.0.1, for the tests' own image server. The CA key never leaves this directory.
pki=$payload/data/pki
ec=(-newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes)
openssl req -x509 "${ec[@]}" -days 7 -subj '/CN=baryon e2e CA' -keyout "$work/ca.key" -out "$pki/ca.pem" \
	-addext basicConstraints=critical,CA:TRUE -addext keyUsage=critical,keyCertSign
openssl req "${ec[@]}" -subj /CN=127.0.0.1 -keyout "$pki/key.pem" -out "$work/server.csr"
printf 'subjectAltName=IP:127.0.0.1\nextendedKeyUsage=serverAuth\n' >"$work/server.ext"
openssl x509 -req -in "$work/server.csr" -CA "$pki/ca.pem" -CAkey "$work/ca.key" -CAcreateserial -days 7 \
	-extfile "$work/server.ext" -out "$pki/cert.pem"
chmod -R a+rX "$payload"
echo "::endgroup::"

echo "::group::The disk"
cp "$here/overlay/Containerfile" "$here/overlay/kargs.toml" "$here/overlay/baryon-e2e.service" "$ctx/"
sudo podman pull -q "$image@$digest"
sudo podman build --build-arg BASE="$image@$digest" -t "$overlay" "$ctx"
rm -f "$work/disk.img"
truncate -s 40G "$work/disk.img"
sudo podman run --rm --privileged --pid=host --security-opt label=disable \
	-v /dev:/dev -v /var/lib/containers:/var/lib/containers -v "$work":/data \
	"$overlay" bootc install to-disk --via-loopback --generic-image --filesystem btrfs /data/disk.img
sudo podman image rm -a -f >/dev/null
echo "::endgroup::"

cp "$vars" "$work/vars.fd"
: >"$logs/tests.log"
timeout 200m qemu-system-x86_64 \
	-machine q35,smm=on,accel=kvm -cpu host -smp "$(nproc)" -m 12G \
	-global driver=cfi.pflash01,property=secure,value=on \
	-drive if=pflash,format=raw,unit=0,readonly=on,file="$code" \
	-drive if=pflash,format=raw,unit=1,file="$work/vars.fd" \
	-drive file="$work/disk.img",format=raw,if=none,id=d0,cache=unsafe -device virtio-blk-pci,drive=d0,bootindex=0 \
	-nodefaults -no-user-config -display none -monitor none -device virtio-vga \
	-serial file:"$logs/serial.log" \
	-device virtio-serial-pci -chardev file,id=e2e,path="$logs/tests.log" -device virtserialport,chardev=e2e,name=org.baryon.e2e \
	-netdev user,id=n0 -device virtio-net-pci,netdev=n0 -device virtio-rng-pci \
	-smbios "type=11,value=io.systemd.credential:e2e.mode=$mode" \
	-no-reboot &
qemu=$!
tail -n +1 -f --pid="$qemu" "$logs/tests.log"
status=0
wait "$qemu" || status=$?

if [ "$status" = 0 ] && grep -q '^E2E-RESULT: PASS' "$logs/tests.log"; then
	say "passed"
	exit 0
fi
say "failed (QEMU exit status $status)"
grep -E '^(FAILED:|[[:space:]]*--- FAIL|E2E-RESULT)' "$logs/tests.log" | tee -a "$summary" || true
echo "::group::The end of the serial console"
tail -n 200 "$logs/serial.log"
echo "::endgroup::"
exit 1
