"""Unit tests for modules/ci/_tofu-apply.py."""

from __future__ import annotations

import base64
import http.server
import importlib.util
import json
import os
import stat
import subprocess
import sys
import tempfile
import threading
import unittest
from pathlib import Path

_CI_DIR = Path(__file__).resolve().parent
sys.path.insert(0, str(_CI_DIR))
_spec = importlib.util.spec_from_file_location("_tofu_apply", _CI_DIR / "_tofu-apply.py")
assert _spec is not None and _spec.loader is not None
ta = importlib.util.module_from_spec(_spec)
sys.modules["_tofu_apply"] = ta
_spec.loader.exec_module(ta)
import _ci_common as cc  # noqa: E402

SAFE_TYPES = frozenset({"cloudflare_dns_record", "cloudflare_zone_setting"})


def _rc(
    address: str,
    rtype: str,
    actions: list[str],
    *,
    before: dict | None = None,
    after: dict | None = None,
    after_unknown: dict | None = None,
) -> dict:
    return {
        "address": address,
        "type": rtype,
        "change": {
            "actions": actions,
            "before": before,
            "after": after,
            "after_unknown": after_unknown or {},
        },
    }


def _noise_rc(*, exclude_before: object = None) -> dict:
    return _rc(
        "cloudflare_zero_trust_device_default_profile.default",
        "cloudflare_zero_trust_device_default_profile",
        ["update"],
        before={
            "account_id": "acc",
            "allowed_to_leave": True,
            "exclude": exclude_before,
            "include": [{"address": "10.30.0.0/24", "description": "net"}],
            "policy_id": "pol-1",
            "switch_locked": False,
        },
        after={
            "account_id": "acc",
            "allowed_to_leave": True,
            "include": [{"address": "10.30.0.0/24", "description": "net"}],
            "switch_locked": False,
        },
        after_unknown={
            "exclude": True,
            "include": [{"address": False, "description": False}],
            "policy_id": True,
        },
    )


def _fake_jwt(claims: dict) -> str:
    hdr = base64.urlsafe_b64encode(b'{"alg":"RS256"}').decode().rstrip("=")
    pay = (
        base64.urlsafe_b64encode(json.dumps(claims).encode()).decode().rstrip("=")
    )
    return f"{hdr}.{pay}.sig"


class ClassifyPlanTests(unittest.TestCase):
    def test_noop_and_only_provider_noise(self) -> None:
        cls = ta.classify_plan({"resource_changes": [_noise_rc()]}, SAFE_TYPES)
        self.assertEqual(cls.kind, "noop")
        self.assertEqual(len(cls.noise_changes), 1)
        self.assertEqual(cls.real_changes, [])

    def test_device_profile_real_change_requires_approval(self) -> None:
        real = _noise_rc()
        real["change"]["after"]["switch_locked"] = True
        cls = ta.classify_plan({"resource_changes": [real]}, SAFE_TYPES)
        self.assertEqual(cls.kind, "approval")
        self.assertEqual(len(cls.real_changes), 1)

    def test_device_profile_clearing_exclude_requires_approval(self) -> None:
        clearing = _noise_rc(exclude_before=[{"address": "192.168.0.0/16"}])
        cls = ta.classify_plan({"resource_changes": [clearing]}, SAFE_TYPES)
        self.assertEqual(cls.kind, "approval")

    def test_dns_create_update_with_noise_is_auto(self) -> None:
        dns = _rc(
            "cloudflare_dns_record.foo",
            "cloudflare_dns_record",
            ["create"],
            after={"name": "foo.shamrock.systems"},
        )
        zs = _rc(
            "cloudflare_zone_setting.https",
            "cloudflare_zone_setting",
            ["update"],
            before={"value": "off"},
            after={"value": "on"},
        )
        cls = ta.classify_plan(
            {"resource_changes": [dns, zs, _noise_rc()]}, SAFE_TYPES
        )
        self.assertEqual(cls.kind, "auto")
        self.assertEqual(len(cls.real_changes), 2)
        self.assertEqual(len(cls.noise_changes), 1)

    def test_destroy_replace_and_access_require_approval(self) -> None:
        dns_del = _rc("cloudflare_dns_record.old", "cloudflare_dns_record", ["delete"])
        self.assertEqual(
            ta.classify_plan({"resource_changes": [dns_del]}, SAFE_TYPES).kind,
            "approval",
        )
        dns_rep = _rc(
            "cloudflare_dns_record.rep",
            "cloudflare_dns_record",
            ["delete", "create"],
        )
        self.assertEqual(
            ta.classify_plan({"resource_changes": [dns_rep]}, SAFE_TYPES).kind,
            "approval",
        )
        app = _rc(
            "cloudflare_zero_trust_access_application.ui",
            "cloudflare_zero_trust_access_application",
            ["update"],
        )
        self.assertEqual(
            ta.classify_plan({"resource_changes": [app]}, SAFE_TYPES).kind,
            "approval",
        )

    def test_targeted_matches_expected(self) -> None:
        dns = _rc("cloudflare_dns_record.foo", "cloudflare_dns_record", ["create"], after={"name": "a"})
        self.assertTrue(
            ta.targeted_matches_expected({"resource_changes": [dns]}, [dns])
        )
        other = _rc("cloudflare_dns_record.foo", "cloudflare_dns_record", ["delete"])
        self.assertFalse(
            ta.targeted_matches_expected({"resource_changes": [other]}, [dns])
        )


