#!/bin/sh
# Build the release archives into dist/ (`make dist VERSION=v1.2.3`):
#
#   dist/jackstay_<version>_<os>_<arch>.tar.gz   for linux and darwin, amd64 and arm64
#   dist/SHA256SUMS                              `sha256sum -c` and `shasum -a 256 -c` read it
#
# Each archive holds one directory of the same name with jackstay,
# LICENSE, README.md and CHANGELOG.md. The release workflow
# (.github/workflows/release.yml) runs this on a tag; docs/releasing.md
# says how to check it locally.
#
# Reproducible as far as the tools allow: the binaries are built with
# -trimpath and CGO off, so the same commit and Go version give the same
# bytes; the archives list their entries in a fixed order, with owner
# root (0), fixed modes and every mtime set to SOURCE_DATE_EPOCH (the
# commit time of HEAD unless set), in ustar format, and gzip leaves out
# the name and time. GNU tar with GNU gzip (Linux) and bsdtar with
# Apple's gzip (macOS) compress differently, so the archives match from
# run to run on one kind of machine, not between the two.
set -eu

fail() { echo "dist: $*" >&2; exit 1; }

root=$(cd "$(dirname "$0")/.." && pwd -P)
cd "$root"

version=${VERSION:-}
[ -n "$version" ] || fail "VERSION is required, like: make dist VERSION=v1.2.3"
# v<major>.<minor>.<patch>, an optional -suffix of letters, digits, dots
# and hyphens, nothing else (no build metadata, no leading zeros).
if ! printf '%s\n' "$version" | grep -Eq '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z][0-9A-Za-z.-]*)?$'; then
	fail "VERSION must look like v1.2.3 or v1.2.3-rc.1, not: $version"
fi
[ "$(printf '%s\n' "$version" | wc -l | tr -d ' ')" = 1 ] || fail "VERSION must be one line"

epoch=${SOURCE_DATE_EPOCH:-}
if [ -z "$epoch" ]; then
	epoch=$(git log -1 --format=%ct 2>/dev/null) || fail "cannot read HEAD's commit time; set SOURCE_DATE_EPOCH"
fi
case $epoch in '' | *[!0-9]*) fail "SOURCE_DATE_EPOCH must be seconds since 1970, not: $epoch" ;; esac

# touch -t wants [[CC]YY]MMDDhhmm[.SS]; GNU date reads @<epoch>, BSD date -r.
if date -u -d "@0" >/dev/null 2>&1; then
	stamp=$(date -u -d "@$epoch" +%Y%m%d%H%M.%S)
else
	stamp=$(date -u -r "$epoch" +%Y%m%d%H%M.%S)
fi

if command -v sha256sum >/dev/null 2>&1; then
	sum() { sha256sum "$@"; }
elif command -v shasum >/dev/null 2>&1; then
	sum() { shasum -a 256 "$@"; }
else
	fail "need sha256sum or shasum"
fi

# Owner, metadata and order options differ between GNU tar and bsdtar.
case $(tar --version 2>/dev/null | head -n 1) in
*"GNU tar"*)
	tarflags="--format=ustar --no-recursion --owner=root:0 --group=root:0 --mtime=@$epoch"
	;;
*bsdtar*)
	tarflags="--format=ustar --no-recursion --uid 0 --uname root --gid 0 --gname root --no-mac-metadata --no-xattrs --no-acls --no-fflags"
	;;
*) fail "need GNU tar or bsdtar; found: $(tar --version 2>&1 | head -n 1)" ;;
esac
# Apple's tar would otherwise add ._ files for extended attributes.
COPYFILE_DISABLE=1
export COPYFILE_DISABLE

for f in LICENSE README.md CHANGELOG.md; do
	[ -f "$f" ] || fail "missing $f"
done

rm -rf dist
mkdir dist
stage=$(mktemp -d "${TMPDIR:-/tmp}/jackstay-dist.XXXXXX")
trap 'rm -rf "$stage"' EXIT
trap 'exit 1' INT TERM

hostos=$(go env GOHOSTOS)
hostarch=$(go env GOHOSTARCH)
for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do
	os=${target%/*}
	arch=${target#*/}
	name="jackstay_${version}_${os}_${arch}"
	dir="$stage/$name"
	mkdir "$dir"
	echo "dist: building $name"
	GOOS=$os GOARCH=$arch CGO_ENABLED=0 go build -trimpath \
		-ldflags "-s -w -X main.version=$version" -o "$dir/jackstay" ./cmd/jackstay
	if [ "$os/$arch" = "$hostos/$hostarch" ]; then
		got=$("$dir/jackstay" version)
		case $got in "jackstay $version "*) ;; *) fail "$name reports the wrong version: $got" ;; esac
	fi
	cp LICENSE README.md CHANGELOG.md "$dir/"
	chmod 0755 "$dir" "$dir/jackstay"
	chmod 0644 "$dir/LICENSE" "$dir/README.md" "$dir/CHANGELOG.md"
	TZ=UTC0 touch -t "$stamp" "$dir" "$dir/jackstay" "$dir/LICENSE" "$dir/README.md" "$dir/CHANGELOG.md"
	# Entries named one by one, sorted bytewise, so no directory order leaks in.
	# shellcheck disable=SC2086 # tarflags is a list of options
	(cd "$stage" && tar -c -f - $tarflags \
		"$name" "$name/CHANGELOG.md" "$name/LICENSE" "$name/README.md" "$name/jackstay") |
		gzip -n -9 >"dist/$name.tar.gz"
done

(cd dist && LC_ALL=C ls jackstay_*.tar.gz | while read -r f; do sum "$f"; done) >"$stage/SHA256SUMS"
mv "$stage/SHA256SUMS" dist/SHA256SUMS
echo "dist: wrote $(ls dist | wc -l | tr -d ' ') files to dist/:"
cat dist/SHA256SUMS
