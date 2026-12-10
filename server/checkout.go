package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/arbaz-wft/anvil/db"
)

// Per-task checkout lifecycle (ANVIL-013).
//
// A checkout is a LOCAL CLONE at <data>/tasks/<taskID>, never a git worktree: a
// worktree writes into the source repo's .git, which would mean giving the
// sandbox write access to the operator's main checkout. The clone is refused
// when the workspace already holds something, so an agent's files are never
// clobbered.

var (
	// errCheckoutTargetOccupied is a 409: the task workspace exists and is not empty.
	errCheckoutTargetOccupied = errors.New("checkout target already exists and is not empty")
	// errCheckoutGit is a 400: the source repo could not be cloned.
	errCheckoutGit = errors.New("git checkout failed")
	// errCheckoutInvalid is a 400: the task id or target path is unusable.
	errCheckoutInvalid = errors.New("invalid checkout request")
)

// checkoutTaskID trims and canonicalizes a task id. Checkout directories and
// branches are derived from it, so a non-numeric id is refused instead of
// reaching the filesystem.
func checkoutTaskID(raw string) (string, error) {
	id, ok := canonicalTaskID(strings.TrimSpace(raw))
	if !ok {
		return "", fmt.Errorf("%w: invalid task id %q", errCheckoutInvalid, raw)
	}
	return id, nil
}

// checkoutPath returns the workspace for id under root. Clean plus a prefix
// check keep the target inside <data>/tasks even for a crafted id.
func checkoutPath(root, id string) (string, error) {
	if strings.TrimSpace(id) == "" {
		return "", fmt.Errorf("%w: task id is required", errCheckoutInvalid)
	}
	root = filepath.Clean(root)
	target := filepath.Clean(filepath.Join(root, id))
	if target == root || !strings.HasPrefix(target, root+string(os.PathSeparator)) {
		return "", fmt.Errorf("%w: checkout path %q is outside %q", errCheckoutInvalid, target, root)
	}
	return target, nil
}

// ensureCheckoutTargetFree refuses a target that is anything but absent or an
// empty directory. A symlink is refused even when its destination is empty:
// following it would put the clone outside <data>/tasks.
func ensureCheckoutTargetFree(target string) error {
	info, err := os.Lstat(target)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect checkout target %s: %w", target, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s is a symlink", errCheckoutTargetOccupied, target)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s is not a directory", errCheckoutTargetOccupied, target)
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return fmt.Errorf("inspect checkout target %s: %w", target, err)
	}
	if len(entries) > 0 {
		return fmt.Errorf("%w: %s", errCheckoutTargetOccupied, target)
	}
	return nil
}

// runGit runs one git command. dir, when set, is passed as -C so callers do not
// change the process cwd. No shell is involved: args reach git verbatim.
func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	return runGitEnv(ctx, dir, nil, args...)
}

