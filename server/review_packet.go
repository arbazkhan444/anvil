package server

// Deterministic review packet (ANV-054).
//
// The packet is Markdown assembled from data the panel already stores: the task,
// its spec, every verification run and the checkout's change-set metadata. No
// model is involved, so the same task state always renders the same packet. The
// unified patch is deliberately omitted; the file list below is the summary and
// the Changes tab carries the diff.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/arbaz-wft/anvil/db"
)

const (
	// packetReviewerTarget marks the machine reviewer run (see review.go's
	// recordReviewRun); the package agent helper of the same name is not visible.
	packetReviewerTarget = "reviewer"
	// packetHumanReviewTarget marks the run a human approve/reject wrote.
	packetHumanReviewTarget = "human_review"
)

// taskReviewPacket is the Packet tab payload.
type taskReviewPacket struct {
	Markdown    string    `json:"markdown"`
	GeneratedAt time.Time `json:"generated_at"`
}

// reviewPacketInput is everything the pure builder renders. The handler fills it
// from the task, its spec, runs and checkout; tests build it directly.
type reviewPacketInput struct {
	TaskID          int64
	TaskName        string
	TaskGoal        string
	TaskDescription string
	Domain          string
	Status          string
	Spec            *db.Spec
	Runs            []db.VerificationRun
	// Change is the checkout's change-set metadata; nil when no diff can be read.
	Change *taskChangeSet
	// CheckoutNote explains a nil Change ("no checkout", "checkout not active").
	CheckoutNote    string
	ReviewThreshold int
}

// packetCriterion is one acceptance criterion with the status of its latest run.
type packetCriterion struct {
	Criterion db.AcceptanceCriterion
	Run       *db.VerificationRun
	Status    string
}

// packetRunSummary is the JSON summary shape of reviewer and human review runs.
type packetRunSummary struct {
	Verdict  string `json:"verdict"`
	Decision string `json:"decision"`
	Note     string `json:"note"`
	Required *bool  `json:"required"`
}

// packetLine flattens free text onto one line. Headings and table cells cannot
// contain a newline without breaking the Markdown structure.
func packetLine(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.TrimSpace(s)
}

// packetCell renders one table cell: one line, pipes escaped, "—" when empty.
func packetCell(s string) string {
	s = packetLine(s)
	if s == "" {
		return "—"
	}
	return strings.ReplaceAll(s, "|", `\|`)
}

// packetValue renders a bullet value: one line, "—" when empty.
func packetValue(s string) string {
	s = packetLine(s)
	if s == "" {
		return "—"
	}
	return s
}

// packetShortSHA is the 12-character form used throughout the packet.
func packetShortSHA(sha string) string {
	sha = strings.TrimSpace(sha)
	if len(sha) > 12 {
		return sha[:12]
	}
	if sha == "" {
		return "—"
	}
	return sha
}

// packetDuration renders a run duration the way time.Duration prints it: 840ms,
// 1.5s, 1m0s.
func packetDuration(ms int) string {
	if ms <= 0 {
		return "0s"
	}
	return (time.Duration(ms) * time.Millisecond).String()
}

// packetCriterionStatuses pairs every spec criterion with its LATEST linked run
// (highest id wins: a later fail supersedes an earlier pass) and the status the
// packet shows. A criterion without a run is "not verified".
func packetCriterionStatuses(spec *db.Spec, runs []db.VerificationRun) []packetCriterion {
	if spec == nil {
		return nil
	}
	latest := make(map[string]*db.VerificationRun, len(runs))
	for i := range runs {
		run := &runs[i]
		id := strings.TrimSpace(run.CriterionID)
		if id == "" {
			continue
		}
		if prev, ok := latest[id]; !ok || run.ID > prev.ID {
			latest[id] = run
		}
	}
	out := make([]packetCriterion, 0, len(spec.Acceptance))
	for _, criterion := range spec.Acceptance {
		entry := packetCriterion{Criterion: criterion, Status: "not verified"}
		if run, ok := latest[strings.TrimSpace(criterion.ID)]; ok {
			entry.Run = run
			entry.Status = run.Status
		}
		out = append(out, entry)
	}
	return out
}

