"""Helpers shared by CI effects that log into OpenBao and ask grants for approval.

Used by `_tofu-apply.py` (tofu-apply-cloudflare) and `_easysmart-ci.py`
(deploy-easysmart), both under nixbot (./effects.nix):

  - nixbot ID tokens, fetched over the VM's loopback
    (`NIXBOT_ID_TOKEN_REQUEST_URL`, set by the effect: the URL nixbot hands
    effects is the public one behind Cloudflare Access).
  - OpenBao: jwt login on the `nixbot` auth mount, KV v2 reads, revoke-self.
  - grants (../kubernetes/apps/grants.nix): POST an approval request, poll
    until the operator approves, and return the one-shot OpenBao token the
    service minted from the target's `approved-*` token role.
  - nixbot's notification hook (`POST /api/v1/notify`, nixbot-notify.patch).

Tokens and secrets are never printed.
"""

from __future__ import annotations

import base64
import json
import os
import re
import sys
import time
import urllib.error
import urllib.request
from typing import Any

USER_AGENT = "shamrock-ci/1.0"
MAX_GRANTS_SUMMARY = 500
MAX_GRANTS_DETAILS = 240 * 1024
MAX_NOTIFY_SUMMARY = 240
MAX_NOTIFY_DETAILS = 1800
ID_TOKEN_REFRESH_SECS = 180.0
HEX_SHA_RE = re.compile(r"^[0-9a-fA-F]{7,40}$")


class CIError(RuntimeError):
    pass


def truncate_lines(
    text: str,
    max_bytes: int,
    *,
    suffix_fmt: str = "\n... ({remaining} more line(s); see nixbot effect log for full output)",
) -> str:
    encoded = text.encode("utf-8")
    if len(encoded) <= max_bytes:
        return text
    lines = text.splitlines(keepends=True)
    kept: list[str] = []
    used = 0
    max_marker = suffix_fmt.format(remaining=len(lines))
    budget = max_bytes - len(max_marker.encode("utf-8"))
    for i, line in enumerate(lines):
        b = len(line.encode("utf-8"))
        if used + b > budget:
            return "".join(kept).rstrip("\n") + suffix_fmt.format(
                remaining=len(lines) - i
            )
        kept.append(line)
        used += b
    return text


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
    ctx = None
    if url.startswith("https://"):
        # Imported here: tofu-pr-plan imports this module through
        # _tofu_common on python3Minimal, which has no _ssl, and never
        # makes a request.
        import ssl

        ctx = ssl.create_default_context()
    try:
        with urllib.request.urlopen(req, timeout=timeout, context=ctx) as resp:
            raw = resp.read().decode("utf-8", errors="replace")
            if not raw.strip():
                return resp.status, {}
            try:
                return resp.status, json.loads(raw)
            except ValueError as e:
                raise CIError(
                    f"{method} {url} returned non-JSON (HTTP {resp.status}): {raw[:200]!r}"
                ) from e
    except urllib.error.HTTPError as e:
        raw = e.read().decode("utf-8", errors="replace")
        try:
            parsed = json.loads(raw) if raw.strip() else {}
        except ValueError:
            parsed = {"raw": raw[:300]}
        return e.code, parsed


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


def fetch_id_token(audience: str) -> tuple[str, dict[str, Any]]:
    url = os.environ.get("NIXBOT_ID_TOKEN_REQUEST_URL", "").strip()
    tok = os.environ.get("NIXBOT_ID_TOKEN_REQUEST_TOKEN", "").strip()
    if not url or not tok:
        raise CIError(
            "NIXBOT_ID_TOKEN_REQUEST_URL/TOKEN not set (missing idTokenAudiences?)"
        )
    status, data = http_json(
        "POST",
        url,
        headers={"Authorization": f"Bearer {tok}"},
        body={"audience": audience},
    )
    if status != 200 or not isinstance(data, dict) or not data.get("token"):
        raise CIError(f"nixbot id-token ({audience}) failed: HTTP {status}")
    jwt_str = str(data["token"])
    return jwt_str, decode_jwt_claims(jwt_str)


def bao_login(openbao_url: str, role: str, audience: str) -> tuple[str, dict[str, Any]]:
    jwt_str, claims = fetch_id_token(audience)
    url = f"{openbao_url.rstrip('/')}/v1/auth/nixbot/login"
    status, data = http_json("POST", url, body={"role": role, "jwt": jwt_str})
    token = (
        data.get("auth", {}).get("client_token") if isinstance(data, dict) else None
    )
    if status != 200 or not isinstance(token, str) or not token:
        raise CIError(f"OpenBao login (role={role}) failed: HTTP {status}")
    return token, claims


def bao_kv(openbao_url: str, token: str, path: str) -> dict[str, Any]:
    url = f"{openbao_url.rstrip('/')}/v1/kv/data/{path.lstrip('/')}"
    status, data = http_json("GET", url, headers={"X-Vault-Token": token})
    kv = data.get("data", {}).get("data") if isinstance(data, dict) else None
    if status != 200 or not isinstance(kv, dict):
        raise CIError(f"OpenBao kv/data/{path} failed: HTTP {status}")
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


def request_and_wait_approval(
    *,
    grants_url: str,
    grants_audience: str,
    kind: str,
    target: str,
    label: str,
    commit: str,
    pr_number: int,
    summary: str,
    details: str,
    timeout_secs: float,
    poll_interval: float,
) -> str:
    """Ask grants for approval of (kind, target); return the OpenBao token it
    mints once the operator approves. `label` prefixes log lines and titles."""
    jwt_str, claims = fetch_id_token(grants_audience)
    jwt_at = time.monotonic()
    resolved_commit = str(claims.get("sha") or commit or "").strip().lower()
    if not HEX_SHA_RE.match(resolved_commit):
        raise CIError(
            f"missing or invalid commit SHA {resolved_commit!r} for grants approval request"
        )

    req_body: dict[str, Any] = {
        "kind": kind,
        "target": target,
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
        raise CIError(f"grants POST /v1/requests failed (HTTP {code}): {msg}")

    req_id = str(created["id"])
    approve_url = str(created.get("url") or f"{grants_url.rstrip('/')}/r/{req_id}")
    print(f"{label}: approval required: {approve_url}", flush=True)
    notify_nixbot(
        f"{summary} — awaiting approval",
        status="info",
        title=f"{target} (approval required)",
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
                raise CIError(
                    f"grants approval timed out after polling error: {type(e).__name__}"
                ) from e
            time.sleep(poll_interval)
            continue

        if code == 404:
            raise CIError(
                f"grants request {req_id} vanished (grants service restarted?); rerun effect"
            )
        if code >= 500:
            if time.monotonic() >= deadline:
                raise CIError(f"grants poll failed (HTTP {code})")
            time.sleep(poll_interval)
            continue
        if code != 200 or not isinstance(view, dict):
            raise CIError(f"grants poll returned HTTP {code}: {view}")

        status = str(view.get("status", ""))
        cred = str(view.get("credential") or "")
        if cred:
            return cred
        if status in ("denied", "expired", "superseded"):
            raise CIError(f"grants approval request {req_id} was {status}")
        if status == "delivered":
            raise CIError(f"grants approval request {req_id} delivered without token")
        if time.monotonic() >= deadline:
            raise CIError(
                f"timed out after {int(timeout_secs)}s waiting for approval at {approve_url}"
            )
        time.sleep(poll_interval)
