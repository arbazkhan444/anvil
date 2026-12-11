package server

// Repo browsing reads the code index without walking the tree again:
// GET /api/repos/{id}/map returns the counts, packages, files and a symbol
// preview for one repo, and GET /api/code/entities searches the indexed
// entities. Both are read-only views over code_entities; an empty index is a
// valid answer, not an error.

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/arbaz-wft/anvil/db"
)

const (
	repoMapPackageLimit  = 200
	repoMapSymbolLimit   = 2000
	repoMapFileLimit     = 500
	repoMapSymbolPreview = 100
	repoMapFileCap       = 300

	codeSearchDefaultLimit = 20
	codeSearchMaxLimit     = 100
	codeSearchMaxQuery     = 200
)

// browseEntityKinds is the set the search endpoint accepts as a kind filter.
// It mirrors the DB's entity kinds; the constants keep the two from drifting.
var browseEntityKinds = map[string]bool{
	db.CodeEntityFile:      true,
	db.CodeEntitySymbol:    true,
	db.CodeEntityPackage:   true,
	db.CodeEntityTest:      true,
	db.CodeEntityRoute:     true,
	db.CodeEntityComponent: true,
	db.CodeEntityModule:    true,
}

type repoMapIndex struct {
	Status    string          `json:"status"`
	IndexedAt *time.Time      `json:"indexed_at"`
	Stats     json.RawMessage `json:"stats"`
}

type repoMapPackage struct {
	Path     string `json:"path"`
	Language string `json:"language"`
}

type repoMapFile struct {
	Path     string `json:"path"`
	Language string `json:"language"`
	Symbols  int    `json:"symbols"`
}

type repoMapSymbol struct {
	Symbol string `json:"symbol"`
	Kind   string `json:"kind"`
	Path   string `json:"path"`
	Line   int    `json:"line"`
}

type repoMapResponse struct {
	RepoID   int64            `json:"repo_id"`
	Index    repoMapIndex     `json:"index"`
	Counts   map[string]int   `json:"counts"`
	Packages []repoMapPackage `json:"packages"`
	Files    []repoMapFile    `json:"files"`
	Symbols  []repoMapSymbol  `json:"symbols"`
}

// emptyIndexStats normalizes the DB's empty-stats sentinel to nil so the map
// reports "never indexed" as null rather than an empty object.
func emptyIndexStats(raw json.RawMessage) json.RawMessage {
	switch strings.TrimSpace(string(raw)) {
	case "", "{}", "null":
		return nil
	}
	return raw
}

