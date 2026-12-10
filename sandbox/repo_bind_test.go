package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestWorkerBinds(t *testing.T) {
	got := workerBinds("/host/tasks/7", "")
	if !slices.Equal(got, []string{"/host/tasks/7:/workspace:rw"}) {
		t.Fatalf("workspace-only binds = %v", got)
	}
	got = workerBinds("/host/tasks/7", "/host/code/repo")
	want := []string{"/host/tasks/7:/workspace:rw", "/host/code/repo:/host/code/repo:ro"}
	if !slices.Equal(got, want) {
		t.Fatalf("repo binds = %v, want %v", got, want)
	}
}

// A repo path is only mountable when the shared rule accepts it. The runner
// applies this before creating the worker, so a crafted exec request cannot
// mount an arbitrary host path.
func TestWorkerRepoBindValidation(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "plain"), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := ValidateRepoForBind([]string{root}, repo); err != nil {
		t.Fatalf("valid repo rejected: %v", err)
	}
	for _, tc := range []struct{ name, path string }{
		{"outside root", "/etc"},
		{"no git", filepath.Join(root, "plain")},
		{"relative", "repo"},
		{"escape", filepath.Join(root, "..", "repo")},
		{"colon", filepath.Join(root, "repo:ro")},
	} {
		if _, err := ValidateRepoForBind([]string{root}, tc.path); err == nil {
			t.Fatalf("%s: expected an error", tc.name)
		}
	}
}
