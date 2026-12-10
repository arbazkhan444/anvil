package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/arbaz-wft/anvil/db"
)

func reviewPacketContains(t *testing.T, markdown, want string) {
	t.Helper()
	if !strings.Contains(markdown, want) {
		t.Fatalf("packet is missing %q:\n%s", want, markdown)
	}
}

func TestReviewPacketBuild(t *testing.T) {
	base := strings.Repeat("b", 40)
	head := strings.Repeat("a", 40)
	approvedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var evidenceID int64 = 9

	spec := &db.Spec{
		ID:         1,
		TaskID:     7,
		Problem:    "Let an operator turn a code request into a task.",
		Scope:      "Intake chat and its draft spec.",
		Status:     "approved",
		ApprovedAt: &approvedAt,
		Acceptance: []db.AcceptanceCriterion{
			{ID: "ac-1", Text: "Starting intake opens a task-bound conversation.", TestHint: "npm run build:static"},
			{ID: "ac-2", Text: "The draft spec lists testable criteria.", TestHint: "go test ./server"},
		},
		Risks: "The intake agent could ask too many questions.",
	}
	newInput := func() reviewPacketInput {
		return reviewPacketInput{
			TaskID:          7,
			TaskName:        "Add intake",
			TaskGoal:        "Let an operator start intake from the task.",
			TaskDescription: "Adds a Start intake button to the Checks tab.",
			Domain:          "code",
			Status:          "running",
			Spec:            spec,
			ReviewThreshold: 150,
			Change: &taskChangeSet{
				Branch:  "anvil/7",
				BaseSHA: base,
				HeadSHA: head,
				Files: []taskChangeFile{
					{Path: "server/review_packet.go", Added: 150, Status: "added"},
					{Path: "web/src/lib/api.ts", Added: 12, Deleted: 3, Status: "modified"},
				},
				TotalAdded:   162,
				TotalDeleted: 3,
			},
		}
	}
	criterionRuns := []db.VerificationRun{
		{ID: 1, CriterionID: "ac-1", Kind: "unit", Status: "pass", HeadSHA: head, DurationMS: 1500, EvidenceID: &evidenceID},
		{ID: 2, CriterionID: "ac-2", Kind: "integration", Status: "pass", HeadSHA: head, DurationMS: 840},
	}
	reviewerRun := db.VerificationRun{
		ID: 3, Kind: "manual", Target: packetReviewerTarget, Status: "pass", HeadSHA: head,
		Summary: json.RawMessage(`{"required":true,"verdict":"PASS","note":"Minimal and in scope."}`),
	}

	cases := []struct {
		name    string
		in      reviewPacketInput
		want    []string
		notWant []string
	}{
		{
			name: "all green",
			in: func() reviewPacketInput {
				in := newInput()
				in.Runs = append(append([]db.VerificationRun{}, criterionRuns...), reviewerRun)
				return in
			}(),
			want: []string{
				"# Review packet: Add intake",
				"- **Task:** 7 — Add intake",
				"- **Domain:** code",
				"- **Status:** running",
				"- **Goal:** Let an operator start intake from the task.",
				"- **Approved at:** 2026-01-02T03:04:05Z",
				"- **Declared risks:** The intake agent could ask too many questions.",
				"| ac-1 | Starting intake opens a task-bound conversation. | npm run build:static | pass |",
				"- **Base → head:** bbbbbbbbbbbb → aaaaaaaaaaaa",
				"- **Files:** 2 (+162 / -3)",
				"| server/review_packet.go | added | +150 | — |",
				"| web/src/lib/api.ts | modified | +12 | -3 |",
				"| 1 | unit | ac-1 | pass | 1.5s | #9 |",
				"| 3 | PASS | required | aaaaaaaaaaaa | Minimal and in scope. |",
				"Machine reviewer and human review runs are listed under Reviews.",
				"No proof gaps detected",
			},
		},
		{
			name: "missing criterion",
			in: func() reviewPacketInput {
				in := newInput()
				in.Runs = []db.VerificationRun{criterionRuns[0], reviewerRun}
				return in
			}(),
			want: []string{
				"| ac-2 | The draft spec lists testable criteria. | go test ./server | not verified |",
				`Acceptance criterion "ac-2" has no verification run.`,
			},
			notWant: []string{"No proof gaps detected"},
		},
		{
			name: "latest fail supersedes earlier pass",
			in: func() reviewPacketInput {
				in := newInput()
				in.Runs = []db.VerificationRun{
					criterionRuns[0],
					{ID: 9, CriterionID: "ac-1", Kind: "unit", Status: "fail", HeadSHA: head},
					criterionRuns[1],
					reviewerRun,
				}
				return in
			}(),
			want: []string{
				"| ac-1 | Starting intake opens a task-bound conversation. | npm run build:static | fail |",
				`Acceptance criterion "ac-1"'s latest run 9 is fail, not pass.`,
			},
			notWant: []string{"No proof gaps detected"},
		},
		{
			name: "missing reviewer",
			in: func() reviewPacketInput {
				in := newInput()
				in.Runs = criterionRuns
				return in
			}(),
			want: []string{
				"No machine reviewer run has been recorded.",
				"A reviewer pass is required for this 165-line change set (threshold 150) and no reviewer run has been recorded.",
			},
			notWant: []string{"No proof gaps detected"},
		},
		{
			name: "no checkout",
			in: func() reviewPacketInput {
				in := newInput()
				in.Change = nil
				in.Runs = criterionRuns
				return in
			}(),
			want: []string{
				"No checkout is attached to this task, so there is no change set to review.",
				"The task has no readable checkout, so the change set, head and reviewer gate cannot be evaluated.",
			},
			notWant: []string{"No proof gaps detected", "**Base → head:**"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			markdown := buildTaskReviewPacket(tc.in)
			for _, want := range tc.want {
				reviewPacketContains(t, markdown, want)
			}
			for _, notWant := range tc.notWant {
				if strings.Contains(markdown, notWant) {
					t.Fatalf("packet unexpectedly contains %q:\n%s", notWant, markdown)
				}
			}
		})
	}
}

