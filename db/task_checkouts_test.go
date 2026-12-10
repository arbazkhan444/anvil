package db

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestTaskCheckoutsCRUD(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		SkipPGUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })
	ctx := context.Background()

	name := fmt.Sprintf("checkout-repo-%d", time.Now().UnixNano())
	repo, err := d.CreateRepo(ctx, NewRepo{Name: name, HostPath: "/home/operator/code/" + name})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	t.Cleanup(func() {
		if _, err := d.DeleteRepo(context.Background(), repo.ID); err != nil {
			t.Errorf("cleanup DeleteRepo: %v", err)
		}
	})

	taskID := fmt.Sprintf("task-%d", time.Now().UnixNano())
	path := "/data/tasks/" + taskID
	branch := "anvil/" + taskID

	if missing, err := d.CheckoutByTask(ctx, taskID); err != nil || missing != nil {
		t.Fatalf("CheckoutByTask(missing) = %+v, %v, want nil, nil", missing, err)
	}

	created, err := d.CreateCheckout(ctx, NewCheckout{
		RepoID:  repo.ID,
		TaskID:  "  " + taskID + "  ",
		Path:    path,
		Branch:  branch,
		BaseSHA: "aaaa",
		HeadSHA: "aaaa",
	})
	if err != nil {
		t.Fatalf("CreateCheckout: %v", err)
	}
	if created.ID <= 0 || created.RepoID != repo.ID || created.TaskID != taskID {
		t.Fatalf("created checkout = %+v, want task %q repo %d", created, taskID, repo.ID)
	}
	if created.Path != path || created.Branch != branch || created.BaseSHA != "aaaa" || created.HeadSHA != "aaaa" {
		t.Fatalf("created checkout fields = %+v", created)
	}
	if created.Status != "active" {
		t.Fatalf("created status = %q, want active", created.Status)
	}

	if _, err := d.CreateCheckout(ctx, NewCheckout{RepoID: repo.ID, TaskID: taskID, Path: path, Branch: branch}); !errors.Is(err, ErrCheckoutExists) {
		t.Fatalf("duplicate CreateCheckout error = %v, want %v", err, ErrCheckoutExists)
	}

	if err := d.SetCheckoutHead(ctx, taskID, "bbbb"); err != nil {
		t.Fatalf("SetCheckoutHead: %v", err)
	}
	byTask, err := d.CheckoutByTask(ctx, taskID)
	if err != nil || byTask == nil || byTask.HeadSHA != "bbbb" || byTask.BaseSHA != "aaaa" {
		t.Fatalf("CheckoutByTask after SetCheckoutHead = %+v, %v", byTask, err)
	}
	if err := d.SetCheckoutHead(ctx, taskID+"-missing", "cccc"); !errors.Is(err, ErrCheckoutNotFound) {
		t.Fatalf("SetCheckoutHead(missing) error = %v, want %v", err, ErrCheckoutNotFound)
	}

	if err := d.AbandonCheckout(ctx, taskID); err != nil {
		t.Fatalf("AbandonCheckout: %v", err)
	}
	byTask, err = d.CheckoutByTask(ctx, taskID)
	if err != nil || byTask == nil || byTask.Status != "abandoned" {
		t.Fatalf("CheckoutByTask after abandon = %+v, %v, want status abandoned", byTask, err)
	}
	if err := d.AbandonCheckout(ctx, taskID+"-missing"); !errors.Is(err, ErrCheckoutNotFound) {
		t.Fatalf("AbandonCheckout(missing) error = %v, want %v", err, ErrCheckoutNotFound)
	}

	// The repo foreign key cascades: cleaning up the repo removes the row.
	if _, err := d.DeleteRepo(ctx, repo.ID); err != nil {
		t.Fatalf("DeleteRepo: %v", err)
	}
	if gone, err := d.CheckoutByTask(ctx, taskID); err != nil || gone != nil {
		t.Fatalf("CheckoutByTask after repo delete = %+v, %v, want nil, nil", gone, err)
	}
}