// latestReviewerRun returns the newest machine reviewer run (highest id), or nil.
func latestReviewerRun(runs []db.VerificationRun) *db.VerificationRun {
	var latest *db.VerificationRun
	for i := range runs {
		if runs[i].Target != packetReviewerTarget {
			continue
		}
		if latest == nil || runs[i].ID > latest.ID {
			latest = &runs[i]
		}
	}
	return latest
}

// packetReviewerSatisfied reports whether run covers the checkout head and
// passed. A below-threshold attestation (required=false) is not a review and
// never satisfies a required gate.
func packetReviewerSatisfied(run *db.VerificationRun, head string) bool {
	if run == nil || run.Status != "pass" {
		return false
	}
	if head != "" && run.HeadSHA != head {
		return false
	}
	var summary struct {
		Required *bool `json:"required"`
	}
	if json.Unmarshal(run.Summary, &summary) != nil {
		return false
	}
	return summary.Required == nil || *summary.Required
}

// packetProofGaps lists every reason a human should not accept the change yet:
// missing/failed criteria, a stale head, a missing reviewer pass, and no
// checkout to review.
func packetProofGaps(in reviewPacketInput, criteria []packetCriterion) []string {
	gaps := make([]string, 0, 8)
	end := func(s string) { gaps = append(gaps, s) }
	if in.Spec == nil {
		end("No spec has been drafted, so no acceptance criterion can be proven.")
	} else {
		if in.Spec.Status != "approved" {
			end(fmt.Sprintf("The spec is %s, not approved; its criteria are not the task's contract yet.", in.Spec.Status))
		}
		if len(in.Spec.Acceptance) == 0 {
			end("The spec has no acceptance criteria, so there is nothing to prove.")
		}
	}
	head := ""
	if in.Change != nil {
		head = strings.TrimSpace(in.Change.HeadSHA)
	}
	for _, criterion := range criteria {
		id := strings.TrimSpace(criterion.Criterion.ID)
		switch {
		case criterion.Run == nil:
			end(fmt.Sprintf("Acceptance criterion %q has no verification run.", id))
		case criterion.Run.Status != "pass":
			end(fmt.Sprintf("Acceptance criterion %q's latest run %d is %s, not pass.", id, criterion.Run.ID, criterion.Run.Status))
		case head != "" && criterion.Run.HeadSHA == "":
			end(fmt.Sprintf("Acceptance criterion %q's passing run %d has no head_sha; checks must run against checkout head %s.",
				id, criterion.Run.ID, packetShortSHA(head)))
		case head != "" && criterion.Run.HeadSHA != head:
			end(fmt.Sprintf("Acceptance criterion %q's passing run %d ran against head %s, not checkout head %s.",
				id, criterion.Run.ID, packetShortSHA(criterion.Run.HeadSHA), packetShortSHA(head)))
		}
	}
	if in.Change == nil {
		end("The task has no readable checkout, so the change set, head and reviewer gate cannot be evaluated.")
	} else if gap := packetReviewerGap(in, head); gap != "" {
		end(gap)
	}
	return gaps
}

// packetReviewerGap reports the missing reviewer pass when the change set is at
// or above the review threshold.
func packetReviewerGap(in reviewPacketInput, head string) string {
	if in.Change == nil || in.ReviewThreshold <= 0 {
		return ""
	}
	lines := in.Change.TotalAdded + in.Change.TotalDeleted
	if lines < in.ReviewThreshold {
		return ""
	}
	latest := latestReviewerRun(in.Runs)
	if latest == nil {
		return fmt.Sprintf("A reviewer pass is required for this %d-line change set (threshold %d) and no reviewer run has been recorded.",
			lines, in.ReviewThreshold)
	}
	if packetReviewerSatisfied(latest, head) {
		return ""
	}
	if latest.Status != "pass" {
		return fmt.Sprintf("A reviewer pass is required for this %d-line change set (threshold %d), but the latest reviewer run %d is %s.",
			lines, in.ReviewThreshold, latest.ID, latest.Status)
	}
	return fmt.Sprintf("A reviewer pass is required for this %d-line change set (threshold %d), but reviewer run %d does not cover the checkout head %s.",
		lines, in.ReviewThreshold, latest.ID, packetShortSHA(head))
}

