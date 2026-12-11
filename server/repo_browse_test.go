package server

// Tests for the repo map and entity search endpoints (repo_browse.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/arbaz-wft/anvil/db"
)

func repoMapRequest(t *testing.T, s *Server, id string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/repos/"+id+"/map", nil)
	if id != "" {
		req.SetPathValue("id", id)
	}
	rec := httptest.NewRecorder()
	s.repoMap(rec, req)
	return rec
}

func codeEntitiesRequest(t *testing.T, s *Server, params url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/code/entities?"+params.Encode(), nil)
	rec := httptest.NewRecorder()
	s.searchCodeEntities(rec, req)
	return rec
}

func TestRepoMapAPIRequiresStore(t *testing.T) {
	s := &Server{m: &Manager{}}
	if rec := repoMapRequest(t, s, "1"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("map with no store = %d %s, want 503", rec.Code, rec.Body)
	}
	// A missing path id is a bad reference and needs no store.
	if rec := repoMapRequest(t, s, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("map without id = %d %s, want 404", rec.Code, rec.Body)
	}
}

func TestCodeEntitiesAPIRequiresStore(t *testing.T) {
	s := &Server{m: &Manager{}}
	rec := codeEntitiesRequest(t, s, url.Values{"repo_id": {"1"}, "q": {"hello"}})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("search with no store = %d %s, want 503", rec.Code, rec.Body)
	}
}

func TestCodeEntitiesAPIValidation(t *testing.T) {
	s := &Server{m: &Manager{}}
	cases := []struct {
		name   string
		params url.Values
	}{
		{"missing repo_id", url.Values{"q": {"x"}}},
		{"non-numeric repo_id", url.Values{"repo_id": {"abc"}, "q": {"x"}}},
		{"zero repo_id", url.Values{"repo_id": {"0"}, "q": {"x"}}},
		{"negative repo_id", url.Values{"repo_id": {"-3"}, "q": {"x"}}},
		{"missing q", url.Values{"repo_id": {"1"}}},
		{"blank q", url.Values{"repo_id": {"1"}, "q": {"   "}}},
		{"q too long", url.Values{"repo_id": {"1"}, "q": {strings.Repeat("a", 201)}}},
		{"unknown kind", url.Values{"repo_id": {"1"}, "q": {"x"}, "kind": {"bogus"}}},
		{"zero limit", url.Values{"repo_id": {"1"}, "q": {"x"}, "limit": {"0"}}},
		{"limit too high", url.Values{"repo_id": {"1"}, "q": {"x"}, "limit": {"101"}}},
		{"non-numeric limit", url.Values{"repo_id": {"1"}, "q": {"x"}, "limit": {"nope"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := codeEntitiesRequest(t, s, c.params)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("search %v = %d %s, want 400", c.params, rec.Code, rec.Body)
			}
		})
	}
	// A 200-rune query is accepted, so validation reaches the store check.
	if rec := codeEntitiesRequest(t, s, url.Values{
		"repo_id": {"1"}, "q": {strings.Repeat("a", 200)}, "limit": {"100"}, "kind": {"symbol"},
	}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("max-length valid search = %d %s, want 503 from the store check", rec.Code, rec.Body)
	}
}

// repoBrowseFixture seeds one repo with entities across paths and kinds.
func repoBrowseFixture(t *testing.T, m *Manager) *db.Repo {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("repo-browse-%d", time.Now().UnixNano())
	repo, err := m.pg.CreateRepo(ctx, db.NewRepo{Name: name, HostPath: t.TempDir()})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	t.Cleanup(func() { _, _ = m.pg.DeleteRepo(context.Background(), repo.ID) })

	seed := func(path, digest, language string, ents ...db.NewCodeEntity) {
		t.Helper()
		if err := m.pg.ReplaceFileIndex(ctx, repo.ID, path, digest, language, ents, nil); err != nil {
			t.Fatalf("ReplaceFileIndex(%s): %v", path, err)
		}
	}
	sym := func(name string, line int, language string) db.NewCodeEntity {
		return db.NewCodeEntity{Kind: db.CodeEntitySymbol, Symbol: name, Line: line, Language: language}
	}
	seed("pkg/a.go", "d1", "go",
		sym("Alpha", 10, "golang"),
		sym("Beta", 20, "golang"),
	)
	seed("pkg/b.ts", "d2", "typescript", sym("Gamma", 5, "typescript"))
	// The file row has no language, so the symbol language is the fallback.
	seed("pkg/c.py", "d3", "",
		sym("Pick1", 1, "python"),
		sym("Pick2", 2, "python"),
		sym("Pick3", 3, "python"),
	)
	seed("pkg/a_test.go", "d4", "go",
		db.NewCodeEntity{Kind: db.CodeEntityTest, Symbol: "TestAlpha", Line: 3, Language: "go"},
	)
	seed("pkg/package.json", "d5", "",
		db.NewCodeEntity{Kind: db.CodeEntityPackage, Path: "pkg", Symbol: "example.test/pkg", Language: "go"},
		db.NewCodeEntity{Kind: db.CodeEntityPackage, Path: ".", Symbol: "example.test", Language: "go"},
	)
	return repo
}

