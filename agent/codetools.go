package agent

// Code-domain tool sets for the staged coding loop (ANV-040).
//
// The pentest planner/worker carry the platform's attack-surface objects: assets,
// companies, coverage scope, mutation leases, credentials, findings and Ghidra.
// A code run works on a repository checkout instead, so its agents get a narrow
// allowlist of the same ToolSet tools plus the SDK file tools — never the pentest
// objects. Both lists are filters over the existing catalog so a tool's schema,
// gating and description stay defined in exactly one place.

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	actool "github.com/Autumn-27/norma/tool"
	"github.com/arbaz-wft/anvil/db"
)

// IsCodePlannerKey reports whether key selects the code-domain planner lane.
func IsCodePlannerKey(key string) bool { return key == CodePlannerKey }

// IsCodeWorkerKey reports whether key selects the code-domain worker lane.
func IsCodeWorkerKey(key string) bool { return key == CodeWorkerKey }

// codePlannerToolNames is the planning surface of a code run: read the graph and
// the checkout's facts, generate/steer work, and judge goals from verification
// evidence. No asset, coverage, lease, gate or company tools.
var codePlannerToolNames = []string{
	"graph_overview",
	"list_facts",
	"node_detail",
	"expand_digest",
	"knowledge_lookup",
	"list_goals",
	"add_intent",
	"prove_goal",
	"goal_met",
	"report_planning_wait",
	"list_planning_continuations",
	"kill_work",
	"steer_work",
	"get_worker_output",
	"get_worker_trace",
	"search_all_worker_traces",
	"repo_map",
	"symbol_search",
}

// codeWorkerToolNames is the execution surface of one work item: its intent
// context, facts, traces and the repository's own checks. The checks tools are
// appended by CodeWorkerTools; no assets, findings, Ghidra, credentials, coverage
// or mutation leases.
var codeWorkerToolNames = []string{
	"get_intent_context",
	"record_fact",
	"node_detail",
	"list_facts",
	"get_worker_trace",
	"search_all_worker_traces",
	"task_brief",
	"repo_map",
	"symbol_search",
}

// toolsByName keeps the tools of base whose names are listed, in base order, so
// the filtered sets cannot drift from the catalog's construction.
func toolsByName(base []actool.CoreTool, names []string) []actool.CoreTool {
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}
	out := make([]actool.CoreTool, 0, len(names))
	for _, t := range base {
		if want[t.Name()] {
			out = append(out, t)
		}
	}
	return out
}

// CodePlannerTools is the code-domain planner's tool set: an allowlist of the
// pentest planner's graph and planning tools, plus the read-only repo-index
// tools every code lane shares.
func (t *ToolSet) CodePlannerTools() []actool.CoreTool {
	out := toolsByName(t.PlannerTools(), codePlannerToolNames)
	return append(out, t.CodeIndexTools()...)
}

// CodeWorkerTools is the code-domain worker's tool set: intent/fact/trace tools
// plus the repository check tools (run_checks, record_verification) that produce
// the verification runs the code proof gate judges. list_facts is added directly
// because the pentest worker set withholds it from workers; a code worker needs
// the task's recorded conclusions while implementing.
func (t *ToolSet) CodeWorkerTools() []actool.CoreTool {
	out := toolsByName(t.WorkerTools(), codeWorkerToolNames)
	out = append(out, t.listFacts(), t.runChecksTool(), t.recordVerificationTool())
	return append(out, t.CodeIndexTools()...)
}

// CodeIndexTools is the read-only repo-index pair over the current task's
// checked-out repository: repo_map (status, counts, packages, a symbol sample,
// conventions) and symbol_search (symbol/path lookup). Built here rather than
// in PlannerTools/WorkerTools because the pentest catalogs have no repository;
// both are side-effect free.
func (t *ToolSet) CodeIndexTools() []actool.CoreTool {
	return []actool.CoreTool{t.repoMapTool(), t.symbolSearchTool(), t.symbolDetailTool(), t.findReferencesTool()}
}

// CodeIntakeTools is the intake lane's repo-index surface: an intake
// conversation grounds its spec in the same indexed checkout, so server
// assembly appends this pair to the conversation's tools.
func (t *ToolSet) CodeIntakeTools() []actool.CoreTool { return t.CodeIndexTools() }

// Bounds of the repo-index tools. Both list a sample, never the whole index:
// the map orients a model, and a specific name goes through symbol_search.
const (
	repoMapDefaultSymbols  = 20
	repoMapMaxSymbols      = 50
	repoMapPackageLimit    = 100
	repoMapConventionLimit = 10

	symbolSearchDefault  = 20
	symbolSearchMax      = 50
	symbolSearchMaxChars = 200
)

