-- 0033_generic_anchors.sql — anchors may reference a generic entity, not only an asset.
--
-- A code-domain task anchors exploration nodes to entities keyed by
-- (entity_kind, entity_id) — e.g. a repo file or symbol — that are not rows of
-- assets. The legacy asset reference stays for pentest rows and keeps its FK and
-- cascade. Because a PostgreSQL primary key implies NOT NULL on every column, the
-- (node_id, asset_id) primary key cannot survive the nullable asset_id: it is
-- replaced by two partial unique indexes that preserve the same idempotency for
-- either kind of reference.

ALTER TABLE exploration_anchors ADD COLUMN IF NOT EXISTS entity_kind TEXT;
ALTER TABLE exploration_anchors ADD COLUMN IF NOT EXISTS entity_id BIGINT;

DO $$
DECLARE cname text;
BEGIN
    -- Drop the legacy primary key (auto-named exploration_anchors_pkey) so
    -- asset_id may be NULL on entity rows.
    SELECT conname INTO cname FROM pg_constraint
     WHERE conrelid = 'exploration_anchors'::regclass AND contype = 'p';
    IF cname IS NOT NULL THEN
        EXECUTE 'ALTER TABLE exploration_anchors DROP CONSTRAINT ' || quote_ident(cname);
    END IF;
END $$;

ALTER TABLE exploration_anchors ALTER COLUMN asset_id DROP NOT NULL;

CREATE UNIQUE INDEX IF NOT EXISTS uq_anchor_node_asset
    ON exploration_anchors (node_id, asset_id) WHERE asset_id IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS uq_anchor_node_entity
    ON exploration_anchors (node_id, entity_kind, entity_id) WHERE entity_kind IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_anchor_entity ON exploration_anchors (entity_kind, entity_id);

DO $$
BEGIN
    -- A row must reference something: an asset, or a complete entity reference.
    -- (Rows written before this migration always have an asset_id.)
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
         WHERE conrelid = 'exploration_anchors'::regclass AND conname = 'ck_anchor_ref'
    ) THEN
        ALTER TABLE exploration_anchors ADD CONSTRAINT ck_anchor_ref
            CHECK (asset_id IS NOT NULL
                   OR (entity_kind IS NOT NULL AND entity_id IS NOT NULL));
    END IF;
END $$;
