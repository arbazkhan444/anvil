package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/arbaz-wft/anvil/db"
)

// Change set diff and human review (ANV-053).
//
// A code task reaches its checkout head through agent commits, but nothing
// proves a human looked at the result. These handlers turn the task branch into
// a reviewable change set (git diff against the recorded base commit) and
// record an approve/reject as a manual verification run, so proof evaluation
// can require the reviewer gate.
//
// Git only ever runs read-only here, with separate arguments (no shell) and a
// per-command safe.directory: the checkout is owned by the executor while the
// panel runs as root. The empty diff.external and --no-ext-diff/--no-textconv
// flags keep a checkout the agent can write from executing a driver configured
// in .git/config or .gitattributes as the panel identity.

const (
	// changeSetDiffLimit caps the unified patch returned to the UI. A checkout
	// can be arbitrarily large, so the panel reads 2 MiB and reports the rest
	// as truncated instead of buffering an entire repository diff.
	changeSetDiffLimit = 2 << 20
	// changeSetUntrackedLimit is how much of an untracked file is read to count
	// its lines. The bytes are agent-authored, so the panel never reads it whole.
	changeSetUntrackedLimit = 64 << 10
	// maxReviewNoteBytes bounds the note stored with a review run.
	maxReviewNoteBytes = 16 << 10
)

// taskChangeFile is one entry of a change set. Added/Deleted are 0 for a
// binary file; untracked entries count the lines of a text file.
type taskChangeFile struct {
	Path    string `json:"path"`
	Added   int    `json:"added"`
	Deleted int    `json:"deleted"`
	Status  string `json:"status"`
}

// taskChangeSet is the Changes tab payload: the refs the diff spans, the files
// it touches, and the unified patch itself.
type taskChangeSet struct {
	Branch       string           `json:"branch"`
	BaseSHA      string           `json:"base_sha"`
	HeadSHA      string           `json:"head_sha"`
	Files        []taskChangeFile `json:"files"`
	TotalAdded   int              `json:"total_added"`
	TotalDeleted int              `json:"total_deleted"`
	Diff         string           `json:"diff"`
	Truncated    bool             `json:"truncated"`
}

// changeSetGitArgs builds the shared prefix of every read-only checkout
// command: no pager, -C so the panel process never changes directory,
// safe.directory so a root panel may read an executor-owned clone, and
// fsmonitor/diff.external disabled so agent-written git config cannot make the
// panel run a command.
func changeSetGitArgs(dir string, args ...string) []string {
	full := []string{
		"--no-pager",
		"-C", dir,
		"-c", "safe.directory=*",
		"-c", "core.fsmonitor=false",
		"-c", "diff.external=",
	}
	return append(full, args...)
}

// cappedWriter keeps the first max bytes written and records that the rest was
// dropped. max <= 0 means unbounded.
type cappedWriter struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (c *cappedWriter) Write(p []byte) (int, error) {
	if c.max <= 0 {
		return c.buf.Write(p)
	}
	remaining := c.max - c.buf.Len()
	if remaining <= 0 {
		c.truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		c.buf.Write(p[:remaining])
		c.truncated = true
		return len(p), nil
	}
	return c.buf.Write(p)
}

// runGitReadOnly runs one read-only git command inside dir. maxOut caps stdout
// (0 = unbounded); truncated reports whether the cap dropped bytes. Failures are
// errCheckoutGit so callers map them consistently.
func runGitReadOnly(ctx context.Context, dir string, maxOut int, args ...string) (out []byte, truncated bool, err error) {
	cmd := exec.CommandContext(ctx, "git", changeSetGitArgs(dir, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	var stderr bytes.Buffer
	capped := &cappedWriter{max: maxOut}
	cmd.Stdout = capped
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(capped.buf.String())
		}
		if msg != "" {
			return nil, false, fmt.Errorf("%w: git %s: %v: %s", errCheckoutGit, strings.Join(args, " "), err, msg)
		}
		return nil, false, fmt.Errorf("%w: git %s: %v", errCheckoutGit, strings.Join(args, " "), err)
	}
	return capped.buf.Bytes(), capped.truncated, nil
}

// validCommitSHA accepts the object names a checkout row can hold (SHA-1 or
// SHA-256) without letting one become a git option.
func validCommitSHA(sha string) bool {
	if len(sha) != 40 && len(sha) != 64 {
		return false
	}
	for _, r := range sha {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f', r >= 'A' && r <= 'F':
		default:
			return false
		}
	}
	return true
}

