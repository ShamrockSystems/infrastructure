#!/usr/bin/env python3
"""Plan, classify, optionally gate via grants, and apply an OpenTofu stack.

Run on `main` pushes and manual runs (`onSchedule.manual`) by nixbot's
`tofu-apply-cloudflare` effect (./effects.nix):

  1. Obtain read-only plan credentials from OpenBao (`--plan-role`):
     `cloudflare-ro`, `state-ro`, `state-passphrase`.
  2. Run `tofu init`, pull encrypted state to extract
     `TF_VAR_keycloak_client_secret` (when declared), and run full untargeted
     `tofu plan -lock=false -out=full.plan.bin`.
  3. Classify the planned changes ignoring known provider computed noise on
     `cloudflare_zero_trust_device_default_profile` (`exclude`/`policy_id`
     marked unknown with no real diff):
       - No real changes -> exit 0.
       - Only creates/updates of `--safe-types` -> if provider noise was
         also planned, re-plan `-target`ed to the safe addresses and verify an
         identical diff; fetch `--auto-role` credentials (`cloudflare-auto`,
         `state-rw`, `state-passphrase`), apply, and notify nixbot.
       - Anything else (destroy, replace, Access, tunnels, WAF, mTLS, real
         WARP profile changes) -> request `tofu-apply` approval via `grants`,
         poll up to `--approval-timeout` until approved, use the returned
         one-shot OpenBao token (`approved-tofu-cloudflare`) to fetch
         `cloudflare-full` + `state-rw`, apply the exact reviewed
         `full.plan.bin`, and notify nixbot.

Tokens, state JSON, and client secrets are never printed.
"""

from __future__ import annotations

import argparse
import base64
import json
import os
import re
import ssl
import sys
import tempfile
import time
import urllib.error
import urllib.request
from dataclasses import dataclass
from pathlib import Path
from typing import Any

from _tofu_common import (
    PlanError,
    check_s3_resolution,
    collect_resource_changes,
    extract_keycloak_secret,
    render_encryption_config,
    run_cmd,
    truncate_lines,
)

USER_AGENT = "shamrock-tofu-apply/1.0"
MAX_GRANTS_SUMMARY = 500
MAX_GRANTS_DETAILS = 240 * 1024
MAX_NOTIFY_SUMMARY = 240
MAX_NOTIFY_DETAILS = 1800
ID_TOKEN_REFRESH_SECS = 180.0
HEX_SHA_RE = re.compile(r"^[0-9a-fA-F]{7,40}$")
NOISE_UNKNOWN_KEYS = frozenset({"exclude", "policy_id"})


@dataclass(frozen=True)
class Classification:
    kind: str  # "noop" | "auto" | "approval"
    real_changes: list[dict[str, Any]]
    noise_changes: list[dict[str, Any]]
    unsafe_reasons: list[str]


def http_json(
    method: str,
    url: str,
    *,
    headers: dict[str, str] | None = None,
    body: Any = None,
    timeout: float = 30.0,
) -> tuple[int, Any]:
    req_headers = {"User-Agent": USER_AGENT, **(headers or {})}
    data = None
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        req_headers.setdefault("Content-Type", "application/json")
    req = urllib.request.Request(url, data=data, headers=req_headers, method=method)
    ctx = ssl.create_default_context() if url.startswith("https://") else None
    try:
        with urllib.request.urlopen(req, timeout=timeout, context=ctx) as resp:
            raw = resp.read().decode("utf-8", errors="replace")
            if not raw.strip():
                return resp.status, {}
            try:
                return resp.status, json.loads(raw)
            except ValueError as e:
                raise PlanError(
                    f"{method} {url} returned non-JSON (HTTP {resp.status}): {raw[:200]!r}"
                ) from e
    except urllib.error.HTTPError as e:
        raw = e.read().decode("utf-8", errors="replace")
        try:
            parsed = json.loads(raw) if raw.strip() else {}
        except ValueError:
            parsed = {"raw": raw[:300]}
        return e.code, parsed


