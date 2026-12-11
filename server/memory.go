package server

// Conventions memory (ANV-062).
//
// After a repo is indexed, its own Markdown tells the agents how the project is
// written: AGENTS.md, CLAUDE.md, CONTRIBUTING.md, README.md and docs/**/*.md.
// The conventions are extracted into project_memory rows so the planner
// prefetch can quote them with a file:line source instead of re-reading the
// repository every turn. Extraction is deliberately dumb and deterministic:
// headings plus bullet lines that read like a rule, deduplicated and capped.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/arbaz-wft/anvil/db"
)

const (
	repoMemoryMaxFiles  = 20
	repoMemoryMaxBytes  = 64 << 10 // per file
	repoMemoryMaxRows   = 80
	repoMemoryMaxText   = 200 // characters, not bytes
	repoMemoryKind      = "convention"
	repoMemoryConfident = "observed"
	repoMemoryDocsDepth = 3
)

// repoMemoryRootFiles are the fixed top-level documents, read in this order.
var repoMemoryRootFiles = []string{"AGENTS.md", "CLAUDE.md", "CONTRIBUTING.md", "README.md"}

// conventionKeywords mark a bullet as a project rule. Matching is
// case-insensitive on the bullet body; "use " keeps the trailing space so
// "user" does not qualify.
var conventionKeywords = []string{
	"must", "always", "never", "prefer", "use ", "do not", "don't", "don’t",
	"convention", "style", "lint", "test",
}

// repoMemoryRow is one project_memory row. ID is zero until the row is read
// back from PostgreSQL.
type repoMemoryRow struct {
	ID         int64  `json:"id"`
	Kind       string `json:"kind"`
	Text       string `json:"text"`
	Source     string `json:"source"`
	Confidence string `json:"confidence"`
}

