#!/usr/bin/env python3
"""Deploys from CI that need an approval in grants: deploy-easysmart,
deploy-arista, and the approval-only hosts' deploy-<host> (greennet).

Run by nixbot's effects (./effects.nix) on pushes to main that change a
switch's generated config, and by "Run now" (schedule `manual`). Neither
switch's credential exists in CI until the operator approves: the approval
mints a one-shot OpenBao token (grants' `approved-switch-<target>` token
role, ../kubernetes/apps/grants.nix) that can do exactly one thing:

  easysmart  read kv/switches/easysmart (the web UI's only, admin, password)
  arista     sign an SSH certificate for the principal `arista-approved`,
             which the switch maps to its user `nixbot`
             (../network/arista/_startup-config.nix, ./deploy-ca.nix)
  greennet   sign SSH certificates for `greennet-approved`, its deploy
             user's only principal (`host-deploy` kind; the effect's ssh
             wrapper does the signing, ./effects.nix deployApproved)

Subcommands, with the effect's shell between them (the deploy lock, the
path through deploy-jump, the switch's own tool):

  base       The generated config to diff against: main's newest succeeded
             build older than this run's and with another tree. This run's
             build is the one whose `id` is the ID token's `build_id`, not
             the one with this commit: nixbot reuses a build for an
             identical tree, so a merge's push runs on the PR's build under
             the PR head's commit, and run 2693 (2026-12-16) diffed that
             build against itself. Best effort: prints {} when there is none.

  request    Ask grants for approval of `<kind>/<target>` (`switch-deploy`, or
             `host-deploy` with the effect's own --summary/--details-file). Nothing reads
             the switch before that, so the request shows the GENERATED
             config's change since the base and the whole target config, plus
             the effect's --note on how it applies. Writes the approved token
             to a 0600 file.

  kv-read    With that token: read one KV field into a 0600 file; revoke.
  ssh-sign   With that token: sign a public key for one principal; revoke.
  revoke     Revoke a token still in its file (a run that gave up early).

  easysmart-apply
             Run easysmart-engine apply against the forwarded web UI (prints
             the live diff, converges, re-reads, fails on anything that did
             not take; never --cut-uplink) and report the outcome.

  notify     Post an outcome to nixbot's notification hook (details on stdin).

Tokens, passwords and certificates never reach argv or the log.
"""

from __future__ import annotations

import argparse
import difflib
import json
import os
import subprocess
import sys
from pathlib import Path
from typing import Any

from _ci_common import (
    CIError,
    bao_kv,
    bao_revoke_self,
    fetch_id_token,
    http_json,
    notify_nixbot,
    request_and_wait_approval,
)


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
    note: str,
    config_name: str,
) -> tuple[str, str]:
    diff = config_diff(previous, previous_label, current)
    if diff is None:
        summary = f"{switch}: converge to the generated config (no base to diff against)"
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
        f"Converge {switch} ({host}) to the config generated from IPAM at this commit.",
        "",
        note.strip(),
        "",
    ]
    if diff:
        parts += [f"--- generated config, {previous_label} -> this commit ---", diff, ""]
    elif diff is None:
        parts += ["(main's previous generated config was not available to diff against.)", ""]
    parts += [f"--- target config ({config_name}) ---", current.read_text(encoding="utf-8")]
    return summary, "\n".join(parts)


def write_secret(path: Path, value: str) -> None:
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as f:
        f.write(value)


def read_token(path: Path) -> str:
    """The approved token, once: the file goes as it is read."""
    try:
        tok = path.read_text(encoding="utf-8").strip()
    finally:
        path.unlink(missing_ok=True)
    if not tok:
        raise CIError(f"no approval token in {path}")
    return tok


def pick_base(items: list[dict[str, Any]], build_id: Any) -> dict[str, Any] | None:
    """main's newest succeeded build older than `build_id`'s, with another tree."""
    cur = next((b for b in items if b.get("id") == build_id), None)
    if cur is None:
        return None
    candidates = [
        b
        for b in items
        if b.get("pr_number") is None
        and b.get("status") == "succeeded"
        and int(b.get("number", 0)) < int(cur.get("number", 0))
        and b.get("tree_hash") != cur.get("tree_hash")
    ]
    return max(candidates, key=lambda b: int(b["number"]), default=None)


