package db

import (
	"fmt"
	"testing"
	"time"
)

func TestConversationTaskBindingRoundTrip(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		SkipPGUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	taskID := newVerificationTask(t, d)
	if err := d.SetTaskDomain(t.Context(), taskID, "code"); err != nil {
		t.Fatalf("SetTaskDomain: %v", err)
	}

	suffix := time.Now().UnixNano()
	bound, err := d.CreateConversationWithTask("code_intake", fmt.Sprintf("intake-%d", suffix), nil, false, &taskID)
	if err != nil {
		t.Fatalf("CreateConversationWithTask: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteConversation(bound.ID) })
	if bound.TaskID == nil || *bound.TaskID != taskID {
		t.Fatalf("created conversation task_id = %v, want %d", bound.TaskID, taskID)
	}

	got, err := d.GetConversation(bound.ID)
	if err != nil || got == nil {
		t.Fatalf("GetConversation = %+v, %v", got, err)
	}
	if got.TaskID == nil || *got.TaskID != taskID {
		t.Fatalf("GetConversation task_id = %v, want %d", got.TaskID, taskID)
	}

	var listed *Conversation
	all, err := d.ListConversations()
	if err != nil {
		t.Fatalf("ListConversations: %v", err)
	}
	for _, c := range all {
		if c.ID == bound.ID {
			listed = c
			break
		}
	}
	if listed == nil {
		t.Fatalf("bound conversation %d missing from list", bound.ID)
	}
	if listed.TaskID == nil || *listed.TaskID != taskID {
		t.Fatalf("ListConversations task_id = %v, want %d", listed.TaskID, taskID)
	}

	// The plain constructors keep opening unbound threads.
	unbound, err := d.CreateConversationGated("mainagent", fmt.Sprintf("plain-%d", suffix), nil, false)
	if err != nil {
		t.Fatalf("CreateConversationGated: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteConversation(unbound.ID) })
	if unbound.TaskID != nil {
		t.Fatalf("unbound conversation task_id = %v, want nil", unbound.TaskID)
	}
}
