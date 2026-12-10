-- Coding repos bound from an allowlisted host path (ANVIL-012).
--
-- host_path is the canonical path ValidateRepoPath returns: absolute, cleaned,
-- every symlink resolved, and strictly inside an ANVIL_REPO_ROOTS directory.
-- The API stores it only after that check, so the runner can bind it without
-- re-deriving the allowlist.
--
-- check_cmds maps a check kind to the command that runs it, e.g.
-- {"build":"go build ./...","test":"go test ./..."}. An empty object means the
-- commands are not known yet.
CREATE TABLE IF NOT EXISTS repos (
    id             BIGSERIAL PRIMARY KEY,
    name           TEXT NOT NULL,
    host_path      TEXT NOT NULL,
    default_branch TEXT NOT NULL DEFAULT 'main',
    language       TEXT,
    setup_cmd      TEXT,
    check_cmds     JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT repos_name_key UNIQUE (name)
);
