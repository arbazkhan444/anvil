package agent

// Code-domain check execution and verification recording (ANV-031/032).
//
// run_checks runs a repo's configured check commands inside the task sandbox and
// records one verification_runs row per kind, with the combined log stored as
// verification evidence. record_verification links those runs to a criterion of
// the task's approved spec; the code proof gate (proof_code.go) then judges the
// goal from the runs. Commands always come from repos.check_cmds — the tools
// never invent a command.

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	actool "github.com/Autumn-27/norma/tool"
	"github.com/arbaz-wft/anvil/db"
	"github.com/arbaz-wft/anvil/evidence"
	"github.com/arbaz-wft/anvil/sandbox"
)

// SetDB wires the Postgres handle the code-domain tools use (run_checks,
// record_verification and the code proof gate). nil keeps them unavailable.
func (t *ToolSet) SetDB(pg *db.DB) { t.pg = pg }

// SetEvidenceStore wires the content-addressed store check logs are saved to.
// nil records the runs without a stored log artifact.
func (t *ToolSet) SetEvidenceStore(ev *evidence.Store) { t.evidence = ev }

// checkKindOrder is every check kind a repo may configure, in the order the
// default (all configured) selection runs. It matches verification_runs' CHECK
// constraint minus "manual", which is a human attestation and never executed.
var checkKindOrder = []string{"build", "typecheck", "lint", "unit", "integration", "e2e", "visual", "api", "db"}

func isCheckKind(kind string) bool {
	for _, k := range checkKindOrder {
		if k == kind {
			return true
		}
	}
	return false
}

// checkCommand resolves the command configured for a kind. A bare "test" key is
// accepted as the unit-test command (the usual repo layout); every other kind
// needs its own key, so a missing kind is honestly reported as skipped.
func checkCommand(commands map[string]string, kind string) (string, bool) {
	if cmd := strings.TrimSpace(commands[kind]); cmd != "" {
		return cmd, true
	}
	if kind == "unit" {
		if cmd := strings.TrimSpace(commands["test"]); cmd != "" {
			return cmd, true
		}
	}
	return "", false
}

// resolveCheckKinds turns a request into the kinds to attempt. Empty means every
// configured kind, in canonical order. Explicitly requested kinds keep the
// caller's order; unknown names are refused so a typo never silently runs
// nothing, while a known but unconfigured kind is skipped by the caller.
func resolveCheckKinds(requested []string, commands map[string]string) ([]string, error) {
	if len(requested) == 0 {
		out := make([]string, 0, len(commands))
		for _, kind := range checkKindOrder {
			if _, ok := checkCommand(commands, kind); ok {
				out = append(out, kind)
			}
		}
		return out, nil
	}
	seen := make(map[string]bool, len(requested))
	out := make([]string, 0, len(requested))
	for _, raw := range requested {
		kind := strings.ToLower(strings.TrimSpace(raw))
		if kind == "" {
			continue
		}
		if kind == "manual" {
			return nil, fmt.Errorf("\"manual\" is a human attestation, not a runnable check (valid kinds: %s)", strings.Join(checkKindOrder, ", "))
		}
		if !isCheckKind(kind) {
			return nil, fmt.Errorf("unknown check kind %q (valid kinds: %s)", raw, strings.Join(checkKindOrder, ", "))
		}
		if seen[kind] {
			continue
		}
		seen[kind] = true
		out = append(out, kind)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("kinds must name at least one of: %s", strings.Join(checkKindOrder, ", "))
	}
	return out, nil
}

// checkStatus maps one sandbox execution to a verification status. A timeout or
// transport failure is always an error, never a pass.
func checkStatus(resp sandbox.ExecResponse, err error) string {
	if err != nil || resp.TimedOut {
		return "error"
	}
	if resp.ExitCode == 0 {
		return "pass"
	}
	return "fail"
}

// combinedCheckLog joins stdout and stderr into the single log artifact stored
// for a check, without injecting a blank line when stdout is empty.
func combinedCheckLog(stdout, stderr string) string {
	if stderr == "" {
		return stdout
	}
	var b strings.Builder
	b.WriteString(stdout)
	if stdout != "" && !strings.HasSuffix(stdout, "\n") {
		b.WriteByte('\n')
	}
	b.WriteString(stderr)
	return b.String()
}

