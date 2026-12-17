# NanoKVM MCP servers

The four `nanokvm-*` MCP servers expose the NanoKVM consoles of `dandelion0`
and `hellebore0`–`hellebore2` through greennet's MCP reverse proxy
(`@mcpProxyUrl@` over `@wgInterface@`, server name `nanokvm-<target>`).
`greennet` injects the upstream Bearer API key from `sops` and logs every
tool call to `journald`. Health and target discovery:
`curl -s @mcpProxyUrl@/healthz`.

@nanokvmRows@

- `dandelion0` is a NanoKVM Full; `hellebore0`–`hellebore2` are NanoKVM PCIe.
- All four expose the same tools: `cube_screenshot`, `cube_click_mouse`,
  `cube_move_mouse`, `cube_press_keys`, `cube_scroll_mouse`, `cube_type_text`.

They are off by default in herdr's coding agents (INFRA-47, 2026-12-17): pi
keeps the four entries in `~/.pi/agent/mcp.json` with `enabled = false`, and
Claude Code, agy and opencode have no entry. The proxy on greennet is
unchanged, and `shamrock-projects` stays on.

## Turning a server back on

Replace `hellebore0` with `dandelion0`, `hellebore1` or `hellebore2` for the
other targets. All of these are undone by the next boot's home seed
(`herdr-seed-config`), which removes the entries from Claude Code, agy and
opencode and resets pi's to `enabled = false`; a running Claude Code session
can also rewrite `~/.claude.json` and add the old servers back, so restart
Claude sessions after seeding.

- pi, for the current session: `/mcp` in a pi session, enable
  `nanokvm-hellebore0`. To add it persistently instead:
  `pi mcp add nanokvm-hellebore0 --url @mcpProxyUrl@/hellebore0/mcp --exposure deferred --description "NanoKVM console (screenshot, keyboard, mouse) of hellebore0"`
- Claude Code (user scope, `~/.claude.json`):
  `claude mcp add --scope user --transport http nanokvm-hellebore0 @mcpProxyUrl@/hellebore0/mcp`
- agy (`~/.gemini/config/mcp_config.json`):
  `agy mcp add --type http nanokvm-hellebore0 @mcpProxyUrl@/hellebore0/mcp`
- opencode (global, `~/.config/opencode/opencode.json`):
  `opencode mcp add --global --url @mcpProxyUrl@/hellebore0/mcp nanokvm-hellebore0`
