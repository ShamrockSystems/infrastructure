-- The repository a project's runs work in. Each worker run gets a git
-- worktree of it (on a branch of its own, per ticket) instead of a shared
-- checkout; a project without one gets scratch directories.
ALTER TABLE projects
  ADD COLUMN IF NOT EXISTS repo_url TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS base_branch TEXT NOT NULL DEFAULT 'main';

-- The infrastructure project predates the column; its runs used this
-- repository's checkout on herdr.
UPDATE projects SET repo_url = 'https://github.com/ShamrockSystems/infrastructure.git'
WHERE slug = 'infrastructure' AND repo_url = '';
