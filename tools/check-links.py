#!/usr/bin/env python3
"""check-links.py [ROOT] [--exclude GLOB]...

Verify that every relative Markdown link in a tree resolves.

For each *.md file under ROOT (default: the current directory) it checks

  [text](path)            the file or directory exists inside ROOT
  [text](path#anchor)     ... and, when path is a Markdown file, a heading or
                          an explicit id/name in it produces that anchor
  [text](#anchor)         a heading of the same file produces that anchor
  ![alt](path)            images, the same way
  [label]: path           reference definitions, the same way
  <a href="…"> <img src="…">   the same way

Links with a scheme (https:, mailto:, …) or starting with // are not fetched:
this tool makes no network request. Text inside fenced code blocks and inline
code spans is not read as links.

Markdown files whose path relative to ROOT matches an --exclude glob are not
read. ROOT/.linkcheckignore, when there is one, holds more such globs, one per
line ('#' starts a comment): for a file whose links are not relative to where
it lies, such as a template.

Anchors follow GitHub's rule for headings: lower-case; drop everything that is
not a letter, a digit, a space, '-' or '_'; spaces become '-'; a repeated
heading gets -1, -2, ….

Output: one line per broken link, `file:line: message`, on stdout. Exit
status 0 when there is none, 1 when there is at least one, 2 on a usage error.

Standard library only; Python 3.8 or newer.
"""

import argparse
import fnmatch
import os
import re
import sys
import urllib.parse

FENCE = re.compile(r"^ {0,3}(`{3,}|~{3,})")
ATX = re.compile(r"^ {0,3}(#{1,6})(?:[ \t]+|$)(.*)$")
SETEXT = re.compile(r"^ {0,3}(=+|-+)[ \t]*$")
CODE_SPAN = re.compile(r"(`+)(.+?)\1", re.S)
# [text](target) and ![alt](target). The text may hold one level of brackets
# (a badge: [![alt](img)](link)); the target may be <in angle brackets> and
# may be followed by a "title".
INLINE = re.compile(
    r"!?\[(?:[^\[\]]|\[[^\[\]]*\])*\]"
    r"\(\s*(<[^<>\n]*>|(?:[^\s()<>]|\([^\s()]*\))*)"
    r"(?:\s+(?:\"[^\"]*\"|'[^']*'|\([^()]*\)))?\s*\)"
)
REFDEF = re.compile(r"^ {0,3}\[([^\]\n]+)\]:[ \t]*(<[^<>\n]*>|\S+)")
HTML_REF = re.compile(r"<(?:a|img)\b[^>]*?\b(?:href|src)\s*=\s*(\"[^\"]*\"|'[^']*')", re.I)
HTML_ID = re.compile(r"<[A-Za-z][^>]*?\b(?:id|name)\s*=\s*(\"[^\"]*\"|'[^']*')", re.I)
SCHEME = re.compile(r"^[A-Za-z][A-Za-z0-9+.-]*:")
SKIP_DIRS = {".git", "node_modules", "vendor"}
IGNORE_FILE = ".linkcheckignore"


def slug(heading):
    """The anchor GitHub gives a heading."""
    text = heading.strip()
    text = re.sub(r"!?\[((?:[^\[\]]|\[[^\[\]]*\])*)\]\([^)]*\)", r"\1", text)  # links: keep the text
    text = re.sub(r"<[^>]+>", "", text)                                        # inline HTML
    text = text.replace("`", "").replace("*", "")
    text = text.lower()
    out = []
    for ch in text:
        if ch.isalnum() or ch in "-_":
            out.append(ch)
        elif ch in " \t":
            out.append("-")
    return "".join(out)


def blank_code_spans(line):
    """Replace inline code with spaces, keeping every column where it was."""
    return CODE_SPAN.sub(lambda m: " " * len(m.group(0)), line)


