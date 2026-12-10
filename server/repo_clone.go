package server

// Repo clone jobs (ANV-014).
//
// POST /api/repos/clone starts a background `git clone` of a public repository
// from an allowlisted host and records the result in the repos table. The clone
// outlives the request, so the caller polls GET /api/repos/clone/{job}. Unlike
// the repos API a clone does not go through ANVIL_REPO_ROOTS: the panel owns
// ANVIL_CLONE_ROOT (default <data>/repos) and hands out a fresh directory in it.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/arbaz-wft/anvil/db"
)

const (
	// envCloneHosts is the comma-separated allowlist of hosts a clone URL may
	// name. Unset falls back to the three public forges.
	envCloneHosts = "ANVIL_CLONE_HOSTS"
	// envCloneRoot is the absolute directory clone targets are created in.
	// Unset means <data>/repos.
	envCloneRoot = "ANVIL_CLONE_ROOT"

	defaultCloneHosts = "github.com,gitlab.com,bitbucket.org"

	maxCloneNameLen = 64
	// cloneJobTTL is how long a finished job stays pollable.
	cloneJobTTL = time.Hour
	// cloneTimeout bounds one git clone. A large repository over a slow link
	// can take a while; the job is not tied to the request that started it.
	cloneTimeout = 15 * time.Minute
	// cloneDirMode is the mode the clone root is created with: the operator's
	// other identity may read clones, nobody else may.
	cloneDirMode = 0o750
)

// cloneStatus is a job's state. It only ever moves forward:
// queued -> running -> done|error.
type cloneStatus string

const (
	cloneQueued  cloneStatus = "queued"
	cloneRunning cloneStatus = "running"
	cloneDone    cloneStatus = "done"
	cloneError   cloneStatus = "error"
)

// errCloneNameBusy refuses a second clone of the same name while the first is
// still queued or running: the loser would otherwise race git for the same
// target directory, and its cleanup could delete the winner's fresh clone.
var errCloneNameBusy = errors.New("a clone for this repository is already running")

// repoCloneJob is one background clone. Its fields are read and written only
// while the owning registry holds its mutex.
type repoCloneJob struct {
	name    string
	created time.Time
	status  cloneStatus
	repo    *db.Repo
	errMsg  string
}

// repoCloneJobView is the body GET /api/repos/clone/{job} returns.
type repoCloneJobView struct {
	Status cloneStatus `json:"status"`
	Repo   *db.Repo    `json:"repo,omitempty"`
	Error  string      `json:"error,omitempty"`
}

// repoCloneRegistry holds every live clone job in memory. Jobs are pruned on
// write once they are older than cloneJobTTL, so a poller never sees an entry
// live forever. names reserves a repo name while its clone is unfinished.
type repoCloneRegistry struct {
	mu    sync.Mutex
	now   func() time.Time
	jobs  map[string]*repoCloneJob
	names map[string]string
}

func newRepoCloneRegistry() *repoCloneRegistry {
	return &repoCloneRegistry{
		now:   time.Now,
		jobs:  map[string]*repoCloneJob{},
		names: map[string]string{},
	}
}

// repoClones is the process-wide registry the handlers use.
var repoClones = newRepoCloneRegistry()

// pruneLocked drops finished and stale jobs with their name reservations.
func (r *repoCloneRegistry) pruneLocked(now time.Time) {
	for id, job := range r.jobs {
		if now.Sub(job.created) > cloneJobTTL {
			delete(r.jobs, id)
			if r.names[job.name] == id {
				delete(r.names, job.name)
			}
		}
	}
}

// add reserves name and registers a queued job, returning its random hex id.
func (r *repoCloneRegistry) add(name string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	r.pruneLocked(now)
	if _, busy := r.names[name]; busy {
		return "", fmt.Errorf("%w: %q", errCloneNameBusy, name)
	}
	var id string
	for {
		var err error
		id, err = newCloneJobID()
		if err != nil {
			return "", err
		}
		if _, taken := r.jobs[id]; !taken {
			break
		}
	}
	r.jobs[id] = &repoCloneJob{name: name, created: now, status: cloneQueued}
	r.names[name] = id
	return id, nil
}

