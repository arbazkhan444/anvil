package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// mustGit runs one git command through the production helper and fails the test
// on error. The checkout lifecycle is plain git, so the test exercises the same
// arg handling the server uses.
func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := runGit(context.Background(), dir, args...)
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return out
}

// checkoutSourceRepo creates a one-commit git repo and returns its path and head.
func checkoutSourceRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	mustGit(t, dir, "init", "-b", "main")
	mustGit(t, dir, "config", "user.email", "checkout@example.invalid")
	mustGit(t, dir, "config", "user.name", "Checkout Test")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("source\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	mustGit(t, dir, "add", "README.md")
	mustGit(t, dir, "commit", "-m", "initial")
	return dir, mustGit(t, dir, "rev-parse", "HEAD")
}

func TestCloneCheckoutLifecycle(t *testing.T) {
	ctx := context.Background()
	source, sourceHead := checkoutSourceRepo(t)

	root := filepath.Join(t.TempDir(), "tasks")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir tasks: %v", err)
	}
	target, err := checkoutPath(root, "42")
	if err != nil {
		t.Fatalf("checkoutPath: %v", err)
	}
	if target != filepath.Join(root, "42") {
		t.Fatalf("checkoutPath = %q, want %q", target, filepath.Join(root, "42"))
	}

	base, head, err := cloneCheckout(ctx, source, target, "anvil/42")
	if err != nil {
		t.Fatalf("cloneCheckout: %v", err)
	}
	if base != sourceHead || head != sourceHead {
		t.Fatalf("base/head = %q/%q, want source head %q", base, head, sourceHead)
	}
	if _, err := os.Stat(filepath.Join(target, ".git")); err != nil {
		t.Fatalf("clone has no .git: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(target, "README.md")); err != nil || string(data) != "source\n" {
		t.Fatalf("cloned README = %q, %v", data, err)
	}
	if branch := mustGit(t, target, "rev-parse", "--abbrev-ref", "HEAD"); branch != "anvil/42" {
		t.Fatalf("branch = %q, want anvil/42", branch)
	}
	if status := mustGit(t, target, "status", "--porcelain"); status != "" {
		t.Fatalf("clone status = %q, want clean", status)
	}

	// An occupied workspace is refused before git runs, so a second checkout
	// cannot clobber the first one.
	if err := ensureCheckoutTargetFree(target); !errors.Is(err, errCheckoutTargetOccupied) {
		t.Fatalf("ensureCheckoutTargetFree(occupied) = %v, want %v", err, errCheckoutTargetOccupied)
	}
	other := filepath.Join(root, "43")
	if _, _, err := cloneCheckout(ctx, source, target, "anvil/43"); err == nil {
		t.Fatalf("cloneCheckout into an occupied target unexpectedly succeeded")
	}
	if _, _, err := cloneCheckout(ctx, source, other, "anvil/43"); err != nil {
		t.Fatalf("cloneCheckout fresh target: %v", err)
	}
}

func TestCheckoutTargetGuards(t *testing.T) {
	root := t.TempDir()

	// A crafted id must not resolve outside <data>/tasks.
	if _, err := checkoutPath(root, "../escape"); err == nil {
		t.Fatalf("checkoutPath(../escape) unexpectedly succeeded")
	}
	if _, err := checkoutPath(root, ".."); err == nil {
		t.Fatalf("checkoutPath(..) unexpectedly succeeded")
	}
	if _, err := checkoutPath(root, "."); err == nil {
		t.Fatalf("checkoutPath(.) unexpectedly succeeded")
	}

	// An empty existing directory is fine; anything in it is not.
	empty := filepath.Join(root, "7")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := ensureCheckoutTargetFree(empty); err != nil {
		t.Fatalf("ensureCheckoutTargetFree(empty dir) = %v, want nil", err)
	}
	if err := os.WriteFile(filepath.Join(empty, "keep.txt"), []byte("agent data\n"), 0o644); err != nil {
		t.Fatalf("write keep.txt: %v", err)
	}
	if err := ensureCheckoutTargetFree(empty); !errors.Is(err, errCheckoutTargetOccupied) {
		t.Fatalf("ensureCheckoutTargetFree(non-empty) = %v, want %v", err, errCheckoutTargetOccupied)
	}

	file := filepath.Join(root, "8")
	if err := os.WriteFile(file, []byte("not a dir\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := ensureCheckoutTargetFree(file); !errors.Is(err, errCheckoutTargetOccupied) {
		t.Fatalf("ensureCheckoutTargetFree(file) = %v, want %v", err, errCheckoutTargetOccupied)
	}

	// A symlink is refused even when it points at an empty directory: following
	// it would put the clone outside the task workspace root.
	outside := t.TempDir()
	link := filepath.Join(root, "9")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := ensureCheckoutTargetFree(link); !errors.Is(err, errCheckoutTargetOccupied) {
		t.Fatalf("ensureCheckoutTargetFree(symlink) = %v, want %v", err, errCheckoutTargetOccupied)
	}
}
