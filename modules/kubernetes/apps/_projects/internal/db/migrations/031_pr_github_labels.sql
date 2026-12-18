-- GitHub PR labels on the stored open-PR row (INFRA-131, part C of INFRA-72).
--
-- The herdr runner's 10-minute PR probe already lists every open PR of a
-- project with one `gh pr list --json`; it now also reports each PR's GitHub
-- labels (for example nixbot's near-merge label ci:ready). Projects records
-- them here so the orchestrator brief and get_board can decide near-merge
-- marking and targeted /refresh comments from stored state, with no extra
-- per-PR GitHub calls and no server-side GitHub credential.
--
-- 031: 014-019 and 025 are reserved by INFRA-37; 020-030 are taken (026 has
-- two files by design, two independent changes on the same reserved number).
ALTER TABLE pull_requests
  ADD COLUMN IF NOT EXISTS github_labels TEXT[] NOT NULL DEFAULT '{}';
