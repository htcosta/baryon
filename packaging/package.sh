#!/bin/sh
# Build the release tarballs: dist/baryon-VERSION-linux-ARCH.tar.gz for each ARCH (amd64 and arm64 unless given), and
# dist/SHA256SUMS over them.
#
#   packaging/package.sh VERSION [ARCH...]
#
# Each tarball unpacks into baryon-VERSION-linux-ARCH/ with the static binary (bin/bn), the install script and the
# units it installs (packaging/), a top-level install.sh that runs it, and the README, licence, docs and third-party notices. So
# on the target host: tar -xzf baryon-*.tar.gz && cd baryon-*/ && sudo ./install.sh --user-mode (or without it, for a server)
# The tarball is reproducible: the same commit and VERSION give the same bytes. That needs GNU tar, and the script refuses
# to build without it rather than make a release whose checksum differs from build to build; BARYON_ALLOW_NONREPRODUCIBLE=1
# (for a local build on a host with another tar, never for a release) builds anyway.
set -eu
umask 022 # the modes in the tarball do not depend on whoever builds it

die() { echo "package.sh: $*" >&2; exit 1; }

[ $# -ge 1 ] || die "usage: package.sh VERSION [ARCH...]"
version=$1
shift
case $version in
'' | *[!A-Za-z0-9._-]*) die "VERSION may only contain letters, digits, '.', '_' and '-': got '$version'" ;;
esac
[ $# -gt 0 ] || set -- amd64 arm64

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"
out=${DIST:-$root/dist}
mkdir -p "$out"

# Files carry the commit's time, not the build's.
epoch=${SOURCE_DATE_EPOCH:-$(git log -1 --format=%ct 2>/dev/null || echo 0)}
gnutar=0
tar --version 2>/dev/null | grep -q GNU && gnutar=1
[ "$gnutar" = 1 ] || [ "${BARYON_ALLOW_NONREPRODUCIBLE:-}" = 1 ] ||
	die "GNU tar is needed for a reproducible tarball (macOS: brew install gnu-tar); BARYON_ALLOW_NONREPRODUCIBLE=1 builds without, for local use"
built=

for arch in "$@"; do
	case $arch in amd64 | arm64) ;; *) die "unsupported ARCH '$arch' (amd64 or arm64)" ;; esac
	name=baryon-$version-linux-$arch
	work=$(mktemp -d)
	trap 'rm -rf "$work"' EXIT
	d=$work/$name
	mkdir -p "$d/bin" "$d/packaging" "$d/docs"

	CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -ldflags "-s -w -X main.version=$version" -o "$d/bin/bn" ./cmd/bn
	install -m 0755 packaging/install.sh "$d/packaging/install.sh"
	mkdir -p "$d/packaging/user"
	for u in baryon.service baryon-netd.service baryon-netd.socket user/baryon.service user/baryon.socket; do
		install -m 0644 "packaging/$u" "$d/packaging/$u"
	done
	cp README.md LICENSE NOTICE CHANGELOG.md THIRD_PARTY_NOTICES "$d/"
	cp docs/*.md "$d/docs/"
	cp -R docs/assets docs/spikes "$d/docs/"
	# `./install.sh` from the unpacked directory, without having to know about packaging/.
	# shellcheck disable=SC2016 # the $ are for the script that is written, not for this one
	printf '#!/bin/sh\nexec "$(dirname "$0")/packaging/install.sh" "$@"\n' >"$d/install.sh"
	chmod 0755 "$d/install.sh"

	if [ "$gnutar" = 1 ]; then
		tar --sort=name --mtime="@$epoch" --owner=0 --group=0 --numeric-owner -C "$work" -cf - "$name"
	else
		tar -C "$work" -cf - "$name"
	fi | gzip -n -9 >"$out/$name.tar.gz"
	rm -rf "$work"
	trap - EXIT
	built="$built $name.tar.gz"
	echo "$out/$name.tar.gz"
done

# Only what was built now: tarballs of other versions left in the directory are not vouched for.
# shellcheck disable=SC2086 # the names are made of safe characters (VERSION is checked above)
(cd "$out" && sha256sum $built >SHA256SUMS)
echo "$out/SHA256SUMS"
