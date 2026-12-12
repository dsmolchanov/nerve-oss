#!/usr/bin/env python3
"""Unit tests for scripts/ci/verify_approval_gate_tests.py."""

import json
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import verify_approval_gate_tests as verifier


def make_events(*items):
    return [json.dumps(item) for item in items]


class VerifyApprovalGateTestsCase(unittest.TestCase):
    def test_passes_when_all_required_pass_with_zero_skips(self):
        required = verifier.parse_manifest(
            [
                "# comment",
                "",
                "neuralmail/internal/store TestA",
                "neuralmail/internal/approval TestB",
            ]
        )
        events = make_events(
            {"Action": "run", "Package": "neuralmail/internal/store", "Test": "TestA"},
            {"Action": "pass", "Package": "neuralmail/internal/store", "Test": "TestA"},
            {"Action": "pass", "Package": "neuralmail/internal/store"},
            {"Action": "run", "Package": "neuralmail/internal/approval", "Test": "TestB"},
            {"Action": "pass", "Package": "neuralmail/internal/approval", "Test": "TestB"},
            {"Action": "pass", "Package": "neuralmail/internal/approval"},
        )
        ok, errors, passed = verifier.verify_test_events(events, required)
        self.assertTrue(ok, errors)
        self.assertEqual(passed, 2)

    def test_fails_on_any_skipped_test_even_if_required_tests_passed(self):
        required = verifier.parse_manifest(["neuralmail/internal/store TestA"])
        events = make_events(
            {"Action": "pass", "Package": "neuralmail/internal/store", "Test": "TestA"},
            {"Action": "skip", "Package": "neuralmail/internal/store", "Test": "TestOtherSkipped"},
            {"Action": "pass", "Package": "neuralmail/internal/store"},
        )
        ok, errors, _ = verifier.verify_test_events(events, required)
        self.assertFalse(ok)
        self.assertTrue(any("skipped" in e for e in errors), errors)

    def test_fails_on_missing_required_test(self):
        required = verifier.parse_manifest(
            [
                "neuralmail/internal/store TestA",
                "neuralmail/internal/store TestMissing",
            ]
        )
        events = make_events(
            {"Action": "pass", "Package": "neuralmail/internal/store", "Test": "TestA"},
            {"Action": "pass", "Package": "neuralmail/internal/store"},
        )
        ok, errors, passed = verifier.verify_test_events(events, required)
        self.assertFalse(ok)
        self.assertEqual(passed, 1)
        self.assertTrue(any("TestMissing" in e for e in errors), errors)

    def test_fails_when_required_test_runs_in_wrong_package(self):
        required = verifier.parse_manifest(["neuralmail/internal/store TestA"])
        events = make_events(
            {"Action": "pass", "Package": "neuralmail/internal/other", "Test": "TestA"},
            {"Action": "pass", "Package": "neuralmail/internal/other"},
        )
        ok, errors, passed = verifier.verify_test_events(events, required)
        self.assertFalse(ok)
        self.assertEqual(passed, 0)
        self.assertTrue(any("missing required passing tests" in e for e in errors), errors)

    def test_fails_on_failed_test_or_package(self):
        required = verifier.parse_manifest(["neuralmail/internal/store TestA"])
        events = make_events(
            {"Action": "pass", "Package": "neuralmail/internal/store", "Test": "TestA"},
            {"Action": "fail", "Package": "neuralmail/internal/store", "Test": "TestBoom"},
            {"Action": "fail", "Package": "neuralmail/internal/store"},
        )
        ok, errors, _ = verifier.verify_test_events(events, required)
        self.assertFalse(ok)
        self.assertTrue(any("failed tests/packages" in e for e in errors), errors)

    def test_fails_on_malformed_json_or_empty_stream(self):
        required = verifier.parse_manifest(["neuralmail/internal/store TestA"])
        ok_empty, errors_empty, _ = verifier.verify_test_events([], required)
        self.assertFalse(ok_empty)
        self.assertTrue(any("empty" in e for e in errors_empty), errors_empty)

        ok_bad, errors_bad, _ = verifier.verify_test_events(["not json"], required)
        self.assertFalse(ok_bad)
        self.assertTrue(any("invalid JSON" in e for e in errors_bad), errors_bad)

    def test_manifest_rejects_empty_and_duplicates(self):
        with self.assertRaises(ValueError):
            verifier.parse_manifest(["# only comments", "   "])
        with self.assertRaises(ValueError):
            verifier.parse_manifest(
                [
                    "neuralmail/internal/store TestA",
                    "neuralmail/internal/store TestA",
                ]
            )

    def test_cli_main_roundtrip_and_repo_manifest_parses(self):
        repo_manifest = Path(__file__).resolve().parent / "approval_gate_required_tests.txt"
        entries = verifier.parse_manifest(repo_manifest.read_text(encoding="utf-8").splitlines())
        self.assertGreaterEqual(len(entries), 30)

        with tempfile.TemporaryDirectory() as tmp:
            log_path = Path(tmp) / "events.jsonl"
            lines = [
                json.dumps({"Action": "pass", "Package": pkg, "Test": test})
                for pkg, test in entries
            ]
            log_path.write_text("\n".join(lines) + "\n", encoding="utf-8")
            rc = verifier.main(["--manifest", str(repo_manifest), str(log_path)])
            self.assertEqual(rc, 0)


if __name__ == "__main__":
    unittest.main()
