package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/arbaz-wft/anvil/db"
)

// --- pure logic ---

// TestRepoMapClampRange pins the shared count clamp used by repo_map and
// symbol_search: zero/negative = default, explicit values clamped to bounds.
func TestRepoMapClampRange(t *testing.T) {
	cases := []struct{ in, def, lo, hi, want int }{
		{0, 20, 1, 50, 20},
		{-5, 20, 1, 50, 20},
		{1, 20, 1, 50, 1},
		{999, 20, 1, 50, 50},
		{3, 20, 1, 50, 3},
	}
	for _, tc := range cases {
		if got := clampToolRange(tc.in, tc.def, tc.lo, tc.hi); got != tc.want {
			t.Errorf("clampToolRange(%d, %d, %d, %d) = %d, want %d", tc.in, tc.def, tc.lo, tc.hi, got, tc.want)
		}
	}
}

// TestRepoMapNoCheckout: with no task context at all (nil DB), both tools refuse
// with the model-facing message instead of panicking.
func TestRepoMapNoCheckout(t *testing.T) {
	ts := NewToolSet(nil, "code_worker")

	res := callGuardTool(t, ts.repoMapTool(), `{}`)
	if !res.IsError || !strings.Contains(res.Flatten(), "no repo checkout for this task") {
		t.Fatalf("repo_map no-checkout = %v %q", res.IsError, res.Flatten())
	}

	res = callGuardTool(t, ts.symbolSearchTool(), `{"query":"Run"}`)
	if !res.IsError || !strings.Contains(res.Flatten(), "no repo checkout for this task") {
		t.Fatalf("symbol_search no-checkout = %v %q", res.IsError, res.Flatten())
	}

	// Input validation runs before the repository lookup.
	res = callGuardTool(t, ts.symbolSearchTool(), `{"query":"   "}`)
	if !res.IsError || !strings.Contains(res.Flatten(), "query is required") {
		t.Fatalf("symbol_search blank query = %v %q", res.IsError, res.Flatten())
	}
	res = callGuardTool(t, ts.symbolSearchTool(), `{"query":"`+strings.Repeat("a", symbolSearchMaxChars+1)+`"}`)
	if !res.IsError || !strings.Contains(res.Flatten(), "200 characters or fewer") {
		t.Fatalf("symbol_search long query = %v %q", res.IsError, res.Flatten())
	}
}

// TestRepoMapSchema pins the published schemas: repo_map has only the optional
// max_symbols bound, symbol_search requires the query.
func TestRepoMapSchema(t *testing.T) {
	ts := NewToolSet(nil, "code_worker")
	repoSchema := ts.repoMapTool().InputSchema()
	props, _ := repoSchema["properties"].(map[string]any)
	if _, ok := props["max_symbols"]; !ok {
		t.Fatalf("repo_map schema properties = %v, want max_symbols", props)
	}
	if _, ok := repoSchema["required"]; ok {
		t.Fatalf("repo_map schema must not require arguments: %v", repoSchema["required"])
	}
	searchSchema := ts.symbolSearchTool().InputSchema()
	req, _ := searchSchema["required"].([]string)
	if len(req) != 1 || req[0] != "query" {
		t.Fatalf("symbol_search required = %v, want [query]", searchSchema["required"])
	}
}

// --- Postgres-backed tests ---

