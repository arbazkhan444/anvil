package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/arbaz-wft/anvil/db"
)

func TestChangeSetParseDiffNumstat(t *testing.T) {
	files := parseDiffNumstat([]byte("12\t3\tmain.go\n-\t-\tassets/logo.png\n0\t4\told.txt\n7\t0\tnew.txt\n"))
	want := []taskChangeFile{
		{Path: "main.go", Added: 12, Deleted: 3, Status: "modified"},
		{Path: "assets/logo.png", Status: "binary"},
		{Path: "old.txt", Deleted: 4, Status: "deleted"},
		{Path: "new.txt", Added: 7, Status: "added"},
	}
	if len(files) != len(want) {
		t.Fatalf("parsed %d files, want %d (%+v)", len(files), len(want), files)
	}
	for i, expected := range want {
		if files[i] != expected {
			t.Fatalf("file %d = %+v, want %+v", i, files[i], expected)
		}
	}

	// The path is everything after the second tab, spaces included; a line
	// without two tabs is not numstat output and is skipped.
	files = parseDiffNumstat([]byte("1\t2\tsome file with spaces.txt\nnot a numstat line\n"))
	if len(files) != 1 || files[0].Path != "some file with spaces.txt" || files[0].Added != 1 || files[0].Deleted != 2 {
		t.Fatalf("space path parse = %+v", files)
	}
}

func TestChangeSetReviewRunStatus(t *testing.T) {
	if got := reviewRunStatus("approve"); got != "pass" {
		t.Fatalf("approve maps to %q, want pass", got)
	}
	if got := reviewRunStatus("reject"); got != "fail" {
		t.Fatalf("reject maps to %q, want fail", got)
	}
}

// changeSetSourceRepo creates a one-commit repo with a tracked file to modify
// and a tracked file to delete, returning its path and base head.
func changeSetSourceRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	mustGit(t, dir, "init", "-b", "main")
	mustGit(t, dir, "config", "user.email", "change-set@example.invalid")
	mustGit(t, dir, "config", "user.name", "Change Set Test")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("one\ntwo\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "gone.txt"), []byte("remove me\n"), 0o644); err != nil {
		t.Fatalf("write gone.txt: %v", err)
	}
	mustGit(t, dir, "add", "-A")
	mustGit(t, dir, "commit", "-m", "base")
	return dir, mustGit(t, dir, "rev-parse", "HEAD")
}

func TestChangeSetBuildFromCheckout(t *testing.T) {
	ctx := context.Background()
	root, base := changeSetSourceRepo(t)

	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("one\nchanged\n"), 0o644); err != nil {
		t.Fatalf("modify README: %v", err)
	}
	if err := os.Remove(filepath.Join(root, "gone.txt")); err != nil {
		t.Fatalf("remove gone.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("alpha\nbeta\n"), 0o644); err != nil {
		t.Fatalf("write untracked notes: %v", err)
	}

	set, err := computeTaskChangeSet(ctx, root, "anvil/7", base, changeSetDiffLimit)
	if err != nil {
		t.Fatalf("computeTaskChangeSet: %v", err)
	}
	if set.Branch != "anvil/7" || set.BaseSHA != base || set.HeadSHA != base {
		t.Fatalf("refs = %q/%q/%q, want anvil/7/%q/%q", set.Branch, set.BaseSHA, set.HeadSHA, base, base)
	}
	if set.Truncated {
		t.Fatalf("small diff reported truncated")
	}
	byPath := make(map[string]taskChangeFile, len(set.Files))
	for _, file := range set.Files {
		byPath[file.Path] = file
	}
	if got := byPath["README.md"]; got.Added != 1 || got.Deleted != 1 || got.Status != "modified" {
		t.Fatalf("README.md = %+v, want +1/-1 modified", got)
	}
	if got := byPath["gone.txt"]; got.Added != 0 || got.Deleted != 1 || got.Status != "deleted" {
		t.Fatalf("gone.txt = %+v, want -1 deleted", got)
	}
	if got := byPath["notes.txt"]; got.Added != 2 || got.Deleted != 0 || got.Status != "untracked" {
		t.Fatalf("notes.txt = %+v, want +2 untracked", got)
	}
	if set.TotalAdded != 3 || set.TotalDeleted != 2 {
		t.Fatalf("totals = +%d/-%d, want +3/-2", set.TotalAdded, set.TotalDeleted)
	}
	if !strings.Contains(set.Diff, "-two") || !strings.Contains(set.Diff, "+changed") {
		t.Fatalf("diff does not contain the README hunk:\n%s", set.Diff)
	}
	if strings.Contains(set.Diff, "notes.txt") {
		t.Fatalf("unified diff includes an untracked file:\n%s", set.Diff)
	}

	// A base that is not an object name is refused before git can read it as an
	// option.
	if _, err := computeTaskChangeSet(ctx, root, "anvil/7", "--output=/tmp/escape", 0); !errors.Is(err, errCheckoutInvalid) {
		t.Fatalf("invalid base err = %v, want errCheckoutInvalid", err)
	}
}

