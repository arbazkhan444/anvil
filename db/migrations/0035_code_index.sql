-- Repo code index (ANV-060).
--
-- A repo row is the root of the index. code_entities holds files, symbols,
-- packages and the other things a walk finds; code_edges holds the references
-- between a source file and what it imports, calls, tests or extends.
-- project_memory holds the durable facts an index extracts (another slice
-- writes them). Every child row is deleted with its repo.
--
-- digest on a file entity is the SHA-256 of the file content, so a later walk
-- re-parses only files whose bytes changed. Symbol, package and other rows
-- carry an empty digest; the file row is the incremental key.
CREATE TABLE IF NOT EXISTS code_entities (
    id         BIGSERIAL PRIMARY KEY,
    repo_id    BIGINT NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    kind       TEXT NOT NULL CHECK (kind IN ('file','symbol','package','test','route','component','module')),
    path       TEXT NOT NULL DEFAULT '',
    symbol     TEXT NOT NULL DEFAULT '',
    language   TEXT NOT NULL DEFAULT '',
    line       INT NOT NULL DEFAULT 0,
    digest     TEXT NOT NULL DEFAULT '',
    props      JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT code_entities_repo_kind_path_symbol_key UNIQUE (repo_id, kind, path, symbol)
);
CREATE INDEX IF NOT EXISTS code_entities_repo_path_idx ON code_entities (repo_id, path);
CREATE INDEX IF NOT EXISTS code_entities_repo_symbol_idx ON code_entities (repo_id, lower(symbol));
CREATE INDEX IF NOT EXISTS code_entities_repo_kind_idx ON code_entities (repo_id, kind);

-- from_path is repo-relative, like code_entities.path. to_ref is exactly what
-- the source wrote (an import path, a callee, a tested path), never resolved
-- here: resolution is the reader's job.
CREATE TABLE IF NOT EXISTS code_edges (
    id        BIGSERIAL PRIMARY KEY,
    repo_id   BIGINT NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    from_path TEXT NOT NULL,
    kind      TEXT NOT NULL CHECK (kind IN ('imports','calls','tests','extends')),
    to_ref    TEXT NOT NULL,
    line      INT NOT NULL DEFAULT 0,
    CONSTRAINT code_edges_repo_from_kind_to_line_key UNIQUE (repo_id, from_path, kind, to_ref, line)
);
CREATE INDEX IF NOT EXISTS code_edges_repo_from_idx ON code_edges (repo_id, from_path);
CREATE INDEX IF NOT EXISTS code_edges_repo_to_idx ON code_edges (repo_id, lower(to_ref));

-- Project memory rows are facts about this codebase, not about a task. kind
-- says what they describe; confidence distinguishes a fact the indexer read
-- (observed) from one it inferred from structure.
CREATE TABLE IF NOT EXISTS project_memory (
    id         BIGSERIAL PRIMARY KEY,
    repo_id    BIGINT NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    kind       TEXT NOT NULL CHECK (kind IN ('convention','decision','gotcha','ownership')),
    text       TEXT NOT NULL,
    source     TEXT NOT NULL DEFAULT '',
    confidence TEXT NOT NULL DEFAULT 'inferred' CHECK (confidence IN ('observed','inferred')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS project_memory_repo_kind_idx ON project_memory (repo_id, kind);
CREATE INDEX IF NOT EXISTS project_memory_repo_created_idx ON project_memory (repo_id, created_at DESC);

-- Index state lives on the repo row so GET /api/repos/{id}/index can answer
-- without a job in memory. indexed_at is the end of the last attempt, whatever
-- its outcome; index_stats keeps the counts of the last successful run.
ALTER TABLE repos
    ADD COLUMN IF NOT EXISTS index_status TEXT NOT NULL DEFAULT 'never',
    ADD COLUMN IF NOT EXISTS indexed_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS index_stats JSONB NOT NULL DEFAULT '{}'::jsonb;
