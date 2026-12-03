#!/usr/bin/env python3
"""Release notes for one tag: its CHANGELOG.md entry, then how to verify a download.

    tools/ci/release-notes.py --tag v1.2.3 --repo sch0tten/hauntty \\
        [--changelog CHANGELOG.md] [--signed-by IDENTITY] [--attested]

The first part is the entry `## [1.2.3]` of the changelog, with each relative
link made absolute at the tag (a release page is not the repository root, so
`docs/<file>.md` would not resolve there). A tag with no entry, or an empty one, is
an error: a release says what changed.

An entry is dated: `## [1.2.3] - 2026-01-31`. While a release is being
prepared its heading says `## [1.2.3] - Unreleased`, and a tag cut in that
state is refused: the date is written in place of the word first, in the
commit that is tagged. `--undated-ok` prints the notes of such an entry
anyway (a manual run of the release workflow, to read them before the day).

The second part names only what the release has. `--signed-by` is the
certificate identity of the Sigstore signature of SHA256SUMS (the workflow
that signed it); `--attested` says that the binaries carry a build provenance
attestation. Without them the notes say that there is neither, instead of
printing a command that cannot succeed.

`--check` only verifies the entry: it exists, it is not empty, it is dated.
With `--links` it also verifies the link definition of the entry at the foot
of the changelog: `[1.2.3]: …/compare/v1.2.2...v1.2.3`, where 1.2.2 is the
entry below it, or `…/releases/tag/v1.2.3` (the only form for the oldest
entry, and the one to use when the two tags share no history, which GitHub
cannot compare). Standard library only.
"""
import argparse
import re
import sys

BINARIES = ("hauntty-linux-amd64", "hauntty-linux-arm64", "hauntty-darwin-arm64")
OIDC_ISSUER = "https://token.actions.githubusercontent.com"

HEADING = re.compile(r"^## \[(?P<version>[^\]]+)\](?P<rest>.*)$")
LINK_DEFINITION = re.compile(r"^\[(?P<label>[^\]]+)\]:\s+(?P<url>\S+)")
DATED = re.compile(r"^\s*[-–—]\s*(\d{4}-\d{2}-\d{2})\s*$")


def changelog_entry(path, version):
    """(body of `## [version]` without the heading, what follows the version
    in the heading); (None, None) if there is no such entry."""
    body, inside, rest = [], False, None
    with open(path, encoding="utf-8") as f:
        for line in f:
            heading = HEADING.match(line)
            if heading:
                if inside:
                    break
                inside = heading.group("version") == version
                if inside:
                    rest = heading.group("rest")
                continue
            if inside:
                if line.startswith("## ") or LINK_DEFINITION.match(line):
                    break
                body.append(line.rstrip("\n"))
    if rest is None:
        return None, None
    while body and not body[0].strip():
        body.pop(0)
    while body and not body[-1].strip():
        body.pop()
    return "\n".join(body), rest


# A Markdown link or image target: `](target)` or `](target "title")`.
LINK_TARGET = re.compile(r"(\]\()([^)\s]+)((?:\s+\"[^\"]*\")?\))")


def absolute_links(text, repo, tag):
    """The entry with every relative link made absolute at the tag.

    The entry is written for CHANGELOG.md at the root of the repository, so
    `docs/<file>.md` and `SECURITY.md#known-gaps` resolve there. On a release page
    the same text is shown under /releases/tag/<tag>, where a relative link
    names a page that does not exist. Each one becomes the file at the tag
    (`/blob/<tag>/…`, a directory `/tree/<tag>/…`); an anchor alone points
    into CHANGELOG.md at the tag. Absolute URLs and mail links are kept."""
    base = f"https://github.com/{repo}"

    def fix(m):
        target = m.group(2)
        if re.match(r"^[a-z][a-z0-9+.-]*:", target, re.I):
            return m.group(0)
        if target.startswith("#"):
            target = f"{base}/blob/{tag}/CHANGELOG.md{target}"
        else:
            path = target[2:] if target.startswith("./") else target
            kind = "tree" if path.split("#", 1)[0].endswith("/") else "blob"
            target = f"{base}/{kind}/{tag}/{path}"
        return m.group(1) + target + m.group(3)

    return LINK_TARGET.sub(fix, text)


def link_problem(path, version):
    """Why the link definition of `version` is wrong, or None."""
    versions, links = [], {}
    with open(path, encoding="utf-8") as f:
        for line in f:
            heading = HEADING.match(line)
            if heading:
                versions.append(heading.group("version"))
                continue
            definition = LINK_DEFINITION.match(line)
            if definition:
                links[definition.group("label")] = definition.group("url")
    older = versions[versions.index(version) + 1:]
    tag_page = f"/releases/tag/v{version}"
    wants = ([f"/compare/v{older[0]}...v{version}"] if older else []) + [tag_page]
    url = links.get(version)
    if url is None:
        return f"no link definition '[{version}]: …{wants[0]}' at the foot of {path}"
    if not any(url.endswith(w) for w in wants):
        return f"the link definition of [{version}] is {url}; it should end in {' or '.join(wants)}"
    return None


