package server

import (
	"testing"

	"github.com/arbaz-wft/anvil/sandbox"
)

func TestConversationSandboxID(t *testing.T) {
	if got := conversationSandboxID(42); got != "code-42" {
		t.Fatalf("conversationSandboxID(42) = %q, want %q", got, "code-42")
	}
}

func TestConversationSandboxCleanupNoOpWhenDisabled(t *testing.T) {
	// Zero mode and nil client: a bare server must not panic or reach Docker.
	s := &Server{}
	s.cleanupConversationSandbox(42)

	// Mode off with a client installed still does nothing.
	stub := &stubSandboxClient{}
	s.sandboxMode, s.sandboxClient = sandbox.ModeOff, stub
	s.cleanupConversationSandbox(42)
	if len(stub.deletes) != 0 {
		t.Fatalf("deletes = %v, want none with the sandbox off", stub.deletes)
	}
}

func TestConversationSandboxCleanupDeletesCodeSandbox(t *testing.T) {
	stub := &stubSandboxClient{}
	s := &Server{sandboxMode: sandbox.ModeRequired, sandboxClient: stub}
	s.cleanupConversationSandbox(42)
	if len(stub.deletes) != 1 || stub.deletes[0] != "code-42" {
		t.Fatalf("deletes = %v, want [code-42]", stub.deletes)
	}
}
