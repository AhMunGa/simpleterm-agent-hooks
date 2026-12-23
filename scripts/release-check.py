#!/usr/bin/env python3
"""What keeps this checkout from a release: the versions of the program and the manifests, the release README.md's
commands name, and CHANGELOG.md.

  python3 -I scripts/release-check.py               # the rules, for the version of internal/version/version.go
  python3 -I scripts/release-check.py v0.17.0       # and the tag to push names that version
  python3 -I scripts/release-check.py --pin 0.17.0  # the line that pins a released section (RELEASED)

A released section stays as its release page shows it (RELEASED), so an edit to one fails here, on every pull request.
Each fault is one line that names the file, the line and the fix; any fault exits 1. It takes well under a second.
release-binaries.yml runs it on a pushed tag before it builds anything, so a tag whose version has no notes in
CHANGELOG.md is not released; test.yml's release-check job runs it on every run, docs-only pull requests
too, and scripts/pre-pr-check.sh before a push; tests/run_tests.py tests the rules (t_versions_rule,
t_changelog_rule, t_release_check) and keeps the checkout to them. Python 3.7 or later, standard library only.
"""
import argparse
import datetime
import hashlib
import importlib.util
import json
import re
import subprocess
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


def plugins_release_faults(plugins, program, changelog):
    """The plugins' version is the program's, or that of an earlier release: one CHANGELOG.md has a section for. A tag
    whose check failed has none, and nobody can install from it."""
    if plugins == program or RN.section(changelog, plugins) is not None:
        return []
    return ["the manifests have version %s, which CHANGELOG.md has no section for: no such release went out; raise them "
            "to %s" % (plugins, program)]


# What an agent installs: the plugins and the catalogs that name them.
PLUGIN_PATHS = ["plugins", ".claude-plugin", ".github/plugin"]


def plugins_changed_faults(root, plugins, program):
    """A release of the program alone ships the plugins as their own release did: SimpleTerm tells them apart by their
    version, so a change under an old one reaches no server. Nothing to say without that release's tag here (a shallow
    checkout; release-binaries.yml fetches the tags first)."""
    def git(*args):
        return subprocess.run(["git", "-C", str(root)] + list(args), stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                              stderr=subprocess.DEVNULL)
    tag = "refs/tags/v" + plugins
    if plugins == program or git("rev-parse", "-q", "--verify", tag + "^{commit}").returncode:
        return []
    changed = git("diff", "--name-only", tag, "HEAD", "--", *PLUGIN_PATHS).stdout.decode("utf-8", "replace").split("\n")[:-1]
    if not changed:
        return []
    return ["the plugins changed since v%s (%s%s) and the manifests still have version %s: raise them to %s"
            % (plugins, ", ".join(changed[:3]), ", …" if len(changed) > 3 else "", plugins, program)]


# The refs of this repository in README.md's commands and addresses, in the forms the agents and git take.
README_REF = re.compile(r"AhMunGa/simpleterm-agent-hooks(?:(?:\.git)?[#@]|/tree/| --ref )([0-9A-Za-z._-]+)"
                        r"|raw\.githubusercontent\.com/AhMunGa/simpleterm-agent-hooks/([^/\s]+)/"
                        r"|--branch (\S+) https://github\.com/AhMunGa/simpleterm-agent-hooks")


def readme_faults(text, plugins):
    """README.md's commands install the plugins' own release, by its tag: a branch moves."""
    faults = []
    for n, line in enumerate(text.splitlines(), 1):
        for m in README_REF.finditer(line):
            ref = m.group(1) or m.group(2) or m.group(3)
            if ref != "v" + plugins:
                faults.append("README.md line %d: names %s of this repository; name v%s, the release of the plugins"
                              % (n, ref, plugins))
    return faults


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
CHANGELOG_UNRELEASED = "## Unreleased"


