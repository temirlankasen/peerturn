"""Qualification, then release, again and again: closed releases keep their own record."""
import json
from pathlib import Path
import re
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
import runtime_pins_test as base  # noqa: E402

COMMON = base.COMMON
FIRST = "https://github.com/example/peerturn/actions/runs/101"
SECOND = "https://github.com/example/peerturn/actions/runs/102"
CLEAN_CHANGELOG = ("# Changelog\n\nIntro.\n\n## Unreleased\n\n"
                   "## [0.7.1-preview](https://github.com/example/peerturn/releases/tag/v0.7.1-preview) — 2026-11-16\n\nOld.\n")


def section(changelog, title):
    """The text of one second-level section, heading included."""
    found = re.search(r"(?ms)^## " + re.escape(title) + r".*?(?=^## |\Z)", changelog)
    return found[0] if found else None


class ReleaseCycleTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        env = patch.dict("os.environ", {"GITHUB_REPOSITORY": "example/peerturn"})
        env.start()
        self.addCleanup(env.stop)
        base.write_tree(self.root, **{"CHANGELOG.md": CLEAN_CHANGELOG})
        registry = self.root / COMMON.RECORDS
        registry.parent.mkdir(parents=True, exist_ok=True)
        registry.write_text(json.dumps({"claude": [dict(version="2.1.306", reference="historical", **base.PLATFORMS[0])],
                                        "codex": [dict(version="0.163.0", reference="historical", **base.PLATFORMS[0])]}, indent=2) + "\n")

    def cycle(self, evidence, tag):
        """What promotion does: record the qualification, then prepare the release."""
        changed = COMMON.update_records(self.root, "claude", "2.1.308", evidence, base.PLATFORMS)
        if changed:
            COMMON.bump_pins(self.root, tag, "2026-12-01")
        return changed

    def changelog(self):
        return (self.root / "CHANGELOG.md").read_text()

    def snapshot(self):
        return {str(path.relative_to(self.root)): path.read_bytes() for path in sorted(self.root.rglob("*")) if path.is_file()}

    def test_the_note_joins_the_release_it_qualified(self):
        self.assertTrue(self.cycle(FIRST, "v0.7.3-preview"))
        text = self.changelog()
        self.assertIn(FIRST, section(text, "[0.7.3-preview]"))
        self.assertNotIn(FIRST, section(text, "Unreleased"))
        self.assertEqual(text.count("## Unreleased\n"), 1)

    def test_a_later_qualification_of_the_same_version_never_rewrites_a_closed_release(self):
        self.cycle(FIRST, "v0.7.3-preview")
        closed = section(self.changelog(), "[0.7.3-preview]")
        older = section(self.changelog(), "[0.7.1-preview]")
        self.assertTrue(self.cycle(SECOND, "v0.7.4-preview"))
        text = self.changelog()
        self.assertEqual(section(text, "[0.7.3-preview]"), closed)
        self.assertEqual(section(text, "[0.7.1-preview]"), older)
        self.assertIn(FIRST, section(text, "[0.7.3-preview]"))
        self.assertNotIn(SECOND, section(text, "[0.7.3-preview]"))
        self.assertIn(SECOND, section(text, "[0.7.4-preview]"))
        self.assertEqual(text.count(FIRST), 1)
        self.assertEqual(text.count("## Unreleased\n"), 1)
        self.assertEqual(section(text, "Unreleased").strip(), "## Unreleased")

    def test_requalification_before_the_release_replaces_the_note_in_the_open_section(self):
        COMMON.update_records(self.root, "claude", "2.1.308", FIRST, base.PLATFORMS)
        self.assertTrue(COMMON.update_records(self.root, "claude", "2.1.308", SECOND, base.PLATFORMS))
        text = self.changelog()
        self.assertEqual(text.count("Verified with claude 2.1.308"), 1)
        self.assertIn(SECOND, section(text, "Unreleased"))
        self.assertNotIn(FIRST, text)

    def test_rerunning_a_finished_qualification_changes_nothing(self):
        self.cycle(FIRST, "v0.7.3-preview")
        before = self.snapshot()
        self.assertFalse(self.cycle(FIRST, "v0.7.4-preview"))
        self.assertEqual(self.snapshot(), before)

    def test_preparing_the_same_tag_twice_refuses_and_leaves_the_closed_release_alone(self):
        self.cycle(FIRST, "v0.7.3-preview")
        before = self.snapshot()
        with self.assertRaises(ValueError):
            COMMON.bump_pins(self.root, "v0.7.3-preview", "2026-12-09")
        self.assertEqual(self.snapshot(), before)

    def test_a_pin_already_at_the_release_opens_the_heading_once_and_no_more(self):
        for name in COMMON.PIN_FILES | {"README.md"}:
            (self.root / name).write_text((self.root / name).read_text().replace(base.OLD, base.NEW))
        installer = self.root / "scripts/install.sh"
        COMMON.bump_pins(self.root, "v" + base.NEW, base.DATE)
        self.assertEqual(self.changelog().count("## [" + base.NEW + "]"), 1)
        self.assertEqual(installer.read_text(), f"version={base.NEW}\n")
        before = self.snapshot()
        with self.assertRaises(ValueError):
            COMMON.bump_pins(self.root, "v" + base.NEW, base.DATE)
        self.assertEqual(self.snapshot(), before)


if __name__ == "__main__":
    unittest.main()
