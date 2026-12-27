#!/bin/sh
# A CycloneDX SBOM for each tarball package.sh just built (syft reads the Go modules out of the binary), written next to
# it and listed with it in SHA256SUMS, so that one signature covers both.
#
#   packaging/sbom.sh [DIST]
set -eu

die() { echo "sbom.sh: $*" >&2; exit 1; }

cd "${1:-dist}" || die "no directory ${1:-dist}"
[ -f SHA256SUMS ] || die "no SHA256SUMS here: run packaging/package.sh first"
export SYFT_CHECK_FOR_APP_UPDATE=false

# A second run replaces the SBOMs of the first.
sed '/\.cdx\.json$/d' SHA256SUMS >SHA256SUMS.tmp
mv SHA256SUMS.tmp SHA256SUMS

tarballs=$(awk '{ print $2 }' SHA256SUMS)
[ -n "$tarballs" ] || die "SHA256SUMS lists no tarball"
for f in $tarballs; do
	name=${f%.tar.gz}
	version=${name#baryon-}
	out=$name.cdx.json
	syft scan "file:$f" -q --source-name "$name" --source-version "${version%-linux-*}" -o "cyclonedx-json=$out"
	grep -q '"stdlib"' "$out" || die "$out lists no Go standard library: syft did not read the binary"
	sha256sum "$out" >>SHA256SUMS
	echo "$PWD/$out"
done
