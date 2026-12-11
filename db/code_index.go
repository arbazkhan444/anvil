package db

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	pathpkg "path"
	"strings"
	"time"
)

// Repo code index (migration 0035_code_index.sql).
//
// A walk hashes every file and writes one transaction per changed file:
// ReplaceFileIndex deletes that file's rows and inserts the parsed ones. The
// file entity's digest is the incremental key, so FileDigests plus a digest
// comparison is all a re-index needs to decide what to re-parse.

// Repo index_status values.
const (
	IndexStatusNever   = "never"
	IndexStatusQueued  = "queued"
	IndexStatusRunning = "running"
	IndexStatusDone    = "done"
	IndexStatusError   = "error"
)

// Entity kinds, matching the CHECK in the migration.
const (
	CodeEntityFile      = "file"
	CodeEntitySymbol    = "symbol"
	CodeEntityPackage   = "package"
	CodeEntityTest      = "test"
	CodeEntityRoute     = "route"
	CodeEntityComponent = "component"
	CodeEntityModule    = "module"
)

// Edge kinds, matching the CHECK in the migration.
const (
	CodeEdgeImports = "imports"
	CodeEdgeCalls   = "calls"
	CodeEdgeTests   = "tests"
	CodeEdgeExtends = "extends"
)

// MaxCodeEntitiesPerFile and MaxCodeEdgesPerFile bound what one file can add.
// A generated or minified file must not turn into an unbounded write; a real
// source file is far below both caps.
const (
	MaxCodeEntitiesPerFile = 4000
	MaxCodeEdgesPerFile    = 4000
)

var (
	// ErrCodeIndexInvalid is a caller bug: an unknown kind, a path that would
	// escape the repo, or a negative line.
	ErrCodeIndexInvalid = errors.New("invalid code index row")
	// ErrCodeIndexStatus is an unknown index_status value.
	ErrCodeIndexStatus = errors.New("invalid repo index status")
)

var codeEntityKinds = map[string]bool{
	CodeEntityFile:      true,
	CodeEntitySymbol:    true,
	CodeEntityPackage:   true,
	CodeEntityTest:      true,
	CodeEntityRoute:     true,
	CodeEntityComponent: true,
	CodeEntityModule:    true,
}

var codeEdgeKinds = map[string]bool{
	CodeEdgeImports: true,
	CodeEdgeCalls:   true,
	CodeEdgeTests:   true,
	CodeEdgeExtends: true,
}

var indexStatuses = map[string]bool{
	IndexStatusNever:   true,
	IndexStatusQueued:  true,
	IndexStatusRunning: true,
	IndexStatusDone:    true,
	IndexStatusError:   true,
}

