package db

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// TestAnchorEntityAndLegacyAsset covers the generic anchor path (0033): a fact
// anchored to a (entity_kind, entity_id) reference reads back, the explicit
// AnchorEntity helper is idempotent and validates its reference, legacy asset
// anchors still work, and an unanchored fact is valid.
func TestAnchorEntityAndLegacyAsset(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		SkipPGUnavailable(t, err)
	}
	defer d.Close()
	ctx := context.Background()

	expID, err := d.CreateExploration("anchor-entity-test", "test")
	if err != nil {
		t.Fatalf("create exploration: %v", err)
	}
	defer d.Exec(`DELETE FROM explorations WHERE id=$1`, expID) // cascades nodes/anchors
	es := d.Exploration(expID)

	// A legacy asset anchor target (the anchor FK needs a real row).
	domain := fmt.Sprintf("anchor-%d.example", time.Now().UnixNano())
	var assetID int64
	if err := d.QueryRow(`INSERT INTO assets(type, domain, root_domain) VALUES ('subdomain', $1, $1) RETURNING id`, domain).Scan(&assetID); err != nil {
		t.Fatalf("create asset: %v", err)
	}
	defer d.Exec(`DELETE FROM assets WHERE id=$1`, assetID)

	// A fact created together with a generic entity anchor.
	factID, err := es.AddNode(KindFact, map[string]any{"summary": "entity anchored fact"}, 5, "confirmed", "worker", nil, EntityAnchor{Kind: "repo_file", ID: 42})
	if err != nil {
		t.Fatalf("AddNode with entity anchor: %v", err)
	}
	var kind string
	var entityID int64
	if err := d.QueryRow(`SELECT entity_kind, entity_id FROM exploration_anchors WHERE node_id=$1 AND entity_kind IS NOT NULL`, factID).Scan(&kind, &entityID); err != nil {
		t.Fatalf("read entity anchor: %v", err)
	}
	if kind != "repo_file" || entityID != 42 {
		t.Fatalf("entity anchor = (%q,%d), want (repo_file,42)", kind, entityID)
	}

	// AnchorEntity is idempotent and validates the reference.
	if err := es.AnchorEntity(factID, "repo_symbol", 7); err != nil {
		t.Fatalf("AnchorEntity: %v", err)
	}
	if err := es.AnchorEntity(factID, "repo_symbol", 7); err != nil {
		t.Fatalf("AnchorEntity repeat: %v", err)
	}
	var entityRows int
	if err := d.QueryRow(`SELECT count(*) FROM exploration_anchors WHERE node_id=$1 AND entity_kind IS NOT NULL`, factID).Scan(&entityRows); err != nil {
		t.Fatalf("count entity anchors: %v", err)
	}
	if entityRows != 2 {
		t.Fatalf("entity anchor rows = %d, want 2 (idempotent insert)", entityRows)
	}
	if err := es.AnchorEntity(factID, "", 7); err == nil {
		t.Fatal("AnchorEntity accepted an empty kind")
	}
	if err := es.AnchorEntity(factID, "repo_file", 0); err == nil {
		t.Fatal("AnchorEntity accepted id 0")
	}

	// A fact with a legacy asset anchor still validates and stores it, and the
	// unanchored case (neither asset nor entity) is valid.
	legacyID, err := es.AddNode(KindFact, map[string]any{"summary": "legacy asset fact"}, 5, "confirmed", "worker", []int64{assetID})
	if err != nil {
		t.Fatalf("AddNode with asset anchor: %v", err)
	}
	var anchoredAsset int64
	if err := d.QueryRow(`SELECT asset_id FROM exploration_anchors WHERE node_id=$1`, legacyID).Scan(&anchoredAsset); err != nil {
		t.Fatalf("read asset anchor: %v", err)
	}
	if anchoredAsset != assetID {
		t.Fatalf("asset anchor = %d, want %d", anchoredAsset, assetID)
	}
	if _, err := es.AddNode(KindFact, map[string]any{"summary": "no anchors"}, 5, "confirmed", "worker", nil); err != nil {
		t.Fatalf("AddNode with no anchors: %v", err)
	}

	// A missing asset id is still refused for facts.
	if _, err := es.AddNode(KindFact, map[string]any{"summary": "bad asset"}, 5, "confirmed", "worker", []int64{-1}); err == nil {
		t.Fatal("AddNode accepted a nonexistent asset id")
	}

	// The DB-level store read sees the anchor by entity id (entity anchors are
	// in exploration_anchors, not a separate table).
	var n int
	if err := d.QueryRowContext(ctx, `SELECT count(*) FROM exploration_anchors WHERE entity_kind='repo_file' AND entity_id=42 AND node_id=$1`, factID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("entity anchor lookup = %d, %v; want 1", n, err)
	}
}
