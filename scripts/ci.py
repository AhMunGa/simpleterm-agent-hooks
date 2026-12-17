#!/usr/bin/env python3
"""CI's own two decisions (.github/workflows/test.yml): which jobs a change needs, and whether the run passed.

  python3 -I scripts/ci.py changes             # the changes job: code=true|false to $GITHUB_OUTPUT
  python3 -I scripts/ci.py ok go hooks build   # the ci-ok job: the run's verdict from $NEEDS, exit 1 on a fault

A pull request that changes only docs (DOC_FILES, DOC_DIRS) gets code=false: its run skips the Go, hooks and build
jobs, whose minutes on 3 systems tell nothing about a text, and still runs the release rules (scripts/release-check.py,
which checks CHANGELOG.md) in seconds. Any other file, a push to main and a run by hand get code=true, and so does a
pull request whose files git does not tell. ci-ok passes only when every job it needs passed, or was skipped (the jobs
named after `ok`) in a code=false run; a failed or cancelled job, or one skipped otherwise, fails it. So ci-ok is the
one check to require on main: it is there and decided on every run, docs-only or not. tests/run_tests.py tests both
(t_ci_gate). Python 3.7 or later, standard library only.
"""
import argparse
import json
import os
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent

# What a pull request may change and still skip the Go, hooks and build jobs: files none of them builds or reads.
# CHANGELOG.md is one: the release-check job, which every run has, checks it.
DOC_FILES = ("README.md", "AGENTS.md", "CLAUDE.md", "CHANGELOG.md")
DOC_DIRS = ("docs/",)


def is_doc(path):
    """A path as git names it (from the repository's root, with /) that is a doc."""
    return path in DOC_FILES or path.startswith(DOC_DIRS)


def changed_files(root=ROOT):
    """The files a pull request changes, or None when git does not tell. On a pull request actions/checkout leaves its
    merge commit, and fetch-depth 2 brings its parents: HEAD^1 is the base branch as it is now, so HEAD^1..HEAD is what
    merging the request changes (and not what the base did since the request branched). A rename counts as both its
    paths, so a file moved into docs/ still names where it came from."""
    def git(*args):
        p = subprocess.run(["git", "-C", str(root)] + list(args), stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        if p.returncode != 0:
            raise OSError(p.stderr.decode("utf-8", "replace").strip())
        return p.stdout.decode("utf-8", "replace")

    try:
        if len(git("rev-list", "--parents", "-n", "1", "HEAD").split()) != 3:
            return None
        names = git("diff", "--name-only", "--no-renames", "-z", "HEAD^1", "HEAD")
    except OSError:
        return None
    return [n for n in names.split("\0") if n]


def some(names, n=5):
    return ", ".join(names[:n]) + (" and %d more" % (len(names) - n) if len(names) > n else "")


def needs_code(event, files):
    """(code, why): code is False, and the Go, hooks and build jobs are skipped, only for a pull request whose every
    changed file is a doc. `event` is $GITHUB_EVENT_NAME, `files` changed_files() (None: not known)."""
    if event != "pull_request":
        return True, "a %s run: every job runs" % (event or "local")
    if files is None:
        return True, "git did not tell the pull request's files (no merge commit at HEAD): every job runs"
    if not files:
        return True, "git names no changed file: every job runs"
    code = [f for f in files if not is_doc(f)]
    if code:
        return True, "%d of %d changed files are not docs (%s): every job runs" % (len(code), len(files), some(code))
    return False, "only docs changed (%s): go, hooks and build are skipped" % some(files)


def gate_faults(needs, skippable):
    """What fails the run, one line per job, [] when it passes. `needs` is the ci-ok job's needs context
    ({job: {"result": ..., "outputs": {...}}}); a job named in `skippable` may have been skipped, and only when the
    changes job succeeded with code=false. Anything else fails: a failed or cancelled job, a skip of a job not named or
    in a code=true run, and a changes job that failed or said neither true nor false."""
    faults = []
    changes = needs.get("changes")
    code = ((changes or {}).get("outputs") or {}).get("code")
    if changes is None:
        faults.append("changes: not a job ci-ok needs, so nothing says what may be skipped")
    elif changes.get("result") == "success" and code not in ("true", "false"):
        faults.append("changes: code=%r, neither true nor false" % code)
    for job in skippable:
        if job not in needs:
            faults.append("%s: named as skippable, but not a job ci-ok needs" % job)
    docs_only = changes is not None and changes.get("result") == "success" and code == "false"
    for job in sorted(needs):
        result = needs[job].get("result")
        if result == "success" or (result == "skipped" and job in skippable and docs_only):
            continue
        if result == "skipped":
            result += " (and the change is not docs only)" if job in skippable else " (a job that always runs)"
        faults.append("%s: %s" % (job, result))
    return faults


def cmd_changes(root):
    event = os.environ.get("GITHUB_EVENT_NAME", "")
    files = changed_files(root) if event == "pull_request" else None
    code, why = needs_code(event, files)
    value = "true" if code else "false"
    print("code=%s: %s" % (value, why))
    for f in (files or [])[:200]:
        print("  %s %s" % ("doc " if is_doc(f) else "code", f))
    out = os.environ.get("GITHUB_OUTPUT")
    if out:
        with open(out, "a", encoding="utf-8") as fh:
            fh.write("code=%s\n" % value)
    return 0


def cmd_ok(skippable):
    try:
        needs = json.loads(os.environ.get("NEEDS") or "null")
    except ValueError:
        needs = None
    if not isinstance(needs, dict) or not all(isinstance(v, dict) for v in needs.values()):
        print("ci-ok: 1 fault\n  NEEDS is not the needs context as a JSON object (NEEDS: ${{ toJSON(needs) }})")
        return 1
    for job in sorted(needs):
        code = ((needs[job].get("outputs") or {}).get("code")) if job == "changes" else None
        print("%s: %s%s" % (job, needs[job].get("result"), ", code=%s" % code if code is not None else ""))
    faults = gate_faults(needs, skippable)
    if faults:
        print("ci-ok: %d fault%s" % (len(faults), "" if len(faults) == 1 else "s"))
        for f in faults:
            print("  " + f)
        return 1
    skipped = [j for j in sorted(needs) if needs[j].get("result") == "skipped"]
    print("ci-ok: ok" + (" (docs only: %s skipped)" % ", ".join(skipped) if skipped else ""))
    return 0


def main(argv=None):
    ap = argparse.ArgumentParser(description="CI's decisions: which jobs a change needs (changes), and the verdict (ok).")
    sub = ap.add_subparsers(dest="cmd")
    c = sub.add_parser("changes", help="code=true|false to $GITHUB_OUTPUT: false only for a docs-only pull request")
    c.add_argument("--root", default=str(ROOT), help="the checkout (default: this one)")
    o = sub.add_parser("ok", help="the run's verdict from $NEEDS (toJSON(needs)); exit 1 on a fault")
    o.add_argument("skippable", nargs="*", help="the jobs a docs-only pull request skips")
    args = ap.parse_args(argv)
    if args.cmd == "changes":
        return cmd_changes(args.root)
    if args.cmd == "ok":
        return cmd_ok(args.skippable)
    ap.print_usage(sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main())
