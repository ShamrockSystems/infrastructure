"""Unit tests for modules/ci/_easysmart-ci.py (deploy-easysmart's driver)."""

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
_spec = importlib.util.spec_from_file_location("_easysmart_ci", _CI_DIR / "_easysmart-ci.py")
assert _spec is not None and _spec.loader is not None
ec = importlib.util.module_from_spec(_spec)
sys.modules["_easysmart_ci"] = ec
_spec.loader.exec_module(ec)

SHA = "0123456789abcdef0123456789abcdef01234567"
PASSWORD = "s3cret-switch-pw"


def _fake_jwt(claims: dict) -> str:
    def b64(d: dict) -> str:
        return base64.urlsafe_b64encode(json.dumps(d).encode()).decode().rstrip("=")

    return f"{b64({'alg': 'none'})}.{b64(claims)}.sig"


class FakeControlPlane:
    """nixbot (id-token, notify), grants and OpenBao on one loopback port."""

    def __init__(self, *, scenario: str = "approved") -> None:
        self.scenario = scenario
        self.poll_count = 0
        self.revoked: list[str] = []
        self.notifies: list[dict] = []
        self.grants_requests: list[dict] = []
        self.kv_reads: list[tuple[str, str]] = []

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
                    cp.kv_reads.append((key, tok))
                    if key != "switches/easysmart" or tok != "approved-bao-tok":
                        self._send(403, {"errors": ["permission denied"]})
                        return
                    self._send(200, {"data": {"data": {"admin-password": PASSWORD}}})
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
                            {"id": "req1", "status": "delivered", "credential": "approved-bao-tok"},
                        )
                    return
                self._send(404, {})

            def do_POST(self) -> None:  # noqa: N802
                body = self._read_json()
                if self.path == "/api/v1/id-token":
                    self._send(200, {"token": _fake_jwt({"aud": body["audience"], "sha": SHA})})
                    return
                if self.path == "/v1/auth/token/revoke-self":
                    cp.revoked.append(self.headers.get("X-Vault-Token", ""))
                    self._send(204, {})
                    return
                if self.path == "/v1/requests":
                    cp.grants_requests.append(body)
                    self._send(201, {"id": "req1", "url": "https://grants.example/r/req1"})
                    return
                if self.path == "/api/v1/notify":
                    cp.notifies.append(body)
                    self._send(200, {"notified": True})
                    return
                self._send(404, {})

        return Handler


class BuildRequestTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = Path(tempfile.mkdtemp())
        self.cur = self.tmp / "cur.json"
        self.cur.write_text('{\n  "pvids": [63, 60]\n}\n')

    def test_with_changed_base(self) -> None:
        prev = self.tmp / "prev.json"
        prev.write_text('{\n  "pvids": [63, 62]\n}\n')
        summary, details = ec.build_request(
            switch="tl-sg1024de", host="10.63.0.2", current=self.cur,
            previous=prev, previous_label="main build 7 (abc1234)",
        )
        self.assertIn("generated config changed (2 line(s)) since main build 7", summary)
        self.assertIn('-  "pvids": [63, 62]', details)
        self.assertIn('+  "pvids": [63, 60]', details)
        self.assertIn("--- target config (easysmart-config) ---", details)
        self.assertIn("--cut-uplink", details)

    def test_without_base(self) -> None:
        summary, details = ec.build_request(
            switch="tl-sg1024de", host="10.63.0.2", current=self.cur,
            previous=None, previous_label="x",
        )
        self.assertIn("no base to diff against", summary)
        self.assertIn("was not available", details)
        self.assertIn('"pvids": [63, 60]', details)

    def test_unchanged_base(self) -> None:
        summary, _ = ec.build_request(
            switch="tl-sg1024de", host="10.63.0.2", current=self.cur,
            previous=self.cur, previous_label="main build 7",
        )
        self.assertIn("unchanged since main build 7; re-converge", summary)


def _b(id_: int, number: int, tree: str, *, status: str = "succeeded", pr: int | None = None, sha: str = "") -> dict:
    return {"id": id_, "number": number, "tree_hash": tree, "status": status, "pr_number": pr, "commit_sha": sha}


