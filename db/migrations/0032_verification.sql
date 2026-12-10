-- 0032_verification.sql — code-task domain, specs, verification runs and evidence.
--
-- Additive: existing tasks stay 'pentest'; the panel decides the default for new
-- tasks. Verification evidence is content-addressed and separate from traffic
-- evidence, so a check log can never be confused with a captured body.

ALTER TABLE tasks ADD COLUMN IF NOT EXISTS domain TEXT NOT NULL DEFAULT 'pentest'
  CHECK (domain IN ('pentest','code'));

CREATE TABLE IF NOT EXISTS specs (
    id          BIGSERIAL PRIMARY KEY,
    task_id     BIGINT NOT NULL UNIQUE REFERENCES tasks(id) ON DELETE CASCADE,
    problem     TEXT NOT NULL DEFAULT '',
    scope       TEXT NOT NULL DEFAULT '',
    acceptance  JSONB NOT NULL DEFAULT '[]'::jsonb,
    touch_list  JSONB NOT NULL DEFAULT '[]'::jsonb,
    risks       TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL DEFAULT 'draft'
                  CHECK (status IN ('draft','approved','superseded')),
    approved_at TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS verification_evidence (
    id         BIGSERIAL PRIMARY KEY,
    task_id    BIGINT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    kind       TEXT NOT NULL,
    sha256     TEXT NOT NULL CHECK (length(sha256) = 64),
    size       BIGINT NOT NULL CHECK (size >= 0),
    media_type TEXT NOT NULL DEFAULT '',
    meta       JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS verification_evidence_identity
    ON verification_evidence (task_id, sha256, kind);

CREATE TABLE IF NOT EXISTS verification_runs (
    id           BIGSERIAL PRIMARY KEY,
    task_id      BIGINT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    intent_id    BIGINT,
    criterion_id TEXT NOT NULL DEFAULT '',
    kind         TEXT NOT NULL
                   CHECK (kind IN ('build','typecheck','lint','unit','integration','e2e','visual','api','db','manual')),
    target       TEXT NOT NULL DEFAULT '',
    command      TEXT NOT NULL DEFAULT '',
    status       TEXT NOT NULL CHECK (status IN ('pass','fail','error','skipped')),
    exit_code    INT,
    duration_ms  INT NOT NULL DEFAULT 0,
    summary      JSONB NOT NULL DEFAULT '{}'::jsonb,
    evidence_id  BIGINT REFERENCES verification_evidence(id) ON DELETE SET NULL,
    head_sha     TEXT NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS verification_runs_task_criterion
    ON verification_runs (task_id, criterion_id, id);
