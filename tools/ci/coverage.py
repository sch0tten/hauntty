#!/usr/bin/env python3
"""Per-package statement coverage from a Go cover profile, held to a floor.

    tools/ci/coverage.py coverage.out --floor-file .github/coverage-floor.txt

Prints a Markdown table (one row per package, then the total) and exits 1 if
the total is below the floor. The percentages are the ones `go test -cover`
prints: covered statements over statements, per package; the total is the same
ratio over every package in the profile, including packages with no tests.

The floor file holds one number, the minimum total in percent; lines that
start with '#' are comments. Standard library only.
"""
import argparse
import os
import sys


def read_profile(path):
    """Return {block: (statements, hit)}; a block seen twice keeps a hit."""
    blocks = {}
    with open(path, encoding="utf-8") as f:
        for lineno, line in enumerate(f, 1):
            line = line.strip()
            if not line or line.startswith("mode:"):
                continue
            try:
                where, statements, count = line.rsplit(" ", 2)
                statements, count = int(statements), int(count)
                where.rsplit(":", 1)[1]  # file:start,end
            except (ValueError, IndexError):
                sys.exit(f"coverage: {path}:{lineno}: not a cover profile line: {line!r}")
            hit = count > 0 or blocks.get(where, (0, False))[1]
            blocks[where] = (statements, hit)
    if not blocks:
        sys.exit(f"coverage: {path} has no coverage blocks")
    return blocks


def by_package(blocks):
    packages = {}
    for where, (statements, hit) in blocks.items():
        package = os.path.dirname(where.rsplit(":", 1)[0])
        total, covered = packages.get(package, (0, 0))
        packages[package] = (total + statements, covered + (statements if hit else 0))
    return packages


def read_floor(path):
    numbers = []
    with open(path, encoding="utf-8") as f:
        for line in f:
            line = line.strip()
            if line and not line.startswith("#"):
                numbers.append(line)
    if len(numbers) != 1:
        sys.exit(f"coverage: {path} must hold exactly one number, found {len(numbers)}")
    try:
        floor = float(numbers[0])
    except ValueError:
        sys.exit(f"coverage: {path}: {numbers[0]!r} is not a number")
    if not 0 <= floor <= 100:
        sys.exit(f"coverage: {path}: {floor} is not a percentage")
    return floor


def percent(covered, total):
    return 100.0 * covered / total if total else 0.0


def main():
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    ap.add_argument("profile", help="file written by `go test -coverprofile`")
    ap.add_argument("--floor-file", help="file with the minimum total, in percent")
    args = ap.parse_args()

    packages = by_package(read_profile(args.profile))
    prefix = os.path.commonpath(list(packages)) if len(packages) > 1 else ""
    all_total = sum(t for t, _ in packages.values())
    all_covered = sum(c for _, c in packages.values())
    total = percent(all_covered, all_total)

    print("| Package | Statements | Covered | Coverage |")
    print("|---|---:|---:|---:|")
    for package in sorted(packages):
        statements, covered = packages[package]
        name = os.path.relpath(package, prefix) if prefix else package
        name = "(module root)" if name == "." else name
        print(f"| `{name}` | {statements} | {covered} | {percent(covered, statements):.1f}% |")
    print(f"| **total** | {all_total} | {all_covered} | **{total:.1f}%** |")

    if not args.floor_file:
        return 0
    floor = read_floor(args.floor_file)
    print()
    # Compared at the precision that is printed, so that a total shown as
    # equal to the floor passes.
    if round(total, 1) < floor:
        print(f"Total coverage {total:.1f}% is below the floor of {floor:.1f}% ({args.floor_file}).")
        print(f"coverage: {total:.1f}% is below the floor of {floor:.1f}%", file=sys.stderr)
        return 1
    print(f"Total coverage {total:.1f}% meets the floor of {floor:.1f}% ({args.floor_file}).")
    if total - floor >= 1.0:
        print(f"The floor can be raised to {int(total)}.0.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
