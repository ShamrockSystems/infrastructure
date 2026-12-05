"""Hidden grading tests for task-plan.txt. Run from the worktree root:
python3 -I /path/to/hidden-plan-tests.py   (prints one line per test with -v)"""
import contextlib, io, json, os, sys, tempfile, unittest
sys.path.insert(0, os.getcwd())
from rackviz.model import RackError, rack_from_dict
from rackviz.render import main, render
from rackviz.plan import Request, place, parse_request

R = {"name": "r", "units": 20, "devices": [
    {"name": "a", "top": 20}, {"name": "b", "top": 17, "height": 3},
    {"name": "c", "top": 10, "height": 4}, {"name": "d", "top": 3, "height": 2}]}
# free runs: 19-18, 14-11, 6-4, 1

def rack(d=R): return rack_from_dict(d)
def P(*specs, strategy="best-fit", d=R):
    return place(rack(d), [parse_request(s) for s in specs], strategy)
def tops(res): return [(x.name, x.top) for x in res.placed]

class Parse(unittest.TestCase):
    def test_examples(self):
        self.assertEqual(parse_request("web1:2"), Request("web1", 2))
        self.assertEqual(parse_request("db:4:server@10"), Request("db", 4, "server", pin=10))
        self.assertEqual(parse_request("sw2:1:switch~sw1"), Request("sw2", 1, "switch", near="sw1"))
        self.assertEqual(parse_request("x:1~y"), Request("x", 1, near="y"))
        self.assertEqual(parse_request("a.b-c_d:12:k_1"), Request("a.b-c_d", 12, "k_1"))
    def test_bad(self):
        for s in ["a:0", "a:01", "a", "a:1@3~b", "a:1:", "a b:1", "", "a:1@0", "a:1:k.x", "a:-1", "a:1@", ":1"]:
            with self.subTest(s=s):
                with self.assertRaises(RackError) as cm:
                    parse_request(s)
                self.assertEqual(str(cm.exception), f"bad --place spec '{s}'")

class Strategies(unittest.TestCase):
    def test_first_fit(self):
        self.assertEqual(tops(P("x:2", strategy="first-fit")), [("x", 19)])
    def test_best_fit(self):
        self.assertEqual(tops(P("x:3")), [("x", 6)])
        self.assertEqual(tops(P("x:1")), [("x", 1)])
    def test_best_fit_tie_prefers_higher(self):
        d = {"name": "t", "units": 10, "devices": [{"name": "p", "top": 8}, {"name": "q", "top": 4}]}
        self.assertEqual(tops(P("x:3", d=d)), [("x", 7)])
    def test_default_is_best_fit(self):
        self.assertEqual(place(rack(), [Request("x", 3)]).placed[0].top, 6)
    def test_unknown_strategy(self):
        with self.assertRaises(RackError) as cm:
            place(rack(), [Request("x", 1)], "worst-fit")
        self.assertIn("unknown strategy 'worst-fit'", str(cm.exception))

class Order(unittest.TestCase):
    def test_pinned_first_then_height(self):
        self.assertEqual(tops(P("x:1", "y:3", "p:2@14")), [("p", 14), ("y", 6), ("x", 1)])
    def test_height_desc_changes_outcome(self):
        d = {"name": "t", "units": 5, "devices": [{"name": "m", "top": 3}]}
        self.assertEqual(tops(P("s:1", "t:2", d=d)), [("t", 5), ("s", 2)])
    def test_ties_keep_input_order(self):
        self.assertEqual(tops(P("m:2", "n:2", strategy="first-fit")), [("m", 19), ("n", 14)])

class Reasons(unittest.TestCase):
    def test_duplicates(self):
        self.assertEqual(P("a:1").unplaced, [("a", "duplicate name")])
        res = P("q:1", "q:1")
        self.assertEqual((tops(res), res.unplaced), ([("q", 1)], [("q", "duplicate name")]))
        self.assertEqual(P("big:30", "big:1").unplaced, [("big", "no space"), ("big", "duplicate name")])
        self.assertEqual(P("a:1@19").unplaced, [("a", "duplicate name")])
    def test_pins(self):
        self.assertEqual(P("p:3@2").unplaced, [("p", "pin out of range")])
        self.assertEqual(P("p:1@21").unplaced, [("p", "pin out of range")])
        self.assertEqual(P("p:2@16").unplaced, [("p", "pin occupied")])
        self.assertEqual(P("p:2@12", "o:1@11").unplaced, [("o", "pin occupied")])
    def test_no_space(self):
        self.assertEqual(P("big:5").unplaced, [("big", "no space")])