// packetSummary decodes a run's review summary; a malformed summary leaves the
// zero value so the packet still renders.
func packetSummary(run db.VerificationRun) packetRunSummary {
	var summary packetRunSummary
	_ = json.Unmarshal(run.Summary, &summary)
	return summary
}

// writePacketTable writes a Markdown table header row and its separator.
func writePacketTable(b *strings.Builder, headers ...string) {
	b.WriteString("| " + strings.Join(headers, " | ") + " |\n")
	seps := make([]string, len(headers))
	for i := range seps {
		seps[i] = "---"
	}
	b.WriteString("| " + strings.Join(seps, " | ") + " |\n")
}

// buildTaskReviewPacket assembles the packet. It is pure: the same input always
// produces the same Markdown.
func buildTaskReviewPacket(in reviewPacketInput) string {
	var b strings.Builder
	name := packetLine(in.TaskName)
	if name == "" {
		name = fmt.Sprintf("Task %d", in.TaskID)
	}
	criteria := packetCriterionStatuses(in.Spec, in.Runs)

	fmt.Fprintf(&b, "# Review packet: %s\n\n", name)
	fmt.Fprintf(&b, "- **Task:** %d — %s\n", in.TaskID, name)
	fmt.Fprintf(&b, "- **Domain:** %s\n", packetValue(in.Domain))
	fmt.Fprintf(&b, "- **Status:** %s\n", packetValue(in.Status))
	fmt.Fprintf(&b, "- **Goal:** %s\n", packetValue(in.TaskGoal))
	if strings.TrimSpace(in.TaskDescription) != "" {
		fmt.Fprintf(&b, "- **Description:** %s\n", packetLine(in.TaskDescription))
	}

	b.WriteString("\n## Specification\n\n")
	if in.Spec == nil {
		b.WriteString("No spec has been drafted for this task.\n\n")
	} else {
		spec := in.Spec
		fmt.Fprintf(&b, "- **Status:** %s\n", packetValue(spec.Status))
		if spec.ApprovedAt != nil {
			fmt.Fprintf(&b, "- **Approved at:** %s\n", spec.ApprovedAt.UTC().Format(time.RFC3339))
		}
		fmt.Fprintf(&b, "- **Problem:** %s\n", packetValue(spec.Problem))
		fmt.Fprintf(&b, "- **Scope:** %s\n", packetValue(spec.Scope))
		if strings.TrimSpace(spec.Risks) != "" {
			fmt.Fprintf(&b, "- **Declared risks:** %s\n", packetLine(spec.Risks))
		}
		b.WriteString("\n### Acceptance criteria\n\n")
		if len(criteria) == 0 {
			b.WriteString("The spec has no acceptance criteria.\n\n")
		} else {
			writePacketTable(&b, "Criterion", "Text", "Test hint", "Status")
			for _, criterion := range criteria {
				fmt.Fprintf(&b, "| %s | %s | %s | %s |\n",
					packetCell(criterion.Criterion.ID), packetCell(criterion.Criterion.Text),
					packetCell(criterion.Criterion.TestHint), packetCell(criterion.Status))
			}
			b.WriteString("\n")
		}
	}

	b.WriteString("## Change set\n\n")
	if in.Change == nil {
		note := packetLine(in.CheckoutNote)
		if note == "" {
			note = "No checkout is attached to this task, so there is no change set to review."
		}
		fmt.Fprintf(&b, "%s\n\n", note)
	} else {
		fmt.Fprintf(&b, "- **Branch:** %s\n", packetValue(in.Change.Branch))
		fmt.Fprintf(&b, "- **Base → head:** %s → %s\n",
			packetShortSHA(in.Change.BaseSHA), packetShortSHA(in.Change.HeadSHA))
		fmt.Fprintf(&b, "- **Files:** %d (+%d / -%d)\n\n",
			len(in.Change.Files), in.Change.TotalAdded, in.Change.TotalDeleted)
		if len(in.Change.Files) == 0 {
			b.WriteString("The checkout matches its base commit.\n\n")
		} else {
			writePacketTable(&b, "File", "Status", "Added", "Deleted")
			for _, file := range in.Change.Files {
				added, deleted := "—", "—"
				if file.Added > 0 {
					added = fmt.Sprintf("+%d", file.Added)
				}
				if file.Deleted > 0 {
					deleted = fmt.Sprintf("-%d", file.Deleted)
				}
				fmt.Fprintf(&b, "| %s | %s | %s | %s |\n",
					packetCell(file.Path), packetCell(file.Status), added, deleted)
			}
			b.WriteString("\n")
		}
		b.WriteString("The unified patch is omitted from this packet; the file list above is the change set summary. Open the Changes tab for the diff.\n\n")
	}

	b.WriteString("## Checks\n\n")
	checkRows := 0
	reviewRows := 0
	for _, run := range in.Runs {
		if run.Target == packetReviewerTarget || run.Target == packetHumanReviewTarget {
			reviewRows++
			continue
		}
		if checkRows == 0 {
			writePacketTable(&b, "ID", "Kind", "Criterion", "Status", "Duration", "Evidence")
		}
		evidence := "—"
		if run.EvidenceID != nil {
			evidence = fmt.Sprintf("#%d", *run.EvidenceID)
		}
		fmt.Fprintf(&b, "| %d | %s | %s | %s | %s | %s |\n",
			run.ID, packetCell(run.Kind), packetCell(run.CriterionID), packetCell(run.Status),
			packetDuration(run.DurationMS), evidence)
		checkRows++
	}
	if checkRows == 0 {
		b.WriteString("No verification runs have been recorded.\n")
	} else if reviewRows > 0 {
		b.WriteString("\nMachine reviewer and human review runs are listed under Reviews.\n")
	}
	b.WriteString("\n")

	b.WriteString("## Reviews\n\n### Machine reviewer\n\n")
	reviewerRows := 0
	for _, run := range in.Runs {
		if run.Target != packetReviewerTarget {
			continue
		}
		summary := packetSummary(run)
		if reviewerRows == 0 {
			writePacketTable(&b, "Run", "Verdict", "Required", "Head", "Note")
		}
		verdict := strings.ToUpper(strings.TrimSpace(summary.Verdict))
		if verdict == "" {
			verdict = strings.ToUpper(run.Status)
		}
		required := "—"
		if summary.Required != nil {
			if *summary.Required {
				required = "required"
			} else {
				required = "below threshold"
			}
		}
		fmt.Fprintf(&b, "| %d | %s | %s | %s | %s |\n",
			run.ID, packetCell(verdict), packetCell(required), packetCell(packetShortSHA(run.HeadSHA)),
			packetCell(summary.Note))
		reviewerRows++
	}
	if reviewerRows == 0 {
		b.WriteString("No machine reviewer run has been recorded.\n")
	}

	b.WriteString("\n### Human review\n\n")
	humanRows := 0
	for _, run := range in.Runs {
		if run.Target != packetHumanReviewTarget {
			continue
		}
		summary := packetSummary(run)
		if humanRows == 0 {
			writePacketTable(&b, "Run", "Decision", "Head", "Note")
		}
		decision := strings.TrimSpace(summary.Decision)
		if decision == "" {
			decision = run.Status
		}
		fmt.Fprintf(&b, "| %d | %s | %s | %s |\n",
			run.ID, packetCell(decision), packetCell(packetShortSHA(run.HeadSHA)), packetCell(summary.Note))
		humanRows++
	}
	if humanRows == 0 {
		b.WriteString("No human review has been recorded.\n")
	}

	b.WriteString("\n## Risks and proof gaps\n\n")
	gaps := packetProofGaps(in, criteria)
	if len(gaps) == 0 {
		b.WriteString("- No proof gaps detected: every acceptance criterion has a passing run against the checkout head, and the reviewer gate is satisfied.\n")
	} else {
		for _, gap := range gaps {
			fmt.Fprintf(&b, "- %s\n", gap)
		}
	}
	return b.String()
}

