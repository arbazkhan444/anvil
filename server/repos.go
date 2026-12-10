package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/arbaz-wft/anvil/db"
	"github.com/arbaz-wft/anvil/repopath"
)

// Repos bound from an allowlisted host path. The validation rule lives in
// repopath so the panel and the runner cannot drift.

const maxRepoNameRunes = 128

// RepoRootsFromEnv reads ANVIL_REPO_ROOTS; see repopath.RootsFromEnv.
func RepoRootsFromEnv() []string { return repopath.RootsFromEnv() }

// ValidateRepoPath checks path against the allowlisted roots; see repopath.Validate.
func ValidateRepoPath(roots []string, path string) (string, error) {
	return repopath.Validate(roots, path)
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
