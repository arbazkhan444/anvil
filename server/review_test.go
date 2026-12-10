package server

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/arbaz-wft/anvil/db"
)

func TestReviewThresholdFromEnv(t *testing.T) {
	cases := []struct {
		raw  string
		want int
	}{
		{raw: "", want: reviewDefaultThreshold},
		{raw: "   ", want: reviewDefaultThreshold},
		{raw: "nope", want: reviewDefaultThreshold},
		{raw: "0", want: reviewDefaultThreshold},
		{raw: "-5", want: reviewDefaultThreshold},
		{raw: "10001", want: reviewDefaultThreshold},
		{raw: "1", want: 1},
		{raw: "42", want: 42},
		{raw: " 10000 ", want: 10000},
	}
	for _, tc := range cases {
		if got := reviewThresholdFromEnv(tc.raw); got != tc.want {
			t.Errorf("reviewThresholdFromEnv(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

func TestReviewThresholdReadsEnv(t *testing.T) {
	t.Setenv("ANVIL_REVIEW_THRESHOLD", "77")
	if got := (&Server{}).reviewThreshold(); got != 77 {
		t.Fatalf("reviewThreshold = %d, want 77", got)
	}
	t.Setenv("ANVIL_REVIEW_THRESHOLD", "off")
	if got := (&Server{}).reviewThreshold(); got != reviewDefaultThreshold {
		t.Fatalf("reviewThreshold with a bad value = %d, want %d", got, reviewDefaultThreshold)
	}
}

// TestBuildReviewPrompt pins what the reviewer is shown: the approved criteria,
// the sized diff, the criterion-linked checks, the exact rules, and a clipped
// patch that names the truncation.
func TestBuildReviewPrompt(t *testing.T) {
	spec := &db.Spec{
		Problem:    "add a health endpoint",
		Scope:      "server/router",
		Acceptance: []db.AcceptanceCriterion{{ID: "ac-1", Text: "GET /healthz returns 200"}},
		TouchList:  []string{"server/router.go", "server/router_test.go"},
		Status:     "approved",
	}
	runs := []db.VerificationRun{
		{ID: 12, CriterionID: "ac-1", Kind: "unit", Status: "pass", HeadSHA: "abc123"},
		{ID: 13, CriterionID: "", Kind: "lint", Status: "pass", HeadSHA: "abc123"},
	}
	prompt := buildReviewPrompt(spec, 4, 180, "deadbeef", "diff --git a/server/router.go b/server/router.go\n+ok\n", runs)
	for _, want := range []string{
		"add a health endpoint",
		"ac-1: GET /healthz returns 200",
		"server/router.go",
		"files: 4",
		"lines (added+deleted, untracked included): 180",
		"diff_sha256: deadbeef",
		"+ok",
		"criterion ac-1: kind=unit status=pass run=12 head=abc123",
		"VERDICT: PASS",
		"Secrets:",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
	if strings.Contains(prompt, "run=13") {
		t.Error("prompt listed a run that is not linked to a criterion")
	}
}

func TestBuildReviewPromptTruncatesPatch(t *testing.T) {
	tail := "THIS-TAIL-MUST-NOT-REACH-THE-MODEL"
	patch := strings.Repeat("+filler line\n", reviewPatchLimit) + tail
	prompt := buildReviewPrompt(nil, 1, 1000, "sha", patch, nil)
	if strings.Contains(prompt, tail) {
		t.Fatal("prompt kept the patch tail beyond the 32 KiB cap")
	}
	if !strings.Contains(prompt, "diff truncated") {
		t.Fatal("prompt does not mark the truncated patch")
	}
	if len(prompt) > reviewPatchLimit+4096 {
		t.Fatalf("prompt is %d bytes, larger than the patch cap allows", len(prompt))
	}
}

func TestTruncatePatchKeepsValidUTF8(t *testing.T) {
	// Every é is two bytes; an odd cut would split one without the boundary walk.
	patch := strings.Repeat("é", 100)
	got := truncatePatch(patch, 7)
	if !utf8.ValidString(got) {
		t.Fatalf("truncatePatch returned invalid UTF-8: %q", got)
	}
	if !strings.Contains(got, "diff truncated") {
		t.Fatalf("truncatePatch did not mark the cut: %q", got)
	}
	if truncatePatch("short", 100) != "short" {
		t.Fatal("truncatePatch changed a patch that fits")
	}
}