// setRunning marks a queued job as running. An unknown or finished job is
// left alone.
func (r *repoCloneRegistry) setRunning(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if job, ok := r.jobs[id]; ok && job.status == cloneQueued {
		job.status = cloneRunning
	}
}

// finish records the outcome: a repo row on success, a message on failure.
// Only the first outcome counts, so a duplicate call cannot flip a finished job.
// A terminal job releases its name reservation.
func (r *repoCloneRegistry) finish(id string, repo *db.Repo, errMsg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	job, ok := r.jobs[id]
	if !ok || job.status == cloneDone || job.status == cloneError {
		return
	}
	if r.names[job.name] == id {
		delete(r.names, job.name)
	}
	if repo != nil {
		job.status = cloneDone
		job.repo = repo
		job.errMsg = ""
		return
	}
	job.status = cloneError
	job.repo = nil
	job.errMsg = errMsg
}

// get copies a job's state out of the registry; ok is false for an unknown id.
func (r *repoCloneRegistry) get(id string) (repoCloneJobView, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	job, ok := r.jobs[id]
	if !ok {
		return repoCloneJobView{}, false
	}
	return repoCloneJobView{Status: job.status, Repo: job.repo, Error: job.errMsg}, true
}

// newCloneJobID returns 16 random bytes as hex, so an id never reuses a stale
// entry and cannot be reached by guessing a counter.
func newCloneJobID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// cloneHostsFromEnv reads ANVIL_CLONE_HOSTS. A blank value falls back to the
// public forges; a value that names no host yields an empty allowlist, so a
// typo can only narrow what is allowed.
func cloneHostsFromEnv() []string {
	raw := strings.TrimSpace(os.Getenv(envCloneHosts))
	if raw == "" {
		raw = defaultCloneHosts
	}
	var hosts []string
	for _, part := range strings.Split(raw, ",") {
		part = strings.ToLower(strings.TrimSpace(part))
		if part != "" {
			hosts = append(hosts, part)
		}
	}
	return hosts
}

// cloneHostAllowed matches host against the allowlist exactly: a subdomain of
// an allowed host, or an allowed host with extra characters appended, is not
// allowed.
func cloneHostAllowed(host string, hosts []string) bool {
	for _, h := range hosts {
		if strings.EqualFold(host, h) {
			return true
		}
	}
	return false
}

// validateCloneURL accepts only https URLs on an allowlisted host with no
// credentials and no fragment, naming a non-empty repository path. The message
// never repeats the input, so a rejected credential cannot be echoed back.
func validateCloneURL(raw string, hosts []string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("clone URL is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) && urlErr.Err != nil {
			return nil, fmt.Errorf("clone URL is not valid: %v", urlErr.Err)
		}
		return nil, errors.New("clone URL is not valid")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return nil, fmt.Errorf("clone URL must use https://, got %q", u.Scheme)
	}
	// Credentials are refused before git sees the URL: git would log and
	// persist them, and the clone target is readable by other panel users.
	if u.User != nil {
		return nil, errors.New("clone URL must not contain credentials")
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, errors.New("clone URL must not contain a fragment")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return nil, errors.New("clone URL must name a host")
	}
	// Only the default https port: an allowlisted host on an arbitrary port is
	// a different service and not what the allowlist names.
	if port := u.Port(); port != "" && port != "443" {
		return nil, errors.New("clone URL must use the default https port")
	}
	if !cloneHostAllowed(host, hosts) {
		return nil, fmt.Errorf("clone host %q is not allowed; allowed hosts: %s", host, strings.Join(hosts, ", "))
	}
	if !cloneURLHasRepoPath(u.Path) {
		return nil, errors.New("clone URL must name a repository (the path is empty)")
	}
	// Canonicalize what git and the job get: the scheme and host are
	// case-insensitive, and one spelling keeps two requests for the same
	// repository from looking different.
	u.Scheme = "https"
	u.Host = strings.ToLower(u.Host)
	return u, nil
}

