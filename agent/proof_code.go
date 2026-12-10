package agent

// The code proof gate (ANV-034/035): a code task's goal is met by an approved
// spec whose acceptance criteria are each covered by a passing verification run
// against the checkout head, not by the pentest traffic rules. The policy core is
// pure so it can be table-tested without a database; proveCodeGoal only loads
// the three inputs and closes the goal.

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	actool "github.com/Autumn-27/norma/tool"
	"github.com/arbaz-wft/anvil/db"
)

// codeProofInput is everything the code proof policy judges. Runs are the
// task's verification runs in creation order (ids ascending).
type codeProofInput struct {
	Approved     bool
	Criteria     []db.AcceptanceCriterion
	Runs         []db.VerificationRun
	CheckoutHead string
	// DiffLines is the size of the change set (added+deleted lines plus
	// untracked-file lines). ReviewThreshold is the size at which a reviewer pass
	// becomes mandatory; 0 disables the reviewer gate.
	DiffLines       int
	ReviewThreshold int
	// ReviewerPass reports whether the latest reviewer run approved the exact
	// head+diff being proved (see reviewerPassed).
	ReviewerPass bool
}

// codeProofKinds are the run kinds that can prove a code criterion. "manual" is
// a human attestation, and a skipped run is not a pass.
var codeProofKinds = map[string]bool{
	"build":       true,
	"typecheck":   true,
	"lint":        true,
	"unit":        true,
	"integration": true,
	"e2e":         true,
	"visual":      true,
	"api":         true,
	"db":          true,
}

// evaluateCodeProof applies the definition of done (§9.1):
//   - an approved spec with at least one acceptance criterion;
//   - every criterion's LATEST run is a pass (a later fail/error supersedes an
//     earlier pass — a green run cannot launder a red one);
//   - the run kind can prove code (never "manual");
//   - when a checkout head exists, every counted pass ran against that exact
//     non-empty head_sha;
//   - when the change needs review, a reviewer pass exists.
func evaluateCodeProof(in codeProofInput) (bool, string) {
	if !in.Approved {
		return false, "the task has no approved spec"
	}
	if len(in.Criteria) == 0 {
		return false, "the approved spec has no acceptance criteria"
	}
	latest := make(map[string]*db.VerificationRun, len(in.Runs))
	for i := range in.Runs {
		r := &in.Runs[i]
		if strings.TrimSpace(r.CriterionID) == "" {
			continue
		}
		if prev, ok := latest[r.CriterionID]; !ok || r.ID > prev.ID {
			latest[r.CriterionID] = r
		}
	}
	verified := 0
	for _, c := range in.Criteria {
		r, ok := latest[c.ID]
		if !ok {
			return false, fmt.Sprintf("acceptance criterion %q has no verification run", c.ID)
		}
		if r.Status != "pass" {
			return false, fmt.Sprintf("acceptance criterion %q's latest run %d is %s, not pass", c.ID, r.ID, r.Status)
		}
		if !codeProofKinds[r.Kind] {
			return false, fmt.Sprintf("acceptance criterion %q is proven only by a %q run, which cannot prove a code criterion", c.ID, r.Kind)
		}
		if in.CheckoutHead != "" {
			if r.HeadSHA == "" {
				return false, fmt.Sprintf("acceptance criterion %q's passing run %d has no head_sha; checks must run against checkout head %s", c.ID, r.ID, in.CheckoutHead)
			}
			if r.HeadSHA != in.CheckoutHead {
				return false, fmt.Sprintf("acceptance criterion %q's passing run %d ran against head %s, not checkout head %s", c.ID, r.ID, r.HeadSHA, in.CheckoutHead)
			}
		}
		verified++
	}
	if in.ReviewThreshold > 0 && in.DiffLines >= in.ReviewThreshold && !in.ReviewerPass {
		return false, fmt.Sprintf("a reviewer pass is required for a %d-line change set (threshold %d) and none matches the current head and diff", in.DiffLines, in.ReviewThreshold)
	}
	return true, fmt.Sprintf("%d acceptance criteria verified by passing runs", verified)
}

