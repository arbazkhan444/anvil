package sandbox

import (
	"encoding/json"
	"testing"
)

// The coding worker image is selected for Code conversation sandboxes ("code-"
// run ids) and for exec requests that name domain=code; every other run keeps
// the analysis worker image. No Docker daemon is involved.
func TestWorkerImageSelection(t *testing.T) {
	b := NewDockerBackend(DockerConfig{
		WorkerImage:     "artex-worker:test",
		CodeWorkerImage: "anvil-worker-code:test",
	})
	cases := []struct {
		name   string
		taskID string
		domain string
		want   string
	}{
		{"analysis task keeps worker image", "task-ab12", "", "artex-worker:test"},
		{"retest run keeps worker image", "retest-ab12", "", "artex-worker:test"},
		{"conversation sandbox uses code image", CodeTaskPrefix + "conv-1", "", "anvil-worker-code:test"},
		{"domain=code uses code image", "task-ab12", DomainCode, "anvil-worker-code:test"},
		{"domain=code is normalized", "task-ab12", "  Code  ", "anvil-worker-code:test"},
		{"unknown domain keeps worker image", "task-ab12", "scan", "artex-worker:test"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := b.workerImageFor(c.taskID, c.domain); got != c.want {
				t.Fatalf("workerImageFor(%q, %q) = %q, want %q", c.taskID, c.domain, got, c.want)
			}
		})
	}
}

func TestWorkerImageSelectionDefaults(t *testing.T) {
	b := NewDockerBackend(DockerConfig{})
	if got := b.workerImageFor("task-ab12", ""); got != DefaultWorkerImage {
		t.Fatalf("analysis image = %q, want %q", got, DefaultWorkerImage)
	}
	if got := b.workerImageFor(CodeTaskPrefix+"conv-1", ""); got != DefaultCodeWorkerImage {
		t.Fatalf("code sandbox image = %q, want %q", got, DefaultCodeWorkerImage)
	}
	if got := b.workerImageFor("task-ab12", DomainCode); got != DefaultCodeWorkerImage {
		t.Fatalf("domain code image = %q, want %q", got, DefaultCodeWorkerImage)
	}
	// A deployment that configures no code image stays on the worker image.
	b.cfg.CodeWorkerImage = ""
	if got := b.workerImageFor(CodeTaskPrefix+"conv-1", DomainCode); got != DefaultWorkerImage {
		t.Fatalf("unconfigured code image = %q, want fallback %q", got, DefaultWorkerImage)
	}
}

func TestExecRequestDomainIsOptional(t *testing.T) {
	var req ExecRequest
	if err := json.Unmarshal([]byte(`{"argv":["true"]}`), &req); err != nil {
		t.Fatal(err)
	}
	if req.Domain != "" {
		t.Fatalf("omitted domain = %q, want empty", req.Domain)
	}
	if err := json.Unmarshal([]byte(`{"argv":["true"],"domain":"code"}`), &req); err != nil {
		t.Fatal(err)
	}
	if req.Domain != DomainCode {
		t.Fatalf("domain = %q, want %q", req.Domain, DomainCode)
	}
	if err := ValidateExecRequest(&req); err != nil {
		t.Fatalf("ValidateExecRequest: %v", err)
	}
	if req.Domain != DomainCode {
		t.Fatalf("ValidateExecRequest dropped domain: %q", req.Domain)
	}
}