// TestReviewPacketDeterministic pins that the builder has no hidden clock or
// map ordering: the same input renders byte-identical Markdown.
func TestReviewPacketDeterministic(t *testing.T) {
	in := reviewPacketInput{
		TaskID: 11,
		Spec: &db.Spec{Status: "draft", Acceptance: []db.AcceptanceCriterion{
			{ID: "ac-2", Text: "second"},
			{ID: "ac-1", Text: "first"},
		}},
		Runs: []db.VerificationRun{
			{ID: 4, CriterionID: "ac-2", Kind: "unit", Status: "pass", HeadSHA: strings.Repeat("c", 40)},
			{ID: 3, CriterionID: "ac-2", Kind: "unit", Status: "fail"},
		},
	}
	first := buildTaskReviewPacket(in)
	second := buildTaskReviewPacket(in)
	if first != second {
		t.Fatalf("builder is not deterministic")
	}
	reviewPacketContains(t, first, "| ac-2 | second | — | pass |")
	reviewPacketContains(t, first, "The spec is draft, not approved")
}

func TestReviewPacketHandlerValidation(t *testing.T) {
	// The zero DB keeps the pg guard satisfied; the bad id is rejected before a
	// query runs.
	s := &Server{m: &Manager{dir: t.TempDir(), pg: &db.DB{}, tasks: map[string]*Task{"7": {ID: "7"}}}}
	req := httptest.NewRequest(http.MethodGet, "/api/tasks/abc/review-packet", nil)
	req.SetPathValue("id", "abc")
	rr := httptest.NewRecorder()
	s.getTaskReviewPacket(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("invalid id: status = %d, want 400 (body %s)", rr.Code, rr.Body)
	}
}

func TestReviewPacketHandlerNoCheckout(t *testing.T) {
	s, _, task := newChangeSetPGFixture(t)

	req := httptest.NewRequest(http.MethodGet, "/api/tasks/"+task.ID+"/review-packet", nil)
	req.SetPathValue("id", task.ID)
	rr := httptest.NewRecorder()
	s.getTaskReviewPacket(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET without checkout: status = %d, want 200 (body %s)", rr.Code, rr.Body)
	}
	var packet taskReviewPacket
	if err := json.Unmarshal(rr.Body.Bytes(), &packet); err != nil {
		t.Fatalf("decode packet: %v (body %s)", err, rr.Body)
	}
	reviewPacketContains(t, packet.Markdown, "No checkout is attached to this task")
	if packet.GeneratedAt.IsZero() {
		t.Fatalf("generated_at is zero")
	}
}
