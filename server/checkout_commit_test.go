package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arbaz-wft/anvil/db"
)

func TestCommitCheckout(t *testing.T) {
	repo, baseHead := checkoutSourceRepo(t)
	ctx := context.Background()

	if _, err := commitCheckout(ctx, repo, "   ", ExecPrivilege{}); !errors.Is(err, errCheckoutInvalid) {
		t.Fatalf("empty message err = %v, want errCheckoutInvalid", err)
	}
	if _, err := commitCheckout(ctx, repo, "no changes", ExecPrivilege{}); !errors.Is(err, errCheckoutNothingToCommit) {
		t.Fatalf("clean tree err = %v, want errCheckoutNothingToCommit", err)
	}

	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "extra.txt"), []byte("extra\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	head, err := commitCheckout(ctx, repo, "task work", ExecPrivilege{})
	if err != nil {
		t.Fatalf("commitCheckout: %v", err)
	}
	if head == baseHead || len(head) != 40 {
		t.Fatalf("head = %q, want a new 40-char sha (base %q)", head, baseHead)
	}
	if subject := mustGit(t, repo, "log", "-1", "--pretty=%s"); subject != "task work" {
		t.Fatalf("subject = %q, want %q", subject, "task work")
	}
	if author := mustGit(t, repo, "log", "-1", "--pretty=%an <%ae>"); author != "ANVIL <anvil@local>" {
		t.Fatalf("author = %q, want the fixed ANVIL identity", author)
	}
	if status := mustGit(t, repo, "status", "--porcelain"); status != "" {
		t.Fatalf("working tree not clean after commit: %q", status)
	}
	if _, err := commitCheckout(ctx, repo, "again", ExecPrivilege{}); !errors.Is(err, errCheckoutNothingToCommit) {
		t.Fatalf("second commit err = %v, want errCheckoutNothingToCommit", err)
	}
}

func TestWriteCommitErrorMapping(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"nothing to commit", errCheckoutNothingToCommit, http.StatusConflict},
		{"inactive checkout", fmt.Errorf("%w: status is \"abandoned\"", errCheckoutInactive), http.StatusConflict},
		{"missing checkout", db.ErrCheckoutNotFound, http.StatusNotFound},
		{"invalid root", errWorkspaceTaskRoot, http.StatusNotFound},
		{"empty message", fmt.Errorf("%w: commit message is required", errCheckoutInvalid), http.StatusBadRequest},
		{"git failure", fmt.Errorf("%w: git commit failed", errCheckoutGit), http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			writeCommitError(rr, tc.err)
			if rr.Code != tc.want {
				t.Fatalf("status = %d, want %d (body %s)", rr.Code, tc.want, rr.Body)
			}
			if !strings.Contains(rr.Body.String(), `"error"`) {
				t.Fatalf("body = %s, want an error field", rr.Body)
			}
		})
	}

	rr := httptest.NewRecorder()
	writeCommitError(rr, errCheckoutNothingToCommit)
	if !strings.Contains(rr.Body.String(), "nothing to commit") {
		t.Fatalf("409 body = %s, want the nothing-to-commit message", rr.Body)
	}
}

// TestCommitTaskCheckoutValidation checks the request checks that run before
// the checker reaches PostgreSQL. The DB is a non-nil zero value so the
// handler's pg guard passes; neither case below touches it.
func TestCommitTaskCheckoutValidation(t *testing.T) {
	s := &Server{m: &Manager{dir: t.TempDir(), pg: &db.DB{}}}

	req := httptest.NewRequest(http.MethodPost, "/api/tasks/abc/checkout/commit", strings.NewReader(`{"message":"x"}`))
	req.SetPathValue("id", "abc")
	rr := httptest.NewRecorder()
	s.commitTaskCheckout(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("non-numeric id: status = %d, want 400 (body %s)", rr.Code, rr.Body)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/tasks/7/checkout/commit", strings.NewReader(`{"message":"   "}`))
	req.SetPathValue("id", "7")
	rr = httptest.NewRecorder()
	s.commitTaskCheckout(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("empty message: status = %d, want 400 (body %s)", rr.Code, rr.Body)
	}
	if !strings.Contains(rr.Body.String(), "commit message is required") {
		t.Fatalf("empty message body = %s", rr.Body)
	}
}