// collectTaskChangeMetadata reads the checkout's diff metadata without building
// the patch: numstat for tracked files, untracked names with a line count, and
// the live head. Every git call is the shared read-only form (no shell, per
// command safe.directory, external diff and textconv disabled).
func collectTaskChangeMetadata(ctx context.Context, root, branch, base string) (*taskChangeSet, error) {
	base = strings.TrimSpace(base)
	if !validCommitSHA(base) {
		return nil, fmt.Errorf("%w: checkout base commit %q is invalid", errCheckoutInvalid, base)
	}
	head, err := changeSetHead(ctx, root)
	if err != nil {
		return nil, err
	}
	numstat, _, err := runGitReadOnly(ctx, root, 0,
		"diff", "--numstat", "--no-color", "--no-ext-diff", "--no-textconv", base)
	if err != nil {
		return nil, err
	}
	files := parseDiffNumstat(numstat)
	untracked, _, err := runGitReadOnly(ctx, root, 0, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	files = append(files, untrackedChangeFiles(root, untracked)...)
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	totalAdded, totalDeleted := 0, 0
	for _, file := range files {
		totalAdded += file.Added
		totalDeleted += file.Deleted
	}
	return &taskChangeSet{
		Branch:       branch,
		BaseSHA:      base,
		HeadSHA:      head,
		Files:        files,
		TotalAdded:   totalAdded,
		TotalDeleted: totalDeleted,
	}, nil
}

// reviewPacketChange resolves the checkout and its metadata. A missing or dead
// checkout is a note in the packet, not an error: the reader still needs to see
// why nothing can be reviewed.
func (s *Server) reviewPacketChange(ctx context.Context, id string, row *db.TaskCheckout) (*taskChangeSet, string) {
	if row == nil {
		return nil, "No checkout is attached to this task, so there is no change set to review."
	}
	root, err := taskCheckoutRoot(s.m.dir, id, row)
	if err != nil {
		if errors.Is(err, errCheckoutInactive) {
			return nil, "The task checkout is not active, so there is no change set to review."
		}
		return nil, "The task checkout path could not be verified, so there is no change set to review."
	}
	set, err := collectTaskChangeMetadata(ctx, root, row.Branch, row.BaseSHA)
	if err != nil {
		return nil, "The task change set could not be read from the checkout, so there is no change set to review."
	}
	return set, ""
}

// GET /api/tasks/{id}/review-packet
func (s *Server) getTaskReviewPacket(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	task, id, ok := s.checkoutTask(w, r)
	if !ok {
		return
	}
	taskID, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid task id")
		return
	}
	ctx := r.Context()
	spec, err := pg.SpecByTask(ctx, taskID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	runs, err := pg.ListVerificationRuns(ctx, taskID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	domain, err := pg.TaskDomain(ctx, taskID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	row, err := pg.CheckoutByTask(ctx, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	change, checkoutNote := s.reviewPacketChange(ctx, id, row)
	status := strings.TrimSpace(task.Status)
	if status == "" && s.engine != nil {
		status = s.resolvedTaskStatus(task)
	}
	if status == "" {
		status = "created"
	}
	in := reviewPacketInput{
		TaskID:          taskID,
		TaskName:        task.Name,
		TaskGoal:        task.Goal,
		TaskDescription: task.Description,
		Domain:          domain,
		Status:          status,
		Spec:            spec,
		Runs:            runs,
		Change:          change,
		CheckoutNote:    checkoutNote,
		ReviewThreshold: s.reviewThreshold(),
	}
	writeJSON(w, http.StatusOK, taskReviewPacket{
		Markdown:    buildTaskReviewPacket(in),
		GeneratedAt: time.Now().UTC(),
	})
}