def verification(tag, repo, signed_by, attested):
    out = [
        "## Verifying a download",
        "",
        "`SHA256SUMS` lists the binaries, their SBOMs and the licence files.",
        "",
        "```bash",
        "sha256sum --check --ignore-missing SHA256SUMS     # macOS: shasum -a 256 --check --ignore-missing SHA256SUMS",
        "```",
        "",
    ]
    if signed_by:
        out += [
            "`SHA256SUMS` is signed by the workflow that built this release, with a",
            "[Sigstore](https://www.sigstore.dev/) keyless signature. The identity below",
            "is that workflow at this tag:",
            "",
            "```bash",
            "cosign verify-blob SHA256SUMS \\",
            "  --bundle SHA256SUMS.sigstore.json \\",
            f"  --certificate-identity {signed_by} \\",
            f"  --certificate-oidc-issuer {OIDC_ISSUER}",
            "```",
            "",
        ]
    if attested:
        out += [
            "Each binary has a build provenance attestation, which names the commit and",
            "the workflow run that produced it:",
            "",
            "```bash",
            f"gh attestation verify {BINARIES[0]} --repo {repo}",
            "```",
            "",
        ]
    if not signed_by and not attested:
        out += [
            "This release has no Sigstore signature and no provenance attestation: it",
            "was built in a repository that is not public. A keyless signature would",
            "have published that repository's name, and attestations were not available",
            "to it. The checksums are the only verification.",
            "",
        ]
    elif not signed_by:
        out += ["`SHA256SUMS` is not signed in this release.", ""]
    elif not attested:
        out += ["The binaries of this release carry no provenance attestation.", ""]
    out += [
        "To rebuild the binaries: `make build-all` in a clone at this tag, with the Go",
        "version `go.mod` states. CI builds every change on a Linux x86-64 runner and",
        "on a macOS arm64 runner and requires the same bytes from both, so a rebuild",
        "at this tag is expected to give the digests in `SHA256SUMS`.",
        "",
        "| File | What it is |",
        "|---|---|",
        "| `hauntty-<os>-<arch>` | The binary: client and daemon are the same file |",
        "| `hauntty-<os>-<arch>.spdx.json` | Its software bill of materials (SPDX) |",
        "| `SHA256SUMS` | SHA-256 of the binaries, the SBOMs and the licence files |",
    ]
    if signed_by:
        out.append("| `SHA256SUMS.sigstore.json` | The signature of `SHA256SUMS` (Sigstore bundle) |")
    out += [
        "| `LICENSE`, `NOTICE` | Apache License 2.0 |",
        "| `THIRD_PARTY_LICENSES` | Licence texts of the Go modules compiled into the binaries |",
    ]
    return "\n".join(out)


def main():
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    ap.add_argument("--tag", required=True, help="the release tag, e.g. v1.2.3")
    ap.add_argument("--repo", help="owner/name, for the verification commands")
    ap.add_argument("--changelog", default="CHANGELOG.md")
    ap.add_argument("--signed-by", default="", help="certificate identity of the SHA256SUMS signature")
    ap.add_argument("--attested", action="store_true", help="the binaries have provenance attestations")
    ap.add_argument("--check", action="store_true", help="only check the changelog entry: there, not empty, dated")
    ap.add_argument("--links", action="store_true", help="also check the entry's link definition")
    ap.add_argument("--undated-ok", action="store_true",
                    help="accept an entry whose heading still says Unreleased")
    args = ap.parse_args()

    if not re.fullmatch(r"v\d+\.\d+\.\d+[0-9A-Za-z.+-]*", args.tag):
        sys.exit(f"release-notes: {args.tag!r} is not a version tag (vMAJOR.MINOR.PATCH)")
    version = args.tag[1:]

    entry, rest = changelog_entry(args.changelog, version)
    if entry is None:
        sys.exit(f"release-notes: {args.changelog} has no entry '## [{version}]' for tag {args.tag}")
    if not entry.strip():
        sys.exit(f"release-notes: the entry '## [{version}]' in {args.changelog} is empty")
    dated = DATED.match(rest)
    if not dated and not args.undated_ok:
        sys.exit(f"release-notes: the entry '## [{version}]{rest}' in {args.changelog} is not dated. "
                 f"Write '## [{version}] - YYYY-MM-DD' in the commit that is tagged; "
                 f"a tag cut before that is not a release.")
    if args.links:
        problem = link_problem(args.changelog, version)
        if problem:
            sys.exit(f"release-notes: {problem}")
    if args.check:
        when = dated.group(1) if dated else "not dated yet"
        print(f"release-notes: {args.changelog} has an entry for {version} "
              f"({len(entry.splitlines())} lines, {when})")
        return 0

    if not args.repo or not re.fullmatch(r"[\w.-]+/[\w.-]+", args.repo):
        sys.exit("release-notes: --repo owner/name is required")
    if args.signed_by and not re.fullmatch(r"https://[\w./@+-]+", args.signed_by):
        sys.exit(f"release-notes: {args.signed_by!r} is not a certificate identity")

    print(absolute_links(entry, args.repo, args.tag))
    print()
    print(verification(args.tag, args.repo, args.signed_by, args.attested))
    return 0


if __name__ == "__main__":
    sys.exit(main())
