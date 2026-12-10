package agent

import (
	"strings"
	"testing"
)

var codePackPromptKeys = []string{
	"code",
	"code_intake",
	"code_goals",
	"code_planner",
	"code_worker",
	"code_reviewer",
	"code_reporter",
}

// TestCodePromptSeeds pins the code pack's seeded prompts: every key exists with
// a substantive body, and no body embeds another code key (a pasted key would
// make a naive lookup resolve the wrong prompt). The bare "code" key is skipped
// as a needle because it is ordinary prose inside these prompts.
func TestCodePromptSeeds(t *testing.T) {
	seeds := BuiltinPromptSeeds()

	for _, key := range codePackPromptKeys {
		body, ok := seeds[key]
		if !ok {
			t.Fatalf("BuiltinPromptSeeds() missing key %q", key)
		}
		if strings.TrimSpace(body) == "" {
			t.Errorf("seed %q has an empty body", key)
		}
		if len(body) <= 200 {
			t.Errorf("seed %q has %d chars, want > 200", key, len(body))
		}
	}

	for _, key := range codePackPromptKeys {
		for _, other := range codePackPromptKeys {
			if other == key || other == "code" {
				continue
			}
			if strings.Contains(seeds[key], other) {
				t.Errorf("seed %q embeds another code key %q", key, other)
			}
		}
	}
}