def fetch_id_token(audience: str) -> tuple[str, dict[str, Any]]:
    url = os.environ.get("NIXBOT_ID_TOKEN_REQUEST_URL", "").strip()
    tok = os.environ.get("NIXBOT_ID_TOKEN_REQUEST_TOKEN", "").strip()
    if not url or not tok:
        raise PlanError(
            "NIXBOT_ID_TOKEN_REQUEST_URL/TOKEN not set (missing idTokenAudiences?)"
        )
    status, data = http_json(
        "POST",
        url,
        headers={"Authorization": f"Bearer {tok}"},
        body={"audience": audience},
    )
    if status != 200 or not isinstance(data, dict) or not data.get("token"):
        raise PlanError(f"nixbot id-token ({audience}) failed: HTTP {status}")
    jwt_str = str(data["token"])
    claims = decode_jwt_claims(jwt_str)
    return jwt_str, claims


def decode_jwt_claims(raw_jwt: str) -> dict[str, Any]:
    parts = raw_jwt.split(".")
    if len(parts) != 3:
        return {}
    pad = "=" * (-len(parts[1]) % 4)
    try:
        raw = base64.urlsafe_b64decode(parts[1] + pad)
        parsed = json.loads(raw.decode("utf-8"))
        return parsed if isinstance(parsed, dict) else {}
    except Exception:
        return {}


def bao_login(openbao_url: str, role: str, audience: str) -> tuple[str, dict[str, Any]]:
    jwt_str, claims = fetch_id_token(audience)
    url = f"{openbao_url.rstrip('/')}/v1/auth/nixbot/login"
    status, data = http_json("POST", url, body={"role": role, "jwt": jwt_str})
    token = (
        data.get("auth", {}).get("client_token") if isinstance(data, dict) else None
    )
    if status != 200 or not isinstance(token, str) or not token:
        raise PlanError(f"OpenBao login (role={role}) failed: HTTP {status}")
    return token, claims


def bao_kv(openbao_url: str, token: str, path: str) -> dict[str, Any]:
    url = f"{openbao_url.rstrip('/')}/v1/kv/data/{path.lstrip('/')}"
    status, data = http_json("GET", url, headers={"X-Vault-Token": token})
    kv = data.get("data", {}).get("data") if isinstance(data, dict) else None
    if status != 200 or not isinstance(kv, dict):
        raise PlanError(f"OpenBao kv/data/{path} failed: HTTP {status}")
    return kv


def bao_revoke_self(openbao_url: str, token: str) -> None:
    if not token:
        return
    url = f"{openbao_url.rstrip('/')}/v1/auth/token/revoke-self"
    try:
        http_json("POST", url, headers={"X-Vault-Token": token}, timeout=10.0)
    except Exception:
        pass


def notify_nixbot(
    summary: str,
    *,
    status: str = "info",
    title: str | None = None,
    details: str | None = None,
) -> None:
    api_url = os.environ.get("NIXBOT_API_URL", "").strip()
    api_tok = os.environ.get("NIXBOT_API_TOKEN", "").strip()
    if not api_url or not api_tok:
        return
    payload: dict[str, str] = {
        "summary": summary[:MAX_NOTIFY_SUMMARY],
        "status": status,
    }
    if title:
        payload["title"] = title[:180]
    if details:
        payload["details"] = truncate_lines(details, MAX_NOTIFY_DETAILS)
    try:
        code, _ = http_json(
            "POST",
            f"{api_url.rstrip('/')}/api/v1/notify",
            headers={"Authorization": f"Bearer {api_tok}"},
            body=payload,
            timeout=15.0,
        )
        if code >= 400:
            print(
                f"warning: nixbot /api/v1/notify returned HTTP {code}", file=sys.stderr
            )
    except Exception as e:
        print(
            f"warning: nixbot /api/v1/notify failed: {type(e).__name__}", file=sys.stderr
        )