// parseDiffNumstat parses `git diff --numstat` output: "added\tdeleted\tpath".
// Binary files report "-" for both counts. numstat has no status column, so the
// status is inferred from the counts: no deletions means the file is new and no
// additions means it is gone; a binary file reports neither.
func parseDiffNumstat(out []byte) []taskChangeFile {
	files := make([]taskChangeFile, 0, 16)
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		path := strings.TrimSpace(parts[2])
		if path == "" {
			continue
		}
		file := taskChangeFile{Path: path, Status: "modified"}
		added, aerr := strconv.Atoi(parts[0])
		deleted, derr := strconv.Atoi(parts[1])
		if aerr != nil || derr != nil {
			file.Status = "binary"
		} else {
			file.Added, file.Deleted = added, deleted
			switch {
			case added > 0 && deleted == 0:
				file.Status = "added"
			case added == 0 && deleted > 0:
				file.Status = "deleted"
			}
		}
		files = append(files, file)
	}
	return files
}

// parseGitLsFiles parses `git ls-files -z` output. -z keeps paths with spaces
// or newlines intact; each record is one NUL-terminated path.
func parseGitLsFiles(out []byte) []string {
	paths := make([]string, 0, 16)
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		paths = append(paths, filepath.ToSlash(string(rec)))
	}
	return paths
}

// countUntrackedLines reads at most limit bytes of rel under root and counts its
// lines. A NUL byte in that window marks the file binary, with no line count.
// The count is therefore exact for files up to the limit and a lower bound for
// larger ones.
func countUntrackedLines(root *os.Root, rel string, limit int64) (lines int, binary bool) {
	f, err := root.Open(filepath.FromSlash(rel))
	if err != nil {
		return 0, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return 0, false
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return 0, true
	}
	lines = bytes.Count(data, []byte{'\n'})
	if len(data) > 0 && data[len(data)-1] != '\n' {
		lines++
	}
	return lines, false
}

// untrackedChangeFiles lists the checkout's untracked files with a line count.
// Paths are opened through an os.Root so a symlink or crafted name cannot read
// outside the checkout.
func untrackedChangeFiles(rootDir string, out []byte) []taskChangeFile {
	paths := parseGitLsFiles(out)
	files := make([]taskChangeFile, 0, len(paths))
	if len(paths) == 0 {
		return files
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		for _, path := range paths {
			files = append(files, taskChangeFile{Path: path, Status: "untracked"})
		}
		return files
	}
	defer root.Close()
	for _, path := range paths {
		lines, binary := countUntrackedLines(root, path, changeSetUntrackedLimit)
		file := taskChangeFile{Path: path, Status: "untracked"}
		if !binary {
			file.Added = lines
		}
		files = append(files, file)
	}
	return files
}

// changeSetHead returns the checkout's current branch head. The stored row can
// lag behind commits made inside the sandbox, so the review always reads git.
func changeSetHead(ctx context.Context, root string) (string, error) {
	out, _, err := runGitReadOnly(ctx, root, 4096, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	head := strings.TrimSpace(string(out))
	if !validCommitSHA(head) {
		return "", fmt.Errorf("%w: git rev-parse HEAD returned %q", errCheckoutGit, head)
	}
	return head, nil
}

// computeTaskChangeSet builds the diff between base and the checkout's working
// tree. diffLimit caps the unified patch; the metadata commands are unbounded
// because they list paths, not content.
func computeTaskChangeSet(ctx context.Context, root, branch, base string, diffLimit int) (*taskChangeSet, error) {
	base = strings.TrimSpace(base)
	if !validCommitSHA(base) {
		return nil, fmt.Errorf("%w: checkout base commit %q is invalid", errCheckoutInvalid, base)
	}
	head, err := changeSetHead(ctx, root)
	if err != nil {
		return nil, err
	}
	numstat, _, err := runGitReadOnly(ctx, root, 0,
		"diff", "--numstat", "--no-color", "--no-ext-diff", "--no-textconv", base)
	if err != nil {
		return nil, err
	}
	files := parseDiffNumstat(numstat)
	untracked, _, err := runGitReadOnly(ctx, root, 0, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	files = append(files, untrackedChangeFiles(root, untracked)...)
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })

	totalAdded, totalDeleted := 0, 0
	for _, file := range files {
		totalAdded += file.Added
		totalDeleted += file.Deleted
	}
	patch, truncated, err := runGitReadOnly(ctx, root, diffLimit,
		"diff", "--no-color", "--no-ext-diff", "--no-textconv", base)
	if err != nil {
		return nil, err
	}
	return &taskChangeSet{
		Branch:       branch,
		BaseSHA:      base,
		HeadSHA:      head,
		Files:        files,
		TotalAdded:   totalAdded,
		TotalDeleted: totalDeleted,
		Diff:         string(patch),
		Truncated:    truncated,
	}, nil
}