// seedCodeIndex writes one package, three symbols and a done state for repoID.
func seedCodeIndex(t *testing.T, d *db.DB, repoID int64, status string) {
	t.Helper()
	ctx := context.Background()
	if err := d.ReplaceFileIndex(ctx, repoID, "src/main.go", "d1", "go", []db.NewCodeEntity{
		{Kind: db.CodeEntityPackage, Path: "src", Symbol: "main", Language: "go"},
		{Kind: db.CodeEntitySymbol, Path: "src/main.go", Symbol: "Run", Language: "go", Line: 10},
		{Kind: db.CodeEntitySymbol, Path: "src/main.go", Symbol: "Stop", Language: "go", Line: 20},
		{Kind: db.CodeEntitySymbol, Path: "src/main.go", Symbol: "StartServer", Language: "go", Line: 30},
	}, []db.NewCodeEdge{
		{FromPath: "src/main.go", Kind: "imports", ToRef: "fmt", Line: 3},
		{FromPath: "src/main.go", Kind: "calls", ToRef: "Run", Line: 11},
	}); err != nil {
		t.Fatalf("ReplaceFileIndex: %v", err)
	}
	stats, err := json.Marshal(db.RepoIndexStats{Files: 1, Symbols: 3, Edges: 0, DurationMS: 7})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetRepoIndexState(ctx, repoID, status, stats); err != nil {
		t.Fatalf("SetRepoIndexState: %v", err)
	}
}

// indexTestTask creates a task with the given domain and (when repo is set) its
// checkout. Separate from checksTestTask because that helper cannot set the
// domain the prefetch gates on.
func indexTestTask(t *testing.T, d *db.DB, repo *db.Repo, domain, head string) *db.Task {
	t.Helper()
	task, err := d.CreateTaskWithOptions("index task", "use the repo map", db.TaskCreateOptions{Domain: domain})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	if repo != nil {
		taskID := fmt.Sprint(task.ID)
		if _, err := d.CreateCheckout(context.Background(), db.NewCheckout{
			RepoID: repo.ID, TaskID: taskID, Path: "/tmp/tasks/" + taskID,
			Branch: "anvil/" + taskID, BaseSHA: head, HeadSHA: head,
		}); err != nil {
			t.Fatalf("CreateCheckout: %v", err)
		}
	}
	return task
}

