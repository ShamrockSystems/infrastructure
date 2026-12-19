"""pr-metrics: numbers about a change, for its reviewer and the operator.

    pr-metrics [<base>] [<head>] [--json]

Compares <head> (default HEAD) with its merge base with <base> (default
origin/main) and prints markdown: size by area, whitespace-only churn,
comment share of added lines, Go test:code ratio, Go functions over
complexity 20 that the change made more complex, rework (deleted lines
under 72 hours old), docs growth, new PROJECTS_* knobs and new migrations.

The survey of the repository's agent-era history (2026-12-18) found the
cost in exactly these: PRs that were mostly re-indent, comments or tests of
prose, functions that only grew, docs that only grew, knobs nobody set and
migration numbers taken twice. Every flag is advisory: the reviewer weighs
it, nothing fails on it.

Needs git, and gocyclo for the complexity line (left out without it).
"""

from __future__ import annotations

import json
import os
import re
import shutil
import subprocess
import sys
from dataclasses import dataclass, field

LOCK_FILES = {
    "flake.lock",
    "go.sum",
    "pnpm-lock.yaml",
    "package-lock.json",
    "Cargo.lock",
}
AREAS = ["go", "go-test", "web", "nix", "sql", "python", "docs", "lock", "other"]
COMMENT_PREFIX = {
    ".go": "//",
    ".nix": "#",
    ".py": "#",
    ".sql": "--",
    ".sh": "#",
    ".ts": "//",
    ".tsx": "//",
}

# Advisory thresholds (the survey's).
COMMENT_SHARE_MAX = 0.40  # of a file's added lines, with at least MIN_LINES of them
MIN_LINES = 20
TEST_RATIO_MAX = 1.5  # Go test lines per Go code line added
DOCS_GROWTH_MAX = 2048  # bytes of docs added net, with nothing deleted
COMPLEXITY_MAX = 20
REWORK_HOURS = 72
REWORK_MIN = 50  # young deleted lines before it is worth a flag

MIGRATION_RE = re.compile(r"(^|/)migrations/(\d+)_[^/]+\.sql$")
KNOB_RE = re.compile(r"\bPROJECTS_[A-Z0-9_]+\b")


def area(path: str) -> str:
    base = os.path.basename(path)
    ext = os.path.splitext(base)[1]
    if base in LOCK_FILES or ext == ".lock":
        return "lock"
    if ext == ".go":
        return "go-test" if base.endswith("_test.go") else "go"
    if "/web/" in f"/{path}" and ext in {".ts", ".tsx", ".css", ".html", ".js"}:
        return "web"
    return {".nix": "nix", ".sql": "sql", ".py": "python", ".md": "docs"}.get(
        ext, "other"
    )


def parse_numstat(text: str) -> list[tuple[str, int, int]]:
    rows = []
    for line in text.splitlines():
        parts = line.split("\t", 2)
        if len(parts) != 3:
            continue
        a, d, path = parts
        if " => " in path:  # a rename: count it under the new name
            path = re.sub(r"\{[^{}]* => ([^{}]*)\}", r"\1", path)
            path = path.split(" => ")[-1]
        rows.append(
            (
                path.replace("//", "/"),
                0 if a == "-" else int(a),
                0 if d == "-" else int(d),
            )
        )
    return rows


@dataclass
class FileDiff:
    old: str = ""  # the path on the base side, "" for a new file
    added: list[str] = field(default_factory=list)
    deleted: list[tuple[int, str]] = field(
        default_factory=list
    )  # (base line number, text)


def parse_unified(text: str) -> dict[str, FileDiff]:
    """Added lines and deleted base ranges per file, from `git diff -U0`."""
    files: dict[str, FileDiff] = {}
    cur: FileDiff | None = None
    old_path = ""
    old_line = 0
    for line in text.splitlines():
        if line.startswith("--- "):
            old_path = line[6:] if line.startswith("--- a/") else ""
            continue
        if line.startswith("+++ "):
            path = line[6:] if line.startswith("+++ b/") else old_path
            cur = files.setdefault(path, FileDiff(old=old_path))
            continue
        if cur is None:
            continue
        if line.startswith("@@"):
            m = re.match(r"@@ -(\d+)", line)
            old_line = int(m.group(1)) if m else 0
            continue
        if line.startswith("+"):
            cur.added.append(line[1:])
        elif line.startswith("-"):
            cur.deleted.append((old_line, line[1:]))
            old_line += 1
    return files


def comment_share(path: str, added: list[str]) -> tuple[int, int]:
    prefix = COMMENT_PREFIX.get(os.path.splitext(path)[1])
    code = [x.strip() for x in added if x.strip()]
    if not prefix:
        return len(code), 0
    return len(code), sum(1 for x in code if x.startswith(prefix))


