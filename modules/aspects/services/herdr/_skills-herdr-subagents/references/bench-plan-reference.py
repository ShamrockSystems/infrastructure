"""Reference answer for bench-plan-task.txt (passes bench-plan-hidden-tests.py).
To grade with it: copy to rackviz/plan.py in a worktree and add the CLI part
(see the bottom of this file). Kept outside any agent's worktree."""

from __future__ import annotations

import re
from dataclasses import dataclass

from .model import Device, Rack, RackError

_SPEC = re.compile(
    r"(?P<name>[A-Za-z0-9._-]+):(?P<height>[1-9][0-9]*)"
    r"(?::(?P<kind>[A-Za-z0-9_-]+))?"
    r"(?:@(?P<pin>[1-9][0-9]*)|~(?P<near>[A-Za-z0-9._-]+))?"
)


@dataclass(frozen=True)
class Request:
    name: str
    height: int
    kind: str = "other"
    pin: int | None = None
    near: str | None = None


@dataclass(frozen=True)
class PlanResult:
    rack: Rack
    placed: list
    unplaced: list


def parse_request(spec: str) -> Request:
    m = _SPEC.fullmatch(spec) if isinstance(spec, str) else None
    if not m:
        raise RackError(f"bad --place spec '{spec}'")
    return Request(
        m["name"],
        int(m["height"]),
        m["kind"] or "other",
        int(m["pin"]) if m["pin"] else None,
        m["near"],
    )


def _runs(units, occupied):
    runs, top = [], None
    for u in range(units, 0, -1):
        if u not in occupied:
            if top is None:
                top = u
        elif top is not None:
            runs.append((top, u + 1))
            top = None
    if top is not None:
        runs.append((top, 1))
    return runs


def place(rack: Rack, requests, strategy: str = "best-fit") -> PlanResult:
    if strategy not in ("first-fit", "best-fit"):
        raise RackError(f"unknown strategy '{strategy}'")
    idx = list(enumerate(requests))
    order = [r for _, r in idx if r.pin is not None] + [
        r for _, r in sorted((p for p in idx if p[1].pin is None), key=lambda p: (-p[1].height, p[0]))
    ]
    devices = {d.name: d for d in rack.devices}
    occupied = {u for d in rack.devices for u in d.occupies()}
    seen, placed, unplaced = set(), [], []

    def fits(top, h):
        return top <= rack.units and top - h + 1 >= 1 and all(u not in occupied for u in range(top - h + 1, top + 1))

    for r in order:
        top = None
        if r.name in devices or r.name in seen:
            reason = "duplicate name"
        elif r.pin is not None:
            if r.pin > rack.units or r.pin - r.height + 1 < 1:
                reason = "pin out of range"
            elif not fits(r.pin, r.height):
                reason = "pin occupied"
            else:
                top = r.pin
        elif r.near is not None:
            target = devices.get(r.near)
            if target is None:
                reason = f"unknown near target '{r.near}'"
            else:
                best = None
                for t in range(rack.units, r.height - 1, -1):
                    if not fits(t, r.height):
                        continue
                    bottom = t - r.height + 1
                    dist = bottom - target.top - 1 if bottom > target.top else target.bottom - t - 1
                    if best is None or dist < best[0]:
                        best = (dist, t)
                top = best[1] if best else None
                reason = "no space"
        else:
            cands = [(t, t - b + 1) for t, b in _runs(rack.units, occupied) if t - b + 1 >= r.height]
            if cands:
                if strategy == "first-fit":
                    top = cands[0][0]
                else:
                    top = min(cands, key=lambda c: (c[1], -c[0]))[0]
            reason = "no space"
        seen.add(r.name)
        if top is None:
            unplaced.append((r.name, reason))
            continue
        d = Device(r.name, top, r.height, r.kind)
        devices[r.name] = d
        occupied.update(d.occupies())
        placed.append(d)
    return PlanResult(Rack(rack.name, rack.units, tuple(devices.values())), placed, unplaced)


# CLI part (rackviz/render.py main), as used for the reference run:
#   parser.add_argument("--place", action="append", default=[])
#   parser.add_argument("--strategy", choices=["first-fit", "best-fit"], default="best-fit")
#   after parse_args: reqs = [parse_request(s) for s in args.place]  (RackError -> "error: ..." to stderr, return 2)
#   after load_rack: if reqs: res = place(rack, reqs, args.strategy); rack, unplaced = res.rack, res.unplaced
#   after printing: print each "unplaced: {name} ({reason})"; return 3 if unplaced else 0