// clampToolRange bounds an optional count: zero/negative means the default, and
// an explicit value is clamped into [lo, hi].
func clampToolRange(n, def, lo, hi int) int {
	if n <= 0 {
		return def
	}
	if n < lo {
		return lo
	}
	if n > hi {
		return hi
	}
	return n
}

// codeIndexState resolves the current task's checkout and repo index state for
// repo_map/symbol_search. A non-empty refusal is the model-facing error text
// (no checkout, or the repo was never indexed); err is a database failure.
func (t *ToolSet) codeIndexState(ctx context.Context) (repoID int64, status string, indexedAt *time.Time, stats json.RawMessage, refusal string, err error) {
	if t.pg == nil || t.taskID <= 0 {
		return 0, "", nil, nil, "no repo checkout for this task", nil
	}
	co, err := t.pg.CheckoutByTask(ctx, strconv.FormatInt(t.taskID, 10))
	if err != nil {
		return 0, "", nil, nil, "", fmt.Errorf("load task checkout: %w", err)
	}
	if co == nil {
		return 0, "", nil, nil, "no repo checkout for this task", nil
	}
	status, indexedAt, stats, err = t.pg.RepoIndexState(ctx, co.RepoID)
	if err != nil {
		return 0, "", nil, nil, "", fmt.Errorf("load repo index state: %w", err)
	}
	if status == db.IndexStatusNever {
		return 0, "", nil, nil, "repo is not indexed yet (status: " + status + "); ask the operator to index it", nil
	}
	return co.RepoID, status, indexedAt, stats, "", nil
}

// repoMapTool is the compact repository map: index status/counts, packages, a
// bounded symbol sample and the repo's recorded conventions. Read-only.
func (t *ToolSet) repoMapTool() actool.CoreTool {
	return readTool("repo_map",
		"Read a compact map of the repository checked out for this task: what the code index holds (status, file/symbol counts), its packages, a sample of symbols with file:line, and the repository's recorded conventions. Purpose: orient before planning or editing without walking the whole tree. Symbols are capped; use symbol_search for a specific name. Read-only.",
		obj(map[string]any{
			"max_symbols": intp("maximum symbols to include (default 20, maximum 50)"),
		}),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				MaxSymbols int `json:"max_symbols"`
			}
			if len(in) > 0 {
				_ = json.Unmarshal(in, &a)
			}
			maxSymbols := clampToolRange(a.MaxSymbols, repoMapDefaultSymbols, 1, repoMapMaxSymbols)
			repoID, status, indexedAt, rawStats, refusal, err := t.codeIndexState(ctx)
			if err != nil {
				return actool.Errorf("repo_map: " + err.Error()), nil
			}
			if refusal != "" {
				return actool.Errorf(refusal), nil
			}
			counts, err := t.pg.RepoEntityCounts(ctx, repoID)
			if err != nil {
				return actool.Errorf("repo_map: " + err.Error()), nil
			}
			if counts == nil {
				counts = map[string]int{}
			}
			packages, err := t.pg.RepoEntities(ctx, repoID, db.CodeEntityPackage, repoMapPackageLimit)
			if err != nil {
				return actool.Errorf("repo_map: " + err.Error()), nil
			}
			symbols, err := t.pg.RepoEntities(ctx, repoID, db.CodeEntitySymbol, maxSymbols)
			if err != nil {
				return actool.Errorf("repo_map: " + err.Error()), nil
			}
			conventions, err := t.pg.ProjectMemory(ctx, repoID, repoMapConventionLimit)
			if err != nil {
				return actool.Errorf("repo_map: " + err.Error()), nil
			}
			index := map[string]any{"status": status, "stats": map[string]any{}}
			if len(rawStats) > 0 {
				var stats map[string]any
				if json.Unmarshal(rawStats, &stats) == nil && stats != nil {
					index["stats"] = stats
				}
			}
			if indexedAt != nil {
				index["indexed_at"] = indexedAt.UTC().Format(time.RFC3339)
			} else {
				index["indexed_at"] = nil
			}
			packageList := make([]map[string]any, 0, len(packages))
			for _, p := range packages {
				packageList = append(packageList, map[string]any{"path": p.Path, "language": p.Language})
			}
			symbolList := make([]map[string]any, 0, len(symbols))
			for _, s := range symbols {
				symbolList = append(symbolList, map[string]any{"symbol": s.Symbol, "path": s.Path, "line": s.Line, "kind": s.Kind})
			}
			conventionList := make([]map[string]any, 0, len(conventions))
			for _, c := range conventions {
				conventionList = append(conventionList, map[string]any{"text": c.Text, "source": c.Source})
			}
			return jsonResult(map[string]any{
				"repo_id":     repoID,
				"index":       index,
				"counts":      counts,
				"packages":    packageList,
				"symbols":     symbolList,
				"conventions": conventionList,
			})
		})
}

