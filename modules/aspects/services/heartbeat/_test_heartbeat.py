"""End-to-end test of the heartbeat receiver (_heartbeat.py), run by the
`heartbeat` flake check: a fake Discord on loopback, the real program with
second-scale timeouts, and the beats Alertmanager would send.

    python3 _test_heartbeat.py <path to the heartbeat executable>
"""

import json
import os
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, HTTPServer

TOKEN = "0123456789abcdef0123456789abcdef"
FIRING = {"status": "firing", "alerts": [{"labels": {"alertname": "Watchdog"}}]}

posts = []


class FakeDiscord(BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers["Content-Length"]))
        posts.append(json.loads(body)["content"])
        self.send_response(204)
        self.end_headers()

    def log_message(self, *args):
        pass


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def post(port, path, payload):
    req = urllib.request.Request(
        f"http://127.0.0.1:{port}{path}",
        data=json.dumps(payload).encode(),
        method="POST",
        headers={"Content-Type": "application/json"},
    )
    try:
        with urllib.request.urlopen(req, timeout=5) as r:
            return r.status
    except urllib.error.HTTPError as e:
        return e.code


def wait_for(pred, seconds, what):
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        if pred():
            return
        time.sleep(0.05)
    raise AssertionError(f"timed out waiting for {what}; Discord got {posts}")


def main(program):
    discord = HTTPServer(("127.0.0.1", 0), FakeDiscord)
    threading.Thread(target=discord.serve_forever, daemon=True).start()
    tmp = tempfile.mkdtemp()
    with open(os.path.join(tmp, "token"), "w") as f:
        f.write(TOKEN + "\n")
    with open(os.path.join(tmp, "discord"), "w") as f:
        f.write(f"http://127.0.0.1:{discord.server_port}/api/webhooks/x\n")
    port = free_port()
    env = dict(
        os.environ,
        HEARTBEAT_LISTEN=f"127.0.0.1:{port}",
        HEARTBEAT_TOKEN_FILE=os.path.join(tmp, "token"),
        HEARTBEAT_DISCORD_FILE=os.path.join(tmp, "discord"),
        HEARTBEAT_TIMEOUT="2",
        HEARTBEAT_REPEAT="3600",
        HEARTBEAT_CHECK="0.1",
    )
    proc = subprocess.Popen([program], env=env)
    try:
        def healthy():
            try:
                with urllib.request.urlopen(f"http://127.0.0.1:{port}/healthz", timeout=1) as r:
                    return r.status == 200
            except OSError:
                return False

        wait_for(healthy, 10, "the receiver to listen")

        # Only the token path counts, and only a firing Watchdog.
        assert post(port, "/wrong", FIRING) == 404
        assert post(port, "/" + TOKEN + "x", FIRING) == 404
        assert post(port, "/" + TOKEN, {"status": "resolved"}) == 202
        assert post(port, "/" + TOKEN, {"status": "firing", "alerts": [{"labels": {"alertname": "Other"}}]}) == 202
        assert post(port, "/" + TOKEN, FIRING) == 200

        # Beats inside the timeout: nothing goes to Discord.
        for _ in range(3):
            time.sleep(0.8)
            assert post(port, "/" + TOKEN, FIRING) == 200
        assert posts == [], posts

        # Silence past the timeout: one alert, and no repeat within REPEAT.
        wait_for(lambda: len(posts) == 1, 5, "the missing-heartbeat alert")
        assert posts[0].startswith("**CRITICAL** No heartbeat"), posts
        assert TOKEN not in posts[0]
        time.sleep(1)
        assert len(posts) == 1, posts

        # The next beat resolves it.
        assert post(port, "/" + TOKEN, FIRING) == 200
        wait_for(lambda: len(posts) == 2, 5, "the resolved message")
        assert posts[1].startswith("**RESOLVED**"), posts
    finally:
        proc.terminate()
        proc.wait(timeout=5)
        discord.shutdown()
    print("heartbeat: all tests passed")


if __name__ == "__main__":
    main(sys.argv[1])