def cmd_base(args: argparse.Namespace) -> int:
    token = os.environ.get("NIXBOT_REPO_API_TOKEN", "").strip()
    try:
        if not token:
            raise CIError("no nixbot API token")
        _, claims = fetch_id_token(args.audience)
        build_id = claims.get("build_id")
        if build_id is None:
            raise CIError("ID token has no build_id")
        hdr = {"Authorization": f"Bearer {token}"}
        api = args.repo_api.rstrip("/")
        items: list[dict[str, Any]] = []
        base = None
        for page in range(1, 6):
            code, resp = http_json("GET", f"{api}/builds?branch=main&page={page}", headers=hdr)
            if code != 200 or not isinstance(resp, dict):
                raise CIError(f"builds page {page}: HTTP {code}")
            items += resp.get("items") or []
            base = pick_base(items, build_id)
            if base is not None or not resp.get("has_next"):
                break
        if base is None:
            raise CIError(f"no older main build with another tree than build id {build_id}")
        code, build = http_json("GET", f"{api}/builds/{base['number']}", headers=hdr)
        if code != 200 or not isinstance(build, dict):
            raise CIError(f"build {base['number']}: HTTP {code}")
        path = next(
            (
                (a.get("outputs") or {}).get("out")
                for a in build.get("attributes") or []
                if str(a.get("attr", "")).endswith("." + args.attr)
            ),
            None,
        )
        if not path:
            raise CIError(f"build {base['number']} has no {args.attr}")
        if not Path(path).exists():
            subprocess.run(
                ["nix-store", "-r", path],
                check=True,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
            )
        sha = str(base.get("commit_sha") or "")[:7]
        print(json.dumps({"path": path, "label": f"main build {base['number']} ({sha})"}))
    except (CIError, OSError, subprocess.CalledProcessError, ValueError) as e:
        print(f"switch-ci: no diff base ({e})", file=sys.stderr)
        print("{}")
    return 0


def cmd_request(args: argparse.Namespace) -> int:
    note = Path(args.note_file).read_text(encoding="utf-8") if args.note_file else ""
    if args.details_file:
        # A host deploy: the effect renders the summary and the details
        # (the closure diff) itself.
        if not args.summary:
            raise CIError("--details-file needs --summary")
        summary = args.summary
        details = note.strip() + "\n\n" + Path(args.details_file).read_text(encoding="utf-8")
    else:
        if not (args.config and args.config_name and args.switch_name and args.switch_host):
            raise CIError("--config, --config-name, --switch-name and --switch-host, or --details-file")
        previous = Path(args.previous_config) if args.previous_config else None
        summary, details = build_request(
            switch=args.switch_name,
            host=args.switch_host,
            current=Path(args.config),
            previous=previous,
            previous_label=args.previous_label,
            note=note,
            config_name=args.config_name,
        )
    print(f"deploy-{args.target}: {summary}", flush=True)
    approved = request_and_wait_approval(
        grants_url=args.grants_url,
        grants_audience=args.grants_audience,
        kind=args.kind,
        target=args.target,
        label=f"deploy-{args.target}",
        commit=args.commit,
        pr_number=0,
        summary=summary,
        details=details,
        timeout_secs=args.approval_timeout,
        poll_interval=args.poll_interval,
    )
    write_secret(Path(args.token_out), approved)
    print(f"deploy-{args.target}: approved", flush=True)
    return 0


def cmd_kv_read(args: argparse.Namespace) -> int:
    tok = read_token(Path(args.token_file))
    try:
        kv = bao_kv(args.openbao_url, tok, args.path)
    finally:
        bao_revoke_self(args.openbao_url, tok)
    value = kv.get(args.field)
    if not isinstance(value, str) or not value:
        raise CIError(f"kv/{args.path} has no `{args.field}`")
    write_secret(Path(args.out), value)
    print(f"kv/{args.path}: released; approval token revoked", flush=True)
    return 0