// cloneURLHasRepoPath reports whether a URL path has a last segment that can
// name a repository.
func cloneURLHasRepoPath(p string) bool {
	p = strings.TrimRight(p, "/")
	if p == "" {
		return false
	}
	base := path.Base(p)
	return base != "" && base != "." && base != ".." && base != "/"
}

// cloneNameFromURL derives the repo name from the URL's last path segment with
// a trailing .git removed.
func cloneNameFromURL(u *url.URL) string {
	return strings.TrimSuffix(path.Base(strings.TrimRight(u.Path, "/")), ".git")
}

const cloneNameAllowed = "abcdefghijklmnopqrstuvwxyz0123456789._-"

// sanitizeCloneName lowercases name and checks it is a safe directory name:
// only [a-z0-9._-], at most maxCloneNameLen characters, no leading dot or dash.
// The name is refused rather than repaired, so the directory a caller gets is
// exactly the one it asked for.
func sanitizeCloneName(raw string) (string, error) {
	name := strings.ToLower(strings.TrimSpace(raw))
	if name == "" {
		return "", errors.New(`clone URL does not name a repository; pass "name"`)
	}
	for _, c := range name {
		if !strings.ContainsRune(cloneNameAllowed, c) {
			return "", fmt.Errorf("repo name %q may contain only letters, digits, '.', '_' and '-'", raw)
		}
	}
	if len(name) > maxCloneNameLen {
		return "", fmt.Errorf("repo name must be at most %d characters", maxCloneNameLen)
	}
	if name[0] == '.' || name[0] == '-' {
		return "", fmt.Errorf("repo name %q must not start with '.' or '-'", raw)
	}
	return name, nil
}

// repoCloneRoot returns ANVIL_CLONE_ROOT, or <data>/repos when it is unset, and
// creates it 0750. A relative value is refused: clone targets must not land
// under the process working directory.
func (s *Server) repoCloneRoot() (string, error) {
	root := strings.TrimSpace(os.Getenv(envCloneRoot))
	if root == "" {
		root = filepath.Join(s.m.dir, "repos")
	}
	if !filepath.IsAbs(root) {
		return "", fmt.Errorf("%s must be an absolute path, got %q", envCloneRoot, root)
	}
	root = filepath.Clean(root)
	if err := os.MkdirAll(root, cloneDirMode); err != nil {
		return "", fmt.Errorf("create clone root %s: %w", root, err)
	}
	return root, nil
}

// cloneTargetPath resolves a sanitized name under root. Clean plus a prefix
// check keep the target inside root, and the base-name comparison refuses a
// name that carries its own path.
func cloneTargetPath(root, name string) (string, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
		return "", fmt.Errorf("invalid repo name %q", name)
	}
	root = filepath.Clean(root)
	target := filepath.Join(root, name)
	if filepath.Base(target) != name || !strings.HasPrefix(target, root+string(os.PathSeparator)) {
		return "", fmt.Errorf("clone target for %q is outside %q", name, root)
	}
	return target, nil
}

// cloneTargetTaken reports whether anything already occupies target. A symlink
// counts: following it would put the clone outside the clone root.
func cloneTargetTaken(target string) (bool, error) {
	_, err := os.Lstat(target)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect clone target %s: %w", target, err)
	}
	return true, nil
}

// cloneFunc runs one clone; tests replace it so no git binary or network is
// needed.
type cloneFunc func(ctx context.Context, rawURL, target string) error

// cloneRemoteRepo runs git clone with the URL as a single argument: no shell is
// involved, so a crafted URL cannot inject another command. On failure the
// exact git stderr is returned; the URL in it carries no credentials because
// validateCloneURL refused them first.
func cloneRemoteRepo(ctx context.Context, rawURL, target string) error {
	cmd := exec.CommandContext(ctx, "git", "clone", "--no-hardlinks", rawURL, target)
	// GIT_TERMINAL_PROMPT=0 turns an authentication prompt into an error
	// instead of a hang, since the job has no terminal.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg == "" {
			msg = err.Error()
		}
		return errors.New(msg)
	}
	return nil
}