// --- JUnit parsing ---

type junitSummary struct {
	Tests       int      `json:"tests"`
	Failures    int      `json:"failures"`
	Errors      int      `json:"errors"`
	Skipped     int      `json:"skipped"`
	FailedTests []string `json:"failed_tests"`
}

type junitSuites struct {
	Suites []junitSuite `xml:"testsuite"`
}

type junitSuite struct {
	Name     string      `xml:"name,attr"`
	Tests    int         `xml:"tests,attr"`
	Failures int         `xml:"failures,attr"`
	Errors   int         `xml:"errors,attr"`
	Skipped  int         `xml:"skipped,attr"`
	Cases    []junitCase `xml:"testcase"`
}

type junitCase struct {
	Name      string    `xml:"name,attr"`
	Classname string    `xml:"classname,attr"`
	Failure   *junitTag `xml:"failure"`
	Error     *junitTag `xml:"error"`
	Skipped   *junitTag `xml:"skipped"`
}

type junitTag struct {
	Message string `xml:"message,attr"`
}

func summarizeJUnitSuite(s junitSuite) junitSummary {
	sum := junitSummary{}
	if len(s.Cases) == 0 {
		// Some producers emit only the attributes.
		sum.Tests, sum.Failures, sum.Errors, sum.Skipped = s.Tests, s.Failures, s.Errors, s.Skipped
		return sum
	}
	sum.Tests = len(s.Cases)
	for _, c := range s.Cases {
		name := c.Name
		if c.Classname != "" && name != "" {
			name = c.Classname + "." + name
		}
		switch {
		case c.Failure != nil:
			sum.Failures++
			if name != "" {
				sum.FailedTests = append(sum.FailedTests, name)
			}
		case c.Error != nil:
			sum.Errors++
			if name != "" {
				sum.FailedTests = append(sum.FailedTests, name)
			}
		case c.Skipped != nil:
			sum.Skipped++
		}
	}
	return sum
}

// junitXMLSlice carves the XML document out of a command log. Test runners
// often print progress lines before and after the report, and xml.Unmarshal
// rejects both, so only the root element is kept.
func junitXMLSlice(data []byte) []byte {
	text := string(data)
	start := strings.Index(text, "<testsuites")
	single := strings.Index(text, "<testsuite")
	if start < 0 && single < 0 {
		return nil
	}
	var end int
	if start >= 0 && (single < 0 || start <= single) {
		if i := strings.LastIndex(text, "</testsuites>"); i >= 0 {
			end = i + len("</testsuites>")
		} else {
			end = len(text)
		}
	} else {
		start = single
		if i := strings.LastIndex(text, "</testsuite>"); i >= 0 {
			end = i + len("</testsuite>")
		} else {
			end = len(text)
		}
	}
	if start < 0 || end <= start {
		return nil
	}
	return data[start:end]
}

// parseJUnit reports the aggregate counts and failed test names of a JUnit XML
// report embedded in a check log. ok=false means the log held no report.
func parseJUnit(data []byte) (junitSummary, bool) {
	body := junitXMLSlice(data)
	if len(body) == 0 {
		return junitSummary{}, false
	}
	var suites junitSuites
	if err := xml.Unmarshal(body, &suites); err == nil && len(suites.Suites) > 0 {
		sum := junitSummary{}
		for _, s := range suites.Suites {
			one := summarizeJUnitSuite(s)
			sum.Tests += one.Tests
			sum.Failures += one.Failures
			sum.Errors += one.Errors
			sum.Skipped += one.Skipped
			sum.FailedTests = append(sum.FailedTests, one.FailedTests...)
		}
		return sum, true
	}
	var single junitSuite
	if err := xml.Unmarshal(body, &single); err == nil && (single.Tests > 0 || len(single.Cases) > 0) {
		return summarizeJUnitSuite(single), true
	}
	return junitSummary{}, false
}

// --- run_checks ---

