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
import json
import os
import sys
import tempfile
from dataclasses import dataclass
from pathlib import Path
from typing import Any

from _ci_common import (
    bao_kv,
    bao_login,
    bao_revoke_self,
    notify_nixbot,
)
from _ci_common import request_and_wait_approval as _request_and_wait_approval
from _tofu_common import (
    PlanError,
    check_s3_resolution,
    collect_resource_changes,
    extract_keycloak_secret,
    render_encryption_config,
    run_cmd,
)

NOISE_UNKNOWN_KEYS = frozenset({"exclude", "policy_id"})


@dataclass(frozen=True)
class Classification:
    kind: str  # "noop" | "auto" | "approval"
    real_changes: list[dict[str, Any]]
    noise_changes: list[dict[str, Any]]
    unsafe_reasons: list[str]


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


def request_and_wait_approval(*, stack: str, **kwargs: Any) -> str:
    return _request_and_wait_approval(
        kind="tofu-apply", target=stack, label=f"tofu-apply ({stack})", **kwargs
    )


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
