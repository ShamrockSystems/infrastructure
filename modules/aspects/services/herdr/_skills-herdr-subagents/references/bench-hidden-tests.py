"""Hidden grading tests for the free-runs task (bench-task.txt).
Run from the rackviz worktree root: python3 /path/to/bench-hidden-tests.py"""
import contextlib, io, json, os, sys, tempfile, unittest
sys.path.insert(0, os.getcwd())
from rackviz.model import rack_from_dict
from rackviz import model
from rackviz.render import main

def rack(units, devs):
    return rack_from_dict({"name": "r", "units": units,
        "devices": [{"name": f"d{i}", "top": t, "height": h} for i, (t, h) in enumerate(devs)]})

class FreeRuns(unittest.TestCase):
    def test_example(self):
        r = rack(42, [(42,1),(40,2),(30,10),(15,4),(3,3)])
        self.assertEqual(r.free_runs(), [(41,41),(38,31),(20,16),(11,4)])
    def test_empty_rack(self):
        self.assertEqual(rack(5, []).free_runs(), [(5,1)])
    def test_full_rack(self):
        self.assertEqual(rack(3, [(3,3)]).free_runs(), [])
    def test_edges(self):
        self.assertEqual(rack(6, [(5,4)]).free_runs(), [(6,6),(1,1)])
    def test_returns_tuples(self):
        self.assertTrue(all(type(x) is tuple for x in rack(4, [(2,1)]).free_runs()))

class Cli(unittest.TestCase):
    def run_cli(self, d, *args):
        with tempfile.NamedTemporaryFile("w", suffix=".json", delete=False) as f:
            json.dump(d, f)
        out, err = io.StringIO(), io.StringIO()
        try:
            with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
                rc = main([f.name, *args])
        finally:
            os.unlink(f.name)
        return rc, out.getvalue().strip(), err.getvalue()
    def d(self, units, devs):
        return {"name": "r", "units": units,
                "devices": [{"name": f"d{i}", "top": t, "height": h} for i, (t, h) in enumerate(devs)]}
    def test_runs_flag(self):
        self.assertEqual(self.run_cli(self.d(42, [(42,1),(40,2),(30,10),(15,4),(3,3)]), "--free", "--runs")[:2],
                         (0, "41,38-31,20-16,11-4"))
    def test_runs_none(self):
        self.assertEqual(self.run_cli(self.d(2, [(2,2)]), "--free", "--runs")[:2], (0, "none"))
    def test_runs_requires_free(self):
        rc, out, err = self.run_cli(self.d(2, []), "--runs")
        self.assertEqual(rc, 2); self.assertIn("error:", err); self.assertIn("--free", err)
    def test_free_unchanged(self):
        self.assertEqual(self.run_cli(self.d(4, [(3,2)]), "--free")[:2], (0, "4,1"))

if __name__ == "__main__":
    unittest.main()
