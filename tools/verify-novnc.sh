#!/bin/sh
# Check the embedded noVNC files against the upstream release they claim to be (internal/vnc/novnc/SOURCE.txt): download
# the source archive, check it against the SHA-256 recorded there, and compare every file we ship with the archive's copy.
# Needs network. Run it when noVNC is updated, and now and then: `mise run verify-novnc`.
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
dir=$root/internal/vnc/novnc
url=$(sed -n 's|^Source archive: *||p' "$dir/SOURCE.txt")
want=$(sed -n 's|^Archive SHA-256: *||p' "$dir/SOURCE.txt")
case $url in https://github.com/novnc/noVNC/archive/refs/tags/v*.tar.gz) ;; *) echo "verify-novnc: unexpected source URL '$url'" >&2; exit 1 ;; esac
case $want in [0-9a-f][0-9a-f]*) [ ${#want} -eq 64 ] || { echo "verify-novnc: SOURCE.txt has no SHA-256" >&2; exit 1; } ;; *) echo "verify-novnc: SOURCE.txt has no SHA-256" >&2; exit 1 ;; esac

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
curl -fsSL --retry 3 -o "$work/noVNC.tar.gz" "$url"
got=$(sha256sum "$work/noVNC.tar.gz" | cut -d' ' -f1)
[ "$got" = "$want" ] || { echo "verify-novnc: the archive is $got, SOURCE.txt says $want" >&2; exit 1; }
mkdir "$work/up"
tar -xzf "$work/noVNC.tar.gz" -C "$work/up" --strip-components=1

bad=0
for f in vnc_lite.html $(cd "$dir" && find core vendor -type f | sort); do
	case $f in vendor/pako/README*) continue ;; esac
	if ! cmp -s "$dir/$f" "$work/up/$f"; then echo "verify-novnc: $f differs from upstream" >&2; bad=1; fi
done
# nothing may be missing from what we ship either: every upstream file of the directories we took must be here
for f in $(cd "$work/up" && find core vendor/pako -type f | sort); do
	case $f in vendor/pako/README*) continue ;; esac
	[ -f "$dir/$f" ] || { echo "verify-novnc: $f is upstream but not shipped" >&2; bad=1; }
done
[ "$bad" = 0 ] || exit 1
echo "verify-novnc: the embedded files are those of $(basename "$url")"
