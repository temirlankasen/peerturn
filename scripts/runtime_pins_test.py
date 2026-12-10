"""Release preparation must move every user-visible version, date and heading together."""
import importlib.util
import json
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch


ROOT = Path(__file__).resolve().parent.parent
SPEC = importlib.util.spec_from_file_location("runtime_common", ROOT / "scripts/runtime_common.py")
COMMON = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(COMMON)
PLATFORMS = [{"os": "linux", "arch": "arm64", "adapter_revision": COMMON.E["ADAPTER_REVISION"], "profile": COMMON.E["PROFILE"]}]
CLAUDE = "adapters/claude/.claude-plugin/plugin.json"
CODEX = "adapters/codex/plugin/.codex-plugin/plugin.json"
# A synthetic series, so this file never counts as a stray pin of the real release.
OLD, NEW, DATE = "0.7.2-preview", "0.7.3-preview", "2026-12-01"
HEADING = f"## [{NEW}](https://github.com/example/peerturn/releases/tag/v{NEW}) — {DATE}\n"
CHANGELOG = ("# Changelog\n\nIntro.\n\n## Unreleased\n\n- Verified with claude 2.1.308.\n\n"
             "## [0.7.1-preview](https://github.com/example/peerturn/releases/tag/v0.7.1-preview) — 2026-11-16\n\nOld.\n")
README = (f"# PeerTurn\n\nThe current release is **[v{OLD}](https://github.com/example/peerturn/releases/tag/v{OLD}), "
          f"published 2026-11-04**. Historical 0.1.0-preview.\n\n<!-- runtime-verification -->\n")


def manifest(version):
    return f'{{\n  "name": "peerturn",\n  "version": "{version}",\n  "description": "kept as is"\n}}\n'


def write_tree(root, **overrides):
    files = {name: f"Pinned v{OLD}, published on 2026-11-18.\n" for name in COMMON.PIN_FILES}
    files["scripts/install.sh"] = f"version={OLD}\n"
    files.update({"README.md": README, "CHANGELOG.md": CHANGELOG, CLAUDE: manifest("0.7.2"), CODEX: manifest("0.1.9")})
    files.update(overrides)
    for name, text in files.items():
        (root / name).parent.mkdir(parents=True, exist_ok=True)
        (root / name).write_text(text)
    return files


class PrepareReleaseTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        env = patch.dict("os.environ", {"GITHUB_REPOSITORY": "example/peerturn"})
        env.start()
        self.addCleanup(env.stop)

    def snapshot(self):
        return {str(path.relative_to(self.root)): path.read_text() for path in sorted(self.root.rglob("*")) if path.is_file()}

    def test_both_plugin_manifests_follow_the_pin_even_when_one_had_drifted(self):
        write_tree(self.root)
        COMMON.bump_pins(self.root, "v" + NEW, DATE)
        self.assertEqual((self.root / CLAUDE).read_text(), manifest("0.7.3"))
        self.assertEqual((self.root / CODEX).read_text(), manifest("0.7.3"))

    def test_publication_dates_follow_the_release_but_history_does_not(self):
        write_tree(self.root)
        COMMON.bump_pins(self.root, "v" + NEW, DATE)
        readme = (self.root / "README.md").read_text()
        self.assertIn(f"v{NEW}), published {DATE}**", readme)
        self.assertIn("Historical 0.1.0-preview.", readme)
        for name in COMMON.PIN_FILES - {"scripts/install.sh"}:
            self.assertIn(f"published on {DATE}", (self.root / name).read_text(), name)

    def test_unreleased_heading_becomes_the_release_and_a_new_one_opens(self):
        write_tree(self.root)
        COMMON.bump_pins(self.root, "v" + NEW, DATE)
        text = (self.root / "CHANGELOG.md").read_text()
        self.assertEqual(text.count("## Unreleased\n"), 1)
        self.assertIn("## Unreleased\n\n" + HEADING + "\n- Verified with claude 2.1.308.\n", text)
        self.assertIn("— 2026-11-16", text)

    def test_nothing_is_written_when_any_release_surface_is_missing(self):
        cases = {
            "date missing in README": {"README.md": README.replace("published 2026-11-04", "published soon")},
            "no Unreleased heading": {"CHANGELOG.md": CHANGELOG.replace("## Unreleased", "## Next")},
            "two Unreleased headings": {"CHANGELOG.md": CHANGELOG + "\n## Unreleased\n"},
            "release already in changelog": {"CHANGELOG.md": CHANGELOG + "\n" + HEADING},
            "manifest without version": {CODEX: '{"name": "peerturn"}\n'},
            "manifest with two versions": {CLAUDE: manifest("0.7.2") + manifest("0.7.2")},
            "pin missing from a document": {"docs/install.md": "No pin here.\n"},
        }
        for label, override in cases.items():
            with self.subTest(label), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                write_tree(root, **override)
                before = {str(path.relative_to(root)): path.read_text() for path in root.rglob("*") if path.is_file()}
                with self.assertRaises(ValueError):
                    COMMON.bump_pins(root, "v" + NEW, DATE)
                after = {str(path.relative_to(root)): path.read_text() for path in root.rglob("*") if path.is_file()}
                self.assertEqual(before, after)

    def test_invalid_tag_or_date_is_refused(self):
        write_tree(self.root)
        before = self.snapshot()
        for tag, date in (("v0.2.3", DATE), ("v" + NEW, "2026-13-45"), ("v" + NEW, "tomorrow"), ("v" + NEW, "")):
            with self.subTest(tag=tag, date=date), self.assertRaises(ValueError):
                COMMON.bump_pins(self.root, tag, date)
        self.assertEqual(self.snapshot(), before)

    def test_default_date_is_today_in_utc(self):
        write_tree(self.root)
        COMMON.bump_pins(self.root, "v" + NEW)
        stamp = re.search(r"published (\d{4}-\d{2}-\d{2})\*\*", (self.root / "README.md").read_text())[1]
        self.assertRegex(stamp, r"^20[0-9]{2}-[01][0-9]-[0-3][0-9]$")
        self.assertNotEqual(stamp, "2026-11-04")

    def test_normalisation_ignores_a_manifest_version_but_not_other_changes(self):
        for name in (CLAUDE, CODEX):
            self.assertEqual(COMMON.pin_normalize(name, manifest("0.7.2")), COMMON.pin_normalize(name, manifest("0.7.3")))
            self.assertNotEqual(COMMON.pin_normalize(name, manifest("0.7.2")),
                                COMMON.pin_normalize(name, manifest("0.7.2").replace("kept as is", "changed")))