// symbolDetailTool shows one exact indexed definition with its file imports and
// sibling symbols, so a worker can orient before editing without a tree walk.
func (t *ToolSet) symbolDetailTool() actool.CoreTool {
	return readTool("symbol_detail",
		"Show the indexed definition of one symbol: file:line, language, the imports of its file and its sibling symbols in that file. Purpose: understand a definition's surroundings before reading or editing. The name must match exactly; use symbol_search for fuzzy lookup. Read-only.",
		obj(map[string]any{
			"symbol": str("exact symbol name (1–200 characters)"),
			"path":   str("optional file path when the name appears in more than one file"),
		}, "symbol"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Symbol string `json:"symbol"`
				Path   string `json:"path"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf("invalid input: " + err.Error()), nil
			}
			symbol := strings.TrimSpace(a.Symbol)
			if symbol == "" {
				return actool.Errorf("symbol is required"), nil
			}
			if utf8.RuneCountInString(symbol) > symbolSearchMaxChars {
				return actool.Errorf(fmt.Sprintf("symbol must be %d characters or fewer", symbolSearchMaxChars)), nil
			}
			path := strings.TrimSpace(a.Path)
			repoID, _, _, _, refusal, err := t.codeIndexState(ctx)
			if err != nil {
				return actool.Errorf("symbol_detail: " + err.Error()), nil
			}
			if refusal != "" {
				return actool.Errorf(refusal), nil
			}
			rows, err := t.pg.SymbolDetail(ctx, repoID, symbol, path)
			if err != nil {
				return actool.Errorf("symbol_detail: " + err.Error()), nil
			}
			if len(rows) == 0 {
				return actool.Text("no symbol matches"), nil
			}
			results := make([]map[string]any, 0, len(rows))
			for _, r := range rows {
				results = append(results, map[string]any{
					"symbol": r.Symbol, "kind": r.Kind, "path": r.Path, "line": r.Line,
					"language": r.Language, "imports": r.Imports, "siblings": r.Siblings,
				})
			}
			return jsonResult(map[string]any{"results": results})
		})
}

// findReferencesTool lists recorded call sites (Go call expressions) of an
// exact symbol, so a worker can judge the blast radius before changing it.
func (t *ToolSet) findReferencesTool() actool.CoreTool {
	return readTool("find_references",
		"List the indexed call sites of an exact symbol: file:line where it is called. Purpose: estimate the blast radius before changing a definition. Only Go call expressions are recorded today; imports are not references. Read-only.",
		obj(map[string]any{"symbol": str("exact symbol name (1–200 characters)")}, "symbol"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Symbol string `json:"symbol"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf("invalid input: " + err.Error()), nil
			}
			symbol := strings.TrimSpace(a.Symbol)
			if symbol == "" {
				return actool.Errorf("symbol is required"), nil
			}
			if utf8.RuneCountInString(symbol) > symbolSearchMaxChars {
				return actool.Errorf(fmt.Sprintf("symbol must be %d characters or fewer", symbolSearchMaxChars)), nil
			}
			repoID, _, _, _, refusal, err := t.codeIndexState(ctx)
			if err != nil {
				return actool.Errorf("find_references: " + err.Error()), nil
			}
			if refusal != "" {
				return actool.Errorf(refusal), nil
			}
			refs, err := t.pg.FindReferences(ctx, repoID, symbol, 100)
			if err != nil {
				return actool.Errorf("find_references: " + err.Error()), nil
			}
			if len(refs) == 0 {
				return actool.Text("no references found"), nil
			}
			out := make([]map[string]any, 0, len(refs))
			for _, r := range refs {
				out = append(out, map[string]any{"path": r.Path, "line": r.Line})
			}
			return jsonResult(map[string]any{"results": out})
		})
}

