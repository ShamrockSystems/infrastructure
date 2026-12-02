# NanoKVM MCP reverse proxy on greennet (`nanokvm-mcp-proxy`).
#
# Why a proxy on greennet rather than direct L3 forwarding to shamrock-mgmt:
#   - Credential isolation: NanoKVM MCP API keys stay in
#     secrets/hosts/greennet.yaml (delivered via systemd LoadCredential) and
#     never enter the `herdr` MicroVM.
#   - Zero L3 reachability to VLAN 60: `herdr` talks only to greennet's
#     wg-herdr address (`172.27.67.1:8090`), so BMCs, PDUs, and other
#     shamrock-mgmt kit remain completely unreachable from the agent VM.
#   - Per-target tool policy & audit trail: parses MCP Streamable HTTP
#     JSON-RPC 2.0 requests/responses, enforces `allowedTools`/`deniedTools`
#     per NanoKVM (filtering both `tools/list` and `tools/call`), and logs
#     every call to greennet's journald with oversized base64 blobs redacted.
#
# Routes:
#   GET  /healthz           -> 200 JSON listing configured targets
#   POST /<target>/mcp      -> upstream NanoKVM `/api/mcp` (JSON or SSE)
#   GET  /<target>/mcp      -> upstream SSE notification stream
#   DELETE /<target>/mcp    -> upstream MCP session teardown
{ ... }:
let
  ipam = import ../../../ipam;
  wg = ipam.agentOverlay;
  mgmt = ipam.networks.shamrock-mgmt;
  nanokvmDandelion0 = ipam.reservationByName mgmt "nanokvm-dandelion0";
  nanokvmHellebore0 = ipam.reservationByName mgmt "nanokvm-hellebore0";
  nanokvmHellebore1 = ipam.reservationByName mgmt "nanokvm-hellebore1";
  nanokvmHellebore2 = ipam.reservationByName mgmt "nanokvm-hellebore2";
