#!/bin/sh
# Builds simpleterm-hook for every system, with SHA256SUMS, into an empty folder (default: dist).
# The same commit gives the same files on any machine.
#   scripts/build-release.sh [folder]
set -eu
cd "$(dirname "$0")/.."
out=${1:-dist}
mkdir -p "$out"
[ -z "$(ls -A "$out")" ] || { echo "$out is not empty" >&2; exit 1; }
# The compiler go.mod names, and nothing of this machine's settings.
export GOTOOLCHAIN="go$(sed -n 's/^go //p' go.mod)" GOFLAGS= GOEXPERIMENT= CGO_ENABLED=0 GOAMD64=v1 GOARM=6 GO386=sse2 GOARM64=v8.0
for t in darwin/arm64 darwin/amd64 linux/arm64 linux/amd64 linux/arm linux/386 windows/arm64 windows/amd64 freebsd/amd64 openbsd/amd64; do
  os=${t%/*} arch=${t#*/} ext=
  [ "$os" = windows ] && ext=.exe
  GOOS=$os GOARCH=$arch go build -trimpath -buildvcs=false -ldflags='-s -w' -o "$out/simpleterm-hook-$os-$arch$ext" ./cmd/simpleterm-hook
done
cd "$out"
if command -v sha256sum >/dev/null; then sha256sum simpleterm-hook-* >SHA256SUMS; else shasum -a 256 simpleterm-hook-* >SHA256SUMS; fi
ls -l
cat SHA256SUMS
