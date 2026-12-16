CREATE EXTENSION IF NOT EXISTS pgcrypto;

CREATE TABLE IF NOT EXISTS app_secrets (
  name TEXT PRIMARY KEY,
  value BYTEA NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS principals (
  id TEXT PRIMARY KEY DEFAULT encode(gen_random_bytes(12), 'hex'),
  kind TEXT NOT NULL CHECK (kind IN ('human', 'workload')),
  issuer TEXT NOT NULL,
  subject TEXT NOT NULL,
  azp TEXT NOT NULL DEFAULT '',
  discord_actor_id TEXT NOT NULL DEFAULT '',
  display_name TEXT NOT NULL,
  trust_tier TEXT NOT NULL CHECK (trust_tier IN ('operator', 'internal', 'foreign')),
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (issuer, subject)
);

CREATE TABLE IF NOT EXISTS virtual_roles (
  name TEXT PRIMARY KEY,
  description TEXT NOT NULL DEFAULT '',
  capabilities JSONB NOT NULL DEFAULT '[]'::jsonb,
  allowed_create_statuses JSONB NOT NULL DEFAULT '[]'::jsonb,
  allowed_transitions JSONB NOT NULL DEFAULT '[]'::jsonb,
  require_swarm_eligible BOOLEAN NOT NULL DEFAULT false,
  require_pr_for_review BOOLEAN NOT NULL DEFAULT false,
  max_ttl_seconds INT NOT NULL DEFAULT 7200,
  ping_cooldown_seconds INT NOT NULL DEFAULT 300
);

CREATE TABLE IF NOT EXISTS projects (
  id TEXT PRIMARY KEY DEFAULT encode(gen_random_bytes(12), 'hex'),
  slug TEXT NOT NULL UNIQUE,
  key_prefix TEXT NOT NULL UNIQUE,
  name TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  auto_create_channel BOOLEAN NOT NULL DEFAULT true,
  next_ticket_number INT NOT NULL DEFAULT 1,
  created_by TEXT REFERENCES principals(id),
  archived_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS principal_role_bindings (
  id TEXT PRIMARY KEY DEFAULT encode(gen_random_bytes(12), 'hex'),
  principal_id TEXT NOT NULL REFERENCES principals(id) ON DELETE CASCADE,
  role_name TEXT NOT NULL REFERENCES virtual_roles(name) ON DELETE CASCADE,
  project_id TEXT REFERENCES projects(id) ON DELETE CASCADE,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_principal_role_bindings_unique
  ON principal_role_bindings (principal_id, role_name, COALESCE(project_id, ''));

CREATE TABLE IF NOT EXISTS sts_sessions (
  id TEXT PRIMARY KEY DEFAULT encode(gen_random_bytes(12), 'hex'),
  principal_id TEXT NOT NULL REFERENCES principals(id) ON DELETE CASCADE,
  assumed_role TEXT NOT NULL REFERENCES virtual_roles(name),
  project_scope JSONB NOT NULL DEFAULT '[]'::jsonb,
  session_ref TEXT NOT NULL DEFAULT '',
  expires_at TIMESTAMPTZ NOT NULL,
  revoked_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS epics (
  id TEXT PRIMARY KEY DEFAULT encode(gen_random_bytes(12), 'hex'),
  project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  slug TEXT NOT NULL,
  title TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'closed')),
  created_by TEXT REFERENCES principals(id),
  closed_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (project_id, slug)
);

CREATE TABLE IF NOT EXISTS tickets (
  id TEXT PRIMARY KEY DEFAULT encode(gen_random_bytes(12), 'hex'),
  project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  epic_id TEXT REFERENCES epics(id) ON DELETE SET NULL,
  number INT NOT NULL,
  key TEXT NOT NULL UNIQUE,
  title TEXT NOT NULL,
  body_md TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'triage' CHECK (status IN ('triage', 'backlog', 'ready', 'in_progress', 'in_review', 'blocked', 'done', 'wontfix')),
  priority TEXT NOT NULL DEFAULT 'medium' CHECK (priority IN ('low', 'medium', 'high', 'urgent')),
  labels JSONB NOT NULL DEFAULT '[]'::jsonb,
  assignee_principal_id TEXT REFERENCES principals(id) ON DELETE SET NULL,
  assignee_role TEXT NOT NULL DEFAULT '',
  pr_url TEXT NOT NULL DEFAULT '',
  commit_sha TEXT NOT NULL DEFAULT '',
  source_trust TEXT NOT NULL DEFAULT 'internal' CHECK (source_trust IN ('operator', 'internal', 'foreign')),
  created_by TEXT REFERENCES principals(id),
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  closed_at TIMESTAMPTZ,
  UNIQUE (project_id, number)
);

CREATE INDEX IF NOT EXISTS idx_tickets_project_status ON tickets (project_id, status);

CREATE TABLE IF NOT EXISTS ticket_leases (
  ticket_id TEXT PRIMARY KEY REFERENCES tickets(id) ON DELETE CASCADE,
  sts_session_id TEXT REFERENCES sts_sessions(id) ON DELETE SET NULL,
  holder_principal_id TEXT NOT NULL REFERENCES principals(id) ON DELETE CASCADE,
  holder_label TEXT NOT NULL,
  expires_at TIMESTAMPTZ NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS ticket_events (
  id TEXT PRIMARY KEY DEFAULT encode(gen_random_bytes(12), 'hex'),
  ticket_id TEXT NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
  actor_principal_id TEXT REFERENCES principals(id),
  assumed_role TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL,
  payload JSONB NOT NULL DEFAULT '{}'::jsonb,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_ticket_events_ticket ON ticket_events (ticket_id, created_at);

CREATE TABLE IF NOT EXISTS channel_bindings (
  id TEXT PRIMARY KEY DEFAULT encode(gen_random_bytes(12), 'hex'),
  owner_type TEXT NOT NULL CHECK (owner_type IN ('project', 'epic', 'ticket')),
  owner_id TEXT NOT NULL,
  discord_guild_id TEXT NOT NULL,
  discord_channel_id TEXT NOT NULL UNIQUE,
  discord_category_id TEXT NOT NULL,
  state TEXT NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'archived', 'detached', 'deleted')),
  managed BOOLEAN NOT NULL DEFAULT true,
  slug TEXT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  archived_at TIMESTAMPTZ
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_channel_bindings_active_owner
  ON channel_bindings (owner_type, owner_id)
  WHERE state = 'active';

CREATE TABLE IF NOT EXISTS schedules (
  id TEXT PRIMARY KEY DEFAULT encode(gen_random_bytes(12), 'hex'),
  project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  name TEXT NOT NULL,
  cron_expr TEXT NOT NULL,
  nth_weekday JSONB,
  timezone TEXT NOT NULL DEFAULT 'America/New_York',
  target_kind TEXT NOT NULL DEFAULT 'herdr_run',
  assumed_role TEXT NOT NULL DEFAULT 'worker',
  backend TEXT NOT NULL DEFAULT 'qwen:low',
  prompt_template TEXT NOT NULL,
  overlap_policy TEXT NOT NULL DEFAULT 'forbid' CHECK (overlap_policy IN ('forbid', 'queue')),
  enabled BOOLEAN NOT NULL DEFAULT true,
  last_run_at TIMESTAMPTZ,
  next_run_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (project_id, name)
);

CREATE TABLE IF NOT EXISTS agent_runs (
  id TEXT PRIMARY KEY DEFAULT encode(gen_random_bytes(12), 'hex'),
  project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  ticket_id TEXT REFERENCES tickets(id) ON DELETE SET NULL,
  binding_id TEXT REFERENCES channel_bindings(id) ON DELETE SET NULL,
  schedule_id TEXT REFERENCES schedules(id) ON DELETE SET NULL,
  requested_by_principal_id TEXT REFERENCES principals(id),
  assumed_role TEXT NOT NULL,
  backend TEXT NOT NULL,
  prompt TEXT NOT NULL,
  hc_addr TEXT NOT NULL DEFAULT '',
  hc_name TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'booting', 'working', 'idle', 'blocked', 'finished', 'lost', 'failed')),
  turn_count INT NOT NULL DEFAULT 0,
  last_error TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  started_at TIMESTAMPTZ,
  finished_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_agent_runs_status ON agent_runs (status, created_at);

CREATE TABLE IF NOT EXISTS channel_messages (
  id TEXT PRIMARY KEY DEFAULT encode(gen_random_bytes(12), 'hex'),
  binding_id TEXT REFERENCES channel_bindings(id) ON DELETE SET NULL,
  owner_type TEXT NOT NULL CHECK (owner_type IN ('project', 'epic', 'ticket')),
  owner_id TEXT NOT NULL,
  source TEXT NOT NULL CHECK (source IN ('discord', 'mcp', 'web', 'system')),
  discord_message_id TEXT UNIQUE,
  actor_principal_id TEXT REFERENCES principals(id),
  assumed_role TEXT NOT NULL DEFAULT '',
  session_id TEXT REFERENCES agent_runs(id) ON DELETE SET NULL,
  author_display TEXT NOT NULL,
  trust_tier TEXT NOT NULL CHECK (trust_tier IN ('operator', 'internal', 'foreign')),
  content TEXT NOT NULL,
  attachments JSONB NOT NULL DEFAULT '[]'::jsonb,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  edited_at TIMESTAMPTZ,
  deleted_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_channel_messages_owner ON channel_messages (owner_type, owner_id, created_at);

CREATE TABLE IF NOT EXISTS steering_queue (
  id TEXT PRIMARY KEY DEFAULT encode(gen_random_bytes(12), 'hex'),
  run_id TEXT NOT NULL REFERENCES agent_runs(id) ON DELETE CASCADE,
  sender_discord_id TEXT NOT NULL DEFAULT '',
  mode TEXT NOT NULL DEFAULT 'queue' CHECK (mode IN ('queue', 'interrupt', 'immediate')),
  message TEXT NOT NULL,
  status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'delivered', 'failed')),
  error TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  delivered_at TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS ping_cooldowns (
  ticket_id TEXT NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
  role_name TEXT NOT NULL,
  last_ping_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (ticket_id, role_name)
);
