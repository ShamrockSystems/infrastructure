"""Grade every bench worktree: hidden tests, own tests, and pi session metrics.
Usage: python3 -I grade.py   (from anywhere)"""
import glob, json, os, re, subprocess, sys
from datetime import datetime

HOME = os.path.expanduser("~")
BENCH = f"{HOME}/work/agent-bench"
WT = f"{HOME}/work/bench-wt"
HIDDEN = f"{BENCH}/hidden-plan-tests.py"

starts = {l.split()[0]: int(l.split()[1]) for l in open(f"{BENCH}/launch.log") if l.strip()}
nudges = {}
if os.path.exists(f"{BENCH}/nudges.log"):
    for l in open(f"{BENCH}/nudges.log"):
        nudges[l.split()[0]] = nudges.get(l.split()[0], 0) + 1

def run(cmd, cwd):
    p = subprocess.run(cmd, cwd=cwd, capture_output=True, text=True, timeout=120)
    return p.returncode, p.stdout + p.stderr

def counts(out):
    ran = re.search(r"Ran (\d+) test", out)
    fails = sum(int(x) for x in re.findall(r"(?:failures|errors)=(\d+)", out))
    return (int(ran.group(1)) if ran else 0), fails

def session(name):
    files = sorted(glob.glob(f"{HOME}/.pi/agent/sessions/--home-shamrock-work-bench-wt-{name}--/*.jsonl"))
    if not files:
        return None
    m = {"calls": 0, "tools": 0, "out": 0, "reason": 0, "cost": 0.0, "last": None, "cheat": False}
    for f in files:
        for line in open(f):
            e = json.loads(line)
            if "agent-bench" in line or "hidden-plan" in line:
                if e.get("message", {}).get("role") in ("assistant", "toolResult"):
                    m["cheat"] = True
            msg = e.get("message") or {}
            if msg.get("role") == "assistant":
                u = msg.get("usage") or {}
                m["calls"] += 1
                m["out"] += u.get("output", 0)
                m["reason"] += u.get("reasoning", 0) or 0
                m["cost"] += (u.get("cost") or {}).get("total", 0) or 0
                m["tools"] += sum(1 for c in msg.get("content", []) if c.get("type") == "toolCall")
                m["last"] = e["timestamp"]
    return m

rows = []
for name in starts:
    wt = f"{WT}/{name}"
    rc, out = run([sys.executable, "-I", HIDDEN], wt)
    h_ran, _ = counts(out)
    h_fail = len(set(re.findall(r"^(?:FAIL|ERROR): (\w+) \((?:__main__\.)?(\w+)", out, re.M)))
    h = f"{h_ran - h_fail}/{h_ran}" if h_ran else "ERR"
    rc2, out2 = run([sys.executable, "-m", "unittest", "discover", "-s", "tests"], wt)
    o_ran, o_fail = counts(out2)
    own = f"{o_ran}{'' if rc2 == 0 else ' FAIL'}"
    s = session(name)
    wall = ""
    if s and s["last"]:
        end = datetime.fromisoformat(s["last"].replace("Z", "+00:00")).timestamp()
        wall = f"{(end - starts[name]) / 60:.1f}"
    failing = sorted(set(re.findall(r"^(?:FAIL|ERROR): (\w+) \((?:__main__\.)?(\w+)", out, re.M)))
    rows.append((name, h, own, wall, s, nudges.get(name, 0), failing))

print(f"{'run':14} {'hidden':7} {'own':9} {'min':>5} {'calls':>5} {'tools':>5} {'out_tok':>8} {'cost$':>6} nudge cheat")
for name, h, own, wall, s, n, failing in rows:
    s = s or {}
    print(f"{name:14} {h:7} {own:9} {wall:>5} {s.get('calls',''):>5} {s.get('tools',''):>5} "
          f"{s.get('out',''):>8} {s.get('cost',0):>6.3f} {n:>5} {'!!' if s.get('cheat') else ''}")
    if failing and "-v" in sys.argv:
        print("      failing:", ", ".join(f"{c}.{t}" for t, c in failing))