func TestRepoMapPG(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { _ = d.Close() })

	// No checkout: refuse, never invent a repository.
	empty := indexTestTask(t, d, nil, "code", "")
	ts := NewToolSet(d.Exploration(empty.ExplorationID), "code_worker")
	ts.SetTaskID(empty.ID)
	ts.SetDB(d)
	res := callGuardTool(t, ts.repoMapTool(), `{}`)
	if !res.IsError || !strings.Contains(res.Flatten(), "no repo checkout for this task") {
		t.Fatalf("repo_map without checkout = %v %q", res.IsError, res.Flatten())
	}

	// Never-indexed repo: a clear refusal naming the status.
	repo := checksTestRepo(t, d, nil)
	never := indexTestTask(t, d, repo, "code", "abc123")
	ts = NewToolSet(d.Exploration(never.ExplorationID), "code_worker")
	ts.SetTaskID(never.ID)
	ts.SetDB(d)
	res = callGuardTool(t, ts.repoMapTool(), `{}`)
	if !res.IsError || !strings.Contains(res.Flatten(), "repo is not indexed yet (status: never); ask the operator to index it") {
		t.Fatalf("repo_map unindexed = %v %q", res.IsError, res.Flatten())
	}

	// Indexed repo: the map carries status, counts, a symbol sample and conventions.
	seedCodeIndex(t, d, repo.ID, db.IndexStatusDone)
	if _, err := d.Exec(`INSERT INTO project_memory(repo_id, kind, text, source, confidence)
VALUES ($1,'convention','Format with gofmt','AGENTS.md','observed'),($1,'convention','One package per directory','CONTRIBUTING.md','inferred')`, repo.ID); err != nil {
		t.Fatalf("seed project_memory: %v", err)
	}
	task := indexTestTask(t, d, repo, "code", "abc123")
	ts = NewToolSet(d.Exploration(task.ExplorationID), "code_worker")
	ts.SetTaskID(task.ID)
	ts.SetDB(d)

	res = callGuardTool(t, ts.repoMapTool(), `{"max_symbols":2}`)
	if res.IsError {
		t.Fatalf("repo_map: %s", res.Flatten())
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(res.Flatten()), &out); err != nil {
		t.Fatalf("parse repo_map: %v (%s)", err, res.Flatten())
	}
	if got := int(out["repo_id"].(float64)); got != int(repo.ID) {
		t.Fatalf("repo_id = %d, want %d", got, repo.ID)
	}
	index, ok := out["index"].(map[string]any)
	if !ok || index["status"] != db.IndexStatusDone {
		t.Fatalf("index = %v", out["index"])
	}
	stats, _ := index["stats"].(map[string]any)
	if stats["files"] != float64(1) || stats["symbols"] != float64(3) {
		t.Fatalf("index.stats = %v", index["stats"])
	}
	if index["indexed_at"] == nil {
		t.Fatalf("index.indexed_at missing after a done run: %v", index)
	}
	counts, _ := out["counts"].(map[string]any)
	if counts["file"] != float64(1) || counts["symbol"] != float64(3) || counts["package"] != float64(1) {
		t.Fatalf("counts = %v", out["counts"])
	}
	packages, _ := out["packages"].([]any)
	if len(packages) != 1 {
		t.Fatalf("packages = %v", out["packages"])
	}
	pkg, _ := packages[0].(map[string]any)
	if pkg["path"] != "src" || pkg["language"] != "go" {
		t.Fatalf("package = %v", pkg)
	}
	symbols, _ := out["symbols"].([]any)
	if len(symbols) != 2 {
		t.Fatalf("symbols with max_symbols=2 = %v", out["symbols"])
	}
	first, _ := symbols[0].(map[string]any)
	for _, key := range []string{"symbol", "path", "line", "kind"} {
		if _, ok := first[key]; !ok {
			t.Fatalf("symbol entry %v missing %s", first, key)
		}
	}
	conventions, _ := out["conventions"].([]any)
	if len(conventions) != 2 {
		t.Fatalf("conventions = %v", out["conventions"])
	}
	conv, _ := conventions[0].(map[string]any)
	if conv["text"] == "" || conv["source"] == "" {
		t.Fatalf("convention = %v, want text and source", conv)
	}

	// No conventions is an empty list, not a missing key.
	emptyRepo := checksTestRepo(t, d, nil)
	seedCodeIndex(t, d, emptyRepo.ID, db.IndexStatusDone)
	noConv := indexTestTask(t, d, emptyRepo, "code", "abc123")
	ts = NewToolSet(d.Exploration(noConv.ExplorationID), "code_worker")
	ts.SetTaskID(noConv.ID)
	ts.SetDB(d)
	res = callGuardTool(t, ts.repoMapTool(), `{}`)
	var noConvOut map[string]any
	if err := json.Unmarshal([]byte(res.Flatten()), &noConvOut); err != nil {
		t.Fatalf("parse repo_map: %v (%s)", err, res.Flatten())
	}
	if convs, ok := noConvOut["conventions"].([]any); !ok || len(convs) != 0 {
		t.Fatalf("empty conventions = %v", noConvOut["conventions"])
	}
}