def _has_unknown(val: Any) -> bool:
    if isinstance(val, bool):
        return val
    if isinstance(val, list):
        return any(_has_unknown(item) for item in val)
    if isinstance(val, dict):
        return any(_has_unknown(v) for v in val.values())
    return False


def is_device_profile_noise(rc: dict[str, Any]) -> bool:
    """Detect Cloudflare provider v5's spurious computed-unknown plan on
    `cloudflare_zero_trust_device_default_profile.default` (`exclude` +
    `policy_id` unknown with every configured attribute unchanged).
    """
    if rc.get("type") != "cloudflare_zero_trust_device_default_profile":
        return False
    change = rc.get("change")
    if not isinstance(change, dict) or change.get("actions") != ["update"]:
        return False
    before = change.get("before")
    after = change.get("after")
    after_unknown = change.get("after_unknown")
    if not (
        isinstance(before, dict)
        and isinstance(after, dict)
        and isinstance(after_unknown, dict)
    ):
        return False
    # OpenTofu's after_unknown includes `false` leaves for unchanged nested objects/lists.
    unknown_keys = {k for k, v in after_unknown.items() if _has_unknown(v)}
    if not unknown_keys or not unknown_keys <= NOISE_UNKNOWN_KEYS:
        return False
    # Never hide clearing a non-empty exclude rule.
    if "exclude" in unknown_keys and before.get("exclude") not in (None, []):
        return False
    for key in (set(before.keys()) | set(after.keys())) - unknown_keys:
        if before.get(key) != after.get(key):
            return False
    return True


def non_noop_changes(plan_json: dict[str, Any]) -> list[dict[str, Any]]:
    out: list[dict[str, Any]] = []
    for rc in plan_json.get("resource_changes") or []:
        if not isinstance(rc, dict):
            continue
        change = rc.get("change")
        if not isinstance(change, dict):
            continue
        actions = change.get("actions")
        if not actions or actions in (["no-op"], ["read"]):
            continue
        out.append(rc)
    return out


def classify_plan(
    plan_json: dict[str, Any], safe_types: frozenset[str]
) -> Classification:
    real_changes: list[dict[str, Any]] = []
    noise_changes: list[dict[str, Any]] = []
    unsafe_reasons: list[str] = []

    for rc in non_noop_changes(plan_json):
        if is_device_profile_noise(rc):
            noise_changes.append(rc)
            continue
        real_changes.append(rc)
        rtype = str(rc.get("type", "?"))
        addr = str(rc.get("address", "?"))
        actions = rc["change"]["actions"]
        if actions not in (["create"], ["update"]):
            unsafe_reasons.append(f"{'/'.join(actions)} {addr}")
        elif rtype not in safe_types:
            unsafe_reasons.append(f"non-auto resource {addr}")

    if not real_changes:
        return Classification("noop", real_changes, noise_changes, [])
    if not unsafe_reasons:
        return Classification("auto", real_changes, noise_changes, [])
    return Classification("approval", real_changes, noise_changes, unsafe_reasons)


def _change_fingerprint(rc: dict[str, Any]) -> tuple[Any, ...]:
    change = rc["change"]
    return (
        rc.get("address"),
        rc.get("type"),
        tuple(change.get("actions") or ()),
        json.dumps(change.get("before"), sort_keys=True),
        json.dumps(change.get("after"), sort_keys=True),
    )


def targeted_matches_expected(
    targeted_json: dict[str, Any], expected_changes: list[dict[str, Any]]
) -> bool:
    got = sorted(_change_fingerprint(rc) for rc in non_noop_changes(targeted_json))
    want = sorted(_change_fingerprint(rc) for rc in expected_changes)
    return got == want


def summary_counts_for(changes: list[dict[str, Any]]) -> str:
    _, summary = collect_resource_changes({"resource_changes": changes})
    return summary