class FakeControlPlane:
    def __init__(self, *, scenario: str) -> None:
        self.scenario = scenario
        self.calls: list[tuple[str, str, dict]] = []
        self.poll_count = 0
        self.revoked: list[str] = []
        self.notifies: list[dict] = []
        self.grants_requests: list[dict] = []

    def handler_cls(self) -> type[http.server.BaseHTTPRequestHandler]:
        cp = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, fmt: str, *args: object) -> None:
                return

            def _send(self, code: int, body: dict) -> None:
                raw = json.dumps(body).encode()
                self.send_response(code)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def _read_json(self) -> dict:
                n = int(self.headers.get("Content-Length", "0"))
                return json.loads(self.rfile.read(n).decode()) if n else {}

            def do_GET(self) -> None:  # noqa: N802
                if self.path.startswith("/v1/kv/data/"):
                    key = self.path.removeprefix("/v1/kv/data/")
                    tok = self.headers.get("X-Vault-Token", "")
                    if key == "tofu/cloudflare-full" and tok != "approved-bao-tok":
                        self._send(403, {"errors": ["permission denied"]})
                        return
                    values = {
                        "tofu/state-ro": {
                            "access-key-id": "ro-key",
                            "secret-access-key": "ro-sec",
                        },
                        "tofu/state-rw": {
                            "access-key-id": "rw-key",
                            "secret-access-key": "rw-sec",
                        },
                        "tofu/state-passphrase": {"passphrase": "pass"},
                        "tofu/cloudflare-ro": {"api-token": "cf-ro-tok"},
                        "tofu/cloudflare-auto": {"api-token": "cf-auto-tok"},
                        "tofu/cloudflare-full": {"api-token": "cf-full-tok"},
                    }
                    self._send(200, {"data": {"data": values[key]}})
                    return
                if self.path.startswith("/v1/requests/"):
                    cp.poll_count += 1
                    if cp.scenario == "denied":
                        self._send(200, {"id": "req1", "status": "denied"})
                    elif cp.poll_count < 2:
                        self._send(200, {"id": "req1", "status": "pending"})
                    else:
                        self._send(
                            200,
                            {
                                "id": "req1",
                                "status": "delivered",
                                "credential": "approved-bao-tok",
                            },
                        )
                    return
                self._send(404, {})

            def do_POST(self) -> None:  # noqa: N802
                body = self._read_json()
                cp.calls.append(("POST", self.path, body))
                if self.path == "/api/v1/id-token":
                    aud = body["audience"]
                    jwt = _fake_jwt(
                        {
                            "aud": aud,
                            "sha": "0123456789abcdef0123456789abcdef01234567",
                        }
                    )
                    self._send(200, {"token": jwt, "expires_at": "2026-12-16T01:00:00Z"})
                    return
                if self.path == "/v1/auth/nixbot/login":
                    role = body["role"]
                    tok = "plan-bao-tok" if "plan" in role else "auto-bao-tok"
                    self._send(200, {"auth": {"client_token": tok}})
                    return
                if self.path == "/v1/auth/token/revoke-self":
                    cp.revoked.append(self.headers.get("X-Vault-Token", ""))
                    self._send(204, {})
                    return
                if self.path == "/v1/requests":
                    cp.grants_requests.append(body)
                    self._send(
                        201,
                        {
                            "id": "req1",
                            "url": "https://grants.example/r/req1",
                            "status": "pending",
                        },
                    )
                    return
                if self.path == "/api/v1/notify":
                    cp.notifies.append(body)
                    self._send(200, {"notified": True})
                    return
                self._send(404, {})

        return Handler