// symbolSearchTool looks up indexed symbols (and paths) by text, over the same
// checked-out repository. Read-only.
func (t *ToolSet) symbolSearchTool() actool.CoreTool {
	return readTool("symbol_search",
		"Search the repository's code index for symbols whose name or path contains the query (case-insensitive). Purpose: locate a definition before reading or editing instead of grepping the tree. Returns symbol rows only (kind, file:line, language); path matches help rank. Read-only.",
		obj(map[string]any{
			"query": str("text to match against symbol names and paths (case-insensitive, 1–200 characters)"),
			"limit": intp("maximum results (default 20, maximum 50)"),
		}, "query"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Query string `json:"query"`
				Limit int    `json:"limit"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf("invalid input: " + err.Error()), nil
			}
			query := strings.TrimSpace(a.Query)
			if query == "" {
				return actool.Errorf("query is required"), nil
			}
			if utf8.RuneCountInString(query) > symbolSearchMaxChars {
				return actool.Errorf(fmt.Sprintf("query must be %d characters or fewer", symbolSearchMaxChars)), nil
			}
			limit := clampToolRange(a.Limit, symbolSearchDefault, 1, symbolSearchMax)
			repoID, _, _, _, refusal, err := t.codeIndexState(ctx)
			if err != nil {
				return actool.Errorf("symbol_search: " + err.Error()), nil
			}
			if refusal != "" {
				return actool.Errorf(refusal), nil
			}
			// Path matches (file/package rows) only help rank; a symbol search
			// returns symbol rows, so ask for a wider window and filter.
			rows, err := t.pg.SearchCodeEntities(ctx, repoID, query, 100)
			if err != nil {
				return actool.Errorf("symbol_search: " + err.Error()), nil
			}
			results := make([]map[string]any, 0, limit)
			for _, e := range rows {
				if e.Kind != db.CodeEntitySymbol {
					continue
				}
				results = append(results, map[string]any{
					"symbol": e.Symbol, "kind": e.Kind, "path": e.Path,
					"line": e.Line, "language": e.Language,
				})
				if len(results) >= limit {
					break
				}
			}
			if len(results) == 0 {
				return actool.Text("no symbols match"), nil
			}
			return jsonResult(map[string]any{"results": results})
		})
}

// defaultReadOnlyTools keeps only the inspection file tools of the confined
// default set (Read/LS/Glob/Grep) — a planner that must not modify the checkout.
func defaultReadOnlyTools(base string) []actool.CoreTool {
	all := defaultTools(base)
	out := make([]actool.CoreTool, 0, len(readOnlyChatToolNames))
	for _, t := range all {
		if readOnlyChatToolNames[t.Name()] {
			out = append(out, t)
		}
	}
	return out
}

// ToolBindingKey is the key a code-pack role shares its tools-table bindings
// with. The platform's tool rows bind roles (planner/worker), not the code pack's
// lanes; mapping keeps the DB binding/description layer working for code_planner
// and code_worker while prompts, skills and MCP visibility still use the code key.
func ToolBindingKey(agentKey string) string {
	switch agentKey {
	case CodePlannerKey:
		return "planner"
	case CodeWorkerKey:
		return "worker"
	}
	return agentKey
}

// CodeToolBindingAllowed reports whether a tool in the code pack's own base set
// must survive tools-table binding resolution although its row binds only another
// role. list_facts is deliberately withheld from pentest workers (it is bound to
// planner/mainagent) but a code worker needs the task's recorded conclusions, so
// its explicit code allowlist entry must not be dropped by the binding filter.
func CodeToolBindingAllowed(agentKey, toolName string) bool {
	return agentKey == CodeWorkerKey && toolName == "list_facts"
}

// CodeAllowlistAgent reports whether key runs an explicit code-pack tool
// allowlist. Such an agent must not receive tools-table injection: every tool it
// sees is listed in CodePlannerTools/CodeWorkerTools, so role-bound domain tools
// missing from the base must stay absent.
func CodeAllowlistAgent(agentKey string) bool {
	return IsCodePlannerKey(agentKey) || IsCodeWorkerKey(agentKey)
}

// codeTaskRoot returns <base>/tasks/<taskID>: the task checkout a code run works
// in (the runner mounts it at /workspace). Unlike ensureRunDir it adds no per-run
// leaf, so file tools and Bash edit the repository root instead of a subdirectory.
func codeTaskRoot(base string, taskID int64) string {
	dir := filepath.Join(base, "tasks", strconv.FormatInt(taskID, 10))
	makeRunDir(base, dir)
	return dir
}

// codeToolOutputDir is the tool-output directory of a code run: the task's
// server-owned spill directory, never a path inside the checkout, so oversized
// output and cmd-output files cannot appear as repository changes. With a spill
// maker configured it keeps the executor-sharing behavior; otherwise it is
// created directly (the run and the server then share an identity).
func codeToolOutputDir(base string, taskID int64) string {
	spill := TaskSpillDir(base, strconv.FormatInt(taskID, 10))
	if spillDirMaker != nil {
		return toolOutputDir(base, "", spill)
	}
	makeRunDir(base, spill)
	return spill
}
