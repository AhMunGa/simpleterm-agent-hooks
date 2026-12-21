#!/usr/bin/env python3
"""The notes of a release: the section of CHANGELOG.md for its version, as a release page shows it best.

  python3 -I scripts/release-notes.py v0.16.0 [--repo OWNER/NAME] [--changelog FILE] >notes.md

release-binaries.yml hands the output to `gh release create --notes-file`. The section is what follows the heading
"## 0.16.0" (a "v", brackets and " - <date>" may come with it) up to the next heading of its level or above, outside
code blocks. A release page breaks a line wherever the text does, so the lines of one paragraph or list item are
joined. With --repo, links to the repository's files point at the tag, so a feature's README.md is the one of its
release, and the footer's "Full history" at CHANGELOG.md on main, which has every release since and reads as it does
now. A section that is missing or empty gives "See CHANGELOG.md." and a note on standard error; release-binaries.yml
never gets there, as scripts/release-check.py refuses such a tag first. Python 3, standard library only.
"""
import argparse
import re
import sys
from pathlib import Path

FALLBACK = "See CHANGELOG.md."
HISTORY = "main"  # the branch whose CHANGELOG.md the footer links to: every release, as the notes read today
FOOTER = ("Every file is checked against `SHA256SUMS`; the build is reproducible (`scripts/build-release.sh`). "
          "Full history: [CHANGELOG.md](CHANGELOG.md).")
FENCE = re.compile(r"^ *(`{3,}|~{3,})(.*)$")
HEADING = re.compile(r"^ {0,3}(#{1,6})(?:[ \t]|$)")
# A line that starts a block of its own after a paragraph: a bullet, a quote, a table row, a heading or a rule.
BLOCK = re.compile(r"^\s*(?:[-*+][ \t]|>|\||#{1,6}(?:[ \t]|$)|(?:[-*_=][ \t]*){3,}$)")
ORDERED = re.compile(r"^(\s*)(\d{1,9})[.)][ \t]")
LINK = re.compile(r"(!?)\[((?:[^\]\\]|\\.)*)\]\([ \t]*(<[^>\n]*>|[^\s)]+)((?:[ \t]+(?:\"[^\"]*\"|'[^']*'))?[ \t]*)\)")
DEFINITION = re.compile(r"^( {0,3}\[[^\]]+\]:[ \t]*)(<[^>]*>|\S+)(.*)$")
CODE_SPAN = re.compile(r"(`+).*?(?<!`)\1(?!`)")
SCHEME = re.compile(r"^(?:[A-Za-z][A-Za-z0-9+.-]*:|//)")


def fenced(line, fence):
    """The code block open after line: (character, length), or None. A backtick fence has no backtick after it."""
    m = FENCE.match(line)
    if fence is None:
        if m and not (m.group(1)[0] == "`" and "`" in m.group(2)):
            return m.group(1)[0], len(m.group(1))
        return None
    if m and m.group(1)[0] == fence[0] and len(m.group(1)) >= fence[1] and not m.group(2).strip():
        return None
    return fence


def outside_comments(line, comment, n=0):
    """The parts of a CHANGELOG.md line that are outside HTML comments (inline code taken out first, so a `<!--` in it
    opens nothing), and the comment after it: the number of the line where one that is still open began, or None."""
    seen, rest = [], re.sub(r"`[^`]*`", "", line)
    while rest:
        if comment is None:
            k = rest.find("<!--")
            if k < 0:
                seen.append(rest)
                break
            seen.append(rest[:k])
            rest, comment = rest[k + 4:], n
        else:
            k = rest.find("-->")
            if k < 0:
                break
            rest, comment = rest[k + 3:], None
    return "".join(seen), comment


def section(text, version):
    """The lines under the heading of version (a leading v ignored), or None when no heading names it."""
    want = re.compile(r"^ {0,3}(#{1,6})[ \t]+\[?[vV]?%s\]?(?=[ \t]|$)" % re.escape(version.lstrip("vV")))
    out, level, fence, comment = None, 0, None, None
    for n, line in enumerate(text.splitlines(), 1):
        if comment is not None:
            # A line that starts inside an HTML comment is neither a heading nor a fence, matching release-check.py.
            seen, comment = outside_comments(line, comment, n)
            if out is not None:
                out.append(line)
            if comment is not None or not seen.strip():
                continue
            line = seen
        elif fence is None:
            seen, comment = outside_comments(line, comment, n)
            if comment is not None and not seen.strip():
                if out is not None:
                    out.append(line)
                continue
            if "<!--" in line and not FENCE.match(line):
                if out is not None:
                    out.append(line)
                h = HEADING.match(seen)
                if out is not None and h and len(h.group(1)) <= level:
                    out.pop()
                    break
                m = want.match(seen) if out is None else None
                if m:
                    out, level = [], len(m.group(1))
                continue
        if fence is None:
            h = HEADING.match(line)
            if out is not None and h and len(h.group(1)) <= level:
                break
            m = want.match(line) if out is None else None
            if m:
                out, level = [], len(m.group(1))
                continue
        fence = fenced(line, fence)
        if out is not None:
            out.append(line)
    return out


