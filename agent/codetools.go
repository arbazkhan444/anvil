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
	"path/filepath"
	"strconv"

	actool "github.com/Autumn-27/norma/tool"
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
// pentest planner's graph and planning tools.
func (t *ToolSet) CodePlannerTools() []actool.CoreTool {
	return toolsByName(t.PlannerTools(), codePlannerToolNames)
}

// CodeWorkerTools is the code-domain worker's tool set: intent/fact/trace tools
// plus the repository check tools (run_checks, record_verification) that produce
// the verification runs the code proof gate judges. list_facts is added directly
// because the pentest worker set withholds it from workers; a code worker needs
// the task's recorded conclusions while implementing.
func (t *ToolSet) CodeWorkerTools() []actool.CoreTool {
	out := toolsByName(t.WorkerTools(), codeWorkerToolNames)
	out = append(out, t.listFacts(), t.runChecksTool(), t.recordVerificationTool())
	return out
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
