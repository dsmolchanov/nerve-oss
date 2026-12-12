#!/usr/bin/env python3
"""Verify `go test -json` output for the mandatory approval-gate PG16 CI gate.

Enforces three fail-closed invariants:
  1. Zero failed tests or packages (including build/JSON parse failures).
  2. Zero skipped tests or packages (Action == "skip").
  3. Every required test listed in --manifest explicitly recorded Action == "pass".
"""

from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path
from typing import Iterable, List, Optional, Sequence, Set, Tuple

ManifestEntry = Tuple[Optional[str], str]


def parse_manifest(lines: Iterable[str]) -> List[ManifestEntry]:
    entries: List[ManifestEntry] = []
    seen: Set[ManifestEntry] = set()
    for lineno, raw in enumerate(lines, start=1):
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        parts = line.split()
        if len(parts) == 1:
            entry: ManifestEntry = (None, parts[0])
        elif len(parts) == 2:
            entry = (parts[0], parts[1])
        else:
            raise ValueError(
                f"manifest line {lineno}: expected '<test>' or '<package> <test>', got {raw!r}"
            )
        if entry in seen:
            raise ValueError(f"manifest line {lineno}: duplicate entry {line!r}")
        seen.add(entry)
        entries.append(entry)
    if not entries:
        raise ValueError("manifest contains no required test entries")
    return entries


def verify_test_events(
    lines: Iterable[str],
    required: Sequence[ManifestEntry],
) -> Tuple[bool, List[str], int]:
    """Verify a go test -json event stream against required manifest entries.

    Returns (ok, errors, passed_required_count).
    """
    errors: List[str] = []
    passed_by_pkg_and_test: Set[Tuple[str, str]] = set()
    passed_test_names: Set[str] = set()
    failed: List[str] = []
    skipped: List[str] = []
    event_count = 0

    for lineno, raw in enumerate(lines, start=1):
        line = raw.strip()
        if not line:
            continue
        try:
            event = json.loads(line)
        except json.JSONDecodeError as exc:
            errors.append(f"line {lineno}: invalid JSON in go test stream: {exc}")
            continue
        if not isinstance(event, dict):
            errors.append(f"line {lineno}: expected JSON object, got {type(event).__name__}")
            continue

        event_count += 1
        action = event.get("Action")
        pkg = event.get("Package") or ""
        test = event.get("Test") or ""
        label = f"{pkg} {test}".strip() if pkg or test else f"line {lineno}"

        if action == "fail":
            failed.append(label)
        elif action == "skip":
            skipped.append(label)
        elif action == "pass" and test:
            passed_by_pkg_and_test.add((pkg, test))
            passed_test_names.add(test)

    if event_count == 0:
        errors.append("empty go test -json event stream")

    if failed:
        errors.append("failed tests/packages: " + ", ".join(sorted(set(failed))))
    if skipped:
        errors.append("skipped tests/packages (zero-skip gate violated): " + ", ".join(sorted(set(skipped))))

    passed_required = 0
    missing: List[str] = []
    for req_pkg, req_test in required:
        if req_pkg is None:
            matched = req_test in passed_test_names
        else:
            matched = (req_pkg, req_test) in passed_by_pkg_and_test
        if matched:
            passed_required += 1
        else:
            missing.append(f"{req_pkg} {req_test}".strip() if req_pkg else req_test)

    if missing:
        errors.append("missing required passing tests: " + ", ".join(missing))

    return (len(errors) == 0), errors, passed_required


def main(argv: Optional[Sequence[str]] = None) -> int:
    parser = argparse.ArgumentParser(
        description="Verify go test -json stream has zero failures, zero skips, and all required approval-gate tests passing."
    )
    parser.add_argument(
        "--manifest",
        required=True,
        help="Path to required tests manifest file.",
    )
    parser.add_argument(
        "json_files",
        nargs="*",
        help="Path(s) to go test -json output files (defaults to stdin if omitted or '-').",
    )
    args = parser.parse_args(argv)

    try:
        manifest_text = Path(args.manifest).read_text(encoding="utf-8")
        required = parse_manifest(manifest_text.splitlines())
    except (OSError, ValueError) as exc:
        print(f"ERROR loading manifest {args.manifest}: {exc}", file=sys.stderr)
        return 2

    stream_lines: List[str] = []
    if not args.json_files or args.json_files == ["-"]:
        stream_lines = sys.stdin.read().splitlines()
    else:
        for path in args.json_files:
            try:
                stream_lines.extend(Path(path).read_text(encoding="utf-8").splitlines())
            except OSError as exc:
                print(f"ERROR reading test log {path}: {exc}", file=sys.stderr)
                return 2

    ok, errors, passed_required = verify_test_events(stream_lines, required)
    if not ok:
        for err in errors:
            print(f"FAIL: {err}", file=sys.stderr)
        return 1

    print(
        f"approval-gate test verification passed: {passed_required}/{len(required)} required tests passed, 0 failed, 0 skipped"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