func TestChangeSetDiffTruncation(t *testing.T) {
	ctx := context.Background()
	root, base := changeSetSourceRepo(t)
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte(strings.Repeat("a new line\n", 100)), 0o644); err != nil {
		t.Fatalf("rewrite README: %v", err)
	}

	const limit = 64
	set, err := computeTaskChangeSet(ctx, root, "anvil/7", base, limit)
	if err != nil {
		t.Fatalf("computeTaskChangeSet: %v", err)
	}
	if !set.Truncated {
		t.Fatalf("diff over the %d-byte limit did not report truncation", limit)
	}
	if len(set.Diff) != limit {
		t.Fatalf("diff length = %d, want the %d-byte cap", len(set.Diff), limit)
	}
}

func TestChangeSetHandlerValidation(t *testing.T) {
	// The DB is a non-nil zero value so the handler's pg guard passes; every
	// case below is rejected before a query runs.
	s := &Server{m: &Manager{dir: t.TempDir(), pg: &db.DB{}, tasks: map[string]*Task{"7": {ID: "7"}}}}

	req := httptest.NewRequest(http.MethodGet, "/api/tasks/abc/change-set", nil)
	req.SetPathValue("id", "abc")
	rr := httptest.NewRecorder()
	s.getTaskChangeSet(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("invalid id: status = %d, want 400 (body %s)", rr.Code, rr.Body)
	}

	cases := []struct {
		name string
		body string
		want int
	}{
		{`malformed json`, `{`, http.StatusBadRequest},
		{`unknown decision`, `{"decision":"maybe"}`, http.StatusBadRequest},
		{`reject without note`, `{"decision":"reject","note":"   "}`, http.StatusBadRequest},
		{`oversized note`, `{"decision":"approve","note":"` + strings.Repeat("x", maxReviewNoteBytes+1) + `"}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/tasks/7/review", strings.NewReader(tc.body))
			req.SetPathValue("id", "7")
			rr := httptest.NewRecorder()
			s.reviewTaskChange(rr, req)
			if rr.Code != tc.want {
				t.Fatalf("status = %d, want %d (body %s)", rr.Code, tc.want, rr.Body)
			}
			if !strings.Contains(rr.Body.String(), `"error"`) {
				t.Fatalf("body = %s, want an error field", rr.Body)
			}
		})
	}
}

// newChangeSetPGFixture opens the test database and creates one live task for
// the handlers. The DB is skipped when PostgreSQL is not reachable.
func newChangeSetPGFixture(t *testing.T) (*Server, *Manager, *Task) {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		db.SkipPGUnavailable(t, err)
	}
	t.Cleanup(func() { _ = m.Close() })
	task, err := m.CreateTask("change set fixture", "review the checkout diff", nil, 0, 0)
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	t.Cleanup(func() {
		if taskID, err := strconv.ParseInt(task.ID, 10, 64); err == nil {
			_ = m.pg.DeleteTask(taskID)
		}
	})
	return &Server{m: m}, m, task
}

func changeSetRequest(t *testing.T, s *Server, method, path, taskID, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.SetPathValue("id", taskID)
	rr := httptest.NewRecorder()
	if method == http.MethodGet {
		s.getTaskChangeSet(rr, req)
	} else {
		s.reviewTaskChange(rr, req)
	}
	return rr
}

func TestChangeSetMissingCheckout(t *testing.T) {
	s, _, task := newChangeSetPGFixture(t)

	rr := changeSetRequest(t, s, http.MethodGet, "/api/tasks/"+task.ID+"/change-set", task.ID, "")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("GET without checkout: status = %d, want 404 (body %s)", rr.Code, rr.Body)
	}
	rr = changeSetRequest(t, s, http.MethodPost, "/api/tasks/"+task.ID+"/review", task.ID, `{"decision":"approve"}`)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("POST without checkout: status = %d, want 404 (body %s)", rr.Code, rr.Body)
	}
}

func TestChangeSetHandlerAndReview(t *testing.T) {
	s, m, task := newChangeSetPGFixture(t)
	ctx := context.Background()
	source, sourceHead := checkoutSourceRepo(t)

	repo, err := m.pg.CreateRepo(ctx, db.NewRepo{
		Name:     fmt.Sprintf("change-set-%s-%d", task.ID, time.Now().UnixNano()),
		HostPath: source,
	})
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	t.Cleanup(func() { _, _ = m.pg.DeleteRepo(context.Background(), repo.ID) })

	root := filepath.Join(m.dir, "tasks", task.ID)
	if err := os.MkdirAll(filepath.Dir(root), 0o755); err != nil {
		t.Fatalf("create tasks dir: %v", err)
	}
	base, head, err := cloneCheckout(ctx, source, root, "anvil/"+task.ID)
	if err != nil {
		t.Fatalf("clone checkout: %v", err)
	}
	row, err := m.pg.CreateCheckout(ctx, db.NewCheckout{
		RepoID: repo.ID, TaskID: task.ID, Path: root,
		Branch: "anvil/" + task.ID, BaseSHA: base, HeadSHA: head,
	})
	if err != nil {
		t.Fatalf("record checkout: %v", err)
	}
	if base != sourceHead || head != sourceHead {
		t.Fatalf("clone refs = %q/%q, want source head %q", base, head, sourceHead)
	}

	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("changed\n"), 0o644); err != nil {
		t.Fatalf("modify README: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("one\ntwo\nthree\n"), 0o644); err != nil {
		t.Fatalf("write untracked notes: %v", err)
	}

	rr := changeSetRequest(t, s, http.MethodGet, "/api/tasks/"+task.ID+"/change-set", task.ID, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET change-set: status = %d, want 200 (body %s)", rr.Code, rr.Body)
	}
	var set taskChangeSet
	if err := json.Unmarshal(rr.Body.Bytes(), &set); err != nil {
		t.Fatalf("decode change-set: %v", err)
	}
	if set.Branch != row.Branch || set.BaseSHA != row.BaseSHA || set.HeadSHA != row.HeadSHA {
		t.Fatalf("change-set refs = %q/%q/%q, want %q/%q/%q",
			set.Branch, set.BaseSHA, set.HeadSHA, row.Branch, row.BaseSHA, row.HeadSHA)
	}
	if len(set.Files) != 2 {
		t.Fatalf("files = %+v, want README.md and notes.txt", set.Files)
	}
	if set.TotalAdded != 4 || set.TotalDeleted != 1 {
		t.Fatalf("totals = +%d/-%d, want +4/-1", set.TotalAdded, set.TotalDeleted)
	}
	if !strings.Contains(set.Diff, "+changed") || set.Truncated {
		t.Fatalf("diff = %q (truncated %v), want the README hunk", set.Diff, set.Truncated)
	}

	rr = changeSetRequest(t, s, http.MethodPost, "/api/tasks/"+task.ID+"/review", task.ID,
		`{"decision":"approve","note":"looks good","head_sha":"`+row.HeadSHA+`"}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("approve: status = %d, want 201 (body %s)", rr.Code, rr.Body)
	}
	var approved db.VerificationRun
	if err := json.Unmarshal(rr.Body.Bytes(), &approved); err != nil {
		t.Fatalf("decode approved run: %v", err)
	}
	if approved.Kind != "manual" || approved.Target != "human_review" || approved.Status != "pass" || approved.HeadSHA != row.HeadSHA {
		t.Fatalf("approved run = %+v", approved)
	}
	var summary map[string]string
	if err := json.Unmarshal(approved.Summary, &summary); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	if summary["decision"] != "approve" || summary["note"] != "looks good" || summary["reviewer"] != "human" {
		t.Fatalf("approved summary = %v", summary)
	}

	rr = changeSetRequest(t, s, http.MethodPost, "/api/tasks/"+task.ID+"/review", task.ID,
		`{"decision":"reject","note":"the error path is untested"}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("reject: status = %d, want 201 (body %s)", rr.Code, rr.Body)
	}
	var rejected db.VerificationRun
	if err := json.Unmarshal(rr.Body.Bytes(), &rejected); err != nil {
		t.Fatalf("decode rejected run: %v", err)
	}
	if rejected.Status != "fail" {
		t.Fatalf("rejected run status = %q, want fail", rejected.Status)
	}

	taskID, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatalf("task id: %v", err)
	}
	runs, err := m.pg.ListVerificationRuns(ctx, taskID)
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("recorded %d human review runs, want 2", len(runs))
	}

	// A stale head means the reviewer saw a different tree than the current
	// one; the review must not be recorded against it.
	rr = changeSetRequest(t, s, http.MethodPost, "/api/tasks/"+task.ID+"/review", task.ID,
		`{"decision":"approve","head_sha":"`+strings.Repeat("0", 40)+`"}`)
	if rr.Code != http.StatusConflict {
		t.Fatalf("stale head: status = %d, want 409 (body %s)", rr.Code, rr.Body)
	}
	// Rejecting still requires a note even when the head matches.
	rr = changeSetRequest(t, s, http.MethodPost, "/api/tasks/"+task.ID+"/review", task.ID,
		`{"decision":"reject","note":"  "}`)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("empty rejection note: status = %d, want 400 (body %s)", rr.Code, rr.Body)
	}
}
