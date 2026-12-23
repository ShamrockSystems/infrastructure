"""Unit tests for modules/ci/_pr-metrics.py, on a throwaway git repository."""

from __future__ import annotations

import importlib.util
import os
import subprocess
import sys
import tempfile
import textwrap
import unittest
from pathlib import Path

_CI_DIR = Path(__file__).resolve().parent
_spec = importlib.util.spec_from_file_location(
    "_pr_metrics", _CI_DIR / "_pr-metrics.py"
)
assert _spec is not None and _spec.loader is not None
pm = importlib.util.module_from_spec(_spec)
sys.modules["_pr_metrics"] = pm
_spec.loader.exec_module(pm)


class PureTest(unittest.TestCase):
    def test_area(self):
        cases = {
            "modules/kubernetes/apps/_projects/internal/store/runs.go": "go",
            "x/runs_test.go": "go-test",
            "modules/kubernetes/apps/_projects/web/src/pages/Settings.tsx": "web",
            "flake.lock": "lock",
            "modules/x.nix": "nix",
            "a/migrations/040_x.sql": "sql",
            "docs/networks.md": "docs",
            "modules/ci/_x.py": "python",
            "justfile": "other",
        }
        for path, want in cases.items():
            self.assertEqual(pm.area(path), want, path)

    def test_parse_numstat_renames_and_binary(self):
        rows = pm.parse_numstat(
            "3\t1\tdocs/{old.md => new.md}\n-\t-\timg.png\n2\t0\ta.go\n"
        )
        self.assertEqual(
            rows, [("docs/new.md", 3, 1), ("img.png", 0, 0), ("a.go", 2, 0)]
        )

    def test_comment_share(self):
        self.assertEqual(
            pm.comment_share("a.go", ["// why", "x := 1", "", "  // more"]), (3, 2)
        )
        self.assertEqual(pm.comment_share("a.txt", ["# not a comment here"]), (1, 0))

    def test_parse_gocyclo(self):
        got = pm.parse_gocyclo(
            "25 store (*Store).Claim store/runs.go:10:1\n3 main main main.go:1:1\n"
        )
        self.assertEqual(got, {"store.(*Store).Claim": 25, "main.main": 3})


class RepoTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.git("init", "-q", "-b", "main")
        self.git("config", "user.email", "t@example.com")
        self.git("config", "user.name", "t")

    def git(self, *args, date=None):
        env = dict(os.environ)
        if date:
            env["GIT_COMMITTER_DATE"] = env["GIT_AUTHOR_DATE"] = date
        return subprocess.run(
            ["git", *args],
            cwd=self.dir.name,
            check=True,
            capture_output=True,
            text=True,
            env=env,
        ).stdout

    def write(self, path, text):
        p = Path(self.dir.name, path)
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(textwrap.dedent(text))

    def commit(self, msg, date):
        self.git("add", "-A")
        self.git("commit", "-q", "-m", msg, date=date)

    def test_measure(self):
        self.write(
            "svc/main.go", "package main\n\nfunc main() {\n\ta := 1\n\t_ = a\n}\n"
        )
        self.write("docs/a.md", "old line\n" * 5)
        self.write("db/migrations/001_init.sql", "select 1;\n")
        self.write("cfg.nix", "{\n  a = 1;\n}\n")
        self.commit("base", "2026-12-10T00:00:00Z")
        self.git("checkout", "-q", "-b", "topic")
        # A re-indent, a comment-heavy new file, tests, docs growth, a knob,
        # a migration number already taken, and deletions of young lines.
        self.write("cfg.nix", "{\n    a = 1;\n}\n")
        self.write(
            "svc/notes.go",
            "package main\n" + "// why this exists\n" * 25 + "var x = 1\n",
        )
        self.write(
            "svc/main_test.go", "package main\n" + "// t\nfunc TestA() {}\n" * 30
        )
        self.write("docs/b.md", "new docs line that is reasonably long\n" * 80)
        self.write("svc/knob.go", 'package main\n\nconst k = "PROJECTS_NEW_KNOB"\n')
        self.write("db/migrations/001_more.sql", "select 2;\n")
        self.write("docs/a.md", "old line\n")
        self.commit("topic", "2026-12-11T00:00:00Z")

        m = pm.measure(pm.Git(self.dir.name), "main", "topic")
        self.assertEqual(m["size"]["nix"], {"added": 1, "deleted": 1})
        self.assertEqual(m["whitespace_only"], 2)
        self.assertEqual(
            [f["file"] for f in m["comment_heavy_files"]],
            ["svc/main_test.go", "svc/notes.go"],
        )
        self.assertGreater(m["go_test_ratio"], 1.5)
        # 4 docs lines, a day old at the head; the re-indented nix line
        # moved rather than went.
        self.assertEqual(m["rework"], {"deleted": 4, "young": 4})
        self.assertEqual(m["knobs"], ["PROJECTS_NEW_KNOB"])
        self.assertEqual(
            m["migrations"],
            [{"file": "db/migrations/001_more.sql", "number": "001", "taken": True}],
        )
        self.assertGreater(m["docs_growth_bytes"], 2048)

        out = pm.markdown(m)
        self.assertIn("| go-test |", out)
        self.assertIn("new knobs: PROJECTS_NEW_KNOB", out)
        self.assertIn("migration number 001 is already taken", out)
        self.assertIn("svc/notes.go: 25 of 27 added lines are comments", out)


if __name__ == "__main__":
    unittest.main()
