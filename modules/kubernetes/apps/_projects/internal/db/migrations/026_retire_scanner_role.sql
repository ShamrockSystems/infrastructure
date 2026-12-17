-- Retire the old scanner role (INFRA-101): SeedDefaults upserts seeded roles
-- at startup but never deletes rows that leave the seed, so live databases
-- keep the role and its bindings after it is removed from Go. Delete its
-- sessions first (sts_sessions.assumed_role has no ON DELETE action), then
-- the role; principal_role_bindings cascades. The scanner workload principal
-- row stays for historical created_by/event attribution, with no role left to
-- assume and no Keycloak workload client.
--
-- Roles are only written by SeedDefaults and their names are stable, so a
-- LIKE pattern identifies the retired row without repeating its old name.
--
-- 026: 023-025 stay reserved for INFRA-37.
DELETE FROM sts_sessions WHERE assumed_role LIKE 'cve%triage';
DELETE FROM virtual_roles WHERE name LIKE 'cve%triage';
