#!/usr/bin/env python3
"""What keeps this checkout from a release: the versions of the program and the manifests, and CHANGELOG.md.

  python3 -I scripts/release-check.py            # the rules, for the version of internal/version/version.go
  python3 -I scripts/release-check.py v0.17.0    # and the tag to push names that version

Each fault is one line that names the file, the line and the fix; any fault exits 1. It takes well under a second.
release-binaries.yml runs it on a pushed tag before it builds anything, so a tag whose version has no notes in
CHANGELOG.md is not released; test.yml's release-check job runs it on every run, docs-only pull requests
too, and scripts/pre-pr-check.sh before a push; tests/run_tests.py tests the rules (t_versions_rule,
t_changelog_rule, t_release_check) and keeps the checkout to them. Python 3.7 or later, standard library only.
"""
import argparse
import datetime
import importlib.util
import json
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent


def script(name):
    """scripts/<name>.py as a module (a hyphen keeps it from an import statement)."""
    spec = importlib.util.spec_from_file_location(name.replace("-", "_"), str(Path(__file__).resolve().parent / (name + ".py")))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


RN = script("release-notes")


# --- the versions: the manifests name one plugin version, never above the program's ---

MANIFESTS = ["plugins/simpleterm/.claude-plugin/plugin.json", "plugins/simpleterm/.codex-plugin/plugin.json",
             "plugins/antigravity/plugin.json", "plugins/opencode/package.json", "plugins/copilot/plugin.json"]


def engine_version(root=ROOT):
    """The program's release: the version of internal/version/version.go."""
    m = re.search(r'Version = "([^"]+)"', (Path(root) / "internal" / "version" / "version.go").read_text(encoding="utf-8"))
    if not m:
        raise ValueError("internal/version/version.go names no Version")
    return m.group(1)


SEMVER = re.compile(r"^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)"
                    r"(?:-((?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*))*))?"
                    r"(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$")


def semver_key(v):
    """A key that sorts versions as SemVer 2.0 does (build metadata left out), or None for no version: 0.10.0 is above
    0.9.0, and 1.0.0-rc.10 above 1.0.0-rc.2 and below 1.0.0."""
    m = SEMVER.match(v) if isinstance(v, str) else None
    if not m:
        return None
    pre = m.group(4)
    tail = (1,) if pre is None else (0,) + tuple((0, int(p), "") if p.isdigit() else (1, 0, p) for p in pre.split("."))
    return (int(m.group(1)), int(m.group(2)), int(m.group(3)), tail)


def version_faults(program, manifests):
    """What breaks the release rule (SimpleTerm if/hook-binary#deploy) for the program's version and {manifest: version}:
    the manifests name one plugin version, never above the program's. A release of the program alone raises only
    version.go; a release of the plugins raises the manifests to the program's version."""
    faults = []
    top = semver_key(program)
    if top is None:
        faults.append("internal/version/version.go has version %r, not a SemVer version" % (program,))
    faults += ["%s has version %r, not a SemVer version" % (m, v) for m, v in manifests.items() if semver_key(v) is None]
    if len(set(manifests.values())) > 1:
        faults.append("the manifests differ: " + ", ".join("%s %s" % (m, v) for m, v in manifests.items()))
    if top is not None:
        faults += ["%s has version %s, above the program's %s" % (m, v, program) for m, v in manifests.items()
                   if semver_key(v) is not None and semver_key(v) > top]
    return faults


def versions_check(root=ROOT):
    """The manifests agree and are at most the program's release: the app pins the program on its own."""
    return version_faults(engine_version(root), {m: json.loads((Path(root) / m).read_text(encoding="utf-8")).get("version")
                                                 for m in MANIFESTS})


# --- CHANGELOG.md: a release's notes, one line per change, for the people who use the hooks ---

CHANGELOG_RULE_FROM = "0.12.0"  # the sections of this version and later keep the rule; the older ones stay as written
CHANGELOG_ITEM_MAX = 160  # characters of a bullet as a person reads it (changelog_read)
CHANGELOG_RULE = ("one bullet per feature or fix, on one line, that alone tells a person what was added or fixed "
                  "(the top of CHANGELOG.md; README.md, \"Releasing\")")