func getRepoMap(t *testing.T, s *Server, id int64) repoMapResponse {
	t.Helper()
	rec := repoMapRequest(t, s, fmt.Sprint(id))
	if rec.Code != http.StatusOK {
		t.Fatalf("map = %d %s, want 200", rec.Code, rec.Body)
	}
	var resp repoMapResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("map body = %s (%v)", rec.Body, err)
	}
	return resp
}

func TestRepoMapAPIPG(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		db.SkipPGUnavailable(t, err)
	}
	defer m.Close()
	s := &Server{m: m, ctx: t.Context()}
	repo := repoBrowseFixture(t, m)

	t.Run("empty index", func(t *testing.T) {
		empty, err := m.pg.CreateRepo(context.Background(), db.NewRepo{
			Name:     fmt.Sprintf("repo-browse-empty-%d", time.Now().UnixNano()),
			HostPath: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("CreateRepo: %v", err)
		}
		t.Cleanup(func() { _, _ = m.pg.DeleteRepo(context.Background(), empty.ID) })

		resp := getRepoMap(t, s, empty.ID)
		if resp.RepoID != empty.ID || resp.Index.Status != db.IndexStatusNever {
			t.Fatalf("empty map = %+v, want the repo id and status never", resp)
		}
		if got := strings.TrimSpace(string(resp.Index.Stats)); got != "" && got != "null" {
			t.Fatalf("empty map stats = %s, want null", resp.Index.Stats)
		}
		if len(resp.Counts) != 0 {
			t.Fatalf("empty map counts = %v, want none", resp.Counts)
		}
		if resp.Packages == nil || resp.Files == nil || resp.Symbols == nil {
			t.Fatalf("empty map arrays = %+v, want empty arrays not null", resp)
		}
		if len(resp.Packages)+len(resp.Files)+len(resp.Symbols) != 0 {
			t.Fatalf("empty map has content: %+v", resp)
		}
	})

	t.Run("seeded index", func(t *testing.T) {
		stats := json.RawMessage(`{"files":5,"symbols":6,"edges":0,"duration_ms":12}`)
		if err := m.pg.SetRepoIndexState(context.Background(), repo.ID, db.IndexStatusDone, stats); err != nil {
			t.Fatalf("SetRepoIndexState: %v", err)
		}
		resp := getRepoMap(t, s, repo.ID)
		if resp.RepoID != repo.ID || resp.Index.Status != db.IndexStatusDone {
			t.Fatalf("map = %+v, want the repo id and status done", resp)
		}
		if resp.Index.IndexedAt == nil {
			t.Fatal("map has no indexed_at after a done run")
		}
		var got db.RepoIndexStats
		if err := json.Unmarshal(resp.Index.Stats, &got); err != nil || got.Files != 5 {
			t.Fatalf("map stats = %s (%v), want files 5", resp.Index.Stats, err)
		}

		if resp.Counts[db.CodeEntityFile] != 5 || resp.Counts[db.CodeEntitySymbol] != 6 ||
			resp.Counts[db.CodeEntityTest] != 1 || resp.Counts[db.CodeEntityPackage] != 2 {
			t.Fatalf("map counts = %v, want 5 files, 6 symbols, 1 test, 2 packages", resp.Counts)
		}

		wantPackages := []repoMapPackage{{Path: ".", Language: "go"}, {Path: "pkg", Language: "go"}}
		if len(resp.Packages) != len(wantPackages) ||
			resp.Packages[0] != wantPackages[0] || resp.Packages[1] != wantPackages[1] {
			t.Fatalf("map packages = %+v, want %+v sorted by path", resp.Packages, wantPackages)
		}

		wantFiles := []repoMapFile{
			{Path: "pkg/c.py", Language: "python", Symbols: 3},
			{Path: "pkg/a.go", Language: "go", Symbols: 2},
			{Path: "pkg/b.ts", Language: "typescript", Symbols: 1},
		}
		if len(resp.Files) != len(wantFiles) {
			t.Fatalf("map files = %+v, want %+v", resp.Files, wantFiles)
		}
		for i, want := range wantFiles {
			if resp.Files[i] != want {
				t.Fatalf("map files[%d] = %+v, want %+v", i, resp.Files[i], want)
			}
		}

		if len(resp.Symbols) != 6 {
			t.Fatalf("map symbols = %d, want the 6 symbol rows: %+v", len(resp.Symbols), resp.Symbols)
		}
		first := resp.Symbols[0]
		if first != (repoMapSymbol{Symbol: "Alpha", Kind: db.CodeEntitySymbol, Path: "pkg/a.go", Line: 10}) {
			t.Fatalf("map symbols[0] = %+v, want Alpha in pkg/a.go line 10", first)
		}
		for _, sym := range resp.Symbols {
			if sym.Symbol == "TestAlpha" {
				t.Fatalf("map symbols include the test entity: %+v", resp.Symbols)
			}
		}
	})

	t.Run("missing repo", func(t *testing.T) {
		if rec := repoMapRequest(t, s, "999999999"); rec.Code != http.StatusNotFound {
			t.Fatalf("map missing repo = %d %s, want 404", rec.Code, rec.Body)
		}
	})
}

