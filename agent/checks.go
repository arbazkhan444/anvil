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

// recordVerificationTool links executed runs to one acceptance criterion of the
// approved spec. Only the criterion id and run ids are trusted; the proof gate
// (proof_code.go) independently re-reads the stored runs when judging a goal.
func (t *ToolSet) recordVerificationTool() actool.CoreTool {
	return writeTool("record_verification",
		"Link verification runs (the ids run_checks returned) to one acceptance criterion of the task's approved spec. The criterion must exist in the approved spec and every run must belong to this task. A criterion is only proven by a passing run of a non-manual kind, so link the run that actually exercises the criterion.",
		obj(map[string]any{
			"criterion_id": str("acceptance criterion id from the approved spec (e.g. ac-1)"),
			"run_ids": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "integer"},
				"description": "verification run ids returned by run_checks to link to this criterion",
			},
			"note": str("optional note describing what these runs prove"),
		}, "criterion_id"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				CriterionID string            `json:"criterion_id"`
				RunIDs      []json.RawMessage `json:"run_ids"`
				Note        string            `json:"note"`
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
			criterionID := strings.TrimSpace(a.CriterionID)
			if criterionID == "" {
				return actool.Errorf("criterion_id is required"), nil
			}
			spec, err := t.pg.SpecByTask(ctx, t.taskID)
			if err != nil {
				return actool.Errorf("record_verification: load spec: " + err.Error()), nil
			}
			if spec == nil {
				return actool.Errorf(fmt.Sprintf("record_verification refused: task %d has no spec, so criterion %q cannot be verified", t.taskID, criterionID)), nil
			}
			if spec.Status != "approved" {
				return actool.Errorf(fmt.Sprintf("record_verification refused: the task's spec is %q, not approved; an approved spec is the verification contract. Approve the spec first.", spec.Status)), nil
			}
			found := false
			for _, c := range spec.Acceptance {
				if c.ID == criterionID {
					found = true
					break
				}
			}
			if !found {
				return actool.Errorf(fmt.Sprintf("record_verification refused: criterion %q does not exist in the approved spec (criteria: %s)", criterionID, specCriterionIDs(spec.Acceptance))), nil
			}
			if len(a.RunIDs) == 0 {
				return jsonResult(map[string]any{"criterion_id": criterionID, "assigned": 0, "note": a.Note})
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
			assigned, err := t.pg.AssignVerificationCriterion(ctx, t.taskID, ids, criterionID)
			if err != nil {
				return actool.Errorf("record_verification: assign criterion: " + err.Error()), nil
			}
			return jsonResult(map[string]any{"criterion_id": criterionID, "assigned": assigned, "note": a.Note})
		})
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