CHANGELOG_RELEASE = re.compile(r"^## (?:(\S+) - (\d{4}-\d{2}-\d{2})|Unreleased)$")
CHANGELOG_VAGUE = (r"(?:(?:minor|small|various|some|misc(?:ellaneous)?|other|general|bug|stability|performance)\s+)*"
                   r"(?:fix(?:es)?|improvements?|changes?|updates?|tweaks?|clean-?ups?|refactor(?:ing)?|polish)")
CHANGELOG_EMPTY = re.compile(r"^(?:see changelog(?:\.md)?|tbd|todo|wip|n/?a|none|nothing(?: yet)?|\.\.\.|…|-+|%s"
                             r"(?:\s*(?:,|and|&)\s*%s)*)$" % (CHANGELOG_VAGUE, CHANGELOG_VAGUE))
CHANGELOG_COMMIT = re.compile(r"^(?:feat|fix|chore|docs?|tests?|refactor|perf|build|ci|style|revert)(?:\([^)]*\))?!?:\s")
CHANGELOG_HASH = re.compile(r"\b(?=[0-9a-f]*[0-9])(?=[0-9a-f]*[a-f])[0-9a-f]{7,40}\b")


def changelog_read(item):
    """A bullet as a person reads it: no bold or code marks, a link as its text, one space between words."""
    text = re.sub(r"!?\[((?:[^\]\\]|\\.)*)\]\([^)]*\)", r"\1", item)
    return " ".join(text.replace("**", "").replace("`", "").split())


def changelog_says_nothing(read):
    return len(read.split()) < 3 or bool(CHANGELOG_EMPTY.match(read.lower().rstrip(".!:; ")))


