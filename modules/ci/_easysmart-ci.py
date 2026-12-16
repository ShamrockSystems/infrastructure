#!/usr/bin/env python3
"""deploy-easysmart's driver: approval through grants, then converge the switch.

Run by nixbot's `deploy-easysmart` effect (./effects.nix) on pushes to main
that change the generated config (`easysmart-config`), and by "Run now"
(schedule `manual`). Two steps, with the effect's shell between them (the
deploy lock and the ssh forward through deploy-jump):

  request  Ask grants for a `switch-deploy` / `easysmart` approval. The
           switch has one account, admin, so nothing can read it before
           approval: the request shows the GENERATED config's change (against
           main's previous green build, when the effect could fetch it) and
           the whole target config, which is what approval converges the
           switch to. Once approved, read the password with the one-shot
           OpenBao token grants minted (`approved-switch-easysmart`, which
           reads only kv/switches/easysmart), revoke it, and write the
           password to a 0600 file.

  apply    Run the engine (`easysmart-engine apply`, ../network/easysmart/)
           against the forwarded web UI: it prints the live diff, converges,
           re-reads and fails on anything that did not take. Never with
           --cut-uplink: moving the uplink's native VLAN is a cutover, done by
           hand. Reports the outcome through nixbot's notification hook.

The password never reaches argv or the log.
"""

from __future__ import annotations

import argparse
import difflib
import os
import subprocess
import sys
from pathlib import Path

from _ci_common import (
    CIError,
    bao_kv,
    bao_revoke_self,
    notify_nixbot,
    request_and_wait_approval,
)

KV_PATH = "switches/easysmart"
KV_FIELD = "admin-password"


def config_diff(previous: Path | None, previous_label: str, current: Path) -> str | None:
    """Unified diff of the generated configs, or None when there is no base."""
    if previous is None or not previous.is_file():
        return None
    old = previous.read_text(encoding="utf-8").splitlines(keepends=True)
    new = current.read_text(encoding="utf-8").splitlines(keepends=True)
    return "".join(
        difflib.unified_diff(old, new, fromfile=previous_label, tofile="this commit")
    )


def build_request(
    *,
    switch: str,
    host: str,
    current: Path,
    previous: Path | None,
    previous_label: str,
) -> tuple[str, str]:
    diff = config_diff(previous, previous_label, current)
    if diff is None:
        summary = f"{switch}: converge VLANs/PVIDs to the generated config (no base to diff against)"
    elif not diff:
        summary = f"{switch}: generated config unchanged since {previous_label}; re-converge"
    else:
        changed = sum(
            1
            for line in diff.splitlines()
            if line[:1] in "+-" and not line.startswith(("+++", "---"))
        )
        summary = f"{switch}: generated config changed ({changed} line(s)) since {previous_label}"

    parts = [
        f"Converge {switch} ({host}) to the VLAN table and PVIDs generated from IPAM at this commit.",
        "",
        "The switch has a single admin account, released by this approval, so its live",
        "state is read only afterwards: the effect log shows the live diff, apply re-reads",
        "and fails on anything that did not take, and a change of the uplink's native",
        "VLAN (--cut-uplink) is refused from CI. The management IP is never written.",
        "",
    ]
    if diff:
        parts += [f"--- generated config, {previous_label} -> this commit ---", diff, ""]
    elif diff is None:
        parts += ["(main's previous generated config was not available to diff against.)", ""]
    parts += ["--- target config (easysmart-config) ---", current.read_text(encoding="utf-8")]
    return summary, "\n".join(parts)


def write_secret(path: Path, value: str) -> None:
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as f:
        f.write(value)


def cmd_request(args: argparse.Namespace) -> int:
    current = Path(args.config)
    previous = Path(args.previous_config) if args.previous_config else None
    summary, details = build_request(
        switch=args.switch_name,
        host=args.switch_host,
        current=current,
        previous=previous,
        previous_label=args.previous_label,
    )
    print(f"deploy-easysmart: {summary}", flush=True)
    approved = request_and_wait_approval(
        grants_url=args.grants_url,
        grants_audience=args.grants_audience,
        kind="switch-deploy",
        target="easysmart",
        label="deploy-easysmart",
        commit=args.commit,
        pr_number=0,
        summary=summary,
        details=details,
        timeout_secs=args.approval_timeout,
        poll_interval=args.poll_interval,
    )
    try:
        kv = bao_kv(args.openbao_url, approved, KV_PATH)
    finally:
        bao_revoke_self(args.openbao_url, approved)
    password = kv.get(KV_FIELD)
    if not isinstance(password, str) or not password:
        raise CIError(f"kv/{KV_PATH} has no `{KV_FIELD}`")
    write_secret(Path(args.password_out), password)
    print("deploy-easysmart: approved; switch password released", flush=True)
    return 0


def cmd_apply(args: argparse.Namespace) -> int:
    pw_file = Path(args.password_file)
    try:
        password = pw_file.read_text(encoding="utf-8")
    finally:
        pw_file.unlink(missing_ok=True)
    env = {**os.environ, "EASYSMART_URL": args.url, "EASYSMART_PASSWORD": password}
    proc = subprocess.Popen(
        [args.engine, "apply"],
        env=env,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
    )
    assert proc.stdout is not None
    lines: list[str] = []
    for line in proc.stdout:
        sys.stdout.write(line)
        sys.stdout.flush()
        lines.append(line)
    rc = proc.wait()
    output = "".join(lines).strip()
    if rc == 0:
        notify_nixbot(
            f"{args.switch_name}: converged",
            status="succeeded",
            title=f"{args.switch_name} (deploy-easysmart)",
            details=output,
        )
    else:
        notify_nixbot(
            f"{args.switch_name}: apply failed (exit {rc})",
            status="failed",
            title=f"{args.switch_name} (deploy-easysmart)",
            details=output,
        )
    return rc


def main() -> int:
    parser = argparse.ArgumentParser(prog="easysmart-ci")
    sub = parser.add_subparsers(dest="cmd", required=True)

    r = sub.add_parser("request")
    r.add_argument("--config", required=True)
    r.add_argument("--previous-config", default="")
    r.add_argument("--previous-label", default="main's previous build")
    r.add_argument("--switch-name", required=True)
    r.add_argument("--switch-host", required=True)
    r.add_argument("--openbao-url", required=True)
    r.add_argument("--grants-url", required=True)
    r.add_argument("--grants-audience", default="grants")
    r.add_argument("--commit", default="")
    r.add_argument("--password-out", required=True)
    r.add_argument("--approval-timeout", type=float, default=3660.0)
    r.add_argument("--poll-interval", type=float, default=3.0)

    a = sub.add_parser("apply")
    a.add_argument("--engine", required=True)
    a.add_argument("--url", required=True)
    a.add_argument("--password-file", required=True)
    a.add_argument("--switch-name", required=True)

    args = parser.parse_args()
    return cmd_request(args) if args.cmd == "request" else cmd_apply(args)


if __name__ == "__main__":
    try:
        sys.exit(main())
    except CIError as e:
        print(f"deploy-easysmart: {e}", file=sys.stderr)
        sys.exit(1)
