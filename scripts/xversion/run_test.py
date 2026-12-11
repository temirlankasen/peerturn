"""The stand writes nothing, and removes nothing, unless mktemp made its root.

Each case puts a fake mktemp first on PATH inside a throw-away sandbox, runs
run.sh from a working directory there and checks that the run fails before
touching any file of the sandbox. A fake go answers only where the toolchain
is, so a run that gets past the refusal ends quickly instead of building.
"""
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

RUN = Path(__file__).resolve().parent / "run.sh"

FAKES = {
    "fails silently": "exit 1\n",
    "prints nothing": "exit 0\n",
    "names the working directory": 'printf "%s\\n" "$PT_FAKE_WORK"\n',
    "names a directory it did not make": 'printf "%s\\n" "${2%XXXXXX}abcdef"\n',
    "names a directory that holds files": (
        'dir="${2%XXXXXX}abcdef"\nmkdir "$dir"\nprintf "kept" >"$dir/found"\n'
        'printf "%s\\n" "$dir"\n'),
}


FAKE_GO = """#!/bin/sh
case "$1 $2" in
"env GOROOT") printf '%s\\n' "$PT_FAKE_GOROOT" ;;
"env GOCACHE" | "env GOMODCACHE") printf '%s\\n' "$PT_FAKE_GOROOT/cache" ;;
*) echo "the stand reached go $*" >&2; exit 1 ;;
esac
"""


def snapshot(top):
    seen = {}
    for base, dirs, files in os.walk(top):
        for name in dirs + files:
            path = Path(base) / name
            rel = path.relative_to(top).as_posix()
            seen[rel] = "dir" if path.is_dir() else path.read_bytes()
    return seen


class MktempRefusalTest(unittest.TestCase):
    def run_with(self, body):
        sandbox = Path(tempfile.mkdtemp(prefix="ptxversion-test.")).resolve()
        self.addCleanup(shutil.rmtree, sandbox)
        work, tmp, home, fake, goroot = (sandbox / name for name in ("work", "tmp", "home", "bin", "goroot"))
        for path in (work, tmp, home, fake, goroot / "bin"):
            path.mkdir(parents=True)
        (work / "keep.txt").write_text("the caller's file\n")
        for path, text in ((fake / "mktemp", "#!/bin/sh\n" + body), (fake / "go", FAKE_GO),
                           (goroot / "bin" / "go", FAKE_GO)):
            path.write_text(text)
            path.chmod(0o755)
        before = snapshot(sandbox)
        env = {"PATH": str(fake) + os.pathsep + os.environ["PATH"], "HOME": str(home),
               "TMPDIR": str(tmp), "PT_XVERSION_OLD": "HEAD", "PT_FAKE_WORK": str(work),
               "PT_FAKE_GOROOT": str(goroot)}
        result = subprocess.run(["sh", str(RUN)], cwd=work, env=env, capture_output=True,
                                text=True, timeout=60, check=False)
        return sandbox, before, result

    def test_every_refusal_leaves_the_sandbox_alone(self):
        for case, body in FAKES.items():
            with self.subTest(case):
                sandbox, before, result = self.run_with(body)
                after = snapshot(sandbox)
                if case == "names a directory that holds files":
                    made = "tmp/" + next(name for name in os.listdir(sandbox / "tmp"))
                    self.assertEqual(after.pop(made + "/found", None), b"kept")
                    self.assertEqual(after.pop(made, None), "dir")
                self.assertEqual(sorted(set(after) ^ set(before)), [])
                self.assertEqual(after, before)
                self.assertNotEqual(result.returncode, 0, result.stdout)
                self.assertIn("xversion: mktemp", result.stderr)


if __name__ == "__main__":
    unittest.main()
