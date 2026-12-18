-- Ticket thread meta message (INFRA-96-G): channel_bindings.meta_message_id
-- records the system meta message posted as the first message of a newly
-- created ticket thread, so the bot can prove it was posted once and a retry
-- or sweep never duplicates it.
--
-- The meta message is written only when a new thread binding is created,
-- after the binding row is saved and before the thread returns to any caller
-- (or receives a user post). It carries the ticket's Projects URL and status
-- line plus compact Projects/Discord-thread links for its parent, subtasks,
-- blocked-by and blocks at that moment.
--
-- No backfill: existing threads keep the default '' and never receive a meta
-- message retroactively (operator decision 2026-12-17). A recreated binding
-- (the old thread was deleted and a new one started) is a new row, posts its
-- own meta message and records the new id here. Link changes later do not
-- rewrite the meta message: the Projects URL is live, and Discord has no way
-- to edit the first message into place.
--
-- 029 follows 028_resident_orchestrator.sql on main. The former backfill
-- migration 028 was dropped by the operator, so 029 is the next free number
-- reserved for INFRA-96-G (re-checked 2026-12-18; never renumber once pushed).

ALTER TABLE channel_bindings
  ADD COLUMN IF NOT EXISTS meta_message_id TEXT NOT NULL DEFAULT '';
