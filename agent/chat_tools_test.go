package agent

import (
	"slices"
	"testing"
)

// chatToolNames returns the sorted names of a chat agent's base tools.
func chatToolNames(agentKey, workDir string) []string {
	tools := chatBaseTools(agentKey, workDir)
	names := make([]string, 0, len(tools))
	for _, tl := range tools {
		names = append(names, tl.Name())
	}
	slices.Sort(names)
	return names
}

func TestChatToolsReadOnlySets(t *testing.T) {
	workDir := t.TempDir()

	executionTools := []string{"Bash", "Edit", "Glob", "Grep", "LS", "MultiEdit", "Read", "Write"}
	readOnlyTools := []string{"Glob", "Grep", "LS", "Read"}
	mutatingTools := []string{"Bash", "Edit", "MultiEdit", "Write"}

	cases := []struct {
		agentKey  string
		wantExact []string // nil = no exact match, use wantAny
		wantAny   []string
		forbidden []string
	}{
		// Execution agents keep defaultTools unchanged (hover tools such as sleep
		// are part of it too, hence membership rather than an exact list).
		{CodeAgentKey, nil, executionTools, nil},
		{CodeWorkerKey, nil, executionTools, nil},
		{CodePlannerKey, nil, executionTools, nil},
		// Read-only code roles keep the inspection file tools only.
		{CodeIntakeKey, readOnlyTools, readOnlyTools, mutatingTools},
		{CodeReviewerKey, readOnlyTools, readOnlyTools, mutatingTools},
		{CodeReporterKey, readOnlyTools, readOnlyTools, mutatingTools},
		{"assistant", nil, executionTools, nil}, // custom agents keep the full defaults
		{"auto", []string{}, nil, nil},          // orchestration agents execute nothing
	}

	for _, tc := range cases {
		t.Run(tc.agentKey, func(t *testing.T) {
			got := chatToolNames(tc.agentKey, workDir)
			if tc.wantExact != nil {
				if !slices.Equal(got, tc.wantExact) {
					t.Fatalf("chatBaseTools(%q) = %v, want %v", tc.agentKey, got, tc.wantExact)
				}
			}
			for _, name := range tc.wantAny {
				if !slices.Contains(got, name) {
					t.Fatalf("chatBaseTools(%q) = %v, missing %q", tc.agentKey, got, name)
				}
			}
			for _, name := range tc.forbidden {
				if slices.Contains(got, name) {
					t.Fatalf("chatBaseTools(%q) = %v, must not contain %q", tc.agentKey, got, name)
				}
			}
		})
	}
}

// TestChatToolsReadOnlySubsetOfDefaults pins that the read-only filter only ever
// drops tools: every kept tool is one defaultTools already provides.
func TestChatToolsReadOnlySubsetOfDefaults(t *testing.T) {
	workDir := t.TempDir()
	all := chatToolNames(CodeAgentKey, workDir)
	for _, key := range []string{CodeIntakeKey, CodeReviewerKey, CodeReporterKey} {
		for _, name := range chatToolNames(key, workDir) {
			if !slices.Contains(all, name) {
				t.Fatalf("chatBaseTools(%q) contains %q, which defaultTools does not provide", key, name)
			}
		}
	}
}