class PickBaseTests(unittest.TestCase):
    def test_reused_build_is_not_its_own_base(self) -> None:
        # Run 2693: the merge's push ran on build 110, reused from the PR
        # head (same tree), so commit matching picked the build itself.
        items = [_b(1110, 110, "T2", sha="fa4302d"), _b(1108, 108, "T1"), _b(1105, 105, "T0")]
        self.assertEqual(ec.pick_base(items, 1110)["number"], 108)

    def test_skips_same_tree_failed_and_pr_builds(self) -> None:
        items = [
            _b(20, 12, "T3"),
            _b(19, 11, "T3"),
            _b(18, 10, "T2", status="failed"),
            _b(17, 9, "T2", pr=96),
            _b(16, 8, "T1"),
        ]
        self.assertEqual(ec.pick_base(items, 20)["number"], 8)

    def test_never_newer_and_unknown_current(self) -> None:
        items = [_b(30, 14, "T9"), _b(29, 13, "T8")]
        self.assertIsNone(ec.pick_base(items, 29))
        self.assertIsNone(ec.pick_base(items, 999))


class EndToEndTests(unittest.TestCase):
    def _serve(self, cp: FakeControlPlane) -> tuple[http.server.ThreadingHTTPServer, str]:
        srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), cp.handler_cls())
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        self.addCleanup(srv.server_close)
        self.addCleanup(srv.shutdown)
        return srv, f"http://127.0.0.1:{srv.server_port}"

    def _env(self, base: str) -> dict[str, str]:
        return {
            **os.environ,
            "PYTHONDONTWRITEBYTECODE": "1",
            "NIXBOT_ID_TOKEN_REQUEST_URL": f"{base}/api/v1/id-token",
            "NIXBOT_ID_TOKEN_REQUEST_TOKEN": "task-tok",
            "NIXBOT_API_URL": base,
            "NIXBOT_API_TOKEN": "task-tok",
        }

    def _request(self, scenario: str) -> tuple[FakeControlPlane, subprocess.CompletedProcess, Path]:
        cp = FakeControlPlane(scenario=scenario)
        _, base = self._serve(cp)
        tmp = Path(tempfile.mkdtemp())
        cfg = tmp / "cfg.json"
        cfg.write_text('{"pvids": [63]}\n')
        out = tmp / "pw"
        proc = subprocess.run(
            [
                sys.executable, str(_CI_DIR / "_easysmart-ci.py"), "request",
                "--config", str(cfg), "--switch-name", "tl-sg1024de",
                "--switch-host", "10.63.0.2", "--openbao-url", base,
                "--grants-url", base, "--password-out", str(out),
                "--poll-interval", "0.05", "--approval-timeout", "10",
            ],
            env=self._env(base), capture_output=True, text=True, timeout=60,
        )
        return cp, proc, out

    def test_base_prints_previous_config_path_and_label(self) -> None:
        tmp = Path(tempfile.mkdtemp())
        prev = tmp / "prev-easysmart-config.json"
        prev.write_text("{}\n")
        builds = {"items": [_b(1110, 110, "T2", sha="fa4302d"), _b(1108, 108, "T1", sha="dbdc918aa")], "has_next": False}
        detail = {"attributes": [{"attr": "checks.x86_64-linux.easysmart-config", "outputs": {"out": str(prev)}}]}

        class H(http.server.BaseHTTPRequestHandler):
            def log_message(self, *a: object) -> None:
                return

            def _send(self, body: dict) -> None:
                raw = json.dumps(body).encode()
                self.send_response(200)
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def do_GET(self) -> None:  # noqa: N802
                assert self.headers["Authorization"] == "Bearer api-tok"
                self._send(detail if self.path.endswith("/builds/108") else builds)

            def do_POST(self) -> None:  # noqa: N802
                self.rfile.read(int(self.headers.get("Content-Length", "0")))
                self._send({"token": _fake_jwt({"build_id": 1110, "sha": SHA})})

        srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), H)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        self.addCleanup(srv.server_close)
        self.addCleanup(srv.shutdown)
        base = f"http://127.0.0.1:{srv.server_port}"
        env = {**self._env(base), "NIXBOT_REPO_API_TOKEN": "api-tok"}
        proc = subprocess.run(
            [sys.executable, str(_CI_DIR / "_easysmart-ci.py"), "base", "--repo-api", f"{base}/api/repos/x"],
            env=env, capture_output=True, text=True, timeout=60,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(json.loads(proc.stdout), {"path": str(prev), "label": "main build 108 (dbdc918)"})
        # Without an API token: no base, still exit 0.
        env.pop("NIXBOT_REPO_API_TOKEN")
        proc = subprocess.run(
            [sys.executable, str(_CI_DIR / "_easysmart-ci.py"), "base", "--repo-api", f"{base}/api/repos/x"],
            env=env, capture_output=True, text=True, timeout=60,
        )
        self.assertEqual((proc.returncode, proc.stdout.strip()), (0, "{}"))

    def test_request_approved_writes_password_0600_and_revokes(self) -> None:
        cp, proc, out = self._request("approved")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(out.read_text(), PASSWORD)
        self.assertEqual(stat.S_IMODE(out.stat().st_mode), 0o600)
        self.assertNotIn(PASSWORD, proc.stdout + proc.stderr)
        self.assertEqual(cp.revoked, ["approved-bao-tok"])
        self.assertEqual(cp.kv_reads, [("switches/easysmart", "approved-bao-tok")])
        (req,) = cp.grants_requests
        self.assertEqual((req["kind"], req["target"], req["commit"]), ("switch-deploy", "easysmart", SHA))
        self.assertIn("awaiting approval", cp.notifies[0]["summary"])

    def test_request_denied_releases_nothing(self) -> None:
        cp, proc, out = self._request("denied")
        self.assertEqual(proc.returncode, 1)
        self.assertIn("was denied", proc.stderr)
        self.assertFalse(out.exists())
        self.assertEqual(cp.kv_reads, [])

    def _apply(self, engine_rc: int) -> tuple[FakeControlPlane, subprocess.CompletedProcess, Path, Path]:
        cp = FakeControlPlane()
        _, base = self._serve(cp)
        tmp = Path(tempfile.mkdtemp())
        seen = tmp / "seen"
        engine = tmp / "engine"
        engine.write_text(
            "#!/bin/sh\n"
            f'printf "%s|%s|%s" "$1" "$EASYSMART_URL" "$EASYSMART_PASSWORD" >{seen}\n'
            'echo "==> tl-sg1024de: live vs IPAM"\necho "    ~ port 5: PVID 1 -> 60"\n'
            f"exit {engine_rc}\n"
        )
        engine.chmod(0o755)
        pw = tmp / "pw"
        pw.write_text(PASSWORD)
        proc = subprocess.run(
            [
                sys.executable, str(_CI_DIR / "_easysmart-ci.py"), "apply",
                "--engine", str(engine), "--url", "http://127.0.0.1:4242",
                "--password-file", str(pw), "--switch-name", "tl-sg1024de",
            ],
            env=self._env(base), capture_output=True, text=True, timeout=60,
        )
        return cp, proc, seen, pw

    def test_apply_success(self) -> None:
        cp, proc, seen, pw = self._apply(0)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(seen.read_text(), f"apply|http://127.0.0.1:4242|{PASSWORD}")
        self.assertFalse(pw.exists())
        self.assertIn("PVID 1 -> 60", proc.stdout)
        self.assertNotIn(PASSWORD, proc.stdout + proc.stderr)
        (n,) = cp.notifies
        self.assertEqual(n["status"], "succeeded")
        self.assertIn("PVID 1 -> 60", n["details"])

    def test_apply_failure_propagates_and_notifies(self) -> None:
        cp, proc, _, pw = self._apply(1)
        self.assertEqual(proc.returncode, 1)
        self.assertFalse(pw.exists())
        (n,) = cp.notifies
        self.assertEqual(n["status"], "failed")


if __name__ == "__main__":
    unittest.main()
