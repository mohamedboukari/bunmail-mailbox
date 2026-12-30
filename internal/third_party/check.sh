#!/usr/bin/env bash
# Checks that go-imap/ is exactly the release plus go-imap.patch, without the
# tests, sample programs and CI files of the release. With "update",
# it writes the patch from go-imap/ instead.
set -euo pipefail

module=github.com/emersion/go-imap/v2
version=v2.0.0-beta.10

cd "$(dirname "$0")"
here=$PWD
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# Outside of our module, so that go downloads the release and not our copy. Go
# checks it against the public checksum database.
cd "$work"
release=$(GOFLAGS='' go mod download -json "$module@$version" | sed -n 's/^\t"Dir": "\(.*\)",$/\1/p')
[ -n "$release" ] || { echo "cannot find $module@$version" >&2; exit 1; }
cp -R "$release" a
chmod -R u+w a
find a -name '*_test.go' -delete
rm -r a/cmd a/.github a/.build.yml
cp -R "$here/go-imap" b

if [ "${1:-}" = update ]; then
	# No dates, so the same change always gives the same patch.
	diff -ruN a b | sed -E -e '/^diff /d' -e "s/^((---|\+\+\+) [^[:space:]]+)[[:space:]].*/\1/" >"$here/go-imap.patch" || true
	echo "go-imap.patch written"
	exit 0
fi

patch -d a -p1 --quiet <"$here/go-imap.patch"
find a -name '*.orig' -delete
if ! diff -r a b; then
	echo "go-imap/ is not $version plus go-imap.patch, see internal/third_party/README.md" >&2
	exit 1
fi
echo "go-imap/ is $version plus go-imap.patch"
