package server

// Thresholded reviewer gate (ANV-045).
//
// A code change set at or above ANVIL_REVIEW_THRESHOLD lines is judged once by
// the task's planner model before prove_goal may close a goal. The review is
// cached per diff SHA (verification_runs target='reviewer'), so repeated
// prove_goal calls cost nothing and a FAIL stands until the worker changes the
// code. A small change records a below-threshold attestation and skips the
// model call entirely.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/arbaz-wft/anvil/agent"
	"github.com/arbaz-wft/anvil/db"
	"github.com/arbaz-wft/anvil/evidence"
)

const (
	// reviewDefaultThreshold is the changed-line count at which a reviewer pass
	// becomes mandatory. Small fixes stay cheap; a real feature earns a review.
	reviewDefaultThreshold = 150
	// reviewMinThreshold and reviewMaxThreshold bound the environment override:
	// 0 would silently disable the gate, and an absurd cap would let one change
	// skip review entirely.
	reviewMinThreshold = 1
	reviewMaxThreshold = 10000
	// reviewPatchLimit caps the diff text sent to the reviewer. The stat, spec
	// and check runs are always complete; only the patch body is clipped.
	reviewPatchLimit = 32 << 10
	// reviewRunsShown bounds the criterion-linked check runs listed in the prompt.
	reviewRunsShown = 50
)

// reviewThreshold reads ANVIL_REVIEW_THRESHOLD. An unset or unusable value falls
// back to reviewDefaultThreshold; a value outside the sane bounds is ignored
// rather than silently disabling or bypassing the gate.
func (s *Server) reviewThreshold() int {
	return reviewThresholdFromEnv(os.Getenv("ANVIL_REVIEW_THRESHOLD"))
}

func reviewThresholdFromEnv(raw string) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < reviewMinThreshold || n > reviewMaxThreshold {
		return reviewDefaultThreshold
	}
	return n
}

// reviewerSystemPrompt is the strict review contract. The verdict line comes
// first so a parse failure can never be mistaken for approval.
const reviewerSystemPrompt = `You are a strict senior code reviewer. You judge one repository change set against the approved specification it claims to implement.

Answer rules:
- The FIRST line of your reply must be exactly VERDICT: PASS or VERDICT: FAIL.
- PASS only when the diff is minimal and in scope, every acceptance criterion is plausibly satisfied, the supporting checks are real executed checks, and the diff contains no secrets.
- FAIL on the first concrete violation: unrelated edits, out-of-scope files, cross-stack changes without their callers/tests, weak or missing proof, committed credentials/tokens/private keys/internal URLs, or code that cannot build.
- After the verdict line, give at most two sentences naming the evidence for your decision (for FAIL, name the first violation and the file).
- Never edit files, never call tools, never describe a patch. Judge only the material provided.`

