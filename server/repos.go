package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/arbaz-wft/anvil/db"
)

// Repos bound from an allowlisted host path (ANVIL-012). A path is accepted
// only when it is an absolute, symlink-free directory strictly below one of
// ANVIL_REPO_ROOTS and holds a .git entry; the canonical path is what gets
// stored and later bound into the sandbox.

const (
	envRepoRoots     = "ANVIL_REPO_ROOTS"
	maxRepoNameRunes = 128
)

// RepoRootsFromEnv reads ANVIL_REPO_ROOTS: comma-separated absolute directories.
// Entries that are blank or not absolute are dropped (with a log line), so a
// typo can only narrow what is allowed, never widen it. No roots means every
// repo path is refused.
func RepoRootsFromEnv() []string {
	raw := strings.TrimSpace(os.Getenv(envRepoRoots))
	if raw == "" {
		return nil
	}
	var roots []string
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !filepath.IsAbs(part) {
			log.Printf("[repos] ignoring %s entry %q: not an absolute path", envRepoRoots, part)
			continue
		}
		roots = append(roots, filepath.Clean(part))
	}
	return roots
}

// ValidateRepoPath checks path against the allowlisted roots and returns its
// canonical form: cleaned, with every symlink resolved. It rejects a relative
// path, any path with a ".." element, a path outside every root (including one
// that reaches outside through a symlink), a non-directory, and a directory
// without a .git entry. A root that cannot be resolved is ignored, so an
// unreadable root never widens the allowlist.
func ValidateRepoPath(roots []string, path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New("repo path is required")
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("repo path %q must be an absolute path", path)
	}
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if part == ".." {
			return "", fmt.Errorf("repo path %q must not contain '..'", path)
		}
	}

	// Resolve the roots first: with none usable, every path is refused.
	usable := make([]string, 0, len(roots))
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" || !filepath.IsAbs(root) {
			continue
		}
		resolved, err := filepath.EvalSymlinks(filepath.Clean(root))
		if err != nil {
			log.Printf("[repos] ignoring %s entry %q: %v", envRepoRoots, root, err)
			continue
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.IsDir() {
			continue
		}
		usable = append(usable, resolved)
	}
	if len(usable) == 0 {
		return "", fmt.Errorf("no usable repository roots are configured; set %s to an absolute directory", envRepoRoots)
	}

	cleaned := filepath.Clean(path)
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		return "", fmt.Errorf("repo path %q does not exist or cannot be resolved: %v", path, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("repo path %q cannot be read: %v", path, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("repo path %q is not a directory", path)
	}

	inside := false
	for _, root := range usable {
		prefix := root
		if !strings.HasSuffix(prefix, string(os.PathSeparator)) {
			prefix += string(os.PathSeparator)
		}
		if strings.HasPrefix(resolved, prefix) {
			inside = true
			break
		}
	}
	if !inside {
		return "", fmt.Errorf("repo path %q is outside the allowed repository roots", path)
	}

	// A worktree keeps a .git file instead of a directory; both are accepted.
	if _, err := os.Stat(filepath.Join(resolved, ".git")); err != nil {
		return "", fmt.Errorf("repo path %q is not a git repository (no .git found)", path)
	}
	return resolved, nil
}

// repoByRef looks a repo up by numeric id or, otherwise, by name.
func (s *Server) repoByRef(ctx context.Context, pg *db.DB, ref string) (*db.Repo, error) {
	if id, err := strconv.ParseInt(ref, 10, 64); err == nil && id > 0 {
		return pg.RepoByID(ctx, id)
	}
	return pg.RepoByName(ctx, ref)
}

func repoRef(r *http.Request) (string, bool) {
	ref := strings.TrimSpace(r.PathValue("id"))
	return ref, ref != ""
}

func writeRepoError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, db.ErrRepoInvalid):
		writeErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, db.ErrRepoNameConflict):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, db.ErrRepoNotFound):
		writeErr(w, http.StatusNotFound, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, err.Error())
	}
}

// Get /api/repos
func (s *Server) listRepos(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	repos, err := pg.ListRepos(r.Context())
	if err != nil {
		writeRepoError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repos": repos})
}

// POST /api/repos
func (s *Server) createRepo(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		Name          string          `json:"name"`
		HostPath      string          `json:"host_path"`
		DefaultBranch string          `json:"default_branch"`
		Language      string          `json:"language"`
		SetupCmd      string          `json:"setup_cmd"`
		CheckCmds     json.RawMessage `json:"check_cmds"`
	}
	if err := decode(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeErr(w, http.StatusBadRequest, "repo name is required")
		return
	}
	if utf8.RuneCountInString(name) > maxRepoNameRunes {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("repo name must be at most %d characters", maxRepoNameRunes))
		return
	}
	if strings.IndexFunc(name, unicode.IsControl) >= 0 {
		writeErr(w, http.StatusBadRequest, "repo name must not contain control characters")
		return
	}
	if strings.ContainsAny(name, `/\`) {
		writeErr(w, http.StatusBadRequest, "repo name must not contain a path separator")
		return
	}
	hostPath, err := ValidateRepoPath(RepoRootsFromEnv(), req.HostPath)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	checkCmds := json.RawMessage(`{}`)
	if trimmed := bytes.TrimSpace(req.CheckCmds); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		var cmds map[string]string
		if err := json.Unmarshal(trimmed, &cmds); err != nil {
			writeErr(w, http.StatusBadRequest, "check_cmds must be a JSON object mapping a check to its command string")
			return
		}
		for kind := range cmds {
			if strings.TrimSpace(kind) == "" {
				writeErr(w, http.StatusBadRequest, "check_cmds must not contain an empty check name")
				return
			}
		}
		if len(cmds) > 0 {
			checkCmds = trimmed
		}
	}
	repo, err := pg.CreateRepo(r.Context(), db.NewRepo{
		Name:          name,
		HostPath:      hostPath,
		DefaultBranch: req.DefaultBranch,
		Language:      req.Language,
		SetupCmd:      req.SetupCmd,
		CheckCmds:     checkCmds,
	})
	if err != nil {
		writeRepoError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, repo)
}

// GET /api/repos/{id} — id is a numeric id or a repo name.
func (s *Server) getRepo(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	ref, ok := repoRef(r)
	if !ok {
		writeRepoError(w, db.ErrRepoNotFound)
		return
	}
	repo, err := s.repoByRef(r.Context(), pg, ref)
	if err != nil {
		writeRepoError(w, err)
		return
	}
	if repo == nil {
		writeRepoError(w, db.ErrRepoNotFound)
		return
	}
	writeJSON(w, http.StatusOK, repo)
}

// DELETE /api/repos/{id} — id is a numeric id or a repo name.
func (s *Server) deleteRepo(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	ref, ok := repoRef(r)
	if !ok {
		writeRepoError(w, db.ErrRepoNotFound)
		return
	}
	var deleted bool
	var err error
	if id, parseErr := strconv.ParseInt(ref, 10, 64); parseErr == nil && id > 0 {
		deleted, err = pg.DeleteRepo(r.Context(), id)
	} else {
		deleted, err = pg.DeleteRepoByName(r.Context(), ref)
	}
	if err != nil {
		writeRepoError(w, err)
		return
	}
	if !deleted {
		writeRepoError(w, db.ErrRepoNotFound)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": 1})
}