func TestSymbolSearchPG(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { _ = d.Close() })

	repo := checksTestRepo(t, d, nil)
	seedCodeIndex(t, d, repo.ID, db.IndexStatusDone)
	task := indexTestTask(t, d, repo, "code", "abc123")
	ts := NewToolSet(d.Exploration(task.ExplorationID), "code_worker")
	ts.SetTaskID(task.ID)
	ts.SetDB(d)

	res := callGuardTool(t, ts.symbolSearchTool(), `{"query":"Run"}`)
	if res.IsError {
		t.Fatalf("symbol_search: %s", res.Flatten())
	}
	var out struct {
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal([]byte(res.Flatten()), &out); err != nil {
		t.Fatalf("parse symbol_search: %v (%s)", err, res.Flatten())
	}
	if len(out.Results) != 1 || out.Results[0]["symbol"] != "Run" {
		t.Fatalf("results = %v, want Run", out.Results)
	}
	if out.Results[0]["path"] != "src/main.go" || out.Results[0]["line"] != float64(10) || out.Results[0]["kind"] != db.CodeEntitySymbol {
		t.Fatalf("row = %v, want file:line and kind", out.Results[0])
	}

	// The limit is applied, and clamping keeps an oversized limit safe.
	res = callGuardTool(t, ts.symbolSearchTool(), `{"query":"o","limit":1}`)
	if err := json.Unmarshal([]byte(res.Flatten()), &out); err != nil {
		t.Fatalf("parse limited symbol_search: %v (%s)", err, res.Flatten())
	}
	if len(out.Results) != 1 {
		t.Fatalf("limit=1 results = %v", out.Results)
	}
	res = callGuardTool(t, ts.symbolSearchTool(), `{"query":"o","limit":999}`)
	if err := json.Unmarshal([]byte(res.Flatten()), &out); err != nil {
		t.Fatalf("parse clamped symbol_search: %v (%s)", err, res.Flatten())
	}
	if len(out.Results) != 3 {
		t.Fatalf("limit=999 results = %d, want all 3", len(out.Results))
	}

	// Empty result set is a plain "no symbols match", not an error.
	res = callGuardTool(t, ts.symbolSearchTool(), `{"query":"zzz-not-in-index"}`)
	if res.IsError || !strings.Contains(res.Flatten(), "no symbols match") {
		t.Fatalf("empty search = %v %q", res.IsError, res.Flatten())
	}
}

// TestCodeIndexPrefetch covers the planner snapshot: a code task on an indexed
// checkout gains code_index + conventions, while a pentest task and an
// unindexed repo gain neither.
func TestCodeIndexPrefetch(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { _ = d.Close() })

	repo := checksTestRepo(t, d, nil)
	seedCodeIndex(t, d, repo.ID, db.IndexStatusDone)
	if _, err := d.Exec(`INSERT INTO project_memory(repo_id, kind, text, source, confidence)
VALUES ($1,'convention','Format with gofmt','AGENTS.md','observed')`, repo.ID); err != nil {
		t.Fatalf("seed project_memory: %v", err)
	}

	codeTask := indexTestTask(t, d, repo, "code", "abc123")
	ts := NewToolSet(d.Exploration(codeTask.ExplorationID), "planner")
	ts.SetTaskID(codeTask.ID)
	ts.SetDB(d)
	overview := ts.graphOverviewDataFor(context.Background(), false)
	ci, ok := overview["code_index"].(map[string]any)
	if !ok {
		t.Fatalf("code_index missing from a code task's overview: keys %v", overviewKeys(overview))
	}
	if ci["status"] != db.IndexStatusDone || ci["files"] != 1 || ci["symbols"] != 3 || ci["edges"] != 0 {
		t.Fatalf("code_index = %v", ci)
	}
	if _, ok := ci["indexed_at"]; !ok {
		t.Fatalf("code_index.indexed_at missing: %v", ci)
	}
	convs, ok := overview["conventions"].([]map[string]any)
	if !ok || len(convs) != 1 || convs[0]["text"] != "Format with gofmt" || convs[0]["source"] != "AGENTS.md" {
		t.Fatalf("conventions = %v", overview["conventions"])
	}

	// Pentest domain on the same checkout: the code-index block is not added.
	pentestTask := indexTestTask(t, d, repo, "pentest", "abc123")
	pts := NewToolSet(d.Exploration(pentestTask.ExplorationID), "planner")
	pts.SetTaskID(pentestTask.ID)
	pts.SetDB(d)
	poverview := pts.graphOverviewDataFor(context.Background(), false)
	if _, ok := poverview["code_index"]; ok {
		t.Fatalf("pentest overview carries code_index: %v", poverview["code_index"])
	}
	if _, ok := poverview["conventions"]; ok {
		t.Fatalf("pentest overview carries conventions: %v", poverview["conventions"])
	}

	// Code task whose repo is not indexed: no code_index.
	queuedRepo := checksTestRepo(t, d, nil)
	seedCodeIndex(t, d, queuedRepo.ID, db.IndexStatusQueued)
	queuedTask := indexTestTask(t, d, queuedRepo, "code", "abc123")
	qts := NewToolSet(d.Exploration(queuedTask.ExplorationID), "planner")
	qts.SetTaskID(queuedTask.ID)
	qts.SetDB(d)
	qoverview := qts.graphOverviewDataFor(context.Background(), false)
	if _, ok := qoverview["code_index"]; ok {
		t.Fatalf("unindexed repo carries code_index: %v", qoverview["code_index"])
	}
}