// runGitEnv is runGit with extra environment entries (used to scope a git
// config file to one command without touching the panel's global config).
func runGitEnv(ctx context.Context, dir string, extraEnv []string, args ...string) (string, error) {
	full := args
	if dir != "" {
		full = append([]string{"-C", dir}, args...)
	}
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	cmd.Env = append(cmd.Env, extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return "", fmt.Errorf("%w: git %s: %v: %s", errCheckoutGit, strings.Join(args, " "), err, msg)
		}
		return "", fmt.Errorf("%w: git %s: %v", errCheckoutGit, strings.Join(args, " "), err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// cloneCheckout makes a local clone of source at target and creates branch
// there. It returns base — the default-branch head the clone started from —
// and head — the new branch head, equal to base until something commits.
func cloneCheckout(ctx context.Context, source, target, branch string) (base, head string, err error) {
	if strings.TrimSpace(source) == "" || strings.TrimSpace(target) == "" || strings.TrimSpace(branch) == "" {
		return "", "", fmt.Errorf("%w: source, target and branch are required", errCheckoutGit)
	}
	// The source repo is owned by the operator, not by the panel process, and
	// the clone spans mount points. A one-command GIT_CONFIG_GLOBAL trusts the
	// validated source; --no-hardlinks copies the object store instead of
	// hardlinking across devices (which fails with EXDEV).
	gitcfg, err := os.CreateTemp("", "anvil-gitconfig-*")
	if err != nil {
		return "", "", fmt.Errorf("%w: create git config: %v", errCheckoutGit, err)
	}
	defer os.Remove(gitcfg.Name())
	if _, werr := gitcfg.WriteString("[safe]\n\tdirectory = *\n"); werr != nil {
		gitcfg.Close()
		return "", "", fmt.Errorf("%w: write git config: %v", errCheckoutGit, werr)
	}
	gitcfg.Close()
	if _, err := runGitEnv(ctx, "", []string{"GIT_CONFIG_GLOBAL=" + gitcfg.Name()},
		"clone", "--no-hardlinks", source, target); err != nil {
		return "", "", err
	}
	base, err = runGit(ctx, target, "rev-parse", "HEAD")
	if err != nil {
		return "", "", err
	}
	if _, err := runGit(ctx, target, "checkout", "-b", branch); err != nil {
		return "", "", err
	}
	head, err = runGit(ctx, target, "rev-parse", "HEAD")
	if err != nil {
		return "", "", err
	}
	return base, head, nil
}

// createCheckout clones repo into <data>/tasks/<taskID> on branch
// anvil/<taskID> and records the row. A duplicate row or a non-empty workspace
// is refused before git runs; a failed DB write removes the fresh clone.
// shareCheckoutWithExecutor hands the clone to the identity agent processes run
// as. The panel creates the clone as root; without this the worker (uid 10001)
// could read the files but not edit them.
func (s *Server) shareCheckoutWithExecutor(target string) error {
	if !s.execPriv.Enabled {
		return nil
	}
	uid, gid := int(s.execPriv.UID), int(s.execPriv.GID)
	return filepath.WalkDir(target, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(path, uid, gid)
	})
}

func (s *Server) createCheckout(ctx context.Context, taskID string, repo *db.Repo) (*db.TaskCheckout, error) {
	if repo == nil {
		return nil, db.ErrRepoNotFound
	}
	pg := s.m.PG()
	if pg == nil {
		return nil, errors.New("task checkout requires PostgreSQL")
	}
	id, err := checkoutTaskID(taskID)
	if err != nil {
		return nil, err
	}
	existing, err := pg.CheckoutByTask(ctx, id)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return nil, db.ErrCheckoutExists
	}
	target, err := checkoutPath(filepath.Join(s.m.dir, "tasks"), id)
	if err != nil {
		return nil, err
	}
	if err := ensureCheckoutTargetFree(target); err != nil {
		return nil, err
	}
	branch := "anvil/" + id
	base, head, err := cloneCheckout(ctx, repo.HostPath, target, branch)
	if err != nil {
		// A partial clone must not survive: the next attempt would see a
		// non-empty target and refuse forever.
		if rmErr := os.RemoveAll(target); rmErr != nil {
			slog.Error("[checkout] remove partial clone failed", "task_id", id, "path", target, "err", rmErr)
		}
		return nil, err
	}
	if err := s.shareCheckoutWithExecutor(target); err != nil {
		if rmErr := os.RemoveAll(target); rmErr != nil {
			slog.Error("[checkout] remove clone after ownership failure", "task_id", id, "path", target, "err", rmErr)
		}
		return nil, fmt.Errorf("share checkout with the executor: %w", err)
	}
	row, err := pg.CreateCheckout(ctx, db.NewCheckout{
		RepoID:  repo.ID,
		TaskID:  id,
		Path:    target,
		Branch:  branch,
		BaseSHA: base,
		HeadSHA: head,
	})
	if err != nil {
		if rmErr := os.RemoveAll(target); rmErr != nil {
			slog.Error("[checkout] remove clone after DB failure", "task_id", id, "path", target, "err", rmErr)
		}
		return nil, err
	}
	slog.Info("[checkout] created", "task_id", id, "repo_id", repo.ID, "path", target, "branch", branch, "base", base)
	return row, nil
}