type checkRunOut struct {
	ID         int64  `json:"id,omitempty"`
	Kind       string `json:"kind"`
	Command    string `json:"command,omitempty"`
	Status     string `json:"status"`
	ExitCode   *int   `json:"exit_code"`
	DurationMS int    `json:"duration_ms"`
	EvidenceID *int64 `json:"evidence_id,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

type checksOut struct {
	Runs   []checkRunOut `json:"runs"`
	Failed []string      `json:"failed"`
}

// ownerIntentID returns the node this run writes to when it is an intent — the
// only case where verification_runs.intent_id is meaningful. Anything else
// (planner begin node, 0) omits it.
func (t *ToolSet) ownerIntentID() *int64 {
	if t.ts == nil || t.ownerNode <= 0 {
		return nil
	}
	n, err := t.ts.GetNode(t.ownerNode)
	if err != nil || n == nil || n.Kind != db.KindIntent {
		return nil
	}
	id := n.ID
	return &id
}

// runChecksTool runs the repo's configured checks in the sandbox and records the
// results. Commands are read from repos.check_cmds; a requested kind with no
// configured command is reported as skipped instead of inventing one.
func (t *ToolSet) runChecksTool() actool.CoreTool {
	return writeTool("run_checks",
		"Run the repository's configured check commands (repos.check_cmds) in the task sandbox and record one verification run per kind, with the combined log stored as verification evidence. Kinds: build, typecheck, lint, unit, integration, e2e, visual, api, db. With no kinds, every configured kind runs. A kind without a configured command is reported as skipped and never invented. Exit code 0 = pass, non-zero = fail, timeout or sandbox failure = error. The returned run ids are what record_verification links to an acceptance criterion.",
		obj(map[string]any{
			"kinds": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "check kinds to run (default: every kind configured for the repo)",
			},
			"target":     str("optional target path or name recorded with the run (e.g. web/src/components)"),
			"timeout_ms": intp("per-check timeout in milliseconds (default 600000, maximum 1800000)"),
		}),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Kinds     []string `json:"kinds"`
				Target    string   `json:"target"`
				TimeoutMS int      `json:"timeout_ms"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf("invalid input: " + err.Error()), nil
			}
			if t.pg == nil {
				return actool.Errorf("run_checks requires the Postgres store, and this agent has no database handle"), nil
			}
			if t.taskID <= 0 {
				return actool.Errorf("run_checks requires a task context (no task id is set for this run)"), nil
			}
			checkout, err := t.pg.CheckoutByTask(ctx, strconv.FormatInt(t.taskID, 10))
			if err != nil {
				return actool.Errorf("run_checks: load task checkout: " + err.Error()), nil
			}
			if checkout == nil {
				return actool.Errorf(fmt.Sprintf("run_checks refused: task %d has no checkout, so there is no workspace to run checks in. Create the task checkout first.", t.taskID)), nil
			}
			repo, err := t.pg.RepoByID(ctx, checkout.RepoID)
			if err != nil {
				return actool.Errorf("run_checks: load repo: " + err.Error()), nil
			}
			if repo == nil {
				return actool.Errorf(fmt.Sprintf("run_checks refused: checkout %d references repo %d, which no longer exists", checkout.ID, checkout.RepoID)), nil
			}
			commands := map[string]string{}
			if len(repo.CheckCmds) > 0 {
				if err := json.Unmarshal(repo.CheckCmds, &commands); err != nil {
					return actool.Errorf(fmt.Sprintf("run_checks refused: repo %q check_cmds is not a JSON object of command strings (%v)", repo.Name, err)), nil
				}
			}
			if len(commands) == 0 {
				return actool.Errorf(fmt.Sprintf("run_checks refused: repo %q has no check commands configured (repos.check_cmds is empty). Configure the repo's build/test/lint commands first — run_checks never invents a command.", repo.Name)), nil
			}
			kinds, err := resolveCheckKinds(a.Kinds, commands)
			if err != nil {
				return actool.Errorf("run_checks refused: " + err.Error()), nil
			}
			if len(kinds) == 0 {
				keys := make([]string, 0, len(commands))
				for k := range commands {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				return actool.Errorf(fmt.Sprintf("run_checks refused: repo %q configures no known check kind (check_cmds keys: %s; valid kinds: %s)", repo.Name, strings.Join(keys, ", "), strings.Join(checkKindOrder, ", "))), nil
			}
			timeoutMS := a.TimeoutMS
			if timeoutMS <= 0 {
				timeoutMS = 600000
			}
			if timeoutMS > 1800000 {
				timeoutMS = 1800000
			}
			intentID := t.ownerIntentID()
			out := checksOut{Runs: []checkRunOut{}, Failed: []string{}}
			for _, kind := range kinds {
				cmd, configured := checkCommand(commands, kind)
				if !configured {
					out.Runs = append(out.Runs, checkRunOut{
						Kind:   kind,
						Status: "skipped",
						Reason: fmt.Sprintf("no command configured for kind %q in repos.check_cmds", kind),
					})
					continue
				}
				start := time.Now()
				resp, execErr := ExecInSandbox(ctx, []string{"bash", "-lc", cmd}, "", timeoutMS, nil)
				durationMS := int(time.Since(start).Milliseconds())
				status := checkStatus(resp, execErr)
				logText := combinedCheckLog(resp.Stdout, resp.Stderr)
				if execErr != nil {
					note := "sandbox execution failed: " + execErr.Error()
					if logText == "" {
						logText = note
					} else {
						logText = note + "\n" + logText
					}
				}
				var exitCode *int
				if execErr == nil {
					ec := resp.ExitCode
					exitCode = &ec
				}
				timedOut := resp.TimedOut || (execErr != nil && (ctx.Err() != nil || errors.Is(execErr, context.DeadlineExceeded)))
				failedTests := []string{}
				if junit, ok := parseJUnit([]byte(logText)); ok {
					failedTests = junit.FailedTests
					if failedTests == nil {
						failedTests = []string{}
					}
				}
				summary, _ := json.Marshal(map[string]any{
					"exit_code":    exitCode,
					"timed_out":    timedOut,
					"truncated":    resp.Truncated,
					"output_bytes": len(logText),
					"failed_tests": failedTests,
				})
				var evidenceID *int64
				if t.evidence != nil {
					row, err := t.evidence.PutVerification(ctx, evidence.VerificationObject{
						TaskID:    t.taskID,
						Kind:      "check_log",
						MediaType: "text/plain",
						Meta:      map[string]any{"kind": kind, "command": cmd, "exit_code": exitCode},
						Body:      []byte(logText),
					})
					if err != nil {
						return actool.Errorf(fmt.Sprintf("run_checks: store %s log: %v", kind, err)), nil
					}
					evidenceID = &row.ID
				}
				run, err := t.pg.CreateVerificationRun(ctx, db.NewVerificationRun{
					TaskID:     t.taskID,
					IntentID:   intentID,
					Kind:       kind,
					Target:     a.Target,
					Command:    cmd,
					Status:     status,
					ExitCode:   exitCode,
					DurationMS: durationMS,
					Summary:    summary,
					EvidenceID: evidenceID,
					HeadSHA:    checkout.HeadSHA,
				})
				if err != nil {
					return actool.Errorf(fmt.Sprintf("run_checks: record %s run: %v", kind, err)), nil
				}
				out.Runs = append(out.Runs, checkRunOut{
					ID:         run.ID,
					Kind:       kind,
					Command:    cmd,
					Status:     status,
					ExitCode:   exitCode,
					DurationMS: durationMS,
					EvidenceID: evidenceID,
				})
				if status == "fail" || status == "error" {
					out.Failed = append(out.Failed, kind)
				}
			}
			return jsonResult(out)
		})
}

