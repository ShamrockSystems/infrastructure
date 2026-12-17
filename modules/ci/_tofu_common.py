"""Shared OpenTofu/S3 helpers for CI PR plans and automatic/approved applies."""

from __future__ import annotations

import json
import socket
import subprocess
from pathlib import Path
from typing import Any

# One error class for every CI helper: `PlanError` is the name the tofu
# scripts have always raised and caught.
from _ci_common import CIError as PlanError
from _ci_common import truncate_lines  # noqa: F401 (re-exported)


def check_s3_resolution(host: str, expected_ipv4: str) -> None:
    """Verify the state bucket resolves directly to its load balancer, not Cloudflare."""
    try:
        infos = socket.getaddrinfo(host, 443, socket.AF_INET)
    except socket.gaierror as e:
        raise PlanError(f"cannot resolve {host}: {e}") from e
    addrs = sorted({info[4][0] for info in infos})
    if addrs != [expected_ipv4]:
        raise PlanError(
            f"{host} resolves to {addrs or 'nothing'} instead of {expected_ipv4}"
        )


def render_encryption_config(template_path: Path, passphrase: str) -> str:
    tpl = template_path.read_text(encoding="utf-8")
    return tpl.replace("__PASSPHRASE__", json.dumps(passphrase))


def extract_keycloak_secret(state_json: dict[str, Any]) -> str:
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


def collect_resource_changes(
    show_json: dict[str, Any],
) -> tuple[list[tuple[str, str, str]], str]:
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
    return changes, ", ".join(parts) if parts else "no changes"


def run_cmd(
    cmd: list[str],
    *,
    cwd: Path,
    env: dict[str, str],
    label: str,
    include_stdout: bool = True,
    allowed_returncodes: tuple[int, ...] = (0,),
) -> subprocess.CompletedProcess[str]:
    res = subprocess.run(cmd, cwd=cwd, env=env, capture_output=True, text=True)
    if res.returncode not in allowed_returncodes:
        parts = [res.stdout, res.stderr] if include_stdout else [res.stderr]
        detail = "\n".join(part.strip() for part in parts if part and part.strip())
        tail = "\n".join(detail.splitlines()[-40:])
        # Tofu prints `Error: ...` for most failures but `Error refreshing
        # state: ...` during init; either one is the line to surface.
        err_line = next(
            (
                ln.strip()
                for ln in tail.splitlines()
                if ln.strip().startswith(("Error:", "Error "))
            ),
            "",
        )
        header = f"{label} failed (exit {res.returncode})"
        if err_line:
            header = f"{header} ({err_line})"
        raise PlanError(f"{header}:\n{tail}")
    return res
