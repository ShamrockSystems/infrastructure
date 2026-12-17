-- Special (additive) roles (INFRA-44, part of INFRA-33): the seeded
-- `budgeter` role carries budget:manage, is never a session's primary role,
-- and cannot be assumed through STS. 009 (INFRA-43) already adds this
-- column; IF NOT EXISTS keeps the two migrations independent of merge
-- order.
ALTER TABLE virtual_roles ADD COLUMN IF NOT EXISTS special BOOLEAN NOT NULL DEFAULT false;