def parse_gocyclo(text: str) -> dict[str, int]:
    """`gocyclo -over 0` lines ("12 pkg Func path:1:1") -> {"pkg.Func": 12}."""
    out = {}
    for line in text.splitlines():
        parts = line.split()
        if len(parts) >= 3 and parts[0].isdigit():
            out[f"{parts[1]}.{parts[2]}"] = int(parts[0])
    return out


class Git:
    def __init__(self, cwd: str = "."):
        self.cwd = cwd

    def __call__(self, *args: str, check: bool = True) -> str:
        r = subprocess.run(["git", *args], cwd=self.cwd, capture_output=True, text=True)
        if check and r.returncode != 0:
            raise SystemExit(f"git {' '.join(args)}: {r.stderr.strip()}")
        return r.stdout


def complexity(git: Git, rev: str, paths: list[str]) -> dict[str, int]:
    gocyclo = shutil.which("gocyclo")
    if not gocyclo or not paths:
        return {}
    import tempfile

    with tempfile.TemporaryDirectory() as d:
        for p in paths:
            src = git("show", f"{rev}:{p}", check=False)
            if not src:
                continue
            dst = os.path.join(d, p)
            os.makedirs(os.path.dirname(dst), exist_ok=True)
            with open(dst, "w") as f:
                f.write(src)
        r = subprocess.run(
            [gocyclo, "-over", "0", "."], cwd=d, capture_output=True, text=True
        )
        return parse_gocyclo(r.stdout)


def rework(
    git: Git, base: str, head_time: int, files: dict[str, FileDiff]
) -> tuple[int, int]:
    """(deleted base lines, of them younger than REWORK_HOURS at the head
    commit). A deleted line that reappears among the added ones moved; it
    is neither."""
    added: dict[str, int] = {}
    for fd in files.values():
        for text in fd.added:
            if text.strip():
                added[text.strip()] = added.get(text.strip(), 0) + 1
    total = young = 0
    for fd in files.values():
        if not fd.old:
            continue
        lines = []
        for n, text in fd.deleted:
            if added.get(text.strip(), 0) > 0:
                added[text.strip()] -= 1
                continue
            lines.append(n)
        total += len(lines)
        # Blame runs of consecutive lines together.
        runs: list[list[int]] = []
        for n in lines:
            if runs and n == runs[-1][1] + 1:
                runs[-1][1] = n
            else:
                runs.append([n, n])
        for a, b in runs:
            out = git(
                "blame",
                "--line-porcelain",
                "-L",
                f"{a},{b}",
                base,
                "--",
                fd.old,
                check=False,
            )
            for line in out.splitlines():
                if (
                    line.startswith("committer-time ")
                    and head_time - int(line.split()[1]) < REWORK_HOURS * 3600
                ):
                    young += 1
    return total, young


def measure(git: Git, base: str, head: str) -> dict:
    mb = git("merge-base", base, head).strip()
    numstat = parse_numstat(git("diff", "--numstat", "-M", mb, head))
    numstat_w = parse_numstat(git("diff", "--numstat", "-M", "-w", mb, head))
    files = parse_unified(git("diff", "-U0", "-M", "--no-color", mb, head))

    size = {a: [0, 0] for a in AREAS}
    for path, a, d in numstat:
        size[area(path)][0] += a
        size[area(path)][1] += d
    churn = sum(a + d for p, a, d in numstat if area(p) != "lock")
    churn_w = sum(a + d for p, a, d in numstat_w if area(p) != "lock")

    comments = []
    for path, fd in sorted(files.items()):
        n, c = comment_share(path, fd.added)
        if n >= MIN_LINES and c / n > COMMENT_SHARE_MAX:
            comments.append({"file": path, "added": n, "comments": c})

    go_files = [p for p, _, _ in numstat if area(p) == "go"]
    cx_base, cx_head = complexity(git, mb, go_files), complexity(git, head, go_files)
    grown = sorted(
        (
            {"func": f, "base": cx_base.get(f, 0), "head": c}
            for f, c in cx_head.items()
            if c > COMPLEXITY_MAX and c > cx_base.get(f, 0)
        ),
        key=lambda x: -x["head"],
    )

    head_time = int(git("log", "-1", "--format=%ct", head).strip())
    deleted, young = rework(git, mb, head_time, files)

    docs_bytes = sum(
        len(x) + 1 for p, fd in files.items() if area(p) == "docs" for x in fd.added
    )
    docs_deleted = size["docs"][1]

    base_text = git("grep", "-h", "-o", "-E", r"PROJECTS_[A-Z0-9_]+", mb, check=False)
    known = set(KNOB_RE.findall(base_text))
    knobs = sorted(
        {k for fd in files.values() for x in fd.added for k in KNOB_RE.findall(x)}
        - known
    )

    base_migrations: dict[str, list[str]] = {}
    for p in git("ls-tree", "-r", "--name-only", mb).splitlines():
        m = MIGRATION_RE.search(p)
        if m:
            base_migrations.setdefault(m.group(2), []).append(p)
    base_paths = {p for ps in base_migrations.values() for p in ps}
    migrations = []
    for p, _, _ in numstat:
        m = MIGRATION_RE.search(p)
        if m and p not in base_paths:
            migrations.append(
                {
                    "file": p,
                    "number": m.group(2),
                    "taken": m.group(2) in base_migrations,
                }
            )

    return {
        "base": base,
        "head": head,
        "merge_base": mb,
        "size": {
            a: {"added": v[0], "deleted": v[1]} for a, v in size.items() if v != [0, 0]
        },
        "churn": churn,
        "whitespace_only": churn - churn_w,
        "comment_heavy_files": comments,
        "go_test_ratio": (size["go-test"][0] / size["go"][0])
        if size["go"][0]
        else None,
        "complexity": grown,
        "complexity_measured": bool(shutil.which("gocyclo")),
        "rework": {"deleted": deleted, "young": young},
        "docs_growth_bytes": docs_bytes,
        "docs_deleted_lines": docs_deleted,
        "knobs": knobs,
        "migrations": migrations,
    }