def changelog_faults(text, version, since=CHANGELOG_RULE_FROM):
    """What keeps CHANGELOG.md from giving the release of version (internal/version/version.go) real notes, and what in
    it breaks the rule. Every "## " heading is "## <version> - <YYYY-MM-DD>" (or "## Unreleased", first), newest first.
    version has a section with a bullet that says what changed: release-binaries.yml makes it the release's notes, and
    refuses the tag without one. A section from since on (and Unreleased) holds only "### " headings and bullets,
    each on one line, as CHANGELOG_RULE says; the sections before since are history and stay as written."""
    rn = RN
    faults, releases, fence = [], [], None
    for n, line in enumerate(text.replace("\r\n", "\n").split("\n"), 1):
        inside, fence = fence is not None, rn.fenced(line, fence)
        if not inside and line.startswith("## "):
            m = CHANGELOG_RELEASE.match(line.rstrip())
            releases.append({"n": n, "version": m.group(1) if m else None, "date": m.group(2) if m else None,
                             "unreleased": bool(m) and m.group(1) is None, "body": []})
            if not m:
                faults.append('CHANGELOG.md line %d: "%s" is no release heading; write "## <version> - <YYYY-MM-DD>"'
                              % (n, line.rstrip()))
        elif releases:
            releases[-1]["body"].append((n, line))

    above = None  # (SemVer key, version, date) of the release above
    for i, r in enumerate(releases):
        if r["unreleased"] and i:
            faults.append('CHANGELOG.md line %d: "## Unreleased" comes first, above every release' % r["n"])
        if r["version"] is None:
            continue
        key = semver_key(r["version"])
        if key is None:
            faults.append("CHANGELOG.md line %d: %r is not a SemVer version" % (r["n"], r["version"]))
            continue
        try:
            day = datetime.date(*map(int, r["date"].split("-")))
        except ValueError:
            faults.append("CHANGELOG.md line %d: %s is not a date" % (r["n"], r["date"]))
            day = None
        if above and key >= above[0]:
            faults.append("CHANGELOG.md line %d: %s is not below %s above it; newest first, each version once"
                          % (r["n"], r["version"], above[1]))
        elif above and day and above[2] and day > above[2]:
            faults.append("CHANGELOG.md line %d: %s is dated after %s above it" % (r["n"], r["version"], above[1]))
        above = (key, r["version"], day)

    def bullets(r):
        return [(n, changelog_read(line[2:])) for n, line in r["body"] if line.startswith("- ")]

    mine = [r for r in releases if r["version"] == version]
    if not mine:
        faults.append('CHANGELOG.md has no section for %s, the version of internal/version/version.go: add "## %s - '
                      '<YYYY-MM-DD>" before the tag is pushed, with %s. Without it release-binaries.yml refuses the tag.'
                      % (version, version, CHANGELOG_RULE))
    elif not [b for b in bullets(mine[0]) if not changelog_says_nothing(b[1])]:
        faults.append('CHANGELOG.md line %d: the section of %s, the version of internal/version/version.go, has no bullet '
                      'that says what changed; its release would show nothing new. Write %s' % (mine[0]["n"], version, CHANGELOG_RULE))
    elif rn.notes(text, "v" + version) is None:
        faults.append("scripts/release-notes.py finds no notes for v%s in CHANGELOG.md" % version)

    floor = semver_key(since)
    for r in releases:
        key = semver_key(r["version"]) if r["version"] else None
        if not (r["unreleased"] or (key is not None and key >= floor)):
            continue
        name = r["version"] or "Unreleased"
        for n, line in r["body"]:
            at = "CHANGELOG.md line %d (%s): " % (n, name)
            if not line.strip() or re.match(r"^### \S", line):
                continue
            if not line.startswith("- "):
                faults.append(at + ("the bullet above goes on here (a wrapped line or a bullet under a bullet); keep each "
                                    "change on one line" if line[:1] in " \t" else
                                    'only bullets and "### " headings belong in a release\'s section; make this a bullet'))
                continue
            read = changelog_read(line[2:])
            if changelog_says_nothing(read):
                faults.append(at + "%r does not say what changed; name the feature or the fix" % read)
            if len(read) > CHANGELOG_ITEM_MAX:
                faults.append(at + "%d characters, above %d; say the change in one short line and link the details in "
                                   "README.md" % (len(read), CHANGELOG_ITEM_MAX))
            if CHANGELOG_COMMIT.match(read):
                faults.append(at + "reads as a commit subject; say what changed for the people who use the hooks")
            if CHANGELOG_HASH.search(read):
                faults.append(at + "names a commit hash; say what changed instead")
            if re.search(r"(?i)<br\s*/?>", line):
                faults.append(at + "has an HTML line break; a bullet is one line")
        if r["version"] != version and not bullets(r):
            faults.append("CHANGELOG.md line %d: the section of %s has no bullet" % (r["n"], name))
    return faults


def faults(root=ROOT, tag=None):
    """Every fault of the checkout at root for its version, and for tag when one is given (the tag to release it)."""
    root = Path(root)
    version = engine_version(root)
    found = versions_check(root)
    if tag is not None and tag != "v" + version:
        found.append("the tag %s is not v%s, the version of internal/version/version.go: tag v%s, or raise version.go "
                     "first (README.md, \"Releasing\")" % (tag, version, version))
    return found + changelog_faults((root / "CHANGELOG.md").read_text(encoding="utf-8"), version)


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    ap.add_argument("tag", nargs="?", help="the tag to release, v<version>: it must name the version of version.go")
    ap.add_argument("--root", default=str(ROOT), help="the checkout to check (default: this script's)")
    a = ap.parse_args(argv)
    try:
        version, found = engine_version(a.root), faults(a.root, a.tag)
    except (OSError, ValueError) as e:  # a file missing or unreadable (json's errors are ValueErrors)
        version, found = "?", [str(e)]
    if found:
        sys.stderr.write("release check: %d fault%s (version %s%s)\n" % (len(found), "" if len(found) == 1 else "s", version,
                                                                         ", tag %s" % a.tag if a.tag else ""))
        sys.stderr.write("".join("  %s\n" % f for f in found))
        return 1
    sys.stdout.write("release check: ok (%s%s)\n" % (version, ", tag %s" % a.tag if a.tag else ""))
    return 0


if __name__ == "__main__":
    sys.exit(main())
