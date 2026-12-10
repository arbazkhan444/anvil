package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"

	"github.com/arbaz-wft/anvil/db"
)

// Committing a task checkout (ANVIL-015).
//
// The workspace browser edits the task's clone directly; this is the one action
// that turns those edits into a commit on the task branch. Git runs with
// separate arguments (no shell), a fixed identity, and -C so the panel process
// never changes directory.

var (
	// errCheckoutNothingToCommit is a 409: the checkout has no staged or
	// unstaged change, so there is nothing to commit.
	errCheckoutNothingToCommit = errors.New("nothing to commit")
)

// runGitRaw is runGit with untrimmed stdout. Callers that parse NUL-delimited
// output need every byte: `git status --porcelain` starts with a space for a
// worktree-only modification, which TrimSpace would eat.
func runGitRaw(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return runGitRawAs(ctx, dir, ExecPrivilege{}, args...)
}

// runGitRawAs is runGitRaw under the executor identity: a task checkout is owned
// by the executor, so git running as the panel (root) would be refused as
// dubious ownership and would leave root-owned objects the executor cannot
// update. p.Enabled=false keeps the server identity (unsandboxed dev).
func runGitRawAs(ctx context.Context, dir string, p ExecPrivilege, args ...string) ([]byte, error) {
	full := args
	if dir != "" {
		full = append([]string{"-C", dir}, args...)
	}
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	applyExecCredential(cmd, p)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return nil, fmt.Errorf("%w: git %s: %v: %s", errCheckoutGit, strings.Join(args, " "), err, msg)
		}
		return nil, fmt.Errorf("%w: git %s: %v", errCheckoutGit, strings.Join(args, " "), err)
	}
	return stdout.Bytes(), nil
}

// commitCheckout stages every change in checkout and commits it with message,
// returning the new head. An empty message is refused before git runs; a tree
// with nothing to commit is errCheckoutNothingToCommit (409) rather than a git
// failure, because it is a normal answer to an idle commit button.
func commitCheckout(ctx context.Context, checkout, message string, p ExecPrivilege) (string, error) {
	msg := strings.TrimSpace(message)
	if msg == "" {
		return "", fmt.Errorf("%w: commit message is required", errCheckoutInvalid)
	}
	if out, err := runGitRawAs(ctx, checkout, p, "add", "-A"); err != nil {
		return "", err
	} else if len(out) == 0 {
		// git add prints nothing on success; keep the variable live.
	}
	status, err := runGitRawAs(ctx, checkout, p, "status", "--porcelain", "-z")
	if err != nil {
		return "", err
	}
	if len(status) == 0 {
		return "", errCheckoutNothingToCommit
	}
	if _, err := runGitRawAs(ctx, checkout, p,
		"-c", "user.name=ANVIL", "-c", "user.email=anvil@local",
		"commit", "-m", msg); err != nil {
		// A commit racing another writer can still report an empty index; keep
		// that answer a 409 instead of a 500.
		if strings.Contains(err.Error(), "nothing to commit") {
			return "", errCheckoutNothingToCommit
		}
		return "", err
	}
	headRaw, err := runGitRawAs(ctx, checkout, p, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	head := strings.TrimSpace(string(headRaw))
	if err != nil {
		return "", err
	}
	return head, nil
}

// writeCommitError maps a checkout-commit failure to its HTTP status.
func writeCommitError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errCheckoutNothingToCommit):
		writeErr(w, http.StatusConflict, "nothing to commit")
	case errors.Is(err, errCheckoutInactive):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, errWorkspaceTaskRoot), errors.Is(err, db.ErrCheckoutNotFound):
		writeErr(w, http.StatusNotFound, "task checkout not found")
	case errors.Is(err, errCheckoutInvalid):
		writeErr(w, http.StatusBadRequest, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, err.Error())
	}
}

// POST /api/tasks/{id}/checkout/commit — body {"message"}.
func (s *Server) commitTaskCheckout(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, err := checkoutTaskID(strings.TrimSpace(r.PathValue("id")))
	if err != nil {
		writeCommitError(w, err)
		return
	}
	var req struct {
		Message string `json:"message"`
	}
	if err := decode(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.Message) == "" {
		writeErr(w, http.StatusBadRequest, "commit message is required")
		return
	}
	row, err := pg.CheckoutByTask(r.Context(), id)
	if err != nil {
		writeCommitError(w, err)
		return
	}
	root, err := taskCheckoutRoot(s.m.dir, id, row)
	if err != nil {
		writeCommitError(w, err)
		return
	}
	head, err := commitCheckout(r.Context(), root, req.Message, s.execPriv)
	if err != nil {
		writeCommitError(w, err)
		return
	}
	if err := pg.SetCheckoutHead(r.Context(), id, head); err != nil {
		writeCommitError(w, err)
		return
	}
	// The commit rewrote files as the panel identity; hand the clone back so
	// the executor can keep editing it.
	if err := s.shareCheckoutWithExecutor(root); err != nil {
		slog.Error("[checkout] share after commit failed", "task_id", id, "path", root, "err", err)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "head_sha": head, "committed": true})
}
