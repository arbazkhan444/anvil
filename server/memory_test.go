package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arbaz-wft/anvil/db"
)

func TestMemoryExtractConventionLines(t *testing.T) {
	doc := `# House rules

Some prose that must not become a memory row.

- Always run gofmt before committing.
- Never commit secrets.
- Prefer table tests over long fixtures.
- This sentence has no keyword at all.
- The user profile lives here.
- Use tabs, not spaces.
* Conventional commits are required.
1. Lint the package you touched.

### Testing

- **Do not** edit generated files.
- Always run gofmt before committing.
`
	rows := extractConventionLines("AGENTS.md", doc)

	want := map[string]string{
		"House rules":                            "AGENTS.md:1",
		"Always run gofmt before committing.":    "AGENTS.md:5",
		"Never commit secrets.":                  "AGENTS.md:6",
		"Prefer table tests over long fixtures.": "AGENTS.md:7",
		"Use tabs, not spaces.":                  "AGENTS.md:10",
		"Conventional commits are required.":     "AGENTS.md:11",
		"Lint the package you touched.":          "AGENTS.md:12",
		"Testing":                                "AGENTS.md:14",
		"**Do not** edit generated files.":       "AGENTS.md:16",
	}
	got := make(map[string]string, len(rows))
	for _, row := range rows {
		if row.Kind != repoMemoryKind || row.Confidence != repoMemoryConfident {
			t.Fatalf("row %+v: kind/confidence not the memory defaults", row)
		}
		got[row.Text] = row.Source
	}
	for text, source := range want {
		if got[text] != source {
			t.Errorf("want %q at %s, got %q (all rows: %v)", text, source, got[text], got)
		}
	}
	if _, ok := got["This sentence has no keyword at all."]; ok {
		t.Error("a plain bullet without a rule keyword was extracted")
	}
	if _, ok := got["The user profile lives here."]; ok {
		t.Error(`"user" matched the "use " keyword`)
	}
	count := 0
	for _, row := range rows {
		if row.Text == "Always run gofmt before committing." {
			count++
		}
	}
	if count != 1 {
		t.Errorf("duplicate rule extracted %d times, want 1", count)
	}
}

func TestMemoryExtractCapsTextAndRows(t *testing.T) {
	long := "- Always " + strings.Repeat("x", 400) + "."
	if rows := extractConventionLines("AGENTS.md", long); len(rows) != 1 {
		t.Fatalf("long rule rows = %d, want 1", len(rows))
	} else if n := len([]rune(rows[0].Text)); n != repoMemoryMaxText {
		t.Errorf("long rule text = %d runes, want %d", n, repoMemoryMaxText)
	}

	var b strings.Builder
	for i := range repoMemoryMaxRows + 20 {
		fmt.Fprintf(&b, "- Always follow rule %d.\n", i)
	}
	if rows := extractConventionLines("AGENTS.md", b.String()); len(rows) != repoMemoryMaxRows {
		t.Errorf("cap = %d rows, want %d", len(rows), repoMemoryMaxRows)
	}
}