class Near(unittest.TestCase):
    def test_tie_prefers_higher(self):
        self.assertEqual(tops(P("n:1~c")), [("n", 11)])
        self.assertEqual(tops(P("n:2~c")), [("n", 12)])
        self.assertEqual(tops(P("n:1~d")), [("n", 4)])
    def test_distance(self):
        self.assertEqual(tops(P("n:3~a")), [("n", 14)])
        self.assertEqual(tops(P("n:1~a", strategy="first-fit")), [("n", 19)])
    def test_near_placed_request(self):
        self.assertEqual(tops(P("base:4", "n:1~base")), [("base", 14), ("n", 18)])
    def test_unknown_targets(self):
        self.assertEqual(P("n:1~zzz").unplaced, [("n", "unknown near target 'zzz'")])
        res = P("n:1~late", "late:1")
        self.assertEqual((res.unplaced, tops(res)), ([("n", "unknown near target 'late'")], [("late", 1)]))
        self.assertEqual(P("huge:50", "n:1~huge").unplaced,
                         [("huge", "no space"), ("n", "unknown near target 'huge'")])
    def test_near_no_space(self):
        self.assertEqual(P("n:5~a").unplaced, [("n", "no space")])

class Result(unittest.TestCase):
    def test_rack_and_devices(self):
        r0 = rack()
        res = place(r0, [Request("web", 2, "server")])
        dev = res.placed[0]
        self.assertEqual((dev.name, dev.top, dev.height, dev.kind, dev.notes), ("web", 19, 2, "server", ""))
        self.assertEqual(len(r0.devices), 4)
        self.assertEqual(res.rack.device_at(18).name, "web")
        self.assertEqual(res.rack.units, 20)
        self.assertEqual(res.rack.name, "r")
        self.assertEqual(len(res.rack.devices), 5)
        self.assertEqual(res.unplaced, [])

class Cli(unittest.TestCase):
    def run_cli(self, *args):
        with tempfile.NamedTemporaryFile("w", suffix=".json", delete=False) as f:
            json.dump(R, f)
        out, err = io.StringIO(), io.StringIO()
        try:
            with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
                rc = main([f.name, *args])
        finally:
            os.unlink(f.name)
        return rc, out.getvalue(), err.getvalue()
    def test_place_render(self):
        rc, out, _ = self.run_cli("--place", "web:2:server", "--place", "db:3")
        self.assertEqual(rc, 0)
        self.assertEqual(out.rstrip("\n"), render(P("web:2:server", "db:3").rack))
    def test_width_and_strategy(self):
        rc, out, _ = self.run_cli("--place", "x:2", "--strategy", "first-fit", "--width", "20")
        self.assertEqual((rc, out.rstrip("\n")), (0, render(P("x:2", strategy="first-fit").rack, 20)))
    def test_unplaced(self):
        rc, out, _ = self.run_cli("--place", "a:1", "--place", "n:1~zzz", "--place", "ok:1", "--free")
        self.assertEqual(rc, 3)
        self.assertEqual(out.strip().splitlines(),
                         ["19,18,14,13,12,11,6,5,4", "unplaced: a (duplicate name)",
                          "unplaced: n (unknown near target 'zzz')"])
    def test_bad_spec(self):
        rc, out, err = self.run_cli("--place", "ok:1", "--place", "bad:0")
        self.assertEqual((rc, out), (2, ""))
        self.assertEqual(err.strip(), "error: bad --place spec 'bad:0'")
    def test_unchanged_without_place(self):
        rc, out, _ = self.run_cli("--free")
        self.assertEqual((rc, out.strip()), (0, "19,18,14,13,12,11,6,5,4,1"))

if __name__ == "__main__":
    unittest.main()
