"""A promotion commit carries the full release bump and still compares equal to qualified code."""
import sys
from pathlib import Path
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
import runtime_promote_test as base  # noqa: E402

PROMOTE = base.PROMOTE


class PromotionPinTests(unittest.TestCase):
    # Reuse the fake repository and API of the promotion tests without re-running them.
    setUp = base.RuntimePromoteTests.setUp
    repository_tree = base.RuntimePromoteTests.repository_tree
    writes = base.RuntimePromoteTests.writes

    def test_promotion_moves_manifests_dates_and_changelog_with_the_pins(self):
        PROMOTE.promote(self.api, self.api.run)
        changes = next(call[2]["tree"] for call in self.writes() if call[1] == "git/trees")
        updated = {item["path"]: item for item in changes}
        for path in PROMOTE.C["MANIFESTS"]:
            self.assertEqual(updated[path]["content"], '{\n  "version": "0.1.2"\n}\n')
            self.assertEqual(updated[path]["mode"], self.main_entries[path]["mode"])
        self.assertNotIn("2026-01-01", updated["README.md"]["content"])
        self.assertIn("historical 0.1.0-preview", updated["README.md"]["content"])
        self.assertIn("## Unreleased\n\n## [0.1.2-preview](https://github.com/", updated["CHANGELOG.md"]["content"])

    def test_a_bump_is_not_code_drift_but_other_manifest_edits_are(self):
        path = next(iter(PROMOTE.C["MANIFESTS"]))
        self.main_entries[path].update(sha="bumped", content='{\n  "version": "0.1.2"\n}\n')
        doc = "docs/install.md"
        self.main_entries[doc].update(sha="redated", content="Release pin 0.1.2-preview, published on 2026-02-02\n")
        self.qualified_entries[doc]["content"] = "Release pin 0.1.1-preview, published on 2026-01-01\n"
        self.assertTrue(PROMOTE.same_code(self.main_entries, self.qualified_entries, self.api))
        self.main_entries[path]["content"] = '{\n  "version": "0.1.2",\n  "hooks": "./other"\n}\n'
        self.assertFalse(PROMOTE.same_code(self.main_entries, self.qualified_entries, self.api))

    def test_a_manifest_missing_from_main_stops_the_promotion_before_any_write(self):
        for entries in (self.main_entries, self.qualified_entries):
            del entries[next(iter(PROMOTE.C["MANIFESTS"]))]
        with self.assertRaises(ValueError):
            PROMOTE.promote(self.api, self.api.run)
        self.assertEqual(self.writes(), [])


if __name__ == "__main__":
    unittest.main()