// proveCodeGoal is prove_goal's code-domain branch. It loads the spec, sizes
// the checkout diff, runs (or reuses) the reviewer when the change set crosses
// the threshold, loads the task's runs, then either refuses (keeping the goal
// open) or closes the goal through the shared tail.
func (t *ToolSet) proveCodeGoal(ctx context.Context, goalID, evidenceID int64, reason string) (actool.Result, error) {
	if t.pg == nil {
		return actool.Errorf("prove_goal refused: the code proof gate requires the Postgres store, and this agent has no database handle"), nil
	}
	spec, err := t.pg.SpecByTask(ctx, t.taskID)
	if err != nil {
		return actool.Errorf(fmt.Sprintf("prove_goal refused (fail-closed): the task's spec could not be read (%v). Goal %d stays open.", err, goalID)), nil
	}
	head := ""
	diffLines := 0
	diffSHA := ""
	checkout, err := t.pg.CheckoutByTask(ctx, strconv.FormatInt(t.taskID, 10))
	if err != nil {
		return actool.Errorf(fmt.Sprintf("prove_goal refused (fail-closed): the task checkout could not be read (%v). Goal %d stays open.", err, goalID)), nil
	}
	// The reviewer gate only matters when a threshold is wired. A checkout is
	// required in that case: an unsized diff cannot be judged.
	needDiff := t.reviewThreshold > 0
	if checkout != nil {
		head = checkout.HeadSHA
	}
	if needDiff && checkout == nil {
		return actool.Errorf(fmt.Sprintf("prove_goal refused (fail-closed): the code reviewer needs a task checkout and none exists. Goal %d stays open.", goalID)), nil
	}
	if needDiff {
		if _, diffLines, diffSHA, _, err = DiffStat(ctx, checkout.Path, checkout.BaseSHA); err != nil {
			return actool.Errorf(fmt.Sprintf("prove_goal refused (fail-closed): the change set could not be sized (%v). Goal %d stays open.", err, goalID)), nil
		}
	}
	// Run or reuse the reviewer before reading the runs, so its verdict is part
	// of this judgment. It is idempotent per diff; an error fails closed.
	if t.reviewChange != nil {
		if err := t.reviewChange(ctx, t.taskID); err != nil {
			return actool.Errorf(fmt.Sprintf("prove_goal refused (fail-closed): the reviewer could not run (%v). Goal %d stays open.", err, goalID)), nil
		}
	}
	runs, err := t.pg.ListVerificationRuns(ctx, t.taskID)
	if err != nil {
		return actool.Errorf(fmt.Sprintf("prove_goal refused (fail-closed): the task's verification runs could not be read (%v). Goal %d stays open.", err, goalID)), nil
	}
	in := codeProofInput{
		Runs:            runs,
		CheckoutHead:    head,
		DiffLines:       diffLines,
		ReviewThreshold: t.reviewThreshold,
		ReviewerPass:    reviewerPassed(runs, head, diffSHA),
	}
	if spec != nil {
		in.Approved = spec.Status == "approved"
		in.Criteria = spec.Acceptance
	}
	met, why := evaluateCodeProof(in)
	if !met {
		return actool.Errorf(fmt.Sprintf("prove_goal refused: the code proof gate is not met (%s). Goal %d stays open: run the repo's checks with run_checks, link passing runs to every acceptance criterion with record_verification, then prove the goal again.", why, goalID)), nil
	}
	closeReason := why
	if r := strings.TrimSpace(reason); r != "" {
		closeReason = why + " — " + r
	}
	return t.closeGoal(goalID, evidenceID, closeReason)
}

// closeGoal is the goal-closing tail shared by prove_goal's pentest and code
// paths: link the proving evidence, mark the goal met, and complete the task
// when every goal of the task is met.
func (t *ToolSet) closeGoal(goalID, evidenceID int64, reason string) (actool.Result, error) {
	if t.ts == nil {
		return actool.Errorf("prove_goal requires a task context (exploration graph)"), nil
	}
	// A code-domain proof needs no evidence node: the goal closes on the recorded
	// verification runs alone, so there is nothing to link.
	if evidenceID > 0 {
		_ = t.ts.Link(evidenceID, db.RelProves, goalID)
	}
	_ = t.ts.SetNodeState(goalID, "met")
	suffix := ""
	if r := strings.TrimSpace(reason); r != "" {
		suffix = ": " + r
	}
	// Each time a goal is marked met, check whether [all goals] of this task are
	// met; if so, automatically judge the task complete (set GoalMet) — no need to
	// rely on the model explicitly calling goal_met.
	if goals, err := t.ts.ListByKind(db.KindGoal, 1000); err == nil && len(goals) > 0 {
		allMet := true
		for _, g := range goals {
			if g.State != "met" {
				allMet = false
				break
			}
		}
		if allMet {
			t.GoalMet = true
			t.Reason = fmt.Sprintf("all %d goals are met (last triggered by goal %d)", len(goals), goalID)
			return actool.Text(fmt.Sprintf("goal %d marked met%s; all goals of this task are met — the task is automatically judged complete", goalID, suffix)), nil
		}
	}
	return actool.Text(fmt.Sprintf("goal %d marked met%s", goalID, suffix)), nil
}