// ingestRepoMemory replaces a repo's conventions memory with what its Markdown
// currently says. It is called after a successful index; a repo that no longer
// exists is an error, not an empty replacement.
func (s *Server) ingestRepoMemory(ctx context.Context, repoID int64) error {
	if s == nil || s.m == nil || s.m.pg == nil {
		return errors.New("repo memory: PostgreSQL is not connected")
	}
	repo, err := s.m.pg.RepoByID(ctx, repoID)
	if err != nil {
		return err
	}
	if repo == nil {
		return fmt.Errorf("%w: id %d", db.ErrRepoNotFound, repoID)
	}
	rows, err := readRepoMemory(repo.HostPath)
	if err != nil {
		return err
	}
	tx, err := s.m.pg.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("repo memory: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	// Serialize concurrent ingests of the same repo: without the row lock two
	// transactions could both see no rows and both insert their own set.
	var locked int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM repos WHERE id=$1 FOR UPDATE`, repoID).Scan(&locked); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: id %d", db.ErrRepoNotFound, repoID)
		}
		return fmt.Errorf("repo memory: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM project_memory WHERE repo_id=$1`, repoID); err != nil {
		return fmt.Errorf("repo memory: %w", err)
	}
	for _, row := range rows {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO project_memory(repo_id, kind, text, source, confidence) VALUES ($1,$2,$3,$4,$5)`,
			repoID, row.Kind, row.Text, row.Source, row.Confidence); err != nil {
			return fmt.Errorf("repo memory: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("repo memory: %w", err)
	}
	return nil
}

// readRepoMemory extracts the convention rows of one repository checkout.
// Missing optional documents are skipped; an unreadable root is an error.
func readRepoMemory(root string) ([]repoMemoryRow, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("repo memory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("repo memory: %s is not a directory", root)
	}
	candidates := repoMemoryCandidates(root)
	rows := make([]repoMemoryRow, 0, repoMemoryMaxRows)
	seen := make(map[string]bool, repoMemoryMaxRows)
	for _, rel := range candidates {
		content, ok := readRepoMemoryFile(filepath.Join(root, filepath.FromSlash(rel)))
		if !ok {
			continue
		}
		for _, row := range extractConventionLines(rel, content) {
			key := strings.ToLower(row.Text)
			if seen[key] {
				continue
			}
			seen[key] = true
			rows = append(rows, row)
			if len(rows) >= repoMemoryMaxRows {
				return rows, nil
			}
		}
	}
	return rows, nil
}

// repoMemoryCandidates lists the documents to read: the fixed root files,
// then .md files under docs/ at most repoMemoryDocsDepth directories deep,
// capped at repoMemoryMaxFiles overall. Paths are slash-relative to root.
func repoMemoryCandidates(root string) []string {
	out := make([]string, 0, repoMemoryMaxFiles)
	for _, name := range repoMemoryRootFiles {
		info, err := os.Lstat(filepath.Join(root, name))
		if err == nil && info.Mode().IsRegular() {
			out = append(out, name)
			if len(out) >= repoMemoryMaxFiles {
				return out
			}
		}
	}
	docs := filepath.Join(root, "docs")
	info, err := os.Lstat(docs)
	if err != nil || !info.IsDir() {
		return out
	}
	var docsFiles []string
	_ = filepath.WalkDir(docs, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil // unreadable subtree: skip it, never fail the ingest
		}
		if d.IsDir() {
			if p != docs && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || !d.Type().IsRegular() {
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if strings.Count(rel, "/") > repoMemoryDocsDepth {
			return nil
		}
		docsFiles = append(docsFiles, rel)
		return nil
	})
	sort.Strings(docsFiles)
	for _, rel := range docsFiles {
		if len(out) >= repoMemoryMaxFiles {
			break
		}
		out = append(out, rel)
	}
	return out
}

// readRepoMemoryFile reads at most repoMemoryMaxBytes of a regular file.
// Symlinks are not followed: a repo must not be able to point the ingest at a
// file outside its own checkout.
func readRepoMemoryFile(path string) (string, bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, repoMemoryMaxBytes))
	if err != nil {
		return "", false
	}
	return string(b), true
}

// extractConventionLines returns the rows of one document: every ATX heading,
// plus bullets that read like a rule. Rows are trimmed, capped at
// repoMemoryMaxText characters, deduplicated case-insensitively and capped at
// repoMemoryMaxRows.
func extractConventionLines(rel, content string) []repoMemoryRow {
	var rows []repoMemoryRow
	seen := make(map[string]bool)
	for i, raw := range strings.Split(content, "\n") {
		text, ok := conventionLine(raw)
		if !ok {
			continue
		}
		text = truncateRunes(text, repoMemoryMaxText)
		key := strings.ToLower(text)
		if text == "" || seen[key] {
			continue
		}
		seen[key] = true
		rows = append(rows, repoMemoryRow{
			Kind:       repoMemoryKind,
			Text:       text,
			Source:     fmt.Sprintf("%s:%d", rel, i+1),
			Confidence: repoMemoryConfident,
		})
		if len(rows) >= repoMemoryMaxRows {
			break
		}
	}
	return rows
}

// conventionLine turns one Markdown line into memory text. Headings always
// qualify; bullet items only when they read like a rule.
func conventionLine(raw string) (string, bool) {
	line := strings.TrimRight(strings.TrimSpace(raw), "\r")
	if line == "" {
		return "", false
	}
	if text, ok := markdownHeading(line); ok {
		return normalizeMemoryText(text), true
	}
	body, ok := markdownBullet(line)
	if !ok {
		return "", false
	}
	if !containsConventionKeyword(body) {
		return "", false
	}
	return normalizeMemoryText(body), true
}

func markdownHeading(line string) (string, bool) {
	n := 0
	for n < len(line) && line[n] == '#' {
		n++
	}
	if n == 0 || n > 6 {
		return "", false
	}
	rest := line[n:]
	if rest != "" && rest[0] != ' ' && rest[0] != '\t' {
		return "", false
	}
	return strings.TrimSpace(strings.TrimRight(strings.TrimSpace(rest), "#")), true
}

// markdownBullet returns the body of an unordered or ordered list item.
func markdownBullet(line string) (string, bool) {
	if len(line) >= 2 && (line[0] == '-' || line[0] == '*' || line[0] == '+') && (line[1] == ' ' || line[1] == '\t') {
		return strings.TrimSpace(line[2:]), true
	}
	i := 0
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	if i == 0 || i >= len(line) || (line[i] != '.' && line[i] != ')') {
		return "", false
	}
	if i+1 < len(line) && line[i+1] != ' ' && line[i+1] != '\t' {
		return "", false
	}
	return strings.TrimSpace(line[i+1:]), true
}

func containsConventionKeyword(body string) bool {
	lower := strings.ToLower(body)
	for _, kw := range conventionKeywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// normalizeMemoryText collapses whitespace so two spellings of the same rule
// dedupe, and the row stays one line.
func normalizeMemoryText(s string) string { return strings.Join(strings.Fields(s), " ") }

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// refreshRepoMemory re-reads a repo's Markdown on demand (POST
// /api/repos/{id}/memory/refresh), so a changed AGENTS.md does not wait for the
// next index run.
func (s *Server) refreshRepoMemory(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, err := memoryRepoID(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.ingestRepoMemory(r.Context(), id); err != nil {
		writeRepoError(w, err)
		return
	}
	rows, err := queryRepoMemory(r.Context(), pg, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repo_id": id, "count": len(rows)})
}

// listRepoMemory returns the convention rows of one repo (GET
// /api/repos/{id}/memory).
func (s *Server) listRepoMemory(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, err := memoryRepoID(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	repo, err := pg.RepoByID(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if repo == nil {
		writeRepoError(w, db.ErrRepoNotFound)
		return
	}
	rows, err := queryRepoMemory(r.Context(), pg, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"memory": rows})
}

func memoryRepoID(r *http.Request) (int64, error) {
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		return 0, errors.New("repo id must be a positive integer")
	}
	return id, nil
}

func queryRepoMemory(ctx context.Context, pg *db.DB, repoID int64) ([]repoMemoryRow, error) {
	rows, err := pg.QueryContext(ctx,
		`SELECT id, kind, text, source, confidence FROM project_memory WHERE repo_id=$1 ORDER BY id`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []repoMemoryRow{}
	for rows.Next() {
		var row repoMemoryRow
		if err := rows.Scan(&row.ID, &row.Kind, &row.Text, &row.Source, &row.Confidence); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
