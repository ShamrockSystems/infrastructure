Golden session fixtures for the transcript observer tests.

`2026-12-17T03-04-00-243Z_pi-1.6-golden.jsonl` mirrors the record shapes, roles,
content block types, usage fields and timestamps of a real pi 1.6.0 session
(session format v3), reduced to a short sequence. Every prompt, system prompt
section, thinking block, tool argument, tool result and file content is a
placeholder; the usage numbers and timestamps are synthetic. No real
transcript text or secret is committed.

`claude-2.1.329-golden/` mirrors the files of a real Claude Code 2.1.329 run:

- `-work-infrastructure-wt-INFRA-26/3f7c2d9e-8b4a-4e6f-9a1c-5d2b7e6f8a90.jsonl`
  is the session transcript for cwd `/work/infrastructure/wt/INFRA-26`
  (Claude Code's project directory name replaces every non-alphanumeric
  character with `-`). It has no header line; each assistant/user record
  carries `"version":"2.1.329"`, assistant messages are one line per content
  block (sharing `message.id` and `usage`, `apiBlockIndex` 0..n), and it
  includes the metadata records the CLI writes alongside them (`mode`,
  `permission-mode`, `session-owner`, `attachment`, `queue-operation`,
  `last-prompt`, `tools-used`, `atis-latch`, `cost-state`, plus an unknown
  future record so the tolerant parser is exercised).
- `-work-infrastructure-wt-INFRA-26/3f7c2d9e-8b4a-4e6f-9a1c-5d2b7e6f8a90/subagents/agent-*.meta.json`
  are two subagent metadata files in the `{agentType, description, model,
  toolUseId, spawnDepth, finished}` shape: one still running (`finished:false`)
  and one finished.
- `sessions/100.json` is the live process file (`<hc foreground pid>.json`):
  `{pid, sessionId, cwd, status: busy|idle|waiting, statusUpdatedAt, name,
  version, entrypoint, kind}`.

Every prompt, system/attachment text, thinking block, tool argument, tool
result, MCP content and subagent prompt is a placeholder; usage numbers,
timestamps and costs are synthetic. No real transcript text or secret is
committed.