def _write_fake_tofu(tmp: Path, record_file: Path, scenario: str) -> Path:
    script = tmp / "fake-tofu"
    script.write_text(
        f"""#!/usr/bin/env python3
import json, os, sys
from pathlib import Path

args = sys.argv[1:]
rec = Path({str(record_file)!r})
prev = json.loads(rec.read_text()) if rec.exists() else []
prev.append({{
    "args": args,
    "cf_token": os.environ.get("CLOUDFLARE_API_TOKEN"),
    "aws_key": os.environ.get("AWS_ACCESS_KEY_ID"),
    "kc_secret": os.environ.get("TF_VAR_keycloak_client_secret"),
    "has_enc": bool(os.environ.get("TF_ENCRYPTION")),
}})
rec.write_text(json.dumps(prev))

cmd = args[0]
scenario = {scenario!r}
dns = json.loads({json.dumps(json.dumps(_rc("cloudflare_dns_record.foo", "cloudflare_dns_record", ["create"], after={"name": "foo"})))})
noise = json.loads({json.dumps(json.dumps(_noise_rc()))})
app = json.loads({json.dumps(json.dumps(_rc("cloudflare_zero_trust_access_application.ui", "cloudflare_zero_trust_access_application", ["update"])))})

if cmd == "init":
    Path(".terraform").mkdir(exist_ok=True)
elif cmd == "state" and args[1] == "pull":
    print(json.dumps({{
        "resources": [{{
            "type": "cloudflare_zero_trust_access_identity_provider",
            "name": "idp_keycloak",
            "instances": [{{"attributes": {{"config": {{"client_secret": "kc-sec"}}}}}}],
        }}]
    }}))
elif cmd == "plan":
    out = [a.split("=", 1)[1] for a in args if a.startswith("-out=")][0]
    Path(out).write_text("plan")
    if scenario == "noop":
        sys.exit(0)
    sys.exit(2)
elif cmd == "show":
    if "-json" in args:
        target_plan = args[-1].endswith("targeted.plan.bin")
        if scenario == "noop":
            rcs = [noise]
        elif scenario == "auto_with_noise":
            rcs = [dns] if target_plan else [dns, noise]
        else:
            rcs = [app, noise]
        print(json.dumps({{"resource_changes": rcs}}))
    else:
        print("OpenTofu plan text for " + scenario)
elif cmd == "apply":
    print("Apply complete!")
""",
        encoding="utf-8",
    )
    script.chmod(script.stat().st_mode | stat.S_IEXEC)
    return script