def tracked_files(root=ROOT):
    listing = subprocess.run(["git", "ls-files", "-z"], cwd=root, capture_output=True, check=True).stdout
    return [name for name in listing.decode().split("\0") if name]


class RepositoryReleaseSurfaceTests(unittest.TestCase):
    """The checked-in files must already agree with what the bump maintains."""

    @classmethod
    def setUpClass(cls):
        cls.root = cls.build_root()
        cls.pin = re.search(r"(?m)^version=(0\.[0-9]+\.[0-9]+-preview)$", (cls.root / "scripts/install.sh").read_text())[1]

    @classmethod
    def build_root(cls):
        return ROOT

    def files(self):
        return tracked_files()

    def test_plugin_manifests_carry_the_pinned_version(self):
        for name in COMMON.MANIFESTS:
            found = re.findall(r'(?m)^\s*"version":\s*"([^"]+)"', (self.root / name).read_text())
            self.assertEqual(found, [self.pin.removesuffix("-preview")], name)

    def test_one_publication_date_across_the_pinned_documents(self):
        dates = {}
        for name in sorted(COMMON.PIN_FILES | {"README.md"}):
            for stamp in re.findall(COMMON.DATE_PATTERN, (self.root / name).read_text()):
                dates.setdefault(stamp[1], []).append(name)
        self.assertEqual(len(dates), 1, dates)

    def test_changelog_names_the_pinned_release_and_keeps_an_open_section(self):
        text = (self.root / "CHANGELOG.md").read_text()
        self.assertEqual(text.count("## Unreleased\n"), 1)
        self.assertRegex(text, rf"(?m)^## \[{re.escape(self.pin)}\]\(\S+/releases/tag/v{re.escape(self.pin)}\) — 20\d\d-\d\d-\d\d$")

    def test_no_other_file_pins_the_current_release_by_accident(self):
        # The registry and the release ledger are what promotion itself writes: a ledger
        # entry names the tag being released, and old tags there are history, not pins.
        allowed = COMMON.PIN_FILES | {"README.md", "CHANGELOG.md", COMMON.RECORDS, COMMON.RELEASES}
        for name in self.files():
            if name.startswith("research/") or name in allowed:
                continue
            try:
                text = (self.root / name).read_text()
            except (UnicodeDecodeError, OSError):
                continue
            with self.subTest(name):
                self.assertFalse(self.pin in text, name + " pins the release: add it to PIN_FILES so the bump moves it")


class PreparedReleaseSurfaceTests(RepositoryReleaseSurfaceTests):
    """The same checks on a tree prepared the way promotion prepares the next release."""

    @classmethod
    def build_root(cls):
        temp = tempfile.TemporaryDirectory()
        cls.addClassCleanup(temp.cleanup)
        root = Path(temp.name)
        for name in tracked_files():
            if not name.startswith("research/"):
                (root / name).parent.mkdir(parents=True, exist_ok=True)
                shutil.copy2(ROOT / name, root / name)
        pin = re.search(r"(?m)^version=(0\.[0-9]+\.[0-9]+-preview)$", (root / "scripts/install.sh").read_text())[1]
        tag = COMMON.next_tag(["v" + pin], COMMON.pin_series(root))
        changelog = root / "CHANGELOG.md"
        # Maintainers fill the open section; the qualification note joins it.
        changelog.write_text(changelog.read_text().replace(
            "## Unreleased\n", "## Unreleased\n\n### Fixed\n\n- A fix this release ships.\n- Verified with claude 2.1.308.\n", 1))
        COMMON.bump_pins(root, tag, "2030-01-02")
        ledger = [{"runtime": "claude", "version": "2.1.308", "run_id": 123, "qualified_sha": "a" * 40,
                   "tag": tag, "policy": COMMON.POLICY, "platforms": PLATFORMS}]
        (root / COMMON.RELEASES).write_text(json.dumps(ledger, indent=2) + "\n")
        return root

    def files(self):
        return [str(path.relative_to(self.root)) for path in self.root.rglob("*") if path.is_file()]

    def test_the_prepared_release_is_the_next_one_with_its_ledger_entry(self):
        self.assertNotEqual(self.pin, tracked_pin())
        self.assertIn("v" + self.pin, (self.root / COMMON.RELEASES).read_text())
        text = (self.root / "CHANGELOG.md").read_text()
        self.assertIn("— 2030-01-02\n\n### Fixed\n\n- A fix this release ships.\n", text)


def tracked_pin():
    return re.search(r"(?m)^version=(0\.[0-9]+\.[0-9]+-preview)$", (ROOT / "scripts/install.sh").read_text())[1]


if __name__ == "__main__":
    unittest.main()
