#!/usr/bin/env python3
"""CI's own two decisions (.github/workflows/test.yml): which jobs a change needs, and whether the run passed.

  python3 -I scripts/ci.py changes             # the changes job: code=true|false to $GITHUB_OUTPUT
  python3 -I scripts/ci.py ok test build       # the ci-ok job: the run's verdict from $NEEDS, exit 1 on a fault
  python3 -I scripts/ci.py mac                 # a commit's statuses on stdin: exit 1 without a pass on a Mac
  python3 -I scripts/ci.py local               # scripts/pre-pr-check.sh: code=true|false for a push from here

A pull request that changes only docs (DOC_FILES, DOC_DIRS) gets code=false: its run skips the test and build jobs,
whose minutes on 2 systems tell nothing about a text, and still runs the release rules (scripts/release-check.py,
which checks CHANGELOG.md) in seconds. Any other file, a push to main and a run by hand get code=true, and so does a
pull request whose files git does not tell. ci-ok passes only when every job it needs passed, or was skipped (the jobs
named after `ok`) in a code=false run; a failed or cancelled job, or one skipped otherwise, fails it. So ci-ok is the
one check to require on main: it is there and decided on every run, docs-only or not. macOS is no job it needs: it asks
for the commit status MAC_CONTEXT instead (`mac`), which scripts/mac-check.sh sets after every check passed on a Mac;
release-binaries.yml asks the same of a tag's commit. `local` makes the first decision
for a push, by the same docs (is_doc): code=false lets scripts/pre-pr-check.sh skip go vet and go test, as CI skips
its test jobs. tests/run_tests.py tests them (t_ci_gate). Python 3.7 or later, standard library only.
"""
import argparse
import json
import os
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent

# What a pull request may change and still skip the test and build jobs: files neither of them builds or reads.
# CHANGELOG.md is one: the release-check job, which every run has, checks it.
DOC_FILES = ("README.md", "AGENTS.md", "CLAUDE.md", "CHANGELOG.md")
DOC_DIRS = ("docs/",)


def is_doc(path):
    """A path as git names it (from the repository's root, with /) that is a doc."""
    return path in DOC_FILES or path.startswith(DOC_DIRS)


def git_in(root):
    """git -C root, its output as text; OSError when it fails or is not there."""
    def git(*args):
        p = subprocess.run(["git", "-C", str(root)] + list(args), stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        if p.returncode != 0:
            raise OSError(p.stderr.decode("utf-8", "replace").strip())
        return p.stdout.decode("utf-8", "replace")
    return git


def changed_files(root=ROOT):
    """The files a pull request changes, or None when git does not tell. On a pull request actions/checkout leaves its
    merge commit, and fetch-depth 2 brings its parents: HEAD^1 is the base branch as it is now, so HEAD^1..HEAD is what
    merging the request changes (and not what the base did since the request branched). A rename counts as both its
    paths, so a file moved into docs/ still names where it came from."""
    git = git_in(root)
    try:
        if len(git("rev-list", "--parents", "-n", "1", "HEAD").split()) != 3:
            return None
        names = git("diff", "--name-only", "--no-renames", "-z", "HEAD^1", "HEAD")
    except OSError:
        return None
    return [n for n in names.split("\0") if n]


def some(names, n=5):
    return ", ".join(names[:n]) + (" and %d more" % (len(names) - n) if len(names) > n else "")


def files_need_code(files, skipped, run):
    """(code, why) for changed files git named: code is False only when there is one at least and every one is a doc.
    `skipped` says what code=False leaves out, `run` what code=True runs."""
    if not files:
        return True, "git names no changed file: " + run
    code = [f for f in files if not is_doc(f)]
    if code:
        return True, "%d of %d changed files are not docs (%s): %s" % (len(code), len(files), some(code), run)
    return False, "only docs changed (%s): %s" % (some(files), skipped)


def needs_code(event, files):
    """(code, why): code is False, and the test and build jobs are skipped, only for a pull request whose every
    changed file is a doc. `event` is $GITHUB_EVENT_NAME, `files` changed_files() (None: not known)."""
    if event != "pull_request":
        return True, "a %s run: every job runs" % (event or "local")
    if files is None:
        return True, "git did not tell the pull request's files (no merge commit at HEAD): every job runs"
    return files_need_code(files, "test and build are skipped", "every job runs")


LOCAL_BASES = ("origin/main", "@{upstream}")


def pushed_files(root=ROOT, bases=LOCAL_BASES):
    """The files a push from the checkout at root may change, or None when git does not tell: from where HEAD left the
    first of `bases` that git knows (origin/main, else the branch's upstream) to the working tree, files not committed
    or not tracked included, as scripts/pre-pr-check.sh checks the working tree. A rename counts as both its paths."""
    git = git_in(root)
    for base in bases:
        try:
            fork = git("merge-base", "HEAD", base).strip()
            names = (git("diff", "--name-only", "--no-renames", "-z", fork) +
                     git("ls-files", "--others", "--exclude-standard", "--full-name", "-z"))
        except OSError:
            continue
        return sorted(set(n for n in names.split("\0") if n))
    return None


def local_needs_code(files):
    """(code, why) for a push: code is False, and scripts/pre-pr-check.sh skips go vet and go test, only when every
    file of pushed_files() is a doc; files None (git did not tell) runs them."""
    if files is None:
        return True, "git did not tell what a push changes (no origin/main, no upstream): go vet and go test run"
    return files_need_code(files, "go vet and go test are skipped", "go vet and go test run")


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


MAC_CONTEXT = "macos"


def mac_fault(status):
    """Why a commit has no pass on a Mac, None when it has: `status` is GitHub's combined status of it (the newest of
    each context)."""
    if not isinstance(status, dict) or not isinstance(status.get("statuses"), list):
        return "GitHub did not tell the commit's statuses"
    for one in status["statuses"]:
        if isinstance(one, dict) and one.get("context") == MAC_CONTEXT:
            return None if one.get("state") == "success" else "the status %s is %s" % (MAC_CONTEXT, one.get("state"))
    return "no status %s" % MAC_CONTEXT


def cmd_mac():
    try:
        status = json.load(sys.stdin)
    except ValueError:
        status = None
    fault = mac_fault(status)
    if fault:
        print("macOS: %s\n  On a Mac, at this commit: scripts/mac-check.sh (after a push of a commit that passed: --tell), "
              "then run this job again." % fault)
        return 1
    print("macOS: ok")
    return 0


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


def cmd_local(root):
    code, why = local_needs_code(pushed_files(root))
    print("code=%s: %s" % ("true" if code else "false", why))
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
    sub.add_parser("mac", help="a commit's combined status on stdin: exit 1 without a pass on a Mac")
    lo = sub.add_parser("local", help="code=true|false for a push from here: false only when it changes docs alone")
    lo.add_argument("--root", default=str(ROOT), help="the checkout (default: this one)")
    args = ap.parse_args(argv)
    if args.cmd == "changes":
        return cmd_changes(args.root)
    if args.cmd == "local":
        return cmd_local(args.root)
    if args.cmd == "ok":
        return cmd_ok(args.skippable)
    if args.cmd == "mac":
        return cmd_mac()
    ap.print_usage(sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main())
