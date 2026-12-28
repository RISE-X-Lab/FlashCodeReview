"""Offline checks for the clean-inclusive scoring protocol."""

from pathlib import Path
from tempfile import TemporaryDirectory
from unittest import IsolatedAsyncioTestCase, TestCase
from unittest.mock import AsyncMock

from common import pr_background
from prepare_legoreview import patch_body
from score_legoreview import Judge, macro, score_case, validate_decision


def review(status="complete", findings=()):
    return {"case_id": "test", "status": status,
            "report": {"comments": [{"content": text} for text in findings]}}


class ScoringTests(IsolatedAsyncioTestCase):
    async def test_clean_prs(self):
        empty = await score_case(None, None, [], review())
        flagged = await score_case(None, None, [], review(findings=["Minor issue"]))
        self.assertEqual(macro([empty]), {"precision": 1, "recall": 1, "f1": 1})
        self.assertEqual(macro([flagged]), {"precision": 0, "recall": 1, "f1": 0})

    async def test_incomplete_reviews_stay_in_denominator(self):
        for status in ("error", "timeout", "partial"):
            for labels in ([], [{"comment": "issue"}]):
                result = await score_case(None, None, labels, review(status))
                self.assertEqual(macro([result]), {"precision": 0, "recall": 0, "f1": 0})

    async def test_f1_is_averaged_per_pr(self):
        matcher = AsyncMock()
        matcher.evaluate_review.return_value = {"tp": 1, "fp": 0, "fn": 1, "errors_count": 0}
        labels = [{"comment": "A"}, {"comment": "B"}]
        hit = await score_case(matcher, None, labels, review(findings=["A"]))
        matcher.evaluate_review.assert_awaited_once_with(None, labels, ["A"])
        clean = await score_case(None, None, [], review(findings=["C"]))
        self.assertEqual(macro([hit, clean]), {"precision": 0.5, "recall": 0.75, "f1": 1 / 3})

    async def test_judge_failure_is_not_a_miss(self):
        matcher = AsyncMock()
        matcher.evaluate_review.return_value = {"errors_count": 1, "errors": [{"error": "timeout"}]}
        with self.assertRaisesRegex(RuntimeError, "timeout"):
            await score_case(matcher, None, [{"comment": "A"}], review(findings=["B"]))
        with TemporaryDirectory() as folder:
            judge = Judge(None, "model", "{golden_comment} {candidate}", Path(folder), 1)
            with self.assertRaisesRegex(ValueError, "offline"):
                await judge.match_comment("A", "B")
        with self.assertRaises(ValueError):
            validate_decision({"match": "false", "confidence": 1})


class SnapshotTests(TestCase):
    def test_hunk_headings_only(self):
        patch = b"@@ -1 +1 @@ old\n-X\n+Y\n"
        self.assertEqual(patch_body(patch), patch_body(patch.replace(b"old", b"new")))
        self.assertNotEqual(patch_body(patch), patch_body(patch.replace(b"+Y", b"+Z")))
        self.assertNotEqual(patch_body(patch), patch_body(patch.replace(b"-1", b"-2")))

    def test_context_limit_counts_bytes(self):
        text, truncated = pr_background("PR", "界" * 6000)
        self.assertTrue(truncated)
        self.assertLessEqual(len(text), 16384)
        self.assertTrue(text.decode().startswith("PR\n\n"))
        self.assertEqual(pr_background("PR", None), (b"PR", False))