func searchResults(t *testing.T, s *Server, repoID int64, q url.Values) []codeEntitySearchResult {
	t.Helper()
	q.Set("repo_id", fmt.Sprint(repoID))
	rec := codeEntitiesRequest(t, s, q)
	if rec.Code != http.StatusOK {
		t.Fatalf("search %v = %d %s, want 200", q, rec.Code, rec.Body)
	}
	var resp struct {
		Results []codeEntitySearchResult `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("search body = %s (%v)", rec.Body, err)
	}
	return resp.Results
}

func TestCodeEntitiesAPIPG(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		db.SkipPGUnavailable(t, err)
	}
	defer m.Close()
	s := &Server{m: m, ctx: t.Context()}
	repo := repoBrowseFixture(t, m)

	t.Run("symbols first", func(t *testing.T) {
		got := searchResults(t, s, repo.ID, url.Values{"q": {"alpha"}})
		if len(got) != 2 {
			t.Fatalf("search alpha = %+v, want the symbol and the test", got)
		}
		if got[0].Symbol != "Alpha" || got[0].Kind != db.CodeEntitySymbol || got[0].Path != "pkg/a.go" ||
			got[0].Line != 10 || got[0].Language != "golang" {
			t.Fatalf("search alpha[0] = %+v, want the Alpha symbol", got[0])
		}
		if got[1].Symbol != "TestAlpha" || got[1].Kind != db.CodeEntityTest {
			t.Fatalf("search alpha[1] = %+v, want the TestAlpha test", got[1])
		}
	})

	t.Run("kind filter", func(t *testing.T) {
		got := searchResults(t, s, repo.ID, url.Values{"q": {"alpha"}, "kind": {db.CodeEntitySymbol}})
		if len(got) != 1 || got[0].Symbol != "Alpha" {
			t.Fatalf("kind=symbol = %+v, want only Alpha", got)
		}
		got = searchResults(t, s, repo.ID, url.Values{"q": {"alpha"}, "kind": {db.CodeEntityTest}})
		if len(got) != 1 || got[0].Symbol != "TestAlpha" {
			t.Fatalf("kind=test = %+v, want only TestAlpha", got)
		}
	})

	t.Run("limit", func(t *testing.T) {
		got := searchResults(t, s, repo.ID, url.Values{"q": {"Pick"}, "limit": {"2"}})
		if len(got) != 2 || got[0].Symbol != "Pick1" || got[1].Symbol != "Pick2" {
			t.Fatalf("limit 2 = %+v, want Pick1 and Pick2", got)
		}
		got = searchResults(t, s, repo.ID, url.Values{"q": {"Pick"}, "kind": {db.CodeEntitySymbol}, "limit": {"2"}})
		if len(got) != 2 {
			t.Fatalf("kind filter with limit 2 = %+v, want 2 results", got)
		}
	})

	t.Run("empty result", func(t *testing.T) {
		q := url.Values{"repo_id": {fmt.Sprint(repo.ID)}, "q": {"zzz-no-match"}}
		rec := codeEntitiesRequest(t, s, q)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"results":[]`) {
			t.Fatalf("empty search = %d %s, want an empty results array", rec.Code, rec.Body)
		}
	})

	t.Run("missing repo", func(t *testing.T) {
		rec := codeEntitiesRequest(t, s, url.Values{"repo_id": {"999999999"}, "q": {"x"}})
		if rec.Code != http.StatusNotFound {
			t.Fatalf("search missing repo = %d %s, want 404", rec.Code, rec.Body)
		}
	})
}