// repoMap GET /api/repos/{id}/map
func (s *Server) repoMap(w http.ResponseWriter, r *http.Request) {
	ref, ok := repoRef(r)
	if !ok {
		writeErr(w, http.StatusNotFound, "repo not found")
		return
	}
	pg := s.pg(w)
	if pg == nil {
		return
	}
	repo, err := s.repoByRef(r.Context(), pg, ref)
	if err != nil {
		writeRepoError(w, err)
		return
	}
	if repo == nil {
		writeErr(w, http.StatusNotFound, "repo not found")
		return
	}

	counts, err := pg.RepoEntityCounts(r.Context(), repo.ID)
	if err != nil {
		writeRepoError(w, err)
		return
	}
	status, indexedAt, stats, err := pg.RepoIndexState(r.Context(), repo.ID)
	if err != nil {
		writeRepoError(w, err)
		return
	}

	pkgRows, err := pg.RepoEntities(r.Context(), repo.ID, db.CodeEntityPackage, repoMapPackageLimit)
	if err != nil {
		writeRepoError(w, err)
		return
	}
	packages := make([]repoMapPackage, 0, len(pkgRows))
	for _, e := range pkgRows {
		packages = append(packages, repoMapPackage{Path: e.Path, Language: e.Language})
	}
	sort.Slice(packages, func(i, j int) bool { return packages[i].Path < packages[j].Path })

	symbolRows, err := pg.RepoEntities(r.Context(), repo.ID, db.CodeEntitySymbol, repoMapSymbolLimit)
	if err != nil {
		writeRepoError(w, err)
		return
	}
	fileRows, err := pg.RepoEntities(r.Context(), repo.ID, db.CodeEntityFile, repoMapFileLimit)
	if err != nil {
		writeRepoError(w, err)
		return
	}
	fileLanguage := make(map[string]string, len(fileRows))
	for _, e := range fileRows {
		fileLanguage[e.Path] = e.Language
	}

	// Group the symbol rows by path. The map tracks the first symbol language
	// seen per path, which is the fallback when the file row has none.
	perPath := make(map[string]int, len(fileRows))
	symbolLanguage := make(map[string]string)
	for _, e := range symbolRows {
		perPath[e.Path]++
		if _, ok := symbolLanguage[e.Path]; !ok && e.Language != "" {
			symbolLanguage[e.Path] = e.Language
		}
	}
	files := make([]repoMapFile, 0, len(perPath))
	for p, n := range perPath {
		lang := fileLanguage[p]
		if lang == "" {
			lang = symbolLanguage[p]
		}
		files = append(files, repoMapFile{Path: p, Language: lang, Symbols: n})
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].Symbols != files[j].Symbols {
			return files[i].Symbols > files[j].Symbols
		}
		return files[i].Path < files[j].Path
	})
	if len(files) > repoMapFileCap {
		files = files[:repoMapFileCap]
	}

	preview := symbolRows
	if len(preview) > repoMapSymbolPreview {
		preview = preview[:repoMapSymbolPreview]
	}
	symbols := make([]repoMapSymbol, 0, len(preview))
	for _, e := range preview {
		symbols = append(symbols, repoMapSymbol{Symbol: e.Symbol, Kind: e.Kind, Path: e.Path, Line: e.Line})
	}

	if counts == nil {
		counts = map[string]int{}
	}
	writeJSON(w, http.StatusOK, repoMapResponse{
		RepoID: repo.ID,
		Index: repoMapIndex{
			Status:    status,
			IndexedAt: indexedAt,
			Stats:     emptyIndexStats(stats),
		},
		Counts:   counts,
		Packages: packages,
		Files:    files,
		Symbols:  symbols,
	})
}

type codeEntitySearchResult struct {
	Symbol   string `json:"symbol"`
	Kind     string `json:"kind"`
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Language string `json:"language"`
}

// searchCodeEntities GET /api/code/entities
func (s *Server) searchCodeEntities(w http.ResponseWriter, r *http.Request) {
	params := r.URL.Query()

	repoID, err := strconv.ParseInt(strings.TrimSpace(params.Get("repo_id")), 10, 64)
	if err != nil || repoID <= 0 {
		writeErr(w, http.StatusBadRequest, "repo_id must be a positive integer")
		return
	}
	query := strings.TrimSpace(params.Get("q"))
	if n := utf8.RuneCountInString(query); n == 0 || n > codeSearchMaxQuery {
		writeErr(w, http.StatusBadRequest, "q must be between 1 and 200 characters")
		return
	}
	kind := strings.TrimSpace(params.Get("kind"))
	if kind != "" && !browseEntityKinds[kind] {
		writeErr(w, http.StatusBadRequest, "kind must be one of file, symbol, package, test, route, component, module")
		return
	}
	limit := codeSearchDefaultLimit
	if raw := strings.TrimSpace(params.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > codeSearchMaxLimit {
			writeErr(w, http.StatusBadRequest, "limit must be between 1 and 100")
			return
		}
		limit = n
	}

	pg := s.pg(w)
	if pg == nil {
		return
	}
	repo, err := pg.RepoByID(r.Context(), repoID)
	if err != nil {
		writeRepoError(w, err)
		return
	}
	if repo == nil {
		writeErr(w, http.StatusNotFound, "repo not found")
		return
	}

	// A kind filter is applied after the DB query, so fetch the largest page
	// the query supports and trim to limit. Without a filter the DB limit is
	// already exact.
	fetch := limit
	if kind != "" {
		fetch = codeSearchMaxLimit
	}
	hits, err := pg.SearchCodeEntities(r.Context(), repoID, query, fetch)
	if err != nil {
		writeRepoError(w, err)
		return
	}
	results := make([]codeEntitySearchResult, 0, min(limit, len(hits)))
	for _, e := range hits {
		if kind != "" && e.Kind != kind {
			continue
		}
		results = append(results, codeEntitySearchResult{
			Symbol:   e.Symbol,
			Kind:     e.Kind,
			Path:     e.Path,
			Line:     e.Line,
			Language: e.Language,
		})
		if len(results) == limit {
			break
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}