// CodeEntity is one row of code_entities. Path is repo-relative with forward
// slashes; Symbol is empty for a file row and the rendered name otherwise.
type CodeEntity struct {
	ID        int64           `json:"id"`
	RepoID    int64           `json:"repo_id"`
	Kind      string          `json:"kind"`
	Path      string          `json:"path"`
	Symbol    string          `json:"symbol"`
	Language  string          `json:"language"`
	Line      int             `json:"line"`
	Digest    string          `json:"digest"`
	Props     json.RawMessage `json:"props"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// NewCodeEntity is one entity a parser produced. Props nil is stored as {}.
type NewCodeEntity struct {
	Kind     string
	Path     string
	Symbol   string
	Language string
	Line     int
	Props    json.RawMessage
}

// CodePackage is one package identity: the repo-relative directory ("." for
// the root) and the name its marker or the directory path gives it.
type CodePackage struct {
	Path   string `json:"path"`
	Symbol string `json:"symbol"`
}

// NewCodeEdge is one reference a parser produced. An empty FromPath means the
// file being replaced.
type NewCodeEdge struct {
	FromPath string
	Kind     string
	ToRef    string
	Line     int
}

// RepoIndexStats is stored as index_stats and returned by the index API.
// Files and Symbols are totals of the index after the run, not counts of what
// that run happened to re-parse; DurationMS is that run only.
type RepoIndexStats struct {
	Files      int   `json:"files"`
	Symbols    int   `json:"symbols"`
	Edges      int   `json:"edges"`
	DurationMS int64 `json:"duration_ms"`
}

const codeEntityCols = `id, repo_id, kind, path, symbol, language, line, digest, props, updated_at`

func scanCodeEntity(sc interface{ Scan(...any) error }) (*CodeEntity, error) {
	var e CodeEntity
	var props []byte
	if err := sc.Scan(&e.ID, &e.RepoID, &e.Kind, &e.Path, &e.Symbol, &e.Language, &e.Line, &e.Digest, &props, &e.UpdatedAt); err != nil {
		return nil, err
	}
	if len(props) == 0 {
		props = []byte(`{}`)
	}
	e.Props = json.RawMessage(props)
	return &e, nil
}

// normalizeIndexPath cleans a repo-relative path and refuses anything that
// could name a file outside the repo. "." is allowed: a package at the repo
// root uses it as its entity path.
func normalizeIndexPath(p string) (string, error) {
	p = strings.TrimSpace(strings.ReplaceAll(p, `\`, "/"))
	if p == "" {
		return "", fmt.Errorf("%w: path is required", ErrCodeIndexInvalid)
	}
	if strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%w: path %q must be relative", ErrCodeIndexInvalid, p)
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return "", fmt.Errorf("%w: path %q must not contain '..'", ErrCodeIndexInvalid, p)
		}
	}
	cleaned := pathpkg.Clean(p)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("%w: path %q escapes the repo", ErrCodeIndexInvalid, p)
	}
	return cleaned, nil
}

// FileDigests maps every indexed file path to the digest stored for it. An
// empty map is returned for a repo that has never been indexed.
func (d *DB) FileDigests(ctx context.Context, repoID int64) (map[string]string, error) {
	rows, err := d.QueryContext(ctx,
		`SELECT path, digest FROM code_entities WHERE repo_id=$1 AND kind=$2`, repoID, CodeEntityFile)
	if err != nil {
		return nil, fmt.Errorf("file digests: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var p, digest string
		if err := rows.Scan(&p, &digest); err != nil {
			return nil, fmt.Errorf("file digests: %w", err)
		}
		out[p] = digest
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("file digests: %w", err)
	}
	return out, nil
}

// ReplaceFileIndex atomically replaces everything recorded for one file: its
// file and symbol entities and its outgoing edges. The file entity is written
// here from digest and language, so callers do not have to build it. Rows
// beyond MaxCodeEntitiesPerFile / MaxCodeEdgesPerFile are dropped.
func (d *DB) ReplaceFileIndex(ctx context.Context, repoID int64, filePath, digest, language string, entities []NewCodeEntity, edges []NewCodeEdge) error {
	if repoID <= 0 {
		return fmt.Errorf("%w: repo id is required", ErrCodeIndexInvalid)
	}
	p, err := normalizeIndexPath(filePath)
	if err != nil {
		return err
	}
	if len(entities) > MaxCodeEntitiesPerFile {
		entities = entities[:MaxCodeEntitiesPerFile]
	}
	if len(edges) > MaxCodeEdgesPerFile {
		edges = edges[:MaxCodeEdgesPerFile]
	}
	// Validate before the transaction so a bad row cannot delete the old index
	// and then fail to replace it.
	ents := make([]NewCodeEntity, 0, len(entities))
	for _, e := range entities {
		if !codeEntityKinds[e.Kind] {
			return fmt.Errorf("%w: unknown entity kind %q", ErrCodeIndexInvalid, e.Kind)
		}
		ep := e.Path
		if strings.TrimSpace(ep) == "" {
			ep = p
		}
		ep, err = normalizeIndexPath(ep)
		if err != nil {
			return err
		}
		if e.Line < 0 {
			return fmt.Errorf("%w: negative line for %q", ErrCodeIndexInvalid, e.Symbol)
		}
		ents = append(ents, NewCodeEntity{
			Kind:     e.Kind,
			Path:     ep,
			Symbol:   strings.TrimSpace(e.Symbol),
			Language: strings.TrimSpace(e.Language),
			Line:     e.Line,
			Props:    e.Props,
		})
	}
	edgs := make([]NewCodeEdge, 0, len(edges))
	for _, e := range edges {
		if !codeEdgeKinds[e.Kind] {
			return fmt.Errorf("%w: unknown edge kind %q", ErrCodeIndexInvalid, e.Kind)
		}
		from := e.FromPath
		if strings.TrimSpace(from) == "" {
			from = p
		}
		from, err = normalizeIndexPath(from)
		if err != nil {
			return err
		}
		to := strings.TrimSpace(e.ToRef)
		if to == "" {
			return fmt.Errorf("%w: edge to_ref is required", ErrCodeIndexInvalid)
		}
		if e.Line < 0 {
			return fmt.Errorf("%w: negative edge line", ErrCodeIndexInvalid)
		}
		edgs = append(edgs, NewCodeEdge{FromPath: from, Kind: e.Kind, ToRef: to, Line: e.Line})
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("replace file index: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM code_edges WHERE repo_id=$1 AND from_path=$2`, repoID, p); err != nil {
		return fmt.Errorf("replace file index: clear edges: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM code_entities WHERE repo_id=$1 AND path=$2`, repoID, p); err != nil {
		return fmt.Errorf("replace file index: clear entities: %w", err)
	}
	if _, err := tx.ExecContext(ctx, insertCodeEntity, repoID, CodeEntityFile, p, "", strings.TrimSpace(language), 0, digest, `{}`); err != nil {
		return fmt.Errorf("replace file index: insert file: %w", err)
	}
	for _, e := range ents {
		props := e.Props
		if len(bytes.TrimSpace(props)) == 0 {
			props = json.RawMessage(`{}`)
		}
		if _, err := tx.ExecContext(ctx, insertCodeEntity,
			repoID, e.Kind, e.Path, e.Symbol, e.Language, e.Line, "", string(props)); err != nil {
			return fmt.Errorf("replace file index: insert %s %q: %w", e.Kind, e.Symbol, err)
		}
	}
	for _, e := range edgs {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO code_edges (repo_id, from_path, kind, to_ref, line)
VALUES ($1,$2,$3,$4,$5) ON CONFLICT (repo_id, from_path, kind, to_ref, line) DO NOTHING`,
			repoID, e.FromPath, e.Kind, e.ToRef, e.Line); err != nil {
			return fmt.Errorf("replace file index: insert %s edge %q: %w", e.Kind, e.ToRef, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("replace file index: commit: %w", err)
	}
	return nil
}

// insertCodeEntity upserts on the entity key. digest only ever matters for a
// file row; every other kind writes its existing digest back unchanged, so an
// upsert cannot erase the incremental key.
const insertCodeEntity = `INSERT INTO code_entities (repo_id, kind, path, symbol, language, line, digest, props)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8::jsonb)
ON CONFLICT (repo_id, kind, path, symbol) DO UPDATE SET
    language = EXCLUDED.language,
    line = EXCLUDED.line,
    digest = CASE WHEN code_entities.kind = 'file' THEN EXCLUDED.digest ELSE code_entities.digest END,
    props = EXCLUDED.props,
    updated_at = now()`

// escapeLike makes query text match literally under LIKE/ILIKE: the wildcard
// characters and the escape character itself are escaped.
func escapeLike(q string) string {
	q = strings.ReplaceAll(q, `\`, `\\`)
	q = strings.ReplaceAll(q, `%`, `\%`)
	q = strings.ReplaceAll(q, `_`, `\_`)
	return q
}

// SearchCodeEntities finds entities whose symbol or path contains query,
// case-insensitively. Symbols come first, then the rest by path. limit is
// clamped to 1..100 (default 20).
func (d *DB) SearchCodeEntities(ctx context.Context, repoID int64, query string, limit int) ([]CodeEntity, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	pattern := "%" + escapeLike(strings.TrimSpace(query)) + "%"
	rows, err := d.QueryContext(ctx,
		`SELECT `+codeEntityCols+` FROM code_entities
WHERE repo_id=$1 AND (symbol ILIKE $2 ESCAPE '\' OR path ILIKE $2 ESCAPE '\')
ORDER BY (kind = 'symbol') DESC, (symbol = '') ASC, lower(symbol), path, line, id
LIMIT $3`, repoID, pattern, limit)
	if err != nil {
		return nil, fmt.Errorf("search code entities: %w", err)
	}
	defer rows.Close()
	out := []CodeEntity{}
	for rows.Next() {
		e, err := scanCodeEntity(rows)
		if err != nil {
			return nil, fmt.Errorf("search code entities: %w", err)
		}
		out = append(out, *e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search code entities: %w", err)
	}
	return out, nil
}

// RepoEntities lists a repo's entities, optionally filtered to one kind. limit
// is clamped to 1..500 (default 100).
func (d *DB) RepoEntities(ctx context.Context, repoID int64, kind string, limit int) ([]CodeEntity, error) {
	kind = strings.TrimSpace(kind)
	if kind != "" && !codeEntityKinds[kind] {
		return nil, fmt.Errorf("%w: unknown entity kind %q", ErrCodeIndexInvalid, kind)
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := d.QueryContext(ctx,
		`SELECT `+codeEntityCols+` FROM code_entities
WHERE repo_id=$1 AND ($2 = '' OR kind=$2)
ORDER BY kind, path, line, symbol, id
LIMIT $3`, repoID, kind, limit)
	if err != nil {
		return nil, fmt.Errorf("repo entities: %w", err)
	}
	defer rows.Close()
	out := []CodeEntity{}
	for rows.Next() {
		e, err := scanCodeEntity(rows)
		if err != nil {
			return nil, fmt.Errorf("repo entities: %w", err)
		}
		out = append(out, *e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("repo entities: %w", err)
	}
	return out, nil
}

// RepoEntityCounts returns how many entities of each kind the repo has.
func (d *DB) RepoEntityCounts(ctx context.Context, repoID int64) (map[string]int, error) {
	rows, err := d.QueryContext(ctx,
		`SELECT kind, count(*) FROM code_entities WHERE repo_id=$1 GROUP BY kind`, repoID)
	if err != nil {
		return nil, fmt.Errorf("repo entity counts: %w", err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var kind string
		var n int
		if err := rows.Scan(&kind, &n); err != nil {
			return nil, fmt.Errorf("repo entity counts: %w", err)
		}
		out[kind] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("repo entity counts: %w", err)
	}
	return out, nil
}

// RepoEdgeCount returns how many edges the repo has.
func (d *DB) RepoEdgeCount(ctx context.Context, repoID int64) (int, error) {
	var n int
	if err := d.QueryRowContext(ctx,
		`SELECT count(*) FROM code_edges WHERE repo_id=$1`, repoID).Scan(&n); err != nil {
		return 0, fmt.Errorf("repo edge count: %w", err)
	}
	return n, nil
}

// PruneCodeIndex deletes entities and edges for paths the walk did not see, so
// a deleted or newly binary file leaves no stale symbol behind. Packages are
// pruned separately by keepPackages: their path is a directory, not a file.
// Empty keep lists are meaningful (the repo now has no files or packages), so
// the caller must pass the complete walk result.
func (d *DB) PruneCodeIndex(ctx context.Context, repoID int64, keepPaths []string, keepPackages []CodePackage) (int64, error) {
	if repoID <= 0 {
		return 0, fmt.Errorf("%w: repo id is required", ErrCodeIndexInvalid)
	}
	keep := make([]string, 0, len(keepPaths))
	for _, p := range keepPaths {
		np, err := normalizeIndexPath(p)
		if err != nil {
			return 0, err
		}
		keep = append(keep, np)
	}
	raw, err := json.Marshal(keep)
	if err != nil {
		return 0, fmt.Errorf("prune code index: %w", err)
	}
	pkgs := make([]CodePackage, 0, len(keepPackages))
	for _, pkg := range keepPackages {
		path, err := normalizeIndexPath(pkg.Path)
		if err != nil {
			return 0, err
		}
		symbol := strings.TrimSpace(pkg.Symbol)
		if symbol == "" {
			return 0, fmt.Errorf("%w: package symbol is required", ErrCodeIndexInvalid)
		}
		pkgs = append(pkgs, CodePackage{Path: path, Symbol: symbol})
	}
	rawPackages, err := json.Marshal(pkgs)
	if err != nil {
		return 0, fmt.Errorf("prune code index: %w", err)
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("prune code index: %w", err)
	}
	defer tx.Rollback()
	ents, err := tx.ExecContext(ctx,
		`DELETE FROM code_entities
WHERE repo_id=$1 AND kind <> $2
  AND path NOT IN (SELECT jsonb_array_elements_text($3::jsonb))`, repoID, CodeEntityPackage, string(raw))
	if err != nil {
		return 0, fmt.Errorf("prune code index: entities: %w", err)
	}
	pkgRows, err := tx.ExecContext(ctx,
		`DELETE FROM code_entities c
WHERE c.repo_id=$1 AND c.kind=$2
  AND NOT EXISTS (
    SELECT 1 FROM jsonb_array_elements($3::jsonb) AS k
    WHERE k->>'path' = c.path AND k->>'symbol' = c.symbol
  )`, repoID, CodeEntityPackage, string(rawPackages))
	if err != nil {
		return 0, fmt.Errorf("prune code index: packages: %w", err)
	}
	edges, err := tx.ExecContext(ctx,
		`DELETE FROM code_edges
WHERE repo_id=$1
  AND from_path NOT IN (SELECT jsonb_array_elements_text($2::jsonb))`, repoID, string(raw))
	if err != nil {
		return 0, fmt.Errorf("prune code index: edges: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("prune code index: commit: %w", err)
	}
	n1, _ := ents.RowsAffected()
	n2, _ := pkgRows.RowsAffected()
	n3, _ := edges.RowsAffected()
	return n1 + n2 + n3, nil
}

// SetRepoIndexState records the index status on the repo row. A nil stats
// keeps the previously stored counts; indexed_at moves only when status is
// done or error, i.e. when an attempt ended.
func (d *DB) SetRepoIndexState(ctx context.Context, repoID int64, status string, stats json.RawMessage) error {
	status = strings.TrimSpace(status)
	if !indexStatuses[status] {
		return fmt.Errorf("%w: %q", ErrCodeIndexStatus, status)
	}
	var statsArg any
	if len(bytes.TrimSpace(stats)) > 0 {
		stats = json.RawMessage(bytes.TrimSpace(stats))
		var obj map[string]any
		if err := json.Unmarshal(stats, &obj); err != nil {
			return fmt.Errorf("%w: stats must be a JSON object: %v", ErrCodeIndexInvalid, err)
		}
		statsArg = string(stats)
	}
	res, err := d.ExecContext(ctx,
		`UPDATE repos SET index_status=$2,
    indexed_at = CASE WHEN $2 IN ('done','error') THEN now() ELSE indexed_at END,
    index_stats = COALESCE($3::jsonb, index_stats)
WHERE id=$1`, repoID, status, statsArg)
	if err != nil {
		return fmt.Errorf("set repo index state: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set repo index state: %w", err)
	}
	if n == 0 {
		return ErrRepoNotFound
	}
	return nil
}

// RepoIndexState returns the stored status, the last attempt's end (nil when
// the repo has never been indexed) and the last successful run's stats.
func (d *DB) RepoIndexState(ctx context.Context, repoID int64) (string, *time.Time, json.RawMessage, error) {
	var status string
	var indexed sql.NullTime
	var raw []byte
	err := d.QueryRowContext(ctx,
		`SELECT index_status, indexed_at, index_stats FROM repos WHERE id=$1`, repoID).
		Scan(&status, &indexed, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil, ErrRepoNotFound
	}
	if err != nil {
		return "", nil, nil, fmt.Errorf("repo index state: %w", err)
	}
	var at *time.Time
	if indexed.Valid {
		t := indexed.Time
		at = &t
	}
	if len(raw) == 0 {
		raw = []byte(`{}`)
	}
	return status, at, json.RawMessage(raw), nil
}

// ProjectMemoryRow is one conventions-memory entry for a repo.
type ProjectMemoryRow struct {
	ID         int64  `json:"id"`
	Kind       string `json:"kind"`
	Text       string `json:"text"`
	Source     string `json:"source"`
	Confidence string `json:"confidence"`
}

// ProjectMemory returns up to limit conventions rows for repoID, newest first.
func (d *DB) ProjectMemory(ctx context.Context, repoID int64, limit int) ([]ProjectMemoryRow, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := d.QueryContext(ctx, `SELECT id, kind, text, source, confidence FROM project_memory WHERE repo_id = $1 ORDER BY id DESC LIMIT $2`, repoID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProjectMemoryRow
	for rows.Next() {
		var r ProjectMemoryRow
		if err := rows.Scan(&r.ID, &r.Kind, &r.Text, &r.Source, &r.Confidence); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SymbolDetailRow is one exact symbol match with the imports of its file and
// its sibling symbols (same file).
type SymbolDetailRow struct {
	CodeEntity
	Imports  []string `json:"imports"`
	Siblings []string `json:"siblings"`
}

// SymbolDetail returns up to 5 exact symbol matches in the repo, each with the
// imports of its file and up to 20 sibling symbols in that file.
func (d *DB) SymbolDetail(ctx context.Context, repoID int64, symbol, path string) ([]SymbolDetailRow, error) {
	rows, err := d.QueryContext(ctx, `SELECT kind, path, symbol, language, line FROM code_entities
		WHERE repo_id = $1 AND kind = 'symbol' AND symbol = $2 AND ($3 = '' OR path = $3)
		ORDER BY path, line LIMIT 5`, repoID, symbol, path)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SymbolDetailRow
	for rows.Next() {
		var r SymbolDetailRow
		if err := rows.Scan(&r.Kind, &r.Path, &r.Symbol, &r.Language, &r.Line); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		imports, err := d.QueryContext(ctx, `SELECT to_ref FROM code_edges
			WHERE repo_id = $1 AND from_path = $2 AND kind = 'imports' ORDER BY line LIMIT 50`, repoID, out[i].Path)
		if err != nil {
			return nil, err
		}
		for imports.Next() {
			var ref string
			if err := imports.Scan(&ref); err != nil {
				imports.Close()
				return nil, err
			}
			out[i].Imports = append(out[i].Imports, ref)
		}
		imports.Close()
		siblings, err := d.QueryContext(ctx, `SELECT symbol FROM code_entities
			WHERE repo_id = $1 AND kind = 'symbol' AND path = $2 AND symbol <> $3 ORDER BY line LIMIT 20`, repoID, out[i].Path, out[i].Symbol)
		if err != nil {
			return nil, err
		}
		for siblings.Next() {
			var name string
			if err := siblings.Scan(&name); err != nil {
				siblings.Close()
				return nil, err
			}
			out[i].Siblings = append(out[i].Siblings, name)
		}
		siblings.Close()
	}
	return out, nil
}

// CodeReference is one call site of a symbol.
type CodeReference struct {
	Path string `json:"path"`
	Line int    `json:"line"`
}

// FindReferences returns up to limit call sites recorded for symbol.
func (d *DB) FindReferences(ctx context.Context, repoID int64, symbol string, limit int) ([]CodeReference, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := d.QueryContext(ctx, `SELECT from_path, line FROM code_edges
		WHERE repo_id = $1 AND kind = 'calls' AND to_ref = $2
		ORDER BY from_path, line LIMIT $3`, repoID, symbol, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CodeReference
	for rows.Next() {
		var r CodeReference
		if err := rows.Scan(&r.Path, &r.Line); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
