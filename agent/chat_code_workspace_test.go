package agent

import (
	"os"
	"path/filepath"
	"testing"
)

func TestChatCodeWorkspace(t *testing.T) {
	root := t.TempDir()
	taskDir := filepath.Join(root, "tasks", "code-1499")
	ctx := WithSandboxRunInfo(t.Context(), SandboxRunInfo{TaskID: "code-1499", TaskDir: taskDir})
	p := &sessionProbe{}
	c := NewChatAgent(p, "test-model", root, nil, 100000)
	if _, err := c.Chat(ctx, CodeAgentKey, "conv-1499", "hello", 1, 0, false, nil); err != nil {
		t.Fatal(err)
	}
	if ids := p.seen(); len(ids) != 1 || ids[0] != "conv-1499" {
		t.Fatalf("session ids: %v", ids)
	}
	if st, err := os.Stat(taskDir); err != nil || !st.IsDir() {
		t.Fatalf("workspace not created: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "sessions", "conv-1499")); !os.IsNotExist(err) {
		t.Fatalf("created a second workspace: %v", err)
	}
}

func TestChatRejectsMismatchedCodeWorkspace(t *testing.T) {
	for _, tc := range []struct{ name, agent, session, task, dir string }{
		{"another_conversation", CodeAgentKey, "conv-1499", "code-1500", "tasks/code-1500"},
		{"another_directory", CodeAgentKey, "conv-1499", "code-1499", "tasks/code-1500"},
		{"outside_tasks", CodeAgentKey, "conv-1499", "code-1499", "code-1499"},
		{"outside_root", CodeAgentKey, "conv-1499", "code-1499", "../code-1499"},
		{"session_directory", CodeAgentKey, "conv-1499", "code-1499", "sessions/conv-1499"},
		{"wrong_agent", "assistant", "conv-1499", "code-1499", "tasks/code-1499"},
		{"wrong_prefix", CodeAgentKey, "other-1499", "code-1499", "tasks/code-1499"},
		{"not_a_conversation", CodeAgentKey, "1499", "code-1499", "tasks/code-1499"},
		{"zero_id", CodeAgentKey, "conv-0", "code-0", "tasks/code-0"},
		{"noncanonical_id", CodeAgentKey, "conv-01499", "code-01499", "tasks/code-01499"},
		{"nonnumeric_id", CodeAgentKey, "conv-test", "code-test", "tasks/code-test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			p := &sessionProbe{}
			c := NewChatAgent(p, "test-model", root, nil, 100000)
			ctx := WithSandboxRunInfo(t.Context(), SandboxRunInfo{TaskID: tc.task, TaskDir: filepath.Join(root, tc.dir)})
			if _, err := c.Chat(ctx, tc.agent, tc.session, "hello", 1, 0, false, nil); err == nil {
				t.Fatal("accepted mismatched code workspace")
			}
			if len(p.seen()) != 0 {
				t.Fatal("provider called before rejecting workspace")
			}
			entries, err := os.ReadDir(root)
			if err != nil || len(entries) != 0 {
				t.Fatalf("rejected request changed filesystem: %v %v", entries, err)
			}
		})
	}
}