def starts_block(line, para):
    """Whether line starts a block after the paragraph para. A number with a dot or parenthesis does so only as the
    next item of para's list, or as a list that starts at 1 (CommonMark): "64) ..." wrapped from a sentence goes on."""
    o = ORDERED.match(line)
    if o:
        p = ORDERED.match(para)
        return o.group(2) == "1" or bool(p and len(p.group(1)) == len(o.group(1)))
    return bool(BLOCK.match(line))


def unwrap(lines):
    """One line per paragraph and list item. Code blocks, headings, tables and quotes keep their lines, and so does a
    line that ends with two spaces or a backslash."""
    out, fence, joinable = [], None, False
    for line in lines:
        was, fence = fence, fenced(line, fence)
        if was is not None or fence is not None:
            out.append(line)
            joinable = False
        elif not line.strip():
            out.append("")
            joinable = False
        else:
            hard = line.endswith("  ") or line.endswith("\\")
            if joinable and not starts_block(line, out[-1]):
                out[-1] += " " + (line.lstrip() if hard else line.strip())
            else:
                out.append(line if hard else line.rstrip())
            joinable = not hard and not HEADING.match(line) and not line.lstrip().startswith("|")
    while out and not out[0].strip():
        out.pop(0)
    while out and not out[-1].strip():
        out.pop()
    return out


def absolute(target, repo, tag, image=False):
    """A link to a file of the repository, at tag; any other link as it is."""
    bare = target[1:-1] if target.startswith("<") else target
    if not repo or not bare or SCHEME.match(bare):
        return target
    path = "CHANGELOG.md" + bare if bare.startswith("#") else re.sub(r"^(?:\./|/)+", "", bare)
    url = "https://github.com/%s/%s/%s/%s" % (repo, "raw" if image else "blob", tag, path)
    return "<%s>" % url if target.startswith("<") else url


def links(lines, repo, tag):
    """lines with the repository's links made absolute, outside code blocks and code spans."""
    def fix(text):
        return LINK.sub(lambda m: "%s[%s](%s%s)" % (m.group(1), m.group(2), absolute(m.group(3), repo, tag, m.group(1) == "!"),
                                                      m.group(4)), text)

    out, fence = [], None
    for line in lines:
        was, fence = fence, fenced(line, fence)
        if was is not None or fence is not None:
            out.append(line)
            continue
        d = DEFINITION.match(line)
        if d:
            out.append(d.group(1) + absolute(d.group(2), repo, tag) + d.group(3))
            continue
        parts, last = [], 0
        for m in CODE_SPAN.finditer(line):
            parts += [fix(line[last:m.start()]), m.group(0)]
            last = m.end()
        out.append("".join(parts) + fix(line[last:]))
    return out


def notes(text, tag, repo=None):
    """The notes of the release tag, or None when CHANGELOG.md has nothing for it."""
    body = unwrap(section(text, tag) or [])
    if not body:
        return None
    return "\n".join(links(body, repo, tag) + ["", links([FOOTER], repo, HISTORY)[0]]) + "\n"


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    ap.add_argument("tag", help="the release's tag, v<version>")
    ap.add_argument("--repo", help="OWNER/NAME: links to its files point at the tag, Full history at main "
                                   "(release-binaries.yml: $GITHUB_REPOSITORY)")
    ap.add_argument("--changelog", default=str(Path(__file__).resolve().parent.parent / "CHANGELOG.md"))
    a = ap.parse_args(argv)
    if a.repo and not re.match(r"^[\w.-]+/[\w.-]+$", a.repo):
        ap.error("--repo is OWNER/NAME")
    try:
        text = Path(a.changelog).read_text(encoding="utf-8")
    except OSError as e:
        sys.stderr.write("release-notes: %s\n" % e)
        text = ""
    out = notes(text, a.tag, a.repo)
    if out is None:
        sys.stderr.write("release-notes: %s has no section for %s, so the notes say %r\n" % (a.changelog, a.tag, FALLBACK))
        out = FALLBACK + "\n"
    sys.stdout.buffer.write(out.encode("utf-8"))
    return 0


if __name__ == "__main__":
    sys.exit(main())