def action_details_lines(changes: list[dict[str, Any]]) -> str:
    _, _ = collect_resource_changes({"resource_changes": changes})
    lines: list[str] = []
    for rc in changes[:30]:
        actions = "/".join(rc["change"]["actions"])
        lines.append(f"{actions}: {rc.get('address', '?')}")
    if len(changes) > 30:
        lines.append(f"... (+{len(changes) - 30} more)")
    return "\n".join(lines)


def request_and_wait_approval(
    *,
    grants_url: str,
    grants_audience: str,
    stack: str,
    commit: str,
    pr_number: int,
    summary: str,
    details: str,
    timeout_secs: float,
    poll_interval: float,
) -> str:
    jwt_str, claims = fetch_id_token(grants_audience)
    jwt_at = time.monotonic()
    resolved_commit = str(claims.get("sha") or commit or "").strip().lower()
    if not HEX_SHA_RE.match(resolved_commit):
        raise PlanError(
            f"missing or invalid commit SHA {resolved_commit!r} for grants approval request"
        )

    req_body: dict[str, Any] = {
        "kind": "tofu-apply",
        "target": stack,
        "commit": resolved_commit,
        "summary": summary[:MAX_GRANTS_SUMMARY],
        "details": truncate_lines(details, MAX_GRANTS_DETAILS),
    }
    if pr_number > 0:
        req_body["pr_number"] = pr_number

    create_url = f"{grants_url.rstrip('/')}/v1/requests"
    code, created = http_json(
        "POST",
        create_url,
        headers={"Authorization": f"Bearer {jwt_str}"},
        body=req_body,
    )
    if code not in (200, 201) or not isinstance(created, dict) or not created.get("id"):
        msg = created.get("error") if isinstance(created, dict) else created
        raise PlanError(f"grants POST /v1/requests failed (HTTP {code}): {msg}")

    req_id = str(created["id"])
    approve_url = str(created.get("url") or f"{grants_url.rstrip('/')}/r/{req_id}")
    print(f"tofu-apply ({stack}): approval required: {approve_url}", flush=True)
    notify_nixbot(
        f"{summary} — awaiting approval",
        status="info",
        title=f"{stack} (approval required)",
        details=f"Approve at: {approve_url}",
    )

    poll_url = f"{grants_url.rstrip('/')}/v1/requests/{req_id}"
    deadline = time.monotonic() + timeout_secs
    while True:
        now = time.monotonic()
        if now - jwt_at >= ID_TOKEN_REFRESH_SECS:
            jwt_str, _ = fetch_id_token(grants_audience)
            jwt_at = now
        try:
            code, view = http_json(
                "GET", poll_url, headers={"Authorization": f"Bearer {jwt_str}"}
            )
        except Exception as e:
            if time.monotonic() >= deadline:
                raise PlanError(
                    f"grants approval timed out after polling error: {type(e).__name__}"
                ) from e
            time.sleep(poll_interval)
            continue

        if code == 404:
            raise PlanError(
                f"grants request {req_id} vanished (grants service restarted?); rerun effect"
            )
        if code >= 500:
            if time.monotonic() >= deadline:
                raise PlanError(f"grants poll failed (HTTP {code})")
            time.sleep(poll_interval)
            continue
        if code != 200 or not isinstance(view, dict):
            raise PlanError(f"grants poll returned HTTP {code}: {view}")

        status = str(view.get("status", ""))
        cred = str(view.get("credential") or "")
        if cred:
            return cred
        if status in ("denied", "expired", "superseded"):
            raise PlanError(f"grants approval request {req_id} was {status}")
        if status == "delivered":
            raise PlanError(f"grants approval request {req_id} delivered without token")
        if time.monotonic() >= deadline:
            raise PlanError(
                f"timed out after {int(timeout_secs)}s waiting for approval at {approve_url}"
            )
        time.sleep(poll_interval)