// --- record_verification ---

// recordVerificationTool links executed runs to acceptance criteria of the
// approved spec. The criteria come from criterion_id / criterion_ids, or from
// the worker's owning intent when neither is given. Only the criterion ids and
// run ids are trusted; the proof gate (proof_code.go) independently re-reads the
// stored runs when judging a goal.
func (t *ToolSet) recordVerificationTool() actool.CoreTool {
	return writeTool("record_verification",
		"Link verification runs (the ids run_checks returned) to acceptance criteria of the task's approved spec. criterion_id names one criterion; criterion_ids names several and links the runs to each. With neither, the criterion ids are read from the worker's owning intent payload (criterion_ids). Every id must exist in the approved spec and every run must belong to this task. A criterion is only proven by a passing run of a non-manual kind, so link the run that actually exercises it.",
		obj(map[string]any{
			"criterion_id": str("optional: one acceptance criterion id from the approved spec (e.g. ac-1)"),
			"criterion_ids": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "optional: several acceptance criteria to link the runs to (defaults to the owning intent's criterion_ids)",
			},
			"run_ids": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "integer"},
				"description": "verification run ids returned by run_checks to link to each criterion",
			},
			"note": str("optional note describing what these runs prove"),
		}),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				CriterionID  string            `json:"criterion_id"`
				CriterionIDs []string          `json:"criterion_ids"`
				RunIDs       []json.RawMessage `json:"run_ids"`
				Note         string            `json:"note"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf("invalid input: " + err.Error()), nil
			}
			if t.pg == nil {
				return actool.Errorf("record_verification requires the Postgres store, and this agent has no database handle"), nil
			}
			if t.taskID <= 0 {
				return actool.Errorf("record_verification requires a task context (no task id is set for this run)"), nil
			}
			criteria, err := t.recordCriterionIDs(a.CriterionID, a.CriterionIDs)
			if err != nil {
				return actool.Errorf("record_verification: " + err.Error()), nil
			}
			if len(criteria) == 0 {
				return actool.Errorf("criterion_id is required (or the worker's owning intent must name criterion_ids)"), nil
			}
			spec, err := t.pg.SpecByTask(ctx, t.taskID)
			if err != nil {
				return actool.Errorf("record_verification: load spec: " + err.Error()), nil
			}
			if spec == nil {
				return actool.Errorf(fmt.Sprintf("record_verification refused: task %d has no spec, so criterion %q cannot be verified", t.taskID, strings.Join(criteria, ", "))), nil
			}
			if spec.Status != "approved" {
				return actool.Errorf(fmt.Sprintf("record_verification refused: the task's spec is %q, not approved; an approved spec is the verification contract. Approve the spec first.", spec.Status)), nil
			}
			knownCriteria := make(map[string]bool, len(spec.Acceptance))
			for _, c := range spec.Acceptance {
				knownCriteria[c.ID] = true
			}
			for _, id := range criteria {
				if !knownCriteria[id] {
					return actool.Errorf(fmt.Sprintf("record_verification refused: criterion %q does not exist in the approved spec (criteria: %s)", id, specCriterionIDs(spec.Acceptance))), nil
				}
			}
			if len(a.RunIDs) == 0 {
				return jsonResult(recordVerificationResult(criteria, 0, a.Note))
			}
			runs, err := t.pg.ListVerificationRuns(ctx, t.taskID)
			if err != nil {
				return actool.Errorf("record_verification: load runs: " + err.Error()), nil
			}
			known := make(map[int64]bool, len(runs))
			for _, r := range runs {
				known[r.ID] = true
			}
			ids := make([]int64, 0, len(a.RunIDs))
			seen := make(map[int64]bool, len(a.RunIDs))
			for _, raw := range a.RunIDs {
				id := pid(raw)
				if id <= 0 {
					return actool.Errorf(fmt.Sprintf("record_verification refused: run id %s is not a valid verification run id", strings.TrimSpace(string(raw)))), nil
				}
				if !known[id] {
					return actool.Errorf(fmt.Sprintf("record_verification refused: verification run %d does not belong to task %d; only runs recorded for this task can be linked", id, t.taskID)), nil
				}
				if seen[id] {
					continue
				}
				seen[id] = true
				ids = append(ids, id)
			}
			assigned, err := t.assignVerificationRuns(ctx, ids, runs, criteria)
			if err != nil {
				return actool.Errorf("record_verification: assign criterion: " + err.Error()), nil
			}
			return jsonResult(recordVerificationResult(criteria, assigned, a.Note))
		})
}

// recordCriterionIDs resolves the criteria a record_verification call targets.
// Explicit arguments win; otherwise the worker's owning intent names them (a
// code work item carries the acceptance criteria it is responsible for). Order
// is preserved and duplicates collapse so a run is never linked twice.
func (t *ToolSet) recordCriterionIDs(single string, many []string) ([]string, error) {
	raw := make([]string, 0, 1+len(many))
	if id := strings.TrimSpace(single); id != "" {
		raw = append(raw, id)
	}
	for _, id := range many {
		if id = strings.TrimSpace(id); id != "" {
			raw = append(raw, id)
		}
	}
	if len(raw) == 0 {
		ids, err := t.intentCriterionIDs()
		if err != nil {
			return nil, err
		}
		raw = ids
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, id := range raw {
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

// intentCriterionIDs reads the owning intent's criterion_ids payload. A missing
// graph, a non-intent owner, or an intent without the field means no criteria.
func (t *ToolSet) intentCriterionIDs() ([]string, error) {
	if t.ts == nil || t.ownerNode <= 0 {
		return nil, nil
	}
	n, err := t.ts.GetNode(t.ownerNode)
	if err != nil {
		return nil, fmt.Errorf("load owning intent %d: %w", t.ownerNode, err)
	}
	if n == nil || n.Kind != db.KindIntent || len(n.Payload) == 0 {
		return nil, nil
	}
	var p struct {
		CriterionIDs []string `json:"criterion_ids"`
	}
	if err := json.Unmarshal(n.Payload, &p); err != nil {
		return nil, fmt.Errorf("owning intent %d payload: %w", n.ID, err)
	}
	out := make([]string, 0, len(p.CriterionIDs))
	for _, id := range p.CriterionIDs {
		if id = strings.TrimSpace(id); id != "" {
			out = append(out, id)
		}
	}
	return out, nil
}

// assignVerificationRuns links every run id to every target criterion. The
// schema stores one criterion id per run row, so a second criterion for the same
// execution is recorded as a sibling row carrying the same result and evidence:
// the proof gate, the API and the Checks tab all read one row per criterion and
// would otherwise lose coverage. Rows already linked to a criterion are skipped,
// so repeating a call cannot stack duplicates.
func (t *ToolSet) assignVerificationRuns(ctx context.Context, runIDs []int64, runs []db.VerificationRun, criteria []string) (int, error) {
	byID := make(map[int64]db.VerificationRun, len(runs))
	for _, r := range runs {
		byID[r.ID] = r
	}
	existing := runs
	assigned := 0
	claimed := make(map[int64]bool, len(runIDs))
	for _, criterion := range criteria {
		direct := make([]int64, 0, len(runIDs))
		for _, id := range runIDs {
			run, ok := byID[id]
			if !ok {
				continue // validated by the caller
			}
			if run.CriterionID == criterion || hasEquivalentVerificationRun(existing, run, criterion) {
				continue
			}
			if !claimed[id] && run.CriterionID == "" {
				direct = append(direct, id)
				claimed[id] = true
				continue
			}
			created, err := t.pg.CreateVerificationRun(ctx, db.NewVerificationRun{
				TaskID:      t.taskID,
				IntentID:    run.IntentID,
				CriterionID: criterion,
				Kind:        run.Kind,
				Target:      run.Target,
				Command:     run.Command,
				Status:      run.Status,
				ExitCode:    run.ExitCode,
				DurationMS:  run.DurationMS,
				Summary:     run.Summary,
				EvidenceID:  run.EvidenceID,
				HeadSHA:     run.HeadSHA,
			})
			if err != nil {
				return assigned, err
			}
			existing = append(existing, *created)
			assigned++
		}
		if len(direct) > 0 {
			n, err := t.pg.AssignVerificationCriterion(ctx, t.taskID, direct, criterion)
			if err != nil {
				return assigned, err
			}
			assigned += n
		}
	}
	return assigned, nil
}

// hasEquivalentVerificationRun reports whether a run with the same result
// already carries criterion, so a repeated record_verification adds no row.
func hasEquivalentVerificationRun(runs []db.VerificationRun, src db.VerificationRun, criterion string) bool {
	for _, r := range runs {
		if r.CriterionID != criterion || r.Kind != src.Kind || r.Command != src.Command ||
			r.Status != src.Status || r.HeadSHA != src.HeadSHA || r.DurationMS != src.DurationMS {
			continue
		}
		if (r.EvidenceID == nil) != (src.EvidenceID == nil) {
			continue
		}
		if r.EvidenceID != nil && *r.EvidenceID != *src.EvidenceID {
			continue
		}
		return true
	}
	return false
}

func recordVerificationResult(criteria []string, assigned int, note string) map[string]any {
	out := map[string]any{
		"criterion_id":  "",
		"criterion_ids": criteria,
		"assigned":      assigned,
		"note":          note,
	}
	if len(criteria) == 1 {
		out["criterion_id"] = criteria[0]
	}
	return out
}

func specCriterionIDs(criteria []db.AcceptanceCriterion) string {
	if len(criteria) == 0 {
		return "(none)"
	}
	ids := make([]string, 0, len(criteria))
	for _, c := range criteria {
		ids = append(ids, c.ID)
	}
	return strings.Join(ids, ", ")
}
