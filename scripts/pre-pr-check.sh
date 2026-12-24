#!/bin/sh
# What CI checks, here and first: a fault shows in seconds, not after the CI run (about 10 minutes).
#   scripts/pre-pr-check.sh          # the release rules (CHANGELOG.md, the versions), go vet, go test -race
#   scripts/pre-pr-check.sh --full   # and every case of tests/run_tests.py, as CI's test jobs (minutes)
# The release rules always run. Without --full, a change of docs only skips go vet and go test, as CI skips its test
# jobs for such a pull request: scripts/ci.py local decides, by CI's own list of docs, from where HEAD left origin/main
# (else its upstream) to the working tree; when git cannot tell, they run.
# .githooks/pre-push runs it before a push once it is on (git config core.hooksPath .githooks); AGENTS.md.
# go test -race needs a C compiler, as on CI; its results are cached, so a run after no Go change takes seconds.
set -eu
cd "$(dirname "$0")/.."
# git names the repository in the environment of its hooks. A test that starts git would work on that one instead of
# its own: tests have committed to the checkout that was being pushed.
unset $(git rev-parse --local-env-vars)
case "${1-}" in
  '') full= ;;
  --full) full=1 ;;
  *) echo "usage: scripts/pre-pr-check.sh [--full]" >&2; exit 2 ;;
esac
py=python3
command -v python3 >/dev/null 2>&1 || py=python
step() {
  echo "== $*"
  "$@" || { echo "pre-pr check: FAILED at: $*" >&2; exit 1; }
}
step "$py" -I scripts/release-check.py
if [ -z "$full" ]; then
  scope=$("$py" -I scripts/ci.py local) || scope=
  [ -z "$scope" ] || echo "$scope"
  case "$scope" in
    code=false:*) echo "pre-pr check: ok (docs only)"; exit 0 ;;
  esac
fi
step go vet ./...
step go test -race ./...
[ -z "$full" ] || step "$py" -I -u tests/run_tests.py --jobs 4
echo "pre-pr check: ok"