func TestRepoMemoryCandidates(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"AGENTS.md", "CLAUDE.md", "CONTRIBUTING.md", "README.md"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("# "+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write := func(rel string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("# doc"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("docs/one.md")
	write("docs/a/two.md")
	write("docs/a/b/three.md")
	write("docs/a/b/c/four.md") // depth 4: excluded
	write("docs/a/nested.txt")  // not Markdown
	if err := os.Symlink(filepath.Join(root, "AGENTS.md"), filepath.Join(root, "docs", "linked.md")); err != nil {
		t.Fatal(err)
	}

	got := repoMemoryCandidates(root)
	want := []string{
		"AGENTS.md", "CLAUDE.md", "CONTRIBUTING.md", "README.md",
		"docs/a/b/three.md", "docs/a/two.md", "docs/one.md",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("candidates = %v, want %v (symlinks, depth>3 and non-.md must be skipped)", got, want)
	}
}

func TestMemoryRepoIDValidation(t *testing.T) {
	for _, tc := range []struct {
		path string
		ok   bool
	}{
		{"/api/repos/7/memory", true},
		{"/api/repos/0/memory", false},
		{"/api/repos/-3/memory", false},
		{"/api/repos/abc/memory", false},
	} {
		r := httptest.NewRequest(http.MethodGet, tc.path, nil)
		mux := http.NewServeMux()
		var got int64
		mux.HandleFunc("GET /api/repos/{id}/memory", func(_ http.ResponseWriter, req *http.Request) {
			id, err := memoryRepoID(req)
			if err != nil {
				if tc.ok {
					t.Errorf("%s: unexpected error %v", tc.path, err)
				}
				got = -1
				return
			}
			got = id
		})
		mux.ServeHTTP(httptest.NewRecorder(), r)
		if tc.ok && got <= 0 {
			t.Errorf("%s: id = %d, want positive", tc.path, got)
		}
		if !tc.ok && got != -1 {
			t.Errorf("%s: invalid id was accepted", tc.path)
		}
	}
}

// Without PostgreSQL the handlers fail closed before touching anything.
func TestMemoryHandlersWithoutDatabase(t *testing.T) {
	s := &Server{m: &Manager{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/repos/{id}/memory", s.listRepoMemory)
	mux.HandleFunc("POST /api/repos/{id}/memory/refresh", s.refreshRepoMemory)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/repos/1/memory"},
		{http.MethodPost, "/api/repos/1/memory/refresh"},
	} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s = %d, want 503", tc.method, tc.path, w.Code)
		}
	}
}

func TestRepoMemoryRoundTripPG(t *testing.T) {
	skipWithoutDSN(t)
	dsn, _, err := db.DSN()
	if err != nil {
		db.SkipPGUnavailable(t, err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		db.SkipPGUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	var hasTable bool
	if err := d.QueryRow(`SELECT to_regclass('public.project_memory') IS NOT NULL`).Scan(&hasTable); err != nil {
		t.Fatalf("project_memory probe: %v", err)
	}
	if !hasTable {
		t.Skip("project_memory migration not applied")
	}

	ctx := context.Background()
	root := t.TempDir()
	repo, err := d.CreateRepo(ctx, db.NewRepo{
		Name:     fmt.Sprintf("memory-%d", time.Now().UnixNano()),
		HostPath: root,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM project_memory WHERE repo_id=$1`, repo.ID)
		_, _ = d.DeleteRepo(ctx, repo.ID)
	})

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("AGENTS.md", "# House rules\n\n- Always run gofmt.\n- Never commit secrets.\n")
	writeFile("README.md", "# Readme\n")
	writeFile("docs/guides/testing.md", "- Prefer table tests.\n")
	writeFile("docs/a/b/c/too-deep.md", "- Always deep rule.\n")

	s := &Server{m: &Manager{pg: d}}
	if err := s.ingestRepoMemory(ctx, repo.ID); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	rows, err := queryRepoMemory(ctx, d, repo.ID)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	byText := map[string]repoMemoryRow{}
	for _, row := range rows {
		byText[row.Text] = row
	}
	for text, source := range map[string]string{
		"House rules":           "AGENTS.md:1",
		"Always run gofmt.":     "AGENTS.md:3",
		"Never commit secrets.": "AGENTS.md:4",
		"Readme":                "README.md:1",
		"Prefer table tests.":   "docs/guides/testing.md:1",
	} {
		if got, ok := byText[text]; !ok {
			t.Errorf("missing row %q", text)
		} else if got.Source != source || got.Kind != repoMemoryKind || got.Confidence != repoMemoryConfident || got.ID <= 0 {
			t.Errorf("row %q = %+v, want source %s with id/kind/confidence", text, got, source)
		}
	}
	if _, ok := byText["Always deep rule."]; ok {
		t.Error("a docs file deeper than the limit was ingested")
	}

	// A refresh replaces the previous rows instead of appending them.
	writeFile("AGENTS.md", "# Only rule\n- Must run tests.\n")
	if err := s.ingestRepoMemory(ctx, repo.ID); err != nil {
		t.Fatalf("re-ingest: %v", err)
	}
	rows, err = queryRepoMemory(ctx, d, repo.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Fatalf("rows after replace = %d, want 4: %+v", len(rows), rows)
	}
	for _, row := range rows {
		if row.Text == "Never commit secrets." {
			t.Fatal("old row survived the replacement")
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/repos/{id}/memory", s.listRepoMemory)
	mux.HandleFunc("POST /api/repos/{id}/memory/refresh", s.refreshRepoMemory)
	call := func(method, path string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w
	}

	w := call(http.MethodGet, fmt.Sprintf("/api/repos/%d/memory", repo.ID))
	if w.Code != http.StatusOK {
		t.Fatalf("list = %d %s", w.Code, w.Body.String())
	}
	var list struct {
		Memory []repoMemoryRow `json:"memory"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Memory) != 4 {
		t.Fatalf("list memory = %d rows, want 4", len(list.Memory))
	}

	if w := call(http.MethodPost, fmt.Sprintf("/api/repos/%d/memory/refresh", repo.ID)); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), `"count":4`) {
		t.Fatalf("refresh = %d %s", w.Code, w.Body.String())
	}
	if w := call(http.MethodGet, "/api/repos/abc/memory"); w.Code != http.StatusBadRequest {
		t.Errorf("invalid id = %d, want 400", w.Code)
	}
	if w := call(http.MethodGet, fmt.Sprintf("/api/repos/%d/memory", repo.ID+1_000_000)); w.Code != http.StatusNotFound {
		t.Errorf("missing repo = %d, want 404", w.Code)
	}
}