def run_tofu_init_and_plan(
    *,
    tofu_bin: str,
    stack: str,
    config_json: dict[str, Any],
    encryption_tpl: Path,
    workdir: Path,
    ro_state: dict[str, Any],
    passphrase: str,
    cf_ro_token: str,
    plan_file: Path,
    targets: list[str] | None = None,
) -> tuple[int, str, dict[str, Any]]:
    tf_encryption = render_encryption_config(encryption_tpl, passphrase)
    base_env = {
        k: v
        for k, v in os.environ.items()
        if k
        not in (
            "TOFU_STATE_PASSPHRASE",
            "TF_VAR_keycloak_client_secret",
            "CLOUDFLARE_API_TOKEN",
            "AWS_ACCESS_KEY_ID",
            "AWS_SECRET_ACCESS_KEY",
        )
    }
    base_env["TF_ENCRYPTION"] = tf_encryption
    base_env["TF_IN_AUTOMATION"] = "1"
    base_env["AWS_ACCESS_KEY_ID"] = str(ro_state["access-key-id"])
    base_env["AWS_SECRET_ACCESS_KEY"] = str(ro_state["secret-access-key"])
    base_env["CLOUDFLARE_API_TOKEN"] = cf_ro_token
    base_env.setdefault("AWS_DEFAULT_REGION", "us-east-1")

    if not (workdir / ".terraform").exists():
        run_cmd(
            [tofu_bin, "init", "-input=false", "-no-color"],
            cwd=workdir,
            env=base_env,
            label=f"tofu init ({stack})",
        )

    plan_env = dict(base_env)
    if stack == "cloudflare" and "keycloak_client_secret" in (
        config_json.get("variable") or {}
    ):
        state_res = run_cmd(
            [tofu_bin, "state", "pull"],
            cwd=workdir,
            env=base_env,
            label=f"tofu state pull ({stack})",
            include_stdout=False,
        )
        state_json = json.loads(state_res.stdout or "{}")
        plan_env["TF_VAR_keycloak_client_secret"] = extract_keycloak_secret(state_json)

    cmd = [
        tofu_bin,
        "plan",
        "-input=false",
        "-lock=false",
        "-no-color",
        "-detailed-exitcode",
        f"-out={plan_file}",
    ]
    for addr in targets or []:
        cmd.append(f"-target={addr}")
    plan_res = run_cmd(
        cmd,
        cwd=workdir,
        env=plan_env,
        label=f"tofu plan ({stack})",
        allowed_returncodes=(0, 2),
    )
    show_text = run_cmd(
        [tofu_bin, "show", "-no-color", str(plan_file)],
        cwd=workdir,
        env=plan_env,
        label=f"tofu show ({stack})",
    ).stdout
    show_json = json.loads(
        run_cmd(
            [tofu_bin, "show", "-json", str(plan_file)],
            cwd=workdir,
            env=plan_env,
            label=f"tofu show -json ({stack})",
        ).stdout
    )
    return plan_res.returncode, show_text, show_json