// gitDefaultBranch reads the branch the clone is on. An empty result means the
// clone is detached, and the repos row falls back to its own default.
func gitDefaultBranch(ctx context.Context, target string) string {
	out, err := runGit(ctx, target, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// repoCloneRun is one queued job's work: where to clone and how.
type repoCloneRun struct {
	reg    *repoCloneRegistry
	pg     *db.DB
	id     string
	url    string
	name   string
	target string
	clone  cloneFunc
}

// do performs the clone and records the outcome. A partial clone is removed on
// every failure path, so a retry with the same name starts from nothing.
func (run repoCloneRun) do(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, cloneTimeout)
	defer cancel()
	run.reg.setRunning(run.id)
	if err := run.clone(ctx, run.url, run.target); err != nil {
		// The message is git's own stderr: the job view shows exactly why the
		// clone failed, including whether the host or the repository was wrong.
		removeCloneTarget(run.target, "a failed clone")
		run.reg.finish(run.id, nil, err.Error())
		return
	}
	branch := gitDefaultBranch(ctx, run.target)
	repo, err := run.pg.CreateRepo(ctx, db.NewRepo{
		Name:          run.name,
		HostPath:      run.target,
		DefaultBranch: branch,
		CheckCmds:     json.RawMessage(`{}`),
	})
	if err != nil {
		removeCloneTarget(run.target, "a database failure")
		run.reg.finish(run.id, nil, err.Error())
		return
	}
	run.reg.finish(run.id, repo, "")
	slog.Info("[repos] cloned", "id", repo.ID, "name", repo.Name, "path", repo.HostPath, "branch", repo.DefaultBranch)
}

// removeCloneTarget drops a clone that will not become a repos row. The clone
// itself is the only thing wrong, so a failed removal is logged, never returned.
func removeCloneTarget(target, why string) {
	if err := os.RemoveAll(target); err != nil {
		slog.Error("[repos] remove clone failed", "path", target, "why", why, "err", err)
	}
}

// POST /api/repos/clone — body {"url":"https://…","name":"optional"}.
func (s *Server) cloneRepo(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		URL  string `json:"url"`
		Name string `json:"name"`
	}
	if err := decode(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	u, err := validateCloneURL(req.URL, cloneHostsFromEnv())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	rawName := strings.TrimSpace(req.Name)
	if rawName == "" {
		rawName = cloneNameFromURL(u)
	}
	name, err := sanitizeCloneName(rawName)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	root, err := s.repoCloneRoot()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	target, err := cloneTargetPath(root, name)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	taken, err := cloneTargetTaken(target)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if taken {
		writeErr(w, http.StatusConflict, fmt.Sprintf("a repository named %q already exists", name))
		return
	}
	existing, err := pg.RepoByName(r.Context(), name)
	if err != nil {
		writeRepoError(w, err)
		return
	}
	if existing != nil {
		writeErr(w, http.StatusConflict, fmt.Sprintf("a repository named %q already exists", name))
		return
	}
	id, err := repoClones.add(name)
	if errors.Is(err, errCloneNameBusy) {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "start clone job: "+err.Error())
		return
	}
	// The job uses the server context, not r.Context(): a client that
	// disconnects, or a proxy that times out the request, must not kill a
	// clone that is already running.
	run := repoCloneRun{
		reg:    repoClones,
		pg:     pg,
		id:     id,
		url:    u.String(),
		name:   name,
		target: target,
		clone:  cloneRemoteRepo,
	}
	go run.do(s.ctx)
	writeJSON(w, http.StatusAccepted, map[string]any{"job_id": id})
}

// GET /api/repos/clone/{job}
func (s *Server) getRepoCloneJob(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("job"))
	if id == "" {
		writeErr(w, http.StatusNotFound, "clone job not found")
		return
	}
	view, ok := repoClones.get(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "clone job not found")
		return
	}
	writeJSON(w, http.StatusOK, view)
}