// ensureTaskReview runs (or reuses) the reviewer for a code task's current
// diff. It is idempotent per diff SHA: any reviewer row for the same diff,
// pass or fail, short-circuits the model call. Below threshold it records a
// required=false attestation and returns without calling a model.
func (s *Server) ensureTaskReview(ctx context.Context, taskID int64) error {
	pg := s.m.PG()
	if pg == nil {
		return errors.New("reviewer: PostgreSQL is unavailable")
	}
	domain, err := pg.TaskDomain(ctx, taskID)
	if err != nil {
		return fmt.Errorf("reviewer: read task domain: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(domain), "code") {
		return nil
	}
	checkout, err := pg.CheckoutByTask(ctx, strconv.FormatInt(taskID, 10))
	if err != nil {
		return fmt.Errorf("reviewer: read task checkout: %w", err)
	}
	if checkout == nil || strings.TrimSpace(checkout.Path) == "" {
		return fmt.Errorf("reviewer: task %d has no checkout to review", taskID)
	}
	files, lines, diffSHA, patch, err := agent.DiffStat(ctx, checkout.Path, checkout.BaseSHA)
	if err != nil {
		return fmt.Errorf("reviewer: size the change set: %w", err)
	}
	runs, err := pg.ListVerificationRuns(ctx, taskID)
	if err != nil {
		return fmt.Errorf("reviewer: read verification runs: %w", err)
	}
	if agent.ReviewCached(runs, diffSHA) {
		return nil
	}
	if lines < s.reviewThreshold() {
		return s.recordReviewRun(ctx, taskID, checkout.HeadSHA, "pass", nil, map[string]any{
			"required": false,
			"lines":    lines,
			"files":    files,
			"diff_sha": diffSHA,
			"note":     "below threshold",
		})
	}
	spec, err := pg.SpecByTask(ctx, taskID)
	if err != nil {
		return fmt.Errorf("reviewer: read spec: %w", err)
	}
	if spec == nil || spec.Status != "approved" {
		return fmt.Errorf("reviewer: task %d has no approved spec to review against", taskID)
	}
	task, ok := s.m.Task(strconv.FormatInt(taskID, 10))
	if !ok || task == nil {
		return fmt.Errorf("reviewer: task %d is not loaded", taskID)
	}
	runtime := s.agentsForTask(task).plannerRuntime
	if runtime == nil {
		return fmt.Errorf("reviewer: task %d has no planner runtime", taskID)
	}
	user := buildReviewPrompt(spec, files, lines, diffSHA, patch, runs)
	reply, err := agent.ReviewChange(ctx, runtime, "task-router", runtime.maxTokens(), reviewerSystemPrompt, user)
	if err != nil {
		return fmt.Errorf("reviewer: %w", err)
	}
	pass, reason := agent.ParseVerdict(reply)
	if strings.TrimSpace(reason) == "" {
		reason = "no reason given"
	}
	var evidenceID *int64
	if ev := s.evidenceStore(); ev != nil {
		row, evErr := ev.PutVerification(ctx, evidence.VerificationObject{
			TaskID:    taskID,
			Kind:      "review_note",
			MediaType: "text/plain",
			Meta: map[string]any{
				"model":    "task-router",
				"diff_sha": diffSHA,
				"lines":    lines,
				"files":    files,
			},
			Body: []byte(reply),
		})
		if evErr != nil {
			return fmt.Errorf("reviewer: store review note: %w", evErr)
		}
		evidenceID = &row.ID
	}
	verdict := "FAIL"
	status := "fail"
	if pass {
		verdict = "PASS"
		status = "pass"
	}
	return s.recordReviewRun(ctx, taskID, checkout.HeadSHA, status, evidenceID, map[string]any{
		"required": true,
		"lines":    lines,
		"files":    files,
		"diff_sha": diffSHA,
		"note":     reason,
		"verdict":  verdict,
	})
}

// recordReviewRun stores one reviewer row (target=reviewer, kind=manual) with
// its summary. Failures surface so prove_goal can fail closed.
func (s *Server) recordReviewRun(ctx context.Context, taskID int64, head, status string, evidenceID *int64, summary map[string]any) error {
	raw, err := json.Marshal(summary)
	if err != nil {
		return fmt.Errorf("reviewer: encode summary: %w", err)
	}
	_, err = s.m.PG().CreateVerificationRun(ctx, db.NewVerificationRun{
		TaskID:     taskID,
		Kind:       "manual",
		Target:     "reviewer",
		Status:     status,
		Summary:    raw,
		EvidenceID: evidenceID,
		HeadSHA:    head,
	})
	if err != nil {
		return fmt.Errorf("reviewer: record run: %w", err)
	}
	return nil
}

// buildReviewPrompt assembles the reviewer's user message: the approved
// contract, the sized diff, the checks linked to criteria, and the exact rules
// the verdict is judged by. The patch is the only clipped part.
func buildReviewPrompt(spec *db.Spec, files, lines int, diffSHA, patch string, runs []db.VerificationRun) string {
	var b strings.Builder
	b.WriteString("[Approved specification]\n")
	if spec != nil {
		fmt.Fprintf(&b, "Problem: %s\n", strings.TrimSpace(spec.Problem))
		if scope := strings.TrimSpace(spec.Scope); scope != "" {
			fmt.Fprintf(&b, "Scope: %s\n", scope)
		}
		b.WriteString("Acceptance criteria:\n")
		for _, c := range spec.Acceptance {
			fmt.Fprintf(&b, "- %s: %s\n", c.ID, strings.TrimSpace(c.Text))
		}
		if len(spec.TouchList) > 0 {
			fmt.Fprintf(&b, "Files the spec expects to touch: %s\n", strings.Join(spec.TouchList, ", "))
		}
	} else {
		b.WriteString("(no spec available)\n")
	}
	fmt.Fprintf(&b, "\n[Change set]\nfiles: %d\nlines (added+deleted, untracked included): %d\ndiff_sha256: %s\n\n", files, lines, diffSHA)
	b.WriteString("[Diff]\n")
	b.WriteString(truncatePatch(patch, reviewPatchLimit))
	b.WriteString("\n\n[Checks linked to acceptance criteria]\n")
	shown := 0
	for _, r := range runs {
		if strings.TrimSpace(r.CriterionID) == "" {
			continue
		}
		if shown >= reviewRunsShown {
			b.WriteString("(older runs omitted)\n")
			break
		}
		fmt.Fprintf(&b, "- criterion %s: kind=%s status=%s run=%d head=%s\n", r.CriterionID, r.Kind, r.Status, r.ID, r.HeadSHA)
		shown++
	}
	if shown == 0 {
		b.WriteString("(none: no verification run is linked to a criterion)\n")
	}
	b.WriteString(`
[Reviewer rules]
1. Minimal diff: no unrelated edits, renames, formatting churn, generated or vendored files, or dead code.
2. Scope: every changed file must be needed by the spec or one of its acceptance criteria; call out out-of-scope files by name.
3. Cross-stack: an API, schema, config or interface change must update every caller, fixture and test it breaks in this same change set.
4. Proof quality: each criterion needs a real executed check (build, typecheck, lint, unit, integration, e2e, ...). A manual or skipped run does not prove anything.
5. Secrets: FAIL for committed credentials, tokens, private keys, internal hostnames/URLs, or customer data.
6. Answer with VERDICT: PASS or VERDICT: FAIL on the first line, then at most two sentences. Judge only what is shown here.
`)
	return b.String()
}

// truncatePatch clips the diff at max bytes on a rune boundary, marking the
// cut so the reviewer knows the tail is missing.
func truncatePatch(patch string, max int) string {
	if max <= 0 || len(patch) <= max {
		return patch
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(patch[cut]) {
		cut--
	}
	if cut == 0 {
		cut = max
	}
	return patch[:cut] + "\n[... diff truncated: " + strconv.Itoa(len(patch)-cut) + " bytes omitted ...]"
}
