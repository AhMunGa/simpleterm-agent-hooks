#!/bin/sh
# Every check on this Mac, told to GitHub as the commit status "macos": ci-ok asks it of a pull request's commit, and
# release-binaries.yml of a tag's (scripts/ci.py mac). GitHub often has no macOS machine for this account, so nothing
# waits for one.
#   scripts/mac-check.sh          # scripts/pre-pr-check.sh --full on HEAD (minutes), then the status
#   scripts/mac-check.sh --tell   # the status alone, for a HEAD that passed here before it was pushed
# It checks a commit, so the working tree has to be clean, and stay so.
set -eu
cd "$(dirname "$0")/.."
say() { echo "mac-check: $*" >&2; }
[ "$(uname -s)" = Darwin ] || { say "this is no Mac"; exit 2; }
head=$(git rev-parse HEAD)
record=$(git rev-parse --git-path mac-check)
case "${1-}" in
  '')
    [ -z "$(git status --porcelain)" ] || { say "commit the changes first: a commit is what passes"; exit 1; }
    scripts/pre-pr-check.sh --full
    [ "$(git rev-parse HEAD)" = "$head" ] && [ -z "$(git status --porcelain)" ] || {
      say "the checkout changed while the tests ran: run it again"; exit 1; }
    echo "$head" >"$record"
    ;;
  --tell)
    [ "$(cat "$record" 2>/dev/null)" = "$head" ] || {
      say "$head has not passed here: run scripts/mac-check.sh"; exit 1; }
    ;;
  *) echo "usage: scripts/mac-check.sh [--tell]" >&2; exit 2 ;;
esac
if gh api -X POST "repos/{owner}/{repo}/statuses/$head" -f state=success -f context=macos \
  -f description="every check passed on macOS $(sw_vers -productVersion), $(uname -m)" >/dev/null; then
  echo "mac-check: ok, told of $head"
else
  say "passed, but GitHub does not know $head: push it, then scripts/mac-check.sh --tell"
  exit 1
fi