def flags(m: dict) -> list[str]:
    out = []
    if m["churn"] and m["whitespace_only"] / m["churn"] > 0.2:
        out.append(
            f"{m['whitespace_only']} of {m['churn']} changed lines are whitespace only"
        )
    for f in m["comment_heavy_files"]:
        out.append(
            f"{f['file']}: {f['comments']} of {f['added']} added lines are comments"
        )
    r = m["go_test_ratio"]
    if (
        r is not None
        and r > TEST_RATIO_MAX
        and m["size"].get("go", {}).get("added", 0) >= MIN_LINES
    ):
        out.append(f"Go tests {r:.1f}x the code added (over {TEST_RATIO_MAX}x)")
    for c in m["complexity"]:
        out.append(f"{c['func']} complexity {c['base']} -> {c['head']}")
    rw = m["rework"]
    if rw["young"] >= REWORK_MIN:
        out.append(
            f"{rw['young']} deleted lines were under {REWORK_HOURS} h old (rework)"
        )
    if m["docs_growth_bytes"] > DOCS_GROWTH_MAX and m["docs_deleted_lines"] == 0:
        out.append(f"docs grew {m['docs_growth_bytes']} bytes with nothing deleted")
    if m["knobs"]:
        out.append(
            "new knobs: " + ", ".join(m["knobs"]) + " (each needs a reason to exist)"
        )
    for mg in m["migrations"]:
        if mg["taken"]:
            out.append(
                f"migration number {mg['number']} is already taken on the base ({mg['file']})"
            )
    return out


def markdown(m: dict) -> str:
    total_a = sum(v["added"] for k, v in m["size"].items() if k != "lock")
    total_d = sum(v["deleted"] for k, v in m["size"].items() if k != "lock")
    lines = [
        f"**pr-metrics** {m['merge_base'][:8]}..{m['head']}: +{total_a} -{total_d} (lock files excluded)",
        "",
    ]
    lines.append("| area | + | - |")
    lines.append("|---|---:|---:|")
    for a in AREAS:
        if a in m["size"]:
            lines.append(
                f"| {a} | {m['size'][a]['added']} | {m['size'][a]['deleted']} |"
            )
    lines.append("")
    r = m["go_test_ratio"]
    lines.append(
        f"Whitespace-only: {m['whitespace_only']} of {m['churn']} lines. Go test:code {'n/a' if r is None else f'{r:.2f}'}. "
        f"Rework: {m['rework']['young']} of {m['rework']['deleted']} deleted lines under {REWORK_HOURS} h old. "
        f"Docs: +{m['docs_growth_bytes']} bytes. Migrations: {', '.join(x['number'] for x in m['migrations']) or 'none'}."
        + ("" if m["complexity_measured"] else " Complexity not measured (no gocyclo).")
    )
    fl = flags(m)
    lines.append("")
    lines.append("Advisory flags: " + ("none." if not fl else ""))
    lines.extend(f"- {f}" for f in fl)
    return "\n".join(lines)


def main(argv: list[str]) -> int:
    as_json = "--json" in argv
    args = [a for a in argv if a != "--json"]
    if any(a in ("-h", "--help") for a in args):
        print(__doc__)
        return 0
    base = args[0] if len(args) > 0 else "origin/main"
    head = args[1] if len(args) > 1 else "HEAD"
    m = measure(Git(), base, head)
    print(json.dumps(m, indent=2) if as_json else markdown(m))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
