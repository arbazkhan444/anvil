package server

import (
	"testing"

	"github.com/arbaz-wft/anvil/agent"
)

// TestAgentKeysForDomain pins the domain → agent-key mapping the task loop uses
// for goal decomposition, planning and execution: only an explicit code domain
// leaves the pentest pack.
func TestAgentKeysForDomain(t *testing.T) {
	pentest := taskAgentKeys{goals: "goals", planner: "planner", worker: "worker"}
	code := taskAgentKeys{goals: agent.CodeGoalsKey, planner: agent.CodePlannerKey, worker: agent.CodeWorkerKey}

	cases := []struct {
		name   string
		domain string
		want   taskAgentKeys
	}{
		{"explicit pentest", "pentest", pentest},
		{"empty defaults to pentest", "", pentest},
		{"unknown defaults to pentest", "other", pentest},
		{"code", "code", code},
		{"code is trimmed and case-folded", "  CODE  ", code},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := agentKeysForDomain(tc.domain); got != tc.want {
				t.Fatalf("agentKeysForDomain(%q) = %+v, want %+v", tc.domain, got, tc.want)
			}
		})
	}

	if got := agentKeysForDomain("code").planner; got != agent.CodePlannerKey {
		t.Fatalf("code planner key = %q, want %q", got, agent.CodePlannerKey)
	}
	if got := agentKeysForDomain("pentest").planner; got != "planner" {
		t.Fatalf("pentest planner key changed: %q", got)
	}
}