// checkoutTask resolves the path id to a live task, writing the 400/404.
func (s *Server) checkoutTask(w http.ResponseWriter, r *http.Request) (*Task, string, bool) {
	raw := strings.TrimSpace(r.PathValue("id"))
	id, err := checkoutTaskID(raw)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return nil, "", false
	}
	t, ok := s.m.Task(raw)
	if !ok {
		t, ok = s.m.Task(id)
	}
	if !ok {
		writeErr(w, http.StatusNotFound, "task not found")
		return nil, "", false
	}
	return t, id, true
}

// taskIsRunning reports whether the task has live engine work. A paused,
// queued or terminal task is not running even when its loops are still up.
func (s *Server) taskIsRunning(t *Task) bool {
	if t == nil {
		return false
	}
	lifecycle := t.lifecycleSnapshot()
	if isTerminalStatus(lifecycle.Status) || lifecycle.Paused || lifecycle.Queued {
		return false
	}
	return s.engine != nil && s.engine.Started(t.ID)
}

func writeCheckoutError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, db.ErrCheckoutExists):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, db.ErrCheckoutNotFound):
		writeErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, db.ErrRepoNotFound):
		writeErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, errCheckoutTargetOccupied):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, errCheckoutGit), errors.Is(err, errCheckoutInvalid):
		writeErr(w, http.StatusBadRequest, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, err.Error())
	}
}

// POST /api/tasks/{id}/checkout — body {"repo_id":N}
func (s *Server) createTaskCheckout(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	t, id, ok := s.checkoutTask(w, r)
	if !ok {
		return
	}
	var req struct {
		RepoID int64 `json:"repo_id"`
	}
	if err := decode(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.RepoID <= 0 {
		writeErr(w, http.StatusBadRequest, "repo_id is required")
		return
	}
	repo, err := pg.RepoByID(r.Context(), req.RepoID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if repo == nil {
		writeErr(w, http.StatusNotFound, db.ErrRepoNotFound.Error())
		return
	}
	row, err := s.createCheckout(r.Context(), id, repo)
	if err != nil {
		if t != nil {
			slog.Warn("[checkout] create failed", "task_id", t.ID, "repo_id", repo.ID, "err", err)
		}
		writeCheckoutError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, row)
}

// GET /api/tasks/{id}/checkout
func (s *Server) getTaskCheckout(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	_, id, ok := s.checkoutTask(w, r)
	if !ok {
		return
	}
	row, err := pg.CheckoutByTask(r.Context(), id)
	if err != nil {
		writeCheckoutError(w, err)
		return
	}
	if row == nil {
		writeCheckoutError(w, db.ErrCheckoutNotFound)
		return
	}
	writeJSON(w, http.StatusOK, row)
}

// DELETE /api/tasks/{id}/checkout — removes the workspace and marks the row
// abandoned. A running task keeps its checkout; stop it first.
func (s *Server) deleteTaskCheckout(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	t, id, ok := s.checkoutTask(w, r)
	if !ok {
		return
	}
	if s.taskIsRunning(t) {
		writeErr(w, http.StatusConflict, "task is running; stop it before removing the checkout")
		return
	}
	row, err := pg.CheckoutByTask(r.Context(), id)
	if err != nil {
		writeCheckoutError(w, err)
		return
	}
	if row == nil {
		writeCheckoutError(w, db.ErrCheckoutNotFound)
		return
	}
	target, err := checkoutPath(filepath.Join(s.m.dir, "tasks"), id)
	if err != nil {
		// The stored row cannot name a path outside the workspace root, and
		// this only fails for a corrupted id; do not delete anything.
		writeCheckoutError(w, err)
		return
	}
	if err := os.RemoveAll(target); err != nil {
		writeErr(w, http.StatusInternalServerError, "remove checkout: "+err.Error())
		return
	}
	if err := pg.AbandonCheckout(r.Context(), id); err != nil {
		writeCheckoutError(w, err)
		return
	}
	slog.Info("[checkout] abandoned", "task_id", id, "path", target)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "task_id": id, "path": target})
}
