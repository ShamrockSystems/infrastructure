-- Board channels and bare ticket threads (INFRA-22-B): the per-owner Discord
-- channel binding model becomes one board channel per project and one bare
-- public thread per ticket inside it. Messages are already stored by owner
-- (channel_messages.owner_type/owner_id), so no message history changes.
--
-- Existing project bindings stay active and become the board channels (kind
-- default 'channel'). Existing per-ticket and per-epic channels stop routing
-- at once: they become state 'legacy' and unmanaged, and the operator deletes
-- those Discord channels by hand (the bot never moves or deletes them).
-- New rows are limited by the store to (project, channel) and (ticket, thread).
-- agent_runs.binding_id is dropped: runs are looked up by ticket_id or
-- project_id instead. projects.auto_create_channel is dropped: every active
-- project has a board channel.

ALTER TABLE channel_bindings
  ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'channel'
    CHECK (kind IN ('channel', 'thread')),
  ADD COLUMN IF NOT EXISTS parent_channel_id TEXT NOT NULL DEFAULT '';

ALTER TABLE channel_bindings DROP CONSTRAINT IF EXISTS channel_bindings_state_check;
ALTER TABLE channel_bindings ADD CONSTRAINT channel_bindings_state_check
  CHECK (state IN ('active', 'archived', 'detached', 'deleted', 'legacy'));

UPDATE channel_bindings
SET state = 'legacy', managed = false
WHERE owner_type IN ('epic', 'ticket') AND state = 'active';

ALTER TABLE projects DROP COLUMN IF EXISTS auto_create_channel;
ALTER TABLE agent_runs DROP COLUMN IF EXISTS binding_id;

-- discord:create_channel is gone from the seeded roles; SeedDefaults upserts
-- role rows at startup, and this also clears it from rows seeded earlier.
UPDATE virtual_roles
SET capabilities = capabilities - 'discord:create_channel'
WHERE capabilities @> '["discord:create_channel"]'::jsonb;