def apply_saved_plan(
    *,
    tofu_bin: str,
    stack: str,
    encryption_tpl: Path,
    workdir: Path,
    plan_file: Path,
    cf_token: str,
    rw_state: dict[str, Any],
    passphrase: str,
) -> str:
    env = {
        k: v
        for k, v in os.environ.items()
        if k
        not in (
            "TOFU_STATE_PASSPHRASE",
            "TF_VAR_keycloak_client_secret",
            "CLOUDFLARE_API_TOKEN",
        )
    }
    env["TF_ENCRYPTION"] = render_encryption_config(encryption_tpl, passphrase)
    env["TF_IN_AUTOMATION"] = "1"
    env["CLOUDFLARE_API_TOKEN"] = cf_token
    env["AWS_ACCESS_KEY_ID"] = str(rw_state["access-key-id"])
    env["AWS_SECRET_ACCESS_KEY"] = str(rw_state["secret-access-key"])
    env.setdefault("AWS_DEFAULT_REGION", "us-east-1")

    res = run_cmd(
        [tofu_bin, "apply", "-input=false", "-no-color", str(plan_file)],
        cwd=workdir,
        env=env,
        label=f"tofu apply ({stack})",
    )
    return res.stdout


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--stack", required=True)
    parser.add_argument("--config", required=True)
    parser.add_argument("--backend", required=True)
    parser.add_argument("--tofu", required=True)
    parser.add_argument("--s3-host", required=True)
    parser.add_argument("--s3-ipv4", required=True)
    parser.add_argument("--encryption-template", required=True)
    parser.add_argument("--safe-types", required=True)
    parser.add_argument("--openbao-url", required=True)
    parser.add_argument("--plan-role", required=True)
    parser.add_argument("--auto-role", required=True)
    parser.add_argument("--grants-url", required=True)
    parser.add_argument("--openbao-audience", default="openbao")
    parser.add_argument("--grants-audience", default="grants")
    parser.add_argument("--approval-timeout", type=float, default=3660.0)
    parser.add_argument("--poll-interval", type=float, default=3.0)
    parser.add_argument("--commit", default="")
    parser.add_argument("--pr-number", type=int, default=0)
    args = parser.parse_args()

    check_s3_resolution(args.s3_host, args.s3_ipv4)
    safe_types = frozenset(t.strip() for t in args.safe_types.split(",") if t.strip())
    config_path = Path(args.config).resolve()
    backend_path = Path(args.backend).resolve()
    encryption_tpl = Path(args.encryption_template).resolve()
    config_json = json.loads(config_path.read_text(encoding="utf-8"))

    # 1. Plan read-only using --plan-role.
    plan_bao_tok, plan_claims = bao_login(
        args.openbao_url, args.plan_role, args.openbao_audience
    )
    try:
        ro_state = bao_kv(args.openbao_url, plan_bao_tok, "tofu/state-ro")
        passphrase_kv = bao_kv(args.openbao_url, plan_bao_tok, "tofu/state-passphrase")
        cf_ro_kv = bao_kv(args.openbao_url, plan_bao_tok, "tofu/cloudflare-ro")
    finally:
        bao_revoke_self(args.openbao_url, plan_bao_tok)

    ro_passphrase = str(passphrase_kv["passphrase"])
    cf_ro_token = str(cf_ro_kv["api-token"])

    with tempfile.TemporaryDirectory(prefix=f"tofu-apply-{args.stack}-") as tmp:
        workdir = Path(tmp)
        (workdir / "config.tf.json").symlink_to(config_path)
        (workdir / "backend.tf.json").symlink_to(backend_path)
        full_plan = workdir / "full.plan.bin"

        rc, show_text, show_json = run_tofu_init_and_plan(
            tofu_bin=args.tofu,
            stack=args.stack,
            config_json=config_json,
            encryption_tpl=encryption_tpl,
            workdir=workdir,
            ro_state=ro_state,
            passphrase=ro_passphrase,
            cf_ro_token=cf_ro_token,
            plan_file=full_plan,
        )
        print(f"=== OpenTofu plan ({args.stack}) ===")
        print(show_text, flush=True)

        cls = classify_plan(show_json, safe_types)
        if rc == 0 or cls.kind == "noop":
            if cls.noise_changes:
                print(
                    f"tofu-apply ({args.stack}): no real changes (ignoring known provider drift on device_default_profile)."
                )
            else:
                print(f"tofu-apply ({args.stack}): no changes.")
            return 0

        summary_str = summary_counts_for(cls.real_changes)
        details_str = action_details_lines(cls.real_changes)

        if cls.kind == "auto":
            apply_plan = full_plan
            if cls.noise_changes:
                targets = [str(item["address"]) for item in cls.real_changes]
                targeted_plan = workdir / "targeted.plan.bin"
                print(
                    f"tofu-apply ({args.stack}): isolating {len(targets)} safe resource(s) from provider noise.",
                    flush=True,
                )
                _, _, targeted_json = run_tofu_init_and_plan(
                    tofu_bin=args.tofu,
                    stack=args.stack,
                    config_json=config_json,
                    encryption_tpl=encryption_tpl,
                    workdir=workdir,
                    ro_state=ro_state,
                    passphrase=ro_passphrase,
                    cf_ro_token=cf_ro_token,
                    plan_file=targeted_plan,
                    targets=targets,
                )
                if not targeted_matches_expected(targeted_json, cls.real_changes):
                    raise PlanError(
                        "targeted safe re-plan diverged from full plan; refusing automatic apply"
                    )
                apply_plan = targeted_plan

            print(
                f"tofu-apply ({args.stack}): safe plan ({summary_str}); applying automatically.",
                flush=True,
            )
            auto_tok, _ = bao_login(
                args.openbao_url, args.auto_role, args.openbao_audience
            )
            try:
                rw_state = bao_kv(args.openbao_url, auto_tok, "tofu/state-rw")
                auto_pass = str(
                    bao_kv(args.openbao_url, auto_tok, "tofu/state-passphrase")[
                        "passphrase"
                    ]
                )
                cf_auto = str(
                    bao_kv(args.openbao_url, auto_tok, "tofu/cloudflare-auto")[
                        "api-token"
                    ]
                )
            finally:
                bao_revoke_self(args.openbao_url, auto_tok)

            out = apply_saved_plan(
                tofu_bin=args.tofu,
                stack=args.stack,
                encryption_tpl=encryption_tpl,
                workdir=workdir,
                plan_file=apply_plan,
                cf_token=cf_auto,
                rw_state=rw_state,
                passphrase=auto_pass,
            )
            print(out, flush=True)
            notify_nixbot(
                summary_str,
                status="succeeded",
                title=f"{args.stack} (auto-applied)",
                details=details_str,
            )
            return 0

        # Approval required.
        reasons = ", ".join(cls.unsafe_reasons[:5])
        if len(cls.unsafe_reasons) > 5:
            reasons += f", ... (+{len(cls.unsafe_reasons) - 5} more)"
        approval_summary = f"{summary_str} ({reasons})"
        commit_hint = str(plan_claims.get("sha") or args.commit or "")
        approved_tok = request_and_wait_approval(
            grants_url=args.grants_url,
            grants_audience=args.grants_audience,
            stack=args.stack,
            commit=commit_hint,
            pr_number=args.pr_number,
            summary=approval_summary,
            details=show_text,
            timeout_secs=args.approval_timeout,
            poll_interval=args.poll_interval,
        )
        try:
            rw_state = bao_kv(args.openbao_url, approved_tok, "tofu/state-rw")
            full_pass = str(
                bao_kv(args.openbao_url, approved_tok, "tofu/state-passphrase")[
                    "passphrase"
                ]
            )
            cf_full = str(
                bao_kv(args.openbao_url, approved_tok, "tofu/cloudflare-full")[
                    "api-token"
                ]
            )
        finally:
            bao_revoke_self(args.openbao_url, approved_tok)

        out = apply_saved_plan(
            tofu_bin=args.tofu,
            stack=args.stack,
            encryption_tpl=encryption_tpl,
            workdir=workdir,
            plan_file=full_plan,
            cf_token=cf_full,
            rw_state=rw_state,
            passphrase=full_pass,
        )
        print(out, flush=True)
        notify_nixbot(
            summary_str,
            status="succeeded",
            title=f"{args.stack} (approved)",
            details=details_str,
        )
        return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except PlanError as e:
        print(f"tofu-apply: {e}", file=sys.stderr)
        sys.exit(1)