// overviewKeys lists the snapshot keys for assertion messages.
func overviewKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func TestSymbolDetailPG(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { _ = d.Close() })
	repo := checksTestRepo(t, d, nil)
	seedCodeIndex(t, d, repo.ID, db.IndexStatusDone)
	task := indexTestTask(t, d, repo, "code", "abc123")
	ts := NewToolSet(d.Exploration(task.ExplorationID), "code_worker")
	ts.SetTaskID(task.ID)
	ts.SetDB(d)

	res := callGuardTool(t, ts.symbolDetailTool(), `{"symbol":"Run"}`)
	if res.IsError {
		t.Fatalf("symbol_detail: %s", res.Flatten())
	}
	var out struct {
		Results []struct {
			Symbol   string   `json:"symbol"`
			Path     string   `json:"path"`
			Line     int      `json:"line"`
			Imports  []string `json:"imports"`
			Siblings []string `json:"siblings"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(res.Flatten()), &out); err != nil {
		t.Fatalf("parse: %v (%s)", err, res.Flatten())
	}
	if len(out.Results) != 1 || out.Results[0].Path != "src/main.go" || out.Results[0].Line != 10 {
		t.Fatalf("results = %+v", out.Results)
	}
	if len(out.Results[0].Imports) != 1 || out.Results[0].Imports[0] != "fmt" {
		t.Fatalf("imports = %v", out.Results[0].Imports)
	}
	if len(out.Results[0].Siblings) != 2 {
		t.Fatalf("siblings = %v", out.Results[0].Siblings)
	}
	if res := callGuardTool(t, ts.symbolDetailTool(), `{"symbol":"Missing"}`); res.IsError || !strings.Contains(res.Flatten(), "no symbol matches") {
		t.Fatalf("missing = %v %q", res.IsError, res.Flatten())
	}
}

func TestFindReferencesPG(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { _ = d.Close() })
	repo := checksTestRepo(t, d, nil)
	seedCodeIndex(t, d, repo.ID, db.IndexStatusDone)
	task := indexTestTask(t, d, repo, "code", "abc123")
	ts := NewToolSet(d.Exploration(task.ExplorationID), "code_worker")
	ts.SetTaskID(task.ID)
	ts.SetDB(d)

	res := callGuardTool(t, ts.findReferencesTool(), `{"symbol":"Run"}`)
	if res.IsError {
		t.Fatalf("find_references: %s", res.Flatten())
	}
	var out struct {
		Results []struct {
			Path string `json:"path"`
			Line int    `json:"line"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(res.Flatten()), &out); err != nil {
		t.Fatalf("parse: %v (%s)", err, res.Flatten())
	}
	if len(out.Results) != 1 || out.Results[0].Path != "src/main.go" || out.Results[0].Line != 11 {
		t.Fatalf("results = %+v", out.Results)
	}
	if res := callGuardTool(t, ts.findReferencesTool(), `{"symbol":"Missing"}`); res.IsError || !strings.Contains(res.Flatten(), "no references found") {
		t.Fatalf("missing = %v %q", res.IsError, res.Flatten())
	}
}