def scan(path):
    """Return (anchors, links) of one Markdown file.

    anchors: set of anchor names the file defines
    links:   list of (line number, target)
    """
    anchors, links, seen = set(), [], {}
    fence = None
    prev = None  # (text of the previous line) when it could be a setext heading

    def add_heading(text):
        base = slug(text)
        n = seen.get(base, 0)
        seen[base] = n + 1
        anchors.add(base if n == 0 else "%s-%d" % (base, n))

    with open(path, encoding="utf-8", errors="replace") as fh:
        lines = fh.read().split("\n")

    for no, raw in enumerate(lines, 1):
        m = FENCE.match(raw)
        if fence:
            if m and m.group(1)[0] == fence[0] and len(m.group(1)) >= len(fence) \
                    and not raw.strip().strip(fence[0]):
                fence = None
            prev = None
            continue
        if m:
            fence = m.group(1)
            prev = None
            continue

        m = ATX.match(raw)
        if m:
            add_heading(re.sub(r"[ \t]+#+[ \t]*$", "", m.group(2)))
            prev = None
        elif SETEXT.match(raw) and prev is not None and prev.strip():
            add_heading(prev)
            prev = None
        else:
            prev = raw if raw.strip() and not raw.startswith("    ") else None

        for h in HTML_ID.finditer(raw):
            anchors.add(h.group(1)[1:-1])

        line = blank_code_spans(raw)
        d = REFDEF.match(line)
        if d and not d.group(1).startswith("^"):
            links.append((no, d.group(2)))
        for h in INLINE.finditer(line):
            links.append((no, h.group(1)))
        for h in HTML_REF.finditer(line):
            links.append((no, h.group(1)[1:-1]))
    return anchors, links


def main():
    ap = argparse.ArgumentParser(description="Check relative Markdown links and anchors in a tree.")
    ap.add_argument("root", nargs="?", default=".")
    ap.add_argument("--exclude", action="append", default=[], metavar="GLOB",
                    help="skip Markdown files whose path (relative to ROOT) matches; repeatable")
    args = ap.parse_args()

    root = os.path.realpath(args.root)
    if not os.path.isdir(root):
        print("check-links: %s is not a directory" % args.root, file=sys.stderr)
        return 2

    exclude = list(args.exclude)
    try:
        with open(os.path.join(root, IGNORE_FILE), encoding="utf-8") as fh:
            exclude += [line.strip() for line in fh if line.strip() and not line.lstrip().startswith("#")]
    except FileNotFoundError:
        pass

    files = []
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames[:] = sorted(d for d in dirnames if d not in SKIP_DIRS)
        for name in sorted(filenames):
            if not name.lower().endswith(".md"):
                continue
            rel = os.path.relpath(os.path.join(dirpath, name), root)
            if any(fnmatch.fnmatch(rel, g) for g in exclude):
                continue
            files.append(rel)

    cache = {}

    def scanned(rel):
        if rel not in cache:
            cache[rel] = scan(os.path.join(root, rel))
        return cache[rel]

    broken = checked = 0
    for rel in files:
        anchors, links = scanned(rel)
        for no, target in links:
            target = target.strip()
            if target.startswith("<") and target.endswith(">"):
                target = target[1:-1]
            if not target or SCHEME.match(target) or target.startswith("//"):
                continue
            checked += 1
            path_part, _, frag = target.partition("#")
            path_part = urllib.parse.unquote(path_part.split("?", 1)[0])
            frag = urllib.parse.unquote(frag)

            if not path_part:
                dest_rel, dest = rel, os.path.join(root, rel)
            else:
                base = root if path_part.startswith("/") else os.path.dirname(os.path.join(root, rel))
                dest = os.path.normpath(os.path.join(base, path_part.lstrip("/")))
                if dest != root and not dest.startswith(root + os.sep):
                    print("%s:%d: link leaves the tree: %s" % (rel, no, target))
                    broken += 1
                    continue
                if not os.path.exists(dest):
                    print("%s:%d: no such file: %s" % (rel, no, target))
                    broken += 1
                    continue
                dest_rel = os.path.relpath(dest, root)

            if frag and os.path.isfile(dest) and dest.lower().endswith(".md"):
                if frag.lower() not in scanned(dest_rel)[0] and frag not in scanned(dest_rel)[0]:
                    print("%s:%d: no such anchor: %s (in %s)" % (rel, no, target, dest_rel))
                    broken += 1

    print("check-links: %d Markdown file(s), %d relative link(s) checked, %d broken"
          % (len(files), checked, broken), file=sys.stderr)
    return 1 if broken else 0


if __name__ == "__main__":
    sys.exit(main())