class EndToEndFlowTests(unittest.TestCase):
    def _run_scenario(
        self, scenario: str, expected_rc: int = 0
    ) -> tuple[FakeControlPlane, list[dict], subprocess.CompletedProcess[str]]:
        cp = FakeControlPlane(scenario=scenario)
        srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), cp.handler_cls())
        port = srv.server_port
        t = threading.Thread(target=srv.serve_forever, daemon=True)
        t.start()
        try:
            with tempfile.TemporaryDirectory() as td:
                tmp = Path(td)
                rec = tmp / "tofu-calls.json"
                tofu = _write_fake_tofu(tmp, rec, scenario)
                cfg = tmp / "config.tf.json"
                cfg.write_text(
                    json.dumps({"variable": {"keycloak_client_secret": {"type": "string"}}})
                )
                backend = tmp / "backend.tf.json"
                backend.write_text("{}")
                tpl = tmp / "enc.tpl"
                tpl.write_text("pass = __PASSPHRASE__")

                base = f"http://127.0.0.1:{port}"
                env = dict(os.environ)
                env["NIXBOT_ID_TOKEN_REQUEST_URL"] = f"{base}/api/v1/id-token"
                env["NIXBOT_ID_TOKEN_REQUEST_TOKEN"] = "task-tok"
                env["NIXBOT_API_URL"] = base
                env["NIXBOT_API_TOKEN"] = "task-tok"

                # Monkeypatch localhost DNS check via s3-host=127.0.0.1 & s3-ipv4=127.0.0.1
                proc = subprocess.run(
                    [
                        sys.executable,
                        str(Path(__file__).resolve().parent / "_tofu-apply.py"),
                        "--stack",
                        "cloudflare",
                        "--config",
                        str(cfg),
                        "--backend",
                        str(backend),
                        "--tofu",
                        str(tofu),
                        "--s3-host",
                        "127.0.0.1",
                        "--s3-ipv4",
                        "127.0.0.1",
                        "--encryption-template",
                        str(tpl),
                        "--safe-types",
                        "cloudflare_dns_record,cloudflare_zone_setting",
                        "--openbao-url",
                        base,
                        "--plan-role",
                        "tofu-apply-cloudflare-plan",
                        "--auto-role",
                        "tofu-apply-cloudflare-auto",
                        "--grants-url",
                        base,
                        "--poll-interval",
                        "0.01",
                        "--approval-timeout",
                        "5",
                    ],
                    env=env,
                    capture_output=True,
                    text=True,
                )
                self.assertEqual(proc.returncode, expected_rc, msg=proc.stderr)
                calls = json.loads(rec.read_text()) if rec.exists() else []
                return cp, calls, proc
        finally:
            srv.shutdown()
            srv.server_close()

    def test_auto_with_noise_isolates_and_uses_auto_token(self) -> None:
        cp, calls, _ = self._run_scenario("auto_with_noise")
        apply_call = [c for c in calls if c["args"][0] == "apply"][0]
        self.assertEqual(apply_call["cf_token"], "cf-auto-tok")
        self.assertEqual(apply_call["aws_key"], "rw-key")
        self.assertTrue(apply_call["args"][-1].endswith("targeted.plan.bin"))
        plan_calls = [c for c in calls if c["args"][0] == "plan"]
        self.assertEqual(plan_calls[0]["cf_token"], "cf-ro-tok")
        self.assertEqual(plan_calls[0]["kc_secret"], "kc-sec")
        self.assertIn("-target=cloudflare_dns_record.foo", plan_calls[1]["args"])
        self.assertEqual(cp.grants_requests, [])
        self.assertEqual(cp.revoked, ["plan-bao-tok", "auto-bao-tok"])
        self.assertEqual(cp.notifies[0]["status"], "succeeded")
        self.assertIn("auto-applied", cp.notifies[0]["title"])

    def test_approval_flow_uses_full_token_and_full_plan(self) -> None:
        cp, calls, _ = self._run_scenario("approval")
        self.assertEqual(len(cp.grants_requests), 1)
        self.assertEqual(cp.grants_requests[0]["kind"], "tofu-apply")
        self.assertEqual(cp.grants_requests[0]["target"], "cloudflare")
        apply_call = [c for c in calls if c["args"][0] == "apply"][0]
        self.assertEqual(apply_call["cf_token"], "cf-full-tok")
        self.assertEqual(apply_call["aws_key"], "rw-key")
        self.assertTrue(apply_call["args"][-1].endswith("full.plan.bin"))
        self.assertEqual(cp.revoked, ["plan-bao-tok", "approved-bao-tok"])
        self.assertEqual(len(cp.notifies), 2)
        self.assertEqual(cp.notifies[0]["status"], "info")
        self.assertEqual(cp.notifies[1]["status"], "succeeded")

    def test_denied_approval_never_applies(self) -> None:
        cp, calls, proc = self._run_scenario("denied", expected_rc=1)
        self.assertIn("denied", proc.stderr)
        self.assertFalse(any(c["args"][0] == "apply" for c in calls))
        self.assertEqual(cp.revoked, ["plan-bao-tok"])

    def test_noop_noise_skips_auto_and_approval(self) -> None:
        cp, calls, proc = self._run_scenario("noop")
        self.assertIn("no real changes", proc.stdout)
        self.assertFalse(any(c["args"][0] == "apply" for c in calls))
        self.assertEqual(cp.grants_requests, [])
        self.assertEqual(cp.revoked, ["plan-bao-tok"])

    def test_http_json_non_json_raises_plan_error(self) -> None:
        class _HtmlHandler(http.server.BaseHTTPRequestHandler):
            def log_message(self, fmt: str, *args: object) -> None:
                return

            def do_POST(self) -> None:  # noqa: N802
                self.send_response(200)
                self.end_headers()
                self.wfile.write(b"<html>Cloudflare Access</html>")

        srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _HtmlHandler)
        t = threading.Thread(target=srv.serve_forever, daemon=True)
        t.start()
        try:
            with self.assertRaises(cc.CIError) as ctx:
                cc.http_json("POST", f"http://127.0.0.1:{srv.server_port}/x", body={})
            self.assertIn("non-JSON", str(ctx.exception))
        finally:
            srv.shutdown()
            srv.server_close()


if __name__ == "__main__":
    unittest.main()
