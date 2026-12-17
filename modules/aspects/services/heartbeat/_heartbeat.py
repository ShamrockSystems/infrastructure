"""The estate's dead-man's switch: Alertmanager's Watchdog heartbeat.

The hellebore cluster's Alertmanager posts its always-firing Watchdog here
about once a minute (POST /<token>, the Alertmanager webhook payload). When
no beat has arrived for --timeout seconds, this posts to Discord itself,
because the cluster can't report its own death. When beats resume it posts
that too. While beats stay missing it reminds every --repeat seconds.

It listens on loopback only; the host's cloudflared publishes it
(heartbeat.nix). The token in the path is the only credential, so it is
compared in constant time and never logged.

Stdlib only. Configuration (environment):
  HEARTBEAT_LISTEN          host:port (default 127.0.0.1:8095)
  HEARTBEAT_TOKEN_FILE      the path token
  HEARTBEAT_DISCORD_FILE    the Discord webhook URL
  HEARTBEAT_TIMEOUT         seconds without a beat before alerting (600)
  HEARTBEAT_REPEAT          seconds between reminders while down (43200)
  HEARTBEAT_CHECK           seconds between checks (30)
  HEARTBEAT_NAME            what is being watched, for messages
"""

import hmac
import json
import os
import sys
import threading
import time
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

MAX_BODY = 1 << 20


def read_secret(path):
    with open(path, encoding="utf-8") as f:
        return f.read().strip()


def log(msg):
    print(msg, file=sys.stderr, flush=True)


class State:
    def __init__(self, timeout, repeat):
        self.lock = threading.Lock()
        self.timeout = timeout
        self.repeat = repeat
        # Grace on start: a fresh process has heard nothing yet, so it
        # waits one timeout before deciding the cluster is gone.
        self.last_beat = time.monotonic()
        self.started = True
        self.down_since = None
        self.last_notice = None

    def beat(self):
        """Record a beat; return when the outage began if one was reported."""
        with self.lock:
            self.last_beat = time.monotonic()
            self.started = False
            was_down = self.down_since if self.last_notice is not None else None
            self.down_since = None
            self.last_notice = None
            return was_down

    def due(self, now):
        """The message to send now, if any."""
        with self.lock:
            silent = now - self.last_beat
            if silent < self.timeout:
                return None
            if self.last_notice is not None and now - self.last_notice < self.repeat:
                return None
            if self.down_since is None:
                self.down_since = self.last_beat
            return int(silent), self.started

    def sent(self, now):
        with self.lock:
            self.last_notice = now


def post_discord(url, content):
    body = json.dumps({"content": content}).encode()
    req = urllib.request.Request(
        url,
        data=body,
        method="POST",
        headers={
            "Content-Type": "application/json",
            # Discord refuses urllib's default User-Agent.
            "User-Agent": "shamrock-heartbeat/1",
        },
    )
    with urllib.request.urlopen(req, timeout=15) as resp:
        resp.read()


def make_handler(token, state, notify):
    expected = "/" + token

    class Handler(BaseHTTPRequestHandler):
        server_version = "heartbeat"
        sys_version = ""

        def log_message(self, fmt, *args):
            # The default log line has the path, which is the token.
            pass

        def reply(self, code, text=""):
            data = text.encode()
            self.send_response(code)
            self.send_header("Content-Type", "text/plain")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def do_GET(self):
            if self.path == "/healthz":
                self.reply(200, "ok\n")
            else:
                self.reply(404)

        def do_POST(self):
            if not hmac.compare_digest(self.path.encode(), expected.encode()):
                self.reply(404)
                return
            length = int(self.headers.get("Content-Length") or 0)
            if length > MAX_BODY:
                self.reply(413)
                return
            try:
                payload = json.loads(self.rfile.read(length) or b"{}")
            except ValueError:
                self.reply(400, "not json\n")
                return
            # Only a firing Watchdog counts; Alertmanager sends nothing
            # else here, but a resolved one or a stray alert must never
            # look like a beat.
            alerts = payload.get("alerts") or []
            if payload.get("status") != "firing" or not any(
                (a.get("labels") or {}).get("alertname") == "Watchdog"
                for a in alerts
                if isinstance(a, dict)
            ):
                self.reply(202, "ignored\n")
                return
            was_down = state.beat()
            if was_down is not None:
                minutes = int((time.monotonic() - was_down) // 60)
                notify(
                    f"**RESOLVED** Heartbeat from {NAME} is back after about "
                    f"{minutes} min without one."
                )
            self.reply(200, "ok\n")

    return Handler


def checker(state, notify, interval):
    while True:
        time.sleep(interval)
        now = time.monotonic()
        due = state.due(now)
        if due is None:
            continue
        silent, never = due
        if never:
            when = f"in the {silent // 60} min since this switch started"
        else:
            when = f"for {silent // 60} min"
        text = (
            f"**CRITICAL** No heartbeat from {NAME} {when} "
            "(dead-man's switch on helianthus). Alertmanager posts its "
            "Watchdog here every minute, so the cluster, its VMAlert or "
            "Alertmanager, or the path from it through Cloudflare is down, "
            "and cluster alerts are not being delivered. Check first: can you "
            "reach https://grafana.shamrock.systems and "
            "`kubectl -n monitoring get pods`? Then the Alertmanager logs "
            "for webhook errors, and greennet (the home's internet)."
        )
        if notify(text):
            state.sent(now)


NAME = os.environ.get("HEARTBEAT_NAME", "the hellebore cluster's Alertmanager")


def main():
    host, _, port = os.environ.get("HEARTBEAT_LISTEN", "127.0.0.1:8095").rpartition(":")
    token = read_secret(os.environ["HEARTBEAT_TOKEN_FILE"])
    discord_file = os.environ["HEARTBEAT_DISCORD_FILE"]
    if len(token) < 16:
        sys.exit("heartbeat: the token is shorter than 16 characters")
    state = State(
        timeout=float(os.environ.get("HEARTBEAT_TIMEOUT", "600")),
        repeat=float(os.environ.get("HEARTBEAT_REPEAT", "43200")),
    )

    def notify(content):
        try:
            post_discord(read_secret(discord_file), content)
            log("heartbeat: posted to Discord")
            return True
        except Exception as e:  # any failure: retried at the next check
            # Never log the URL; it is a credential.
            log(f"heartbeat: Discord post failed: {type(e).__name__}")
            return False

    threading.Thread(
        target=checker,
        args=(state, notify, float(os.environ.get("HEARTBEAT_CHECK", "30"))),
        daemon=True,
    ).start()
    server = ThreadingHTTPServer((host, int(port)), make_handler(token, state, notify))
    log(f"heartbeat: listening on {host}:{port}, timeout {state.timeout:g}s")
    server.serve_forever()


if __name__ == "__main__":
    main()
