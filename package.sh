#!/bin/sh
# Build static, musl-clean binaries (CGO_ENABLED=0 -tags goolm — pure-Go olm + pure-Go SQLite, so the
# binary doesn't even link libc) and bundle each with manifest.json into an installable archive:
#   matrix-<arch>.tar.gz   (matrix/{stoandl-matrix, manifest.json})
#
# Then, on the machine running stoandl (pick the arch):
#   stoandl ext install matrix-arm64.tar.gz   # phone (Plasma Mobile / postmarketOS)
#   stoandl ext install matrix-amd64.tar.gz   # desktop
#
# Needs the Go toolchain (go >= 1.25) on PATH. The `-tags goolm` is REQUIRED: without it the build pulls
# in cgo libolm and is neither static nor musl-clean.
set -e
here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
cd "$here"

build() {
	arch=$1
	echo "Building matrix ($arch, static + goolm)…"
	out=$(mktemp -d)
	mkdir "$out/matrix"
	CGO_ENABLED=0 GOOS=linux GOARCH="$arch" \
		go build -tags goolm -trimpath -ldflags="-s -w" -o "$out/matrix/stoandl-matrix" .
	# Sanity-check it really is static (no dynamic section).
	if command -v readelf >/dev/null 2>&1; then
		if readelf -d "$out/matrix/stoandl-matrix" 2>/dev/null | grep -q 'NEEDED'; then
			echo "  WARNING: binary has dynamic dependencies — did the goolm tag get dropped?" >&2
		fi
	fi
	cp manifest.json config.example "$out/matrix/"
	tar czf "$here/matrix-$arch.tar.gz" -C "$out" matrix
	rm -rf "$out"
	echo "  → matrix-$arch.tar.gz"
}

if [ "$#" -gt 0 ]; then
	for a in "$@"; do build "$a"; done
else
	build arm64
	build amd64
fi

echo
echo "Install it on the stoandl host:  stoandl ext install matrix-<arch>.tar.gz"
echo "Then (cd ~/.config/stoandl/ext/matrix && cp config.example config && edit it), and: stoandl ext restart matrix"
