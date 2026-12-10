package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/arbaz-wft/anvil/db"
)

// Task-checkout workspace roots (ANVIL-015).
//
// Every workspace handler accepts ?task_id=<id>. When present the request is
// confined to that task's checkout at <data>/tasks/<id> instead of the shared
// work dir, so the browser can edit an agent's clone. Without it the shared
// work dir behaves exactly as before.
//
// The checkout root is derived from the recorded row, never from the request
// path: the id must be numeric, the row must be active, its recorded path must
// be exactly <data>/tasks/<id>, and the symlink-resolved directory must be the
// same path. A swapped directory or a crafted row therefore cannot widen the
// root beyond the checkout.

const (
	// maxWorkspaceChanges caps the changed-file list of a checkout listing.
	maxWorkspaceChanges = 2000
)

var (
	// errWorkspaceTaskRoot is a failed checkout-root validation: the recorded
	// path is missing, mismatched, or resolves somewhere other than the
	// checkout directory.
	errWorkspaceTaskRoot = errors.New("task checkout path is invalid")
	// errCheckoutInactive is returned for a checkout whose status is not active.
	errCheckoutInactive = errors.New("task checkout is not active")
)

// wsScope is the resolved workspace root of one request.
type wsScope struct {
	root   string // directory every relative path is confined to
	taskID string // non-empty for a task checkout
}

// denied reports whether the data-dir deny list applies. The list names
// platform-internal subtrees under the data dir, so it must not hide
// same-named files inside a task checkout.
func (sc wsScope) denied() bool { return sc.taskID == "" }

// workspaceScope resolves ?task_id= for one workspace request. It writes the
// error response itself and reports false; an absent or blank task_id keeps
// the shared work-dir root.
func (s *Server) workspaceScope(w http.ResponseWriter, r *http.Request) (wsScope, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get("task_id"))
	if raw == "" {
		return wsScope{root: s.m.dir}, true
	}
	id, err := checkoutTaskID(raw)
	if err != nil {
		writeErr(w, http.StatusNotFound, "task checkout not found")
		return wsScope{}, false
	}
	pg := s.m.PG()
	if pg == nil {
		writeErr(w, http.StatusNotFound, "task checkout not found")
		return wsScope{}, false
	}
	row, err := pg.CheckoutByTask(r.Context(), id)
	if err != nil {
		slog.Error("[workspace] task checkout lookup failed", "task_id", id, "err", err)
		writeErr(w, http.StatusInternalServerError, "task checkout lookup failed")
		return wsScope{}, false
	}
	root, err := taskCheckoutRoot(s.m.dir, id, row)
	if err != nil {
		slog.Warn("[workspace] task checkout root refused", "task_id", id, "err", err)
		writeErr(w, http.StatusNotFound, "task checkout not found")
		return wsScope{}, false
	}
	return wsScope{root: root, taskID: id}, true
}

// taskCheckoutRoot validates row as the active checkout of id and returns the
// canonical directory requests must be confined to. base is the data dir, so
// the checkout is base/tasks/<id>.
func taskCheckoutRoot(base, id string, row *db.TaskCheckout) (string, error) {
	cid, err := checkoutTaskID(id)
	if err != nil {
		return "", err
	}
	if row == nil {
		return "", db.ErrCheckoutNotFound
	}
	if row.Status != "active" {
		return "", fmt.Errorf("%w: status is %q", errCheckoutInactive, row.Status)
	}
	expected, err := checkoutPath(filepath.Join(base, "tasks"), cid)
	if err != nil {
		return "", err
	}
	if filepath.Clean(row.Path) != expected {
		return "", fmt.Errorf("%w: recorded path %q is not %q", errWorkspaceTaskRoot, row.Path, expected)
	}
	tasksReal, err := resolveRealRoot(filepath.Join(base, "tasks"))
	if err != nil {
		return "", fmt.Errorf("%w: %v", errWorkspaceTaskRoot, err)
	}
	checkoutReal, err := resolveRealRoot(expected)
	if err != nil {
		return "", fmt.Errorf("%w: %v", errWorkspaceTaskRoot, err)
	}
	// Requiring the canonical path to be exactly tasks/<id> rejects a symlinked
	// checkout directory even when it points at another checkout under tasks.
	if checkoutReal != filepath.Join(tasksReal, cid) {
		return "", fmt.Errorf("%w: %q resolves to %q", errWorkspaceTaskRoot, expected, checkoutReal)
	}
	return checkoutReal, nil
}

