package db

import "testing"

// TestBuiltinCodeAgents pins the code pack's built-in agents: the seven keys must
// be present once each, with the role and run limits the task loop selects them
// by (goal decomposition plus planner/worker roles; the run limit bounds a single
// item).
func TestBuiltinCodeAgents(t *testing.T) {
	want := []struct {
		key     string
		name    string
		role    string
		shell   bool
		runSecs int
	}{
		{"code", "Code", "assistant", true, 3600},
		{"code_intake", "Code Intake", "assistant", false, 1200},
		{"code_goals", "Code Goals", "goals", false, 1200},
		{"code_planner", "Code Planner", "planner", false, 1200},
		{"code_worker", "Code Worker", "worker", true, 3600},
		{"code_reviewer", "Code Reviewer", "assistant", false, 1800},
		{"code_reporter", "Code Reporter", "assistant", false, 1200},
	}

	counts := make(map[string]int, len(builtinAgents))
	byKey := make(map[string]builtinAgent, len(builtinAgents))
	for _, a := range builtinAgents {
		counts[a.key]++
		if _, seen := byKey[a.key]; !seen {
			byKey[a.key] = a
		}
	}
	for key, n := range counts {
		if n > 1 {
			t.Errorf("builtin agent key %q appears %d times", key, n)
		}
	}

	for _, w := range want {
		a, ok := byKey[w.key]
		if !ok {
			t.Errorf("builtin agents missing %q", w.key)
			continue
		}
		if a.name != w.name {
			t.Errorf("%s: name = %q, want %q", w.key, a.name, w.name)
		}
		if a.role != w.role {
			t.Errorf("%s: role = %q, want %q", w.key, a.role, w.role)
		}
		if a.desc == "" {
			t.Errorf("%s: empty description", w.key)
		}
		if a.interactiveShell != w.shell {
			t.Errorf("%s: interactiveShell = %v, want %v", w.key, a.interactiveShell, w.shell)
		}
		if a.runSeconds == nil {
			t.Errorf("%s: runSeconds is nil, want %d", w.key, w.runSecs)
		} else if *a.runSeconds != w.runSecs {
			t.Errorf("%s: runSeconds = %d, want %d", w.key, *a.runSeconds, w.runSecs)
		}
	}
}
