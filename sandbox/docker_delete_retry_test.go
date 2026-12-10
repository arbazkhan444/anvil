package sandbox

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestRemoveNetworkRetryActiveEndpointsThenSuccess(t *testing.T) {
	var calls int
	remove := func(context.Context, string) error {
		calls++
		if calls < 3 {
			return fmt.Errorf("HTTP 403: network anvil-task-1 has active endpoints")
		}
		return nil
	}
	if err := removeNetworkWithRetry(context.Background(), remove, "anvil-task-1"); err != nil {
		t.Fatalf("removeNetworkWithRetry = %v, want nil", err)
	}
	if calls != 3 {
		t.Fatalf("remove called %d times, want 3", calls)
	}
}

func TestRemoveNetworkRetryOtherErrorNoRetry(t *testing.T) {
	var calls int
	permission := errors.New("HTTP 403: permission denied")
	remove := func(context.Context, string) error {
		calls++
		return permission
	}
	if err := removeNetworkWithRetry(context.Background(), remove, "anvil-task-1"); !errors.Is(err, permission) {
		t.Fatalf("removeNetworkWithRetry = %v, want the permission error", err)
	}
	if calls != 1 {
		t.Fatalf("remove called %d times, want 1", calls)
	}
}

func TestRemoveNetworkRetryGivesUpAfterTenAttempts(t *testing.T) {
	var calls int
	remove := func(context.Context, string) error {
		calls++
		return fmt.Errorf("HTTP 403: network anvil-task-1 has active endpoints (attempt %d)", calls)
	}
	err := removeNetworkWithRetry(context.Background(), remove, "anvil-task-1")
	if err == nil {
		t.Fatal("removeNetworkWithRetry = nil, want the last error")
	}
	if want := "attempt 10"; !strings.Contains(err.Error(), want) {
		t.Fatalf("removeNetworkWithRetry = %v, want the error from the last attempt (%s)", err, want)
	}
	if calls != networkRemoveAttempts {
		t.Fatalf("remove called %d times, want %d", calls, networkRemoveAttempts)
	}
}

func TestRemoveNetworkRetryStopsOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var calls int
	remove := func(context.Context, string) error {
		calls++
		return errors.New("HTTP 403: network anvil-task-1 has active endpoints")
	}
	cancel()
	// The first attempt runs with the cancelled context; the wait before the
	// second observes cancellation and returns the first error.
	err := removeNetworkWithRetry(ctx, remove, "anvil-task-1")
	if err == nil {
		t.Fatal("removeNetworkWithRetry = nil, want the first error")
	}
	if calls != 1 {
		t.Fatalf("remove called %d times, want 1", calls)
	}
}