in
{
  den.aspects.nanokvm-mcp-proxy = {
    dns.records."nanokvm-dandelion0.lan.shamrock.systems".a = [
      nanokvmDandelion0.ipAddress
    ];
    dns.records."nanokvm-hellebore0.lan.shamrock.systems".a = [
      nanokvmHellebore0.ipAddress
    ];
    dns.records."nanokvm-hellebore1.lan.shamrock.systems".a = [
      nanokvmHellebore1.ipAddress
    ];
    dns.records."nanokvm-hellebore2.lan.shamrock.systems".a = [
      nanokvmHellebore2.ipAddress
    ];

    nixos =
      {
        config,
        pkgs,
        ...
      }:
      let
        # Declarative per-target routing and tool policy (no secrets here).
        # `allowedTools = null` permits every tool not in `deniedTools`.
        # Read-only targets can restrict `allowedTools` or add destructive
        # tools to `deniedTools` per host.
        proxyConfig = pkgs.writeText "nanokvm-mcp-proxy.json" (
          builtins.toJSON {
            listenHost = wg.greennet;
            listenPort = wg.mcpProxyPort;
            targets = {
              dandelion0 = {
                upstream = "http://${nanokvmDandelion0.ipAddress}/api/mcp";
                credential = "dandelion0";
                tlsVerify = true;
                # Operator explicitly accepted full interactive (HID + power)
                # access on dandelion0's NanoKVM.
                allowedTools = null;
                deniedTools = [ ];
              };
              hellebore0 = {
                # HTTPS: this unit 307-redirects plain HTTP, and the proxy
                # (http.client) does not follow redirects. Its cert is the
                # firmware's self-signed CN=localhost, which cannot verify
                # against an IP; the hop is greennet -> mgmt60, on a VLAN
                # only greennet routes.
                upstream = "https://${nanokvmHellebore0.ipAddress}/api/mcp";
                credential = "hellebore0";
                tlsVerify = false;
                # Same full access as dandelion0, matching its wiring.
                allowedTools = null;
                deniedTools = [ ];
              };
              hellebore1 = {
                # Same hardware and firmware behaviour as hellebore0's.
                upstream = "https://${nanokvmHellebore1.ipAddress}/api/mcp";
                credential = "hellebore1";
                tlsVerify = false;
                allowedTools = null;
                deniedTools = [ ];
              };
              hellebore2 = {
                # Same hardware and firmware behaviour as hellebore0's.
                upstream = "https://${nanokvmHellebore2.ipAddress}/api/mcp";
                credential = "hellebore2";
                tlsVerify = false;
                allowedTools = null;
                deniedTools = [ ];
              };
            };
          }
        );

        proxyScript = pkgs.writeText "nanokvm-mcp-proxy.py" ''
          #!/usr/bin/env python3
          """Streamable HTTP JSON-RPC 2.0 MCP reverse proxy for NanoKVMs."""

          import http.client
          import http.server
          import json
          import os
          import ssl
          import sys
          import urllib.parse
          from typing import Any

          CONFIG_PATH = sys.argv[1]
          with open(CONFIG_PATH, "r", encoding="utf-8") as f:
              CONFIG = json.load(f)

          TARGETS: dict[str, dict[str, Any]] = CONFIG["targets"]
          CREDS_DIR = os.environ.get("CREDENTIALS_DIRECTORY", "")

          FORWARD_REQ_HEADERS = (
              "Content-Type",
              "Accept",
              "Mcp-Session-Id",
              "MCP-Protocol-Version",
              "Last-Event-ID",
          )
          FORWARD_RESP_HEADERS = (
              "Content-Type",
              "Mcp-Session-Id",
              "MCP-Protocol-Version",
              "Cache-Control",
          )


          def log(event: dict[str, Any]) -> None:
              print(json.dumps(event, separators=(",", ":"), sort_keys=True), flush=True)


          def sanitize_for_log(obj: Any, max_str: int = 200) -> Any:
              if isinstance(obj, str):
                  if len(obj) > max_str:
                      return f"<redacted len={len(obj)}>"
                  return obj
              if isinstance(obj, list):
                  return [sanitize_for_log(x, max_str) for x in obj[:32]]
              if isinstance(obj, dict):
                  return {k: sanitize_for_log(v, max_str) for k, v in obj.items()}
              return obj


          def read_api_key(target_cfg: dict[str, Any]) -> str:
              cred_path = os.path.join(CREDS_DIR, target_cfg["credential"])
              with open(cred_path, "r", encoding="utf-8") as f:
                  return f.read().strip()


          def is_tool_allowed(tool_name: str, target_cfg: dict[str, Any]) -> bool:
              allowed = target_cfg.get("allowedTools")
              denied = target_cfg.get("deniedTools") or []
              if tool_name in denied:
                  return False
              if allowed is not None and tool_name not in allowed:
                  return False
              return True


          def needs_tool_filter(target_cfg: dict[str, Any]) -> bool:
              return target_cfg.get("allowedTools") is not None or bool(
                  target_cfg.get("deniedTools")
              )


          def filter_tools_list_payload(
              payload: Any, list_ids: set[Any], target_cfg: dict[str, Any]
          ) -> Any:
              if isinstance(payload, list):
                  return [
                      filter_tools_list_payload(item, list_ids, target_cfg)
                      for item in payload
                  ]
              if (
                  isinstance(payload, dict)
                  and payload.get("id") in list_ids
                  and isinstance(payload.get("result"), dict)
                  and isinstance(payload["result"].get("tools"), list)
              ):
                  tools = payload["result"]["tools"]
                  filtered = [
                      t
                      for t in tools
                      if isinstance(t, dict)
                      and is_tool_allowed(str(t.get("name", "")), target_cfg)
                  ]
                  out = dict(payload)
                  out["result"] = dict(payload["result"])
                  out["result"]["tools"] = filtered
                  return out
              return payload


          def open_upstream(target_cfg: dict[str, Any]) -> tuple[http.client.HTTPConnection, str]:
              parsed = urllib.parse.urlsplit(target_cfg["upstream"])
              path = parsed.path or "/"
              if parsed.query:
                  path = f"{path}?{parsed.query}"
              if parsed.scheme == "https":
                  ctx = (
                      ssl.create_default_context()
                      if target_cfg.get("tlsVerify", True)
                      else ssl._create_unverified_context()
                  )
                  conn = http.client.HTTPSConnection(
                      parsed.hostname, parsed.port or 443, timeout=60, context=ctx
                  )
              else:
                  conn = http.client.HTTPConnection(
                      parsed.hostname, parsed.port or 80, timeout=60
                  )
              return conn, path


          class ProxyHandler(http.server.BaseHTTPRequestHandler):
              protocol_version = "HTTP/1.1"

              def log_message(self, fmt: str, *args: Any) -> None:
                  # Structured JSON logging is emitted explicitly via log().
                  pass

              def _send_json(self, status: int, body: Any) -> None:
                  raw = json.dumps(body).encode("utf-8")
                  self.send_response(status)
                  self.send_header("Content-Type", "application/json")
                  self.send_header("Content-Length", str(len(raw)))
                  self.send_header("Connection", "close")
                  self.end_headers()
                  self.wfile.write(raw)

              def _resolve_target(self) -> tuple[str, dict[str, Any]] | None:
                  parsed = urllib.parse.urlsplit(self.path)
                  parts = [p for p in parsed.path.split("/") if p]
                  if len(parts) == 2 and parts[1] == "mcp" and parts[0] in TARGETS:
                      return parts[0], TARGETS[parts[0]]
                  return None

              def _build_upstream_headers(
                  self, target_cfg: dict[str, Any], body_len: int | None
              ) -> dict[str, str]:
                  headers = {
                      "Authorization": f"Bearer {read_api_key(target_cfg)}",
                  }
                  for h in FORWARD_REQ_HEADERS:
                      v = self.headers.get(h)
                      if v is not None:
                          headers[h] = v
                  if body_len is not None:
                      headers["Content-Length"] = str(body_len)
                  return headers

              def do_GET(self) -> None:
                  if urllib.parse.urlsplit(self.path).path == "/healthz":
                      self._send_json(200, {"status": "ok", "targets": sorted(TARGETS)})
                      return

                  resolved = self._resolve_target()
                  if not resolved:
                      self._send_json(404, {"error": "unknown MCP target"})
                      return
                  target_name, target_cfg = resolved
                  log({"event": "mcp_get", "target": target_name, "client": self.client_address[0]})
                  self._proxy_passthrough("GET", target_name, target_cfg, None)

              def do_DELETE(self) -> None:
                  resolved = self._resolve_target()
                  if not resolved:
                      self._send_json(404, {"error": "unknown MCP target"})
                      return
                  target_name, target_cfg = resolved
                  log({"event": "mcp_delete", "target": target_name, "client": self.client_address[0]})
                  self._proxy_passthrough("DELETE", target_name, target_cfg, None)

              def do_POST(self) -> None:
                  resolved = self._resolve_target()
                  if not resolved:
                      self._send_json(404, {"error": "unknown MCP target"})
                      return
                  target_name, target_cfg = resolved

                  content_len = int(self.headers.get("Content-Length", "0"))
                  raw_body = self.rfile.read(content_len) if content_len > 0 else b""

                  try:
                      rpc = json.loads(raw_body.decode("utf-8"))
                  except Exception as exc:
                      log({"event": "mcp_bad_json", "target": target_name, "error": str(exc)})
                      self._send_json(
                          400,
                          {
                              "jsonrpc": "2.0",
                              "id": None,
                              "error": {"code": -32700, "message": "Parse error"},
                          },
                      )
                      return

                  messages = rpc if isinstance(rpc, list) else [rpc]
                  tools_list_ids: set[Any] = set()
                  for msg in messages:
                      if not isinstance(msg, dict):
                          continue
                      method = msg.get("method")
                      msg_id = msg.get("id")
                      params = msg.get("params") if isinstance(msg.get("params"), dict) else {}

                      if method == "tools/list" and msg_id is not None:
                          tools_list_ids.add(msg_id)
                          log({"event": "mcp_rpc", "target": target_name, "method": method, "id": msg_id})
                      elif method == "tools/call":
                          tool_name = str(params.get("name", ""))
                          args = sanitize_for_log(params.get("arguments"))
                          if not is_tool_allowed(tool_name, target_cfg):
                              log(
                                  {
                                      "event": "mcp_denied",
                                      "target": target_name,
                                      "tool": tool_name,
                                      "arguments": args,
                                      "id": msg_id,
                                  }
                              )
                              self._send_json(
                                  200,
                                  {
                                      "jsonrpc": "2.0",
                                      "id": msg_id,
                                      "error": {
                                          "code": -32003,
                                          "message": f"Tool '{tool_name}' is denied by proxy policy for target '{target_name}'",
                                      },
                                  },
                              )
                              return
                          log(
                              {
                                  "event": "mcp_tool_call",
                                  "target": target_name,
                                  "tool": tool_name,
                                  "arguments": args,
                                  "id": msg_id,
                              }
                          )
                      else:
                          log({"event": "mcp_rpc", "target": target_name, "method": method, "id": msg_id})

                  self._proxy_passthrough(
                      "POST", target_name, target_cfg, raw_body, tools_list_ids
                  )

              def _proxy_passthrough(
                  self,
                  method: str,
                  target_name: str,
                  target_cfg: dict[str, Any],
                  raw_body: bytes | None,
                  tools_list_ids: set[Any] | None = None,
              ) -> None:
                  conn = None
                  try:
                      conn, path = open_upstream(target_cfg)
                      headers = self._build_upstream_headers(
                          target_cfg, len(raw_body) if raw_body is not None else None
                      )
                      conn.request(method, path, body=raw_body, headers=headers)
                      resp = conn.getresponse()
                      ctype = resp.getheader("Content-Type", "")
                      should_filter = bool(tools_list_ids) and needs_tool_filter(target_cfg)

                      if ctype.lower().startswith("text/event-stream"):
                          self.send_response(resp.status)
                          for h in FORWARD_RESP_HEADERS:
                              v = resp.getheader(h)
                              if v is not None:
                                  self.send_header(h, v)
                          self.send_header("Connection", "close")
                          self.end_headers()
                          while True:
                              line = resp.readline()
                              if not line:
                                  break
                              if should_filter and line.startswith(b"data:"):
                                  payload_bytes = line[5:].strip()
                                  try:
                                      parsed = json.loads(payload_bytes.decode("utf-8"))
                                      filtered = filter_tools_list_payload(
                                          parsed, tools_list_ids or set(), target_cfg
                                      )
                                      line = (
                                          b"data: "
                                          + json.dumps(filtered, separators=(",", ":")).encode("utf-8")
                                          + b"\n"
                                      )
                                  except Exception:
                                      pass
                              self.wfile.write(line)
                              self.wfile.flush()
                          log(
                              {
                                  "event": "mcp_resp_sse",
                                  "target": target_name,
                                  "status": resp.status,
                              }
                          )
                          return

                      resp_body = resp.read()
                      if should_filter and "application/json" in ctype.lower():
                          try:
                              parsed = json.loads(resp_body.decode("utf-8"))
                              filtered = filter_tools_list_payload(
                                  parsed, tools_list_ids or set(), target_cfg
                              )
                              resp_body = json.dumps(filtered, separators=(",", ":")).encode(
                                  "utf-8"
                              )
                          except Exception as exc:
                              log(
                                  {
                                      "event": "mcp_filter_warn",
                                      "target": target_name,
                                      "error": str(exc),
                                  }
                              )

                      self.send_response(resp.status)
                      for h in FORWARD_RESP_HEADERS:
                          v = resp.getheader(h)
                          if v is not None:
                              self.send_header(h, v)
                      self.send_header("Content-Length", str(len(resp_body)))
                      self.send_header("Connection", "close")
                      self.end_headers()
                      if resp_body:
                          self.wfile.write(resp_body)
                      log(
                          {
                              "event": "mcp_resp",
                              "target": target_name,
                              "status": resp.status,
                              "bytes": len(resp_body),
                          }
                      )
                  except Exception as exc:
                      log(
                          {
                              "event": "mcp_upstream_error",
                              "target": target_name,
                              "error": str(exc),
                          }
                      )
                      self._send_json(502, {"error": f"upstream error: {exc}"})
                  finally:
                      if conn is not None:
                          try:
                              conn.close()
                          except Exception:
                              pass


          def main() -> None:
              server = http.server.ThreadingHTTPServer(
                  (CONFIG["listenHost"], int(CONFIG["listenPort"])), ProxyHandler
              )
              log(
                  {
                      "event": "startup",
                      "listen": f"{CONFIG['listenHost']}:{CONFIG['listenPort']}",
                      "targets": sorted(TARGETS),
                  }
              )
              server.serve_forever()


          if __name__ == "__main__":
              main()
        '';
      in
      {
        sops.secrets."nanokvm/dandelion0/mcp-api-key" = {
          sopsFile = ../../../secrets/hosts/greennet.yaml;
          mode = "0400";
          restartUnits = [ "nanokvm-mcp-proxy.service" ];
        };
        sops.secrets."nanokvm/hellebore0/mcp-api-key" = {
          sopsFile = ../../../secrets/hosts/greennet.yaml;
          mode = "0400";
          restartUnits = [ "nanokvm-mcp-proxy.service" ];
        };
        sops.secrets."nanokvm/hellebore1/mcp-api-key" = {
          sopsFile = ../../../secrets/hosts/greennet.yaml;
          mode = "0400";
          restartUnits = [ "nanokvm-mcp-proxy.service" ];
        };
        sops.secrets."nanokvm/hellebore2/mcp-api-key" = {
          sopsFile = ../../../secrets/hosts/greennet.yaml;
          mode = "0400";
          restartUnits = [ "nanokvm-mcp-proxy.service" ];
        };

        # Binding 172.27.67.1 before wg-herdr is up relies on
        # net.ipv4.ip_nonlocal_bind = 1, which router/ztp.nix already sets on
        # greennet. Not repeated here: a second definition fails evaluation.

        systemd.services.nanokvm-mcp-proxy = {
          description = "NanoKVM MCP reverse proxy for coding agents";
          wantedBy = [ "multi-user.target" ];
          after = [ "systemd-networkd.service" ];
          wants = [ "systemd-networkd.service" ];
          serviceConfig = {
            DynamicUser = true;
            LoadCredential = [
              "dandelion0:${config.sops.secrets."nanokvm/dandelion0/mcp-api-key".path}"
              "hellebore0:${config.sops.secrets."nanokvm/hellebore0/mcp-api-key".path}"
              "hellebore1:${config.sops.secrets."nanokvm/hellebore1/mcp-api-key".path}"
              "hellebore2:${config.sops.secrets."nanokvm/hellebore2/mcp-api-key".path}"
            ];
            ExecStart = "${pkgs.python3}/bin/python3 ${proxyScript} ${proxyConfig}";
            Restart = "always";
            RestartSec = "5s";

            NoNewPrivileges = true;
            PrivateTmp = true;
            PrivateDevices = true;
            ProtectSystem = "strict";
            ProtectHome = true;
            RestrictAddressFamilies = [ "AF_INET" ];
            RestrictNamespaces = true;
            LockPersonality = true;
            SystemCallArchitectures = "native";
          };
        };
      };
  };
}
