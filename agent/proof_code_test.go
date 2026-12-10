package agent

import (
	"strings"
	"testing"

	"github.com/arbaz-wft/anvil/db"
)

// codeProofFixture is the all-green baseline: an approved spec with two
// criteria, each covered by a passing non-manual run against the checkout head.
func codeProofFixture() codeProofInput {
	return codeProofInput{
		Approved: true,
		Criteria: []db.AcceptanceCriterion{
			{ID: "ac-1", Text: "the unit test passes"},
			{ID: "ac-2", Text: "lint is clean"},
		},
		Runs: []db.VerificationRun{
			{ID: 1, CriterionID: "ac-1", Kind: "unit", Status: "pass", HeadSHA: "abc123"},
			{ID: 2, CriterionID: "ac-2", Kind: "lint", Status: "pass", HeadSHA: "abc123"},
		},
		CheckoutHead: "abc123",
	}
}

func TestCodeProofEvaluate(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*codeProofInput)
		met    bool
		want   string // substring of the reason
	}{
		{
			name:   "all criteria green",
			mutate: func(*codeProofInput) {},
			met:    true,
			want:   "2 acceptance criteria verified",
		},
		{
			name: "missing criterion",
			mutate: func(in *codeProofInput) {
				in.Criteria = append(in.Criteria, db.AcceptanceCriterion{ID: "ac-3", Text: "docs updated"})
			},
			met:  false,
			want: `"ac-3" has no verification run`,
		},
		{
			name: "later fail supersedes an earlier pass",
			mutate: func(in *codeProofInput) {
				in.Runs = append(in.Runs, db.VerificationRun{ID: 3, CriterionID: "ac-1", Kind: "unit", Status: "fail", HeadSHA: "abc123"})
			},
			met:  false,
			want: "latest run 3 is fail",
		},
		{
			name: "later error supersedes an earlier pass",
			mutate: func(in *codeProofInput) {
				in.Runs = append(in.Runs, db.VerificationRun{ID: 4, CriterionID: "ac-2", Kind: "lint", Status: "error", HeadSHA: "abc123"})
			},
			met:  false,
			want: "latest run 4 is error",
		},
		{
			name: "later pass after a fail is green",
			mutate: func(in *codeProofInput) {
				in.Runs = append(in.Runs,
					db.VerificationRun{ID: 3, CriterionID: "ac-1", Kind: "unit", Status: "fail", HeadSHA: "abc123"},
					db.VerificationRun{ID: 5, CriterionID: "ac-1", Kind: "unit", Status: "pass", HeadSHA: "abc123"},
				)
			},
			met:  true,
			want: "2 acceptance criteria verified",
		},
		{
			name: "skipped latest run is not a pass",
			mutate: func(in *codeProofInput) {
				in.Runs = append(in.Runs, db.VerificationRun{ID: 6, CriterionID: "ac-2", Kind: "lint", Status: "skipped", HeadSHA: "abc123"})
			},
			met:  false,
			want: "is skipped, not pass",
		},
		{
			name: "manual kind cannot prove a code criterion",
			mutate: func(in *codeProofInput) {
				in.Runs[0].Kind = "manual"
			},
			met:  false,
			want: `"manual" run`,
		},
		{
			name: "head mismatch",
			mutate: func(in *codeProofInput) {
				in.Runs[1].HeadSHA = "deadbee"
			},
			met:  false,
			want: "not checkout head abc123",
		},
		{
			name: "empty run head with a checkout head",
			mutate: func(in *codeProofInput) {
				in.Runs[0].HeadSHA = ""
			},
			met:  false,
			want: "has no head_sha",
		},
		{
			name: "no checkout head skips the head check",
			mutate: func(in *codeProofInput) {
				in.CheckoutHead = ""
				in.Runs[0].HeadSHA = ""
				in.Runs[1].HeadSHA = "whatever"
			},
			met:  true,
			want: "2 acceptance criteria verified",
		},
		{
			name: "large change needs a reviewer and has none",
			mutate: func(in *codeProofInput) {
				in.DiffLines = 200
				in.ReviewThreshold = 150
			},
			met:  false,
			want: "reviewer pass is required",
		},
		{
			name: "large change with a passing reviewer",
			mutate: func(in *codeProofInput) {
				in.DiffLines = 200
				in.ReviewThreshold = 150
				in.ReviewerPass = true
			},
			met:  true,
			want: "2 acceptance criteria verified",
		},
		{
			name: "large change with a failed reviewer",
			mutate: func(in *codeProofInput) {
				in.DiffLines = 200
				in.ReviewThreshold = 150
				in.ReviewerPass = false
			},
			met:  false,
			want: "reviewer pass is required",
		},
		{
			name: "small change needs no reviewer",
			mutate: func(in *codeProofInput) {
				in.DiffLines = 40
				in.ReviewThreshold = 150
			},
			met:  true,
			want: "2 acceptance criteria verified",
		},
		{
			name: "change exactly at the threshold needs a reviewer",
			mutate: func(in *codeProofInput) {
				in.DiffLines = 150
				in.ReviewThreshold = 150
			},
			met:  false,
			want: "reviewer pass is required",
		},
		{
			name: "no threshold disables the reviewer gate",
			mutate: func(in *codeProofInput) {
				in.DiffLines = 5000
				in.ReviewThreshold = 0
			},
			met:  true,
			want: "2 acceptance criteria verified",
		},
		{
			name: "approved spec without criteria",
			mutate: func(in *codeProofInput) {
				in.Criteria = nil
			},
			met:  false,
			want: "no acceptance criteria",
		},
		{
			name: "no approved spec",
			mutate: func(in *codeProofInput) {
				in.Approved = false
			},
			met:  false,
			want: "no approved spec",
		},
		{
			name: "unassigned runs do not cover a criterion",
			mutate: func(in *codeProofInput) {
				in.Criteria = []db.AcceptanceCriterion{{ID: "ac-9", Text: "uncovered"}}
				in.Runs = []db.VerificationRun{{ID: 7, Kind: "unit", Status: "pass", HeadSHA: "abc123"}}
			},
			met:  false,
			want: `"ac-9" has no verification run`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := codeProofFixture()
			tc.mutate(&in)
			met, reason := evaluateCodeProof(in)
			if met != tc.met {
				t.Fatalf("evaluateCodeProof = %v (%q), want %v", met, reason, tc.met)
			}
			if !strings.Contains(reason, tc.want) {
				t.Fatalf("reason %q does not contain %q", reason, tc.want)
			}
		})
	}
}
