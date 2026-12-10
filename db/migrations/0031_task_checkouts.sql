-- Per-task checkout lifecycle (ANVIL-013).
--
-- One checkout per task: a LOCAL clone of an allowlisted repo at
-- <data>/tasks/<task_id>. A git worktree is deliberately not used, because it
-- writes into the source repo's .git and the sandbox must never touch the
-- operator's main checkout.
--
-- path is the host-side clone path; the runner already mounts <data>/tasks as
-- /workspace. base_sha is the default-branch head the clone started from and
-- head_sha is the task branch head (equal until the agent commits). An
-- abandoned row keeps its history; status only marks the workspace as no
-- longer live.
CREATE TABLE IF NOT EXISTS task_checkouts (
    id         BIGSERIAL PRIMARY KEY,
    repo_id    BIGINT NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    task_id    TEXT NOT NULL,
    path       TEXT NOT NULL,
    branch     TEXT NOT NULL,
    base_sha   TEXT NOT NULL,
    head_sha   TEXT NOT NULL,
    status     TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','abandoned')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT task_checkouts_task_id_key UNIQUE (task_id)
);
