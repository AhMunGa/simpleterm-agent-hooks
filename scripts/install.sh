#!/bin/sh
# Connects this user's coding agents with SimpleTerm: takes simpleterm-hook for this system from the
# GitHub release, checks its SHA-256 against the release's SHA256SUMS, has it put itself into
# ~/.simpleterm/bin and runs its setup, which puts SimpleTerm's own files into the folders of the
# agents that are here. `simpleterm-hook remove` takes them out again.
#   sh install.sh [version]      (default: the newest release)
set -eu

main() {
  base=${SIMPLETERM_HOOK_RELEASES:-https://github.com/AhMunGa/simpleterm-agent-hooks/releases}
  if [ -n "${1:-}" ]; then base=$base/download/v${1#v}; else base=$base/latest/download; fi
  os=$(uname -s | tr '[:upper:]' '[:lower:]') arch=$(uname -m)
  case $arch in
    x86_64 | amd64) arch=amd64 ;;
    arm64 | aarch64) arch=arm64 ;;
    armv6* | armv7* | armv8*) arch=arm ;;
    i?86) arch=386 ;;
  esac
  # A shell that runs translated on an Apple chip says x86_64.
  if [ "$os" = darwin ] && [ "$(sysctl -n hw.optional.arm64 2>/dev/null || :)" = 1 ]; then arch=arm64; fi
  name=simpleterm-hook-$os-$arch
  umask 077
  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT
  trap 'exit 1' HUP INT TERM
  get "$base/SHA256SUMS" "$tmp/SHA256SUMS" || fail "no release found at $base"
  want=$(awk -v n="$name" '$2 == n || $2 == "*" n { print $1; exit }' "$tmp/SHA256SUMS")
  [ -n "$want" ] || fail "the release has no program for $os-$arch"
  get "$base/$name" "$tmp/$name" || fail "could not download $name"
  [ "$(sum "$tmp/$name")" = "$want" ] || fail "the SHA-256 of $name does not match the release: not installed"
  chmod 700 "$tmp/$name"
  "$tmp/$name" self-update --install
  "$HOME/.simpleterm/bin/simpleterm-hook" setup
}

fail() {
  echo "simpleterm-hook: $1" >&2
  exit 1
}

get() {
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL -o "$2" "$1"
  elif command -v wget >/dev/null 2>&1; then
    wget -q -O "$2" "$1"
  elif command -v fetch >/dev/null 2>&1; then
    fetch -q -o "$2" "$1"
  else
    ftp -V -o "$2" "$1" # OpenBSD
  fi
}

sum() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | cut -d ' ' -f 1
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | cut -d ' ' -f 1
  else
    sha256 -q "$1" # the BSDs
  fi
}

main "$@"