// wsChange is one entry of a checkout's pending-change list, parsed from
// `git status --porcelain -z`. Status keeps git's two-column XY code.
type wsChange struct {
	Path   string `json:"path"`
	Status string `json:"status"`
}

// gitWorkspaceChanges lists the pending changes of a task checkout. A git
// failure is logged and reported as no changes: the file browser stays usable,
// and a checkout that is not a repository cannot show diffs anyway.
func gitWorkspaceChanges(ctx context.Context, dir string, p ExecPrivilege) []wsChange {
	out, err := runGitRawAs(ctx, dir, p, "status", "--porcelain", "-z")
	if err != nil {
		slog.Warn("[workspace] git status failed", "path", dir, "err", err)
		return []wsChange{}
	}
	return parseGitStatus(out, maxWorkspaceChanges)
}

// parseGitStatus parses NUL-delimited `git status --porcelain -z` output. Each
// record is "XY <path>"; a rename or copy is followed by the original path as
// its own record, which is skipped because the entry reports where the file is
// now. Untracked directories keep their trailing slash.
func parseGitStatus(out []byte, limit int) []wsChange {
	changes := make([]wsChange, 0, 16)
	for i := 0; i < len(out); {
		end := bytes.IndexByte(out[i:], 0)
		if end < 0 {
			break
		}
		rec := out[i : i+end]
		i += end + 1
		// "XY p": two status columns, one separator, at least one path byte.
		if len(rec) < 4 {
			continue
		}
		status := string(rec[:2])
		path := string(rec[3:])
		if strings.ContainsRune("RC", rune(status[0])) || strings.ContainsRune("RC", rune(status[1])) {
			if next := bytes.IndexByte(out[i:], 0); next >= 0 {
				i += next + 1
			}
		}
		if path == "" {
			continue
		}
		changes = append(changes, wsChange{Path: filepath.ToSlash(path), Status: status})
		if limit > 0 && len(changes) >= limit {
			break
		}
	}
	return changes
}

// shareWorkspacePathWithExecutor hands one workspace path to the executor
// identity. Lchown changes the entry itself, never a symlink target, and the
// path is resolved inside an os.Root so it cannot leave rootDir.
func (s *Server) shareWorkspacePathWithExecutor(rootDir, rel string, chain bool) error {
	if !s.execPriv.Enabled {
		return nil
	}
	clean := filepath.Clean(rel)
	if clean == "" || clean == "." || filepath.IsAbs(clean) {
		return fmt.Errorf("invalid relative path %q", rel)
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return err
	}
	defer root.Close()
	uid, gid := int(s.execPriv.UID), int(s.execPriv.GID)
	if !chain {
		return root.Lchown(clean, uid, gid)
	}
	parts := strings.Split(filepath.ToSlash(clean), "/")
	cur := ""
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if cur == "" {
			cur = part
		} else {
			cur = filepath.Join(cur, part)
		}
		if err := root.Lchown(cur, uid, gid); err != nil {
			return err
		}
	}
	return nil
}

// shareTaskWorkspacePath hands a path written under a task checkout to the
// executor. It is a no-op for the shared work dir, where the panel does not own
// the files it edits. A chown failure is logged rather than failing the write:
// the bytes are already stored, and the operator can repair ownership.
func (s *Server) shareTaskWorkspacePath(rootDir, rel, taskID string, chain bool) {
	if taskID == "" {
		return
	}
	if err := s.shareWorkspacePathWithExecutor(rootDir, rel, chain); err != nil {
		slog.Warn("[workspace] hand path to executor failed", "task_id", taskID, "path", rel, "err", err)
	}
}