outside_comments = RN.outside_comments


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
    each on one line, as CHANGELOG_RULE says; the sections before since are history and stay as written.

    What an HTML comment holds is neither a heading nor a bullet: GitHub shows none of it (nor this check reads it). A
    comment that never closes hides the rest of the file, and a "## " heading inside one hides its section, so both are
    faults; so is "## Unreleased" anywhere but as a heading of its own, at the start of its line (the header comment may
    name it). A rewrite that took the first "## Unreleased" it found, the header comment's, cut the comment's end and
    put the section into it, and every check passed (PR #61)."""
    rn = RN
    faults, releases, fence, comment, hidden = [], [], None, None, []
    for n, line in enumerate(text.replace("\r\n", "\n").split("\n"), 1):
        opened = comment
        if opened is not None:
            # A line that starts inside a comment: neither a heading nor a fence, whatever it holds, and
            # the text after the comment's end is read as any other.
            seen, comment = outside_comments(line, comment, n)
            if line.startswith("## "):
                hidden.append((opened, n, line.rstrip()))
            if CHANGELOG_UNRELEASED in seen:
                faults.append('CHANGELOG.md line %d: "%s" is no heading here; put it alone on its own line, at its start'
                              % (n, CHANGELOG_UNRELEASED))
            continue
        inside, fence = fence is not None, rn.fenced(line, fence)
        if not inside:
            seen, comment = outside_comments(line, comment, n)
            if CHANGELOG_UNRELEASED in seen and not line.startswith("## "):
                faults.append('CHANGELOG.md line %d: "%s" is no heading here; put it alone on its own line, at its start'
                              % (n, CHANGELOG_UNRELEASED))
        if not inside and line.startswith("## "):
            m = CHANGELOG_RELEASE.match(line.rstrip())
            releases.append({"n": n, "version": m.group(1) if m else None, "date": m.group(2) if m else None,
                             "unreleased": bool(m) and m.group(1) is None, "body": []})
            if not m:
                faults.append('CHANGELOG.md line %d: "%s" is no release heading; write "## <version> - <YYYY-MM-DD>"'
                              % (n, line.rstrip()))
        elif releases:
            releases[-1]["body"].append((n, line))
    for opened, n, head in hidden:
        if opened != comment:
            faults.append('CHANGELOG.md line %d: "%s" is inside the HTML comment opened on line %d, which GitHub hides '
                          'with the section under it; close the comment (-->) above it' % (n, head, opened))
    if comment is not None:
        heads = [h for o, _, h in hidden if o == comment]
        faults.append("CHANGELOG.md line %d: this HTML comment (<!--) never closes (-->): GitHub shows nothing after it and "
                      "this check reads none of it%s; close it where it should end"
                      % (comment, ', "%s" included' % heads[0] if heads else ""))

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


# --- the released sections: a release's page shows its section, so the section stays as released ---

# version: (date, bullets, sha256 of the section as its release page reads it, one line per item). The page of each was
# made from its section (scripts/release-notes.py), so an edit to one would leave CHANGELOG.md and the page apart, and a
# pull request that changes CHANGELOG.md alone runs no check but this one. A release's pin comes once its page is out:
# python3 -I scripts/release-check.py --pin <version> prints the line.
RELEASED = {
    "0.19.0": ("2026-12-22", 24, "a8b107a4e3dec5e1fab114e23722220c937d3087f855480188e7cf5736c15bac"),
    "0.19.1": ("2026-12-23", 16, "baff6fb203590b8a1b49e1e8eef1c208e8eaa6d0d0b5eb3a52571ee37ba922d8"),
    "0.18.0": ("2026-12-21", 2, "7687827537462bd691f06197a18d102d648686bc41ce15b9b3080ca83d2ab620"),
    "0.17.0": ("2026-12-20", 3, "8abebfc7e3981916f9cf3fa237a5efe1f4f128fcb9411478a8fed5459d26566b"),
    "0.16.0": ("2026-12-17", 2, "87c3cce88a163c890bb6f0bec52d8437c17221116bbd6c7e87970068dc852530"),
    "0.15.0": ("2026-12-17", 9, "7f7a6cdb0b165efffff532b70fe2cd2771b6b060802cfdb3f73854c38502c19f"),
    "0.14.2": ("2026-12-14", 2, "468030c8376f656c2dff6c0169b050ee26ddbbb85255bc478848676448bdd837"),
    "0.14.1": ("2026-12-14", 2, "3385ce0471d37a1e48f3312e028657e2dab684f932b57457cc444a24881868b1"),
    "0.14.0": ("2026-12-14", 4, "7c03ad1870651b718be32fdd3f2e7ce81bd957d97f8a8f5c46bb8dcc27281846"),
    "0.13.0": ("2026-12-09", 6, "1d1be4997034650cd719ada5146d8ad09be48a600f1dfd06e92a6f5e7b24fbc4"),
    "0.12.0": ("2026-12-09", 17, "116215aaec5b4ca04efd1dbdab6bac220a9a93d00e0ca6c070e1632156a0a446"),
}


def section_pin(text, version):
    """(line, date, bullets, sha256) of the section of version in CHANGELOG.md's text, as its release page reads it
    (release-notes.py: one line per paragraph and list item), or None when no heading names it. date is None for a
    heading that is not "## <version> - <YYYY-MM-DD>"."""
    body = RN.section(text, version)
    if body is None:
        return None
    want, fence = re.compile(r"^ {0,3}#{1,6}[ \t]+\[?[vV]?%s\]?(?=[ \t]|$)" % re.escape(version)), None
    for n, line in enumerate(text.splitlines(), 1):  # the heading RN.section found: the first outside a code block
        if fence is None and want.match(line):
            break
        fence = RN.fenced(line, fence)
    m = CHANGELOG_RELEASE.match(line.rstrip())
    page = RN.unwrap(body)
    return (n, m.group(2) if m and m.group(1) == version else None, len([l for l in page if l.startswith("- ")]),
            hashlib.sha256("\n".join(page).encode("utf-8")).hexdigest())


def pin_line(version, pin):
    return '"%s": ("%s", %d, "%s"),' % (version, pin[1], pin[2], pin[3])


def released_faults(text, released=RELEASED):
    """What in CHANGELOG.md's text differs from the released sections (RELEASED): a section gone, its date moved, a
    bullet dropped or added, a word changed. A rewrapped line reads the same on the page (changelog_faults finds it)."""
    faults = []
    for version in sorted(released, key=semver_key, reverse=True):
        date, bullets, digest = released[version]
        got = section_pin(text, version)
        if got is None:
            faults.append('CHANGELOG.md has no section for %s, released on %s: its release page shows it, so it stays; '
                          'put "## %s - %s" and its %d bullets back as released' % (version, date, version, date, bullets))
            continue
        at = "CHANGELOG.md line %d: " % got[0]
        fix = ('a released section stays as its release page shows it: undo the edit, and say a correction under '
               '"## Unreleased"; if the page was changed the same way, pin it anew in scripts/release-check.py: ' +
               pin_line(version, got))
        if got[1] != date:
            faults.append(at + "%s was released on %s; put that date back in its heading" % (version, date))
        if got[2] != bullets:
            faults.append(at + "the section of %s has %d bullet%s, released with %d; %s"
                          % (version, got[2], "" if got[2] == 1 else "s", bullets, fix))
        elif got[3] != digest:
            faults.append(at + "the section of %s does not read as released; %s" % (version, fix))
    return faults


def faults(root=ROOT, tag=None):
    """Every fault of the checkout at root for its version, and for tag when one is given (the tag to release it)."""
    root = Path(root)
    version = engine_version(root)
    found = versions_check(root)
    if tag is not None and tag != "v" + version:
        found.append("the tag %s is not v%s, the version of internal/version/version.go: tag v%s, or raise version.go "
                     "first (README.md, \"Releasing\")" % (tag, version, version))
    text = (root / "CHANGELOG.md").read_text(encoding="utf-8")
    if not found:  # the manifests name one version, at most the program's
        plugins = json.loads((root / MANIFESTS[0]).read_text(encoding="utf-8"))["version"]
        found += plugins_release_faults(plugins, version, text)
        found += readme_faults((root / "README.md").read_text(encoding="utf-8"), plugins)
        if tag is not None:  # on main such a change waits for its release
            found += plugins_changed_faults(root, plugins, version)
    return found + changelog_faults(text, version) + released_faults(text)


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    ap.add_argument("tag", nargs="?", help="the tag to release, v<version>: it must name the version of version.go")
    ap.add_argument("--root", default=str(ROOT), help="the checkout to check (default: this script's)")
    ap.add_argument("--pin", metavar="VERSION", help="print the line of RELEASED that pins VERSION's section; check nothing")
    a = ap.parse_args(argv)
    if a.pin:
        version = a.pin.lstrip("vV")
        try:
            pin = section_pin((Path(a.root) / "CHANGELOG.md").read_text(encoding="utf-8"), version)
        except OSError as e:
            sys.stderr.write("release check: %s\n" % e)
            return 1
        if pin is None or pin[1] is None:
            sys.stderr.write("release check: %s\n" % ("CHANGELOG.md has no section for %s" % version if pin is None else
                                                      'CHANGELOG.md line %d: no "## %s - <YYYY-MM-DD>" heading' % (pin[0], version)))
            return 1
        sys.stdout.write("    %s\n" % pin_line(version, pin))
        return 0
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