def cmd_ssh_sign(args: argparse.Namespace) -> int:
    tok = read_token(Path(args.token_file))
    try:
        url = f"{args.openbao_url.rstrip('/')}/v1/{args.sign_path.strip('/')}"
        code, data = http_json(
            "POST",
            url,
            headers={"X-Vault-Token": tok},
            body={
                "public_key": Path(args.public_key).read_text(encoding="utf-8"),
                "valid_principals": args.principal,
                "cert_type": "user",
            },
        )
    finally:
        bao_revoke_self(args.openbao_url, tok)
    signed = data.get("data", {}).get("signed_key") if isinstance(data, dict) else None
    if code != 200 or not isinstance(signed, str) or not signed:
        raise CIError(f"OpenBao {args.sign_path} failed: HTTP {code}")
    out = Path(args.out)
    out.write_text(signed if signed.endswith("\n") else signed + "\n", encoding="utf-8")
    print(f"{args.sign_path}: certificate for {args.principal}; approval token revoked", flush=True)
    return 0


def cmd_revoke(args: argparse.Namespace) -> int:
    path = Path(args.token_file)
    if path.exists():
        tok = read_token(path)
        bao_revoke_self(args.openbao_url, tok)
        print("approval token revoked unused", flush=True)
    return 0


def cmd_easysmart_apply(args: argparse.Namespace) -> int:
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
    report(args.switch_name, "deploy-easysmart", rc, "".join(lines).strip())
    return rc


def report(switch: str, effect: str, rc: int, output: str) -> None:
    if rc == 0:
        notify_nixbot(f"{switch}: converged", status="succeeded", title=f"{switch} ({effect})", details=output)
    else:
        notify_nixbot(
            f"{switch}: apply failed (exit {rc})", status="failed", title=f"{switch} ({effect})", details=output
        )


def cmd_notify(args: argparse.Namespace) -> int:
    report(args.switch_name, args.effect, args.rc, sys.stdin.read().strip())
    return 0


def main() -> int:
    parser = argparse.ArgumentParser(prog="switch-ci")
    sub = parser.add_subparsers(dest="cmd", required=True)

    b = sub.add_parser("base")
    b.add_argument("--repo-api", required=True)
    b.add_argument("--attr", required=True)
    b.add_argument("--audience", default="grants")

    r = sub.add_parser("request")
    r.add_argument("--kind", default="switch-deploy", choices=["switch-deploy", "host-deploy"])
    r.add_argument("--target", required=True)
    r.add_argument("--config", default="")
    r.add_argument("--config-name", default="")
    r.add_argument("--previous-config", default="")
    r.add_argument("--previous-label", default="main's previous build")
    r.add_argument("--switch-name", default="")
    r.add_argument("--switch-host", default="")
    r.add_argument("--summary", default="")
    r.add_argument("--details-file", default="")
    r.add_argument("--note-file", default="")
    r.add_argument("--grants-url", required=True)
    r.add_argument("--grants-audience", default="grants")
    r.add_argument("--commit", default="")
    r.add_argument("--token-out", required=True)
    r.add_argument("--approval-timeout", type=float, default=3660.0)
    r.add_argument("--poll-interval", type=float, default=3.0)

    k = sub.add_parser("kv-read")
    k.add_argument("--openbao-url", required=True)
    k.add_argument("--token-file", required=True)
    k.add_argument("--path", required=True)
    k.add_argument("--field", required=True)
    k.add_argument("--out", required=True)

    s = sub.add_parser("ssh-sign")
    s.add_argument("--openbao-url", required=True)
    s.add_argument("--token-file", required=True)
    s.add_argument("--sign-path", required=True)
    s.add_argument("--principal", required=True)
    s.add_argument("--public-key", required=True)
    s.add_argument("--out", required=True)

    v = sub.add_parser("revoke")
    v.add_argument("--openbao-url", required=True)
    v.add_argument("--token-file", required=True)

    a = sub.add_parser("easysmart-apply")
    a.add_argument("--engine", required=True)
    a.add_argument("--url", required=True)
    a.add_argument("--password-file", required=True)
    a.add_argument("--switch-name", required=True)

    n = sub.add_parser("notify")
    n.add_argument("--switch-name", required=True)
    n.add_argument("--effect", required=True)
    n.add_argument("--rc", type=int, required=True)

    args = parser.parse_args()
    return {
        "base": cmd_base,
        "request": cmd_request,
        "kv-read": cmd_kv_read,
        "ssh-sign": cmd_ssh_sign,
        "revoke": cmd_revoke,
        "easysmart-apply": cmd_easysmart_apply,
        "notify": cmd_notify,
    }[args.cmd](args)


if __name__ == "__main__":
    try:
        sys.exit(main())
    except CIError as e:
        print(f"switch-ci: {e}", file=sys.stderr)
        sys.exit(1)
