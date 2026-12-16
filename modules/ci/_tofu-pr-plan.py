#!/usr/bin/env python3
"""Run a read-only, sanitized `tofu plan` on a PR's config.tf.json.

Evaluated and invoked from `main` by the `deploy-plan` event effect
(./effects.nix). The PR's config.tf.json is untrusted input, so we:
  - reject modules, data sources, outputs, locals, provisioners, connections,
    resource-level provider overrides, explicit backends, and any resource
    type outside the stack's allowed provider prefix;
  - forbid `var` references anywhere outside main's `variable` block and
    Cloudflare's `idp_keycloak.config.client_secret`;
  - discard the PR's `provider` and `terraform` blocks and substitute main's.

Outputs a markdown summary (--summary-out) and an optional collapsed
`tofu show` block (--details-out), while printing the full `tofu show`
to stdout for the nixbot effect log. Never prints state JSON, plan JSON,
or secret environment variables.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import socket
import subprocess
import sys
import tempfile
from pathlib import Path

ALLOWED_TOP_LEVEL = {
    "terraform",
    "provider",
    "resource",
    "variable",
    "moved",
    "removed",
    "import",
}
FORBIDDEN_INNER_KEYS = {"provisioner", "connection", "module"}
ALLOWED_VAR_PATH = (
    "resource",
    "cloudflare_zero_trust_access_identity_provider",
    "idp_keycloak",
    "config",
    "client_secret",
)
MAX_SUMMARY_ROWS = 50
MAX_DETAILS_BYTES = 24000


class PlanError(RuntimeError):
    pass


def as_list(val: object) -> list[object]:
    if isinstance(val, list):
        return val
    return [val]


def check_forbidden_keys(obj: object, path: tuple[str | int, ...]) -> None:
    if isinstance(obj, dict):
        for k, v in obj.items():
            if k in FORBIDDEN_INNER_KEYS:
                raise PlanError(
                    f"forbidden key {k!r} at {'.'.join(map(str, path + (k,)))}"
                )
            check_forbidden_keys(v, path + (k,))
    elif isinstance(obj, list):
        for i, v in enumerate(obj):
            check_forbidden_keys(v, path + (i,))


def check_var_refs(obj: object, path: tuple[str | int, ...]) -> None:
    if isinstance(obj, dict):
        for k, v in obj.items():
            if re.search(r"\bvar\b", k):
                raise PlanError(
                    f"forbidden var reference in key {k!r} at {'.'.join(map(str, path))}"
                )
            check_var_refs(v, path + (k,))
    elif isinstance(obj, list):
        for i, v in enumerate(obj):
            check_var_refs(v, path + (i,))
    elif isinstance(obj, str) and re.search(r"\bvar\b", obj):
        if not (path == ALLOWED_VAR_PATH and obj == "${var.keycloak_client_secret}"):
            raise PlanError(
                f"forbidden var reference at {'.'.join(map(str, path))}"
            )


def sanitize_config(
    pr_cfg: object, main_cfg: dict[str, object], allowed_prefix: str
) -> tuple[dict[str, object], bool]:
    if not isinstance(pr_cfg, dict):
        raise PlanError("PR config.tf.json must be a JSON object")

    unknown_top = set(pr_cfg.keys()) - ALLOWED_TOP_LEVEL
    if unknown_top:
        raise PlanError(
            f"forbidden top-level block(s): {', '.join(sorted(unknown_top))}"
        )

    tf_block = pr_cfg.get("terraform")
    if tf_block is not None:
        if not isinstance(tf_block, dict):
            raise PlanError("PR `terraform` block must be a JSON object")
        for forbidden in ("backend", "cloud"):
            if forbidden in tf_block:
                raise PlanError(f"PR config must not declare `terraform.{forbidden}`")

    if "variable" in main_cfg:
        if "variable" in pr_cfg and pr_cfg["variable"] != main_cfg["variable"]:
            raise PlanError("PR config must not modify `variable` definitions")
    elif "variable" in pr_cfg:
        raise PlanError("PR config must not declare `variable` blocks")

    resources = pr_cfg.get("resource")
    if resources is not None:
        if not isinstance(resources, dict):
            raise PlanError("PR `resource` block must be a JSON object")
        for rtype, instances in resources.items():
            if not rtype.startswith(allowed_prefix):
                raise PlanError(
                    f"disallowed resource type {rtype!r} (must start with {allowed_prefix!r})"
                )
            if not isinstance(instances, dict):
                raise PlanError(f"resource.{rtype} must be a JSON object")
            for rname, raw_body in instances.items():
                for item in as_list(raw_body):
                    if not isinstance(item, dict):
                        raise PlanError(
                            f"resource.{rtype}.{rname} must be a JSON object"
                        )
                    if "provider" in item:
                        raise PlanError(
                            f"resource-level `provider` override forbidden at resource.{rtype}.{rname}"
                        )
                    check_forbidden_keys(item, ("resource", rtype, rname))

    imports = pr_cfg.get("import")
    if imports is not None:
        for i, item in enumerate(as_list(imports)):
            if not isinstance(item, dict):
                raise PlanError(f"import[{i}] must be a JSON object")
            if "provider" in item:
                raise PlanError(f"`provider` override forbidden at import[{i}]")
            to_addr = item.get("to")
            if not isinstance(to_addr, str) or not to_addr.startswith(allowed_prefix):
                raise PlanError(
                    f"disallowed import target {to_addr!r} at import[{i}]"
                )
            check_forbidden_keys(item, ("import", i))

    for section in ("moved", "removed"):
        if section in pr_cfg:
            for i, item in enumerate(as_list(pr_cfg[section])):
                if not isinstance(item, dict):
                    raise PlanError(f"{section}[{i}] must be a JSON object")
                if "provider" in item:
                    raise PlanError(
                        f"`provider` override forbidden at {section}[{i}]"
                    )
                check_forbidden_keys(item, (section, i))

    if "variable" in main_cfg:
        for section in ("resource", "moved", "removed", "import"):
            if section in pr_cfg:
                check_var_refs(pr_cfg[section], (section,))

    substituted_blocks = pr_cfg.get("provider") != main_cfg.get(
        "provider"
    ) or pr_cfg.get("terraform") != main_cfg.get("terraform")

    sanitized = dict(pr_cfg)
    for key in ("provider", "terraform"):
        if key in main_cfg:
            sanitized[key] = main_cfg[key]
        else:
            sanitized.pop(key, None)

    return sanitized, substituted_blocks


def check_s3_resolution(host: str, expected_ipv4: str) -> None:
    try:
        infos = socket.getaddrinfo(host, 443, socket.AF_INET)
    except socket.gaierror as e:
        raise PlanError(f"cannot resolve {host}: {e}") from e
    addrs = sorted({info[4][0] for info in infos})
    if addrs != [expected_ipv4]:
        raise PlanError(
            f"{host} resolves to {addrs or 'nothing'} instead of {expected_ipv4}"
        )


def extract_keycloak_secret(state_json: dict[str, object]) -> str:
    resources = state_json.get("resources")
    if not isinstance(resources, list):
        return ""
    for res in resources:
        if not isinstance(res, dict):
            continue
        if (
            res.get("type") == "cloudflare_zero_trust_access_identity_provider"
            and res.get("name") == "idp_keycloak"
        ):
            for inst in res.get("instances", []):
                if not isinstance(inst, dict):
                    continue
                attrs = inst.get("attributes")
                if not isinstance(attrs, dict):
                    continue
                cfg = attrs.get("config")
                if isinstance(cfg, dict):
                    secret = cfg.get("client_secret")
                    if isinstance(secret, str):
                        return secret
    return ""


def format_action(actions: list[str]) -> tuple[str, str]:
    if actions == ["create"]:
        return ("+", "create")
    if actions == ["update"]:
        return ("~", "update")
    if actions == ["delete"]:
        return ("-", "destroy")
    if actions in (["delete", "create"], ["create", "delete"]):
        return ("-/+", "replace")
    if actions == ["forget"]:
        return ("-", "forget")
    return ("?", "/".join(actions))


def fence_for(text: str) -> str:
    runs = [len(m.group(0)) for m in re.finditer(r"`+", text)]
    return "`" * max(3, (max(runs) + 1) if runs else 3)


def truncate_lines(text: str, max_bytes: int) -> str:
    encoded = text.encode("utf-8")
    if len(encoded) <= max_bytes:
        return text
    lines = text.splitlines(keepends=True)
    kept: list[str] = []
    used = 0
    suffix = "\n... (truncated; see nixbot effect log for full output)"
    budget = max_bytes - len(suffix.encode("utf-8"))
    for i, line in enumerate(lines):
        b = len(line.encode("utf-8"))
        if used + b > budget:
            remaining = len(lines) - i
            return "".join(kept).rstrip("\n") + f"\n... ({remaining} more line(s); see nixbot effect log for full output)"
        kept.append(line)
        used += b
    return text


def run_cmd(
    cmd: list[str],
    *,
    cwd: Path,
    env: dict[str, str],
    label: str,
    include_stdout: bool = True,
) -> subprocess.CompletedProcess[str]:
    res = subprocess.run(cmd, cwd=cwd, env=env, capture_output=True, text=True)
    if res.returncode != 0:
        parts = [res.stdout, res.stderr] if include_stdout else [res.stderr]
        detail = "\n".join(part.strip() for part in parts if part and part.strip())
        tail = "\n".join(detail.splitlines()[-40:])
        err_line = next(
            (ln.strip() for ln in tail.splitlines() if ln.strip().startswith("Error:")),
            "",
        )
        header = f"{label} failed (exit {res.returncode})"
        if err_line:
            header = f"{header} ({err_line})"
        raise PlanError(f"{header}:\n{tail}")
    return res


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--stack", required=True)
    parser.add_argument("--pr-config", required=True)
    parser.add_argument("--main-config", required=True)
    parser.add_argument("--backend", required=True)
    parser.add_argument("--tofu", required=True)
    parser.add_argument("--allowed-prefix", required=True)
    parser.add_argument("--s3-host", required=True)
    parser.add_argument("--s3-ipv4", required=True)
    parser.add_argument("--encryption-template", required=True)
    parser.add_argument("--summary-out", required=True)
    parser.add_argument("--details-out", required=True)
    args = parser.parse_args()

    check_s3_resolution(args.s3_host, args.s3_ipv4)

    passphrase = os.environ.get("TOFU_STATE_PASSPHRASE")
    if not passphrase:
        raise PlanError("TOFU_STATE_PASSPHRASE is not set")

    pr_cfg = json.loads(Path(args.pr_config).read_text(encoding="utf-8"))
    main_cfg = json.loads(Path(args.main_config).read_text(encoding="utf-8"))
    if not isinstance(main_cfg, dict):
        raise PlanError("main config.tf.json must be a JSON object")

    sanitized, substituted_blocks = sanitize_config(
        pr_cfg, main_cfg, args.allowed_prefix
    )

    tpl = Path(args.encryption_template).read_text(encoding="utf-8")
    tf_encryption = tpl.replace("__PASSPHRASE__", json.dumps(passphrase))

    sub_env = {k: v for k, v in os.environ.items() if k != "TOFU_STATE_PASSPHRASE"}
    sub_env["TF_ENCRYPTION"] = tf_encryption
    sub_env["TF_IN_AUTOMATION"] = "1"
    sub_env.setdefault("AWS_DEFAULT_REGION", "us-east-1")

    with tempfile.TemporaryDirectory(prefix=f"tofu-plan-{args.stack}-") as tmp:
        workdir = Path(tmp)
        (workdir / "config.tf.json").write_text(
            json.dumps(sanitized), encoding="utf-8"
        )
        (workdir / "backend.tf.json").symlink_to(Path(args.backend).resolve())

        run_cmd(
            [args.tofu, "init", "-input=false", "-no-color"],
            cwd=workdir,
            env=sub_env,
            label=f"tofu init ({args.stack})",
        )

        plan_env = dict(sub_env)
        if args.stack == "cloudflare" and "keycloak_client_secret" in (
            main_cfg.get("variable") or {}
        ):
            state_res = run_cmd(
                [args.tofu, "state", "pull"],
                cwd=workdir,
                env=sub_env,
                label=f"tofu state pull ({args.stack})",
                include_stdout=False,
            )
            state_json = json.loads(state_res.stdout or "{}")
            plan_env["TF_VAR_keycloak_client_secret"] = extract_keycloak_secret(
                state_json
            )

        plan_file = workdir / "plan.bin"
        run_cmd(
            [
                args.tofu,
                "plan",
                "-input=false",
                "-lock=false",
                "-no-color",
                f"-out={plan_file}",
            ],
            cwd=workdir,
            env=plan_env,
            label=f"tofu plan ({args.stack})",
        )

        show_text = run_cmd(
            [args.tofu, "show", "-no-color", str(plan_file)],
            cwd=workdir,
            env=sub_env,
            label=f"tofu show ({args.stack})",
        ).stdout.strip()

        show_json = json.loads(
            run_cmd(
                [args.tofu, "show", "-json", str(plan_file)],
                cwd=workdir,
                env=sub_env,
                label=f"tofu show -json ({args.stack})",
                include_stdout=False,
            ).stdout
        )

    print(f"=== OpenTofu plan ({args.stack}) ===")
    print(show_text)

    changes: list[tuple[str, str, str]] = []
    counts = {"create": 0, "update": 0, "replace": 0, "destroy": 0, "forget": 0}
    for rc in show_json.get("resource_changes") or []:
        if not isinstance(rc, dict):
            continue
        actions = (rc.get("change") or {}).get("actions")
        if not actions or actions in (["no-op"], ["read"]):
            continue
        sym, label = format_action(actions)
        if label in counts:
            counts[label] += 1
        changes.append((sym, label, str(rc.get("address", "?"))))

    summary_lines: list[str] = []
    if not changes:
        summary_lines.append(f"- **OpenTofu (`{args.stack}`)**: **no changes.**")
        if substituted_blocks:
            summary_lines.append(
                "  _Planned using `main`'s `provider`/`terraform` config._"
            )
        Path(args.summary_out).write_text(
            "\n".join(summary_lines) + "\n", encoding="utf-8"
        )
        Path(args.details_out).write_text("", encoding="utf-8")
        return 0

    parts: list[str] = []
    if counts["create"]:
        parts.append(f"+{counts['create']} to add")
    if counts["update"]:
        parts.append(f"~{counts['update']} to change")
    if counts["replace"]:
        parts.append(f"-/+ {counts['replace']} to replace")
    if counts["destroy"]:
        parts.append(f"-{counts['destroy']} to destroy")
    if counts["forget"]:
        parts.append(f"- {counts['forget']} to forget")
    other = len(changes) - sum(counts.values())
    if other:
        parts.append(f"{other} other")

    summary_lines.append(
        f"- **OpenTofu (`{args.stack}`)**: {', '.join(parts)}"
    )
    if substituted_blocks:
        summary_lines.append(
            "  _Planned using `main`'s `provider`/`terraform` config._"
        )
    summary_lines.extend(
        [
            "",
            "| Action | Resource |",
            "|---|---|",
        ]
    )
    for sym, label, addr in changes[:MAX_SUMMARY_ROWS]:
        summary_lines.append(f"| `{sym}` {label} | `{addr}` |")
    if len(changes) > MAX_SUMMARY_ROWS:
        summary_lines.append(
            f"| | _... and {len(changes) - MAX_SUMMARY_ROWS} more (see full plan below)_ |"
        )
    Path(args.summary_out).write_text(
        "\n".join(summary_lines) + "\n", encoding="utf-8"
    )

    body_text = truncate_lines(show_text, MAX_DETAILS_BYTES)
    fence = fence_for(body_text)
    details = (
        f"<details><summary>OpenTofu <code>{args.stack}</code>: full "
        f"<code>tofu show</code></summary>\n\n"
        f"{fence}\n{body_text}\n{fence}\n\n"
        f"</details>\n\n"
    )
    Path(args.details_out).write_text(details, encoding="utf-8")
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except PlanError as e:
        print(f"tofu-pr-plan: {e}", file=sys.stderr)
        sys.exit(1)