// writeChangeSetError maps a change-set or review failure to its HTTP status.
func writeChangeSetError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, db.ErrCheckoutNotFound), errors.Is(err, errWorkspaceTaskRoot):
		writeErr(w, http.StatusNotFound, "task checkout not found")
	case errors.Is(err, errCheckoutInactive):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, errCheckoutInvalid):
		writeErr(w, http.StatusBadRequest, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, err.Error())
	}
}

// GET /api/tasks/{id}/change-set
func (s *Server) getTaskChangeSet(w http.ResponseWriter, r *http.Request) {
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
		writeChangeSetError(w, err)
		return
	}
	root, err := taskCheckoutRoot(s.m.dir, id, row)
	if err != nil {
		// An abandoned checkout has no workspace left to review; show the tab's
		// empty state instead of a conflict the reader cannot act on.
		if errors.Is(err, errCheckoutInactive) {
			writeErr(w, http.StatusNotFound, "task checkout not found")
			return
		}
		writeChangeSetError(w, err)
		return
	}
	set, err := computeTaskChangeSet(r.Context(), root, row.Branch, row.BaseSHA, changeSetDiffLimit)
	if err != nil {
		writeChangeSetError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, set)
}

// reviewRunStatus maps a validated human decision to the verification status
// the run records: an approval passes, a rejection fails.
func reviewRunStatus(decision string) string {
	if decision == "reject" {
		return "fail"
	}
	return "pass"
}

// taskReviewRequest is the reviewer's decision. head_sha is optional and pins
// the review to the tree the reviewer actually saw.
type taskReviewRequest struct {
	Decision string `json:"decision"`
	Note     string `json:"note"`
	HeadSHA  string `json:"head_sha"`
}

// POST /api/tasks/{id}/review — body {"decision":"approve"|"reject",
// "note":"...","head_sha":"..."}. A rejection needs a note; the run is recorded
// as a manual verification whose summary carries the human decision.
func (s *Server) reviewTaskChange(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	_, id, ok := s.checkoutTask(w, r)
	if !ok {
		return
	}
	var req taskReviewRequest
	if err := decode(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	decision := strings.ToLower(strings.TrimSpace(req.Decision))
	if decision != "approve" && decision != "reject" {
		writeErr(w, http.StatusBadRequest, `decision must be "approve" or "reject"`)
		return
	}
	note := strings.TrimSpace(req.Note)
	if decision == "reject" && note == "" {
		writeErr(w, http.StatusBadRequest, "a rejection needs a note")
		return
	}
	if len(note) > maxReviewNoteBytes {
		writeErr(w, http.StatusBadRequest, "review note is too long")
		return
	}
	row, err := pg.CheckoutByTask(r.Context(), id)
	if err != nil {
		writeChangeSetError(w, err)
		return
	}
	root, err := taskCheckoutRoot(s.m.dir, id, row)
	if err != nil {
		writeChangeSetError(w, err)
		return
	}
	head, err := changeSetHead(r.Context(), root)
	if err != nil {
		writeChangeSetError(w, err)
		return
	}
	if want := strings.TrimSpace(req.HeadSHA); want != "" && want != head {
		writeErr(w, http.StatusConflict, fmt.Sprintf("checkout head changed: reviewed %s, current %s", want, head))
		return
	}
	taskID, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid task id")
		return
	}
	// A commit made inside the sandbox bypasses the panel's commit endpoint, so
	// the recorded head can lag. Keep the row on the head the review proves.
	if row.HeadSHA != head {
		if err := pg.SetCheckoutHead(r.Context(), id, head); err != nil {
			writeChangeSetError(w, err)
			return
		}
	}
	status := reviewRunStatus(decision)
	summary, err := json.Marshal(map[string]string{
		"decision": decision,
		"note":     note,
		"reviewer": "human",
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	run, err := pg.CreateVerificationRun(r.Context(), db.NewVerificationRun{
		TaskID:  taskID,
		Kind:    "manual",
		Target:  "human_review",
		Status:  status,
		HeadSHA: head,
		Summary: summary,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, run)
}
