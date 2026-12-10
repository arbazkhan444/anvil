package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arbaz-wft/anvil/db"
)

// taskCheckoutFixture creates <base>/tasks/<id> plus a sibling checkout and an
// outside directory, so symlinked and mismatched roots can be built per case.
type taskCheckoutFixture struct {
	base     string
	tasks    string
	checkout string
	outside  string
}

func newTaskCheckoutFixture(t *testing.T, id string) taskCheckoutFixture {
	t.Helper()
	base := t.TempDir()
	tasks := filepath.Join(base, "tasks")
	f := taskCheckoutFixture{
		base:     base,
		tasks:    tasks,
		checkout: filepath.Join(tasks, id),
		outside:  t.TempDir(),
	}
	if err := os.MkdirAll(f.checkout, 0o755); err != nil {
		t.Fatalf("mkdir checkout: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(tasks, "8"), 0o755); err != nil {
		t.Fatalf("mkdir sibling checkout: %v", err)
	}
	return f
}

func TestTaskCheckoutRoot(t *testing.T) {
	f := newTaskCheckoutFixture(t, "7")
	realTasks, err := resolveRealRoot(f.tasks)
	if err != nil {
		t.Fatalf("resolve tasks: %v", err)
	}
	valid := &db.TaskCheckout{TaskID: "7", Path: f.checkout, Status: "active"}

	cases := []struct {
		name string
		id   string
		row  *db.TaskCheckout
		want string
		err  error
	}{
		{name: "active checkout", id: "7", row: valid, want: filepath.Join(realTasks, "7")},
		{name: "missing row", id: "7", row: nil, err: db.ErrCheckoutNotFound},
		{name: "abandoned", id: "7", row: &db.TaskCheckout{TaskID: "7", Path: f.checkout, Status: "abandoned"}, err: errCheckoutInactive},
		{name: "non-numeric id", id: "../7", row: valid, err: errCheckoutInvalid},
		{name: "path of another checkout", id: "7", row: &db.TaskCheckout{TaskID: "7", Path: filepath.Join(f.tasks, "8"), Status: "active"}, err: errWorkspaceTaskRoot},
		{name: "path outside tasks", id: "7", row: &db.TaskCheckout{TaskID: "7", Path: filepath.Join(f.base, "..", "escape"), Status: "active"}, err: errWorkspaceTaskRoot},
		{name: "recorded path missing", id: "9", row: &db.TaskCheckout{TaskID: "9", Path: filepath.Join(f.tasks, "9"), Status: "active"}, err: errWorkspaceTaskRoot},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := taskCheckoutRoot(f.base, tc.id, tc.row)
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Fatalf("err = %v, want %v", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("taskCheckoutRoot: %v", err)
			}
			if got != tc.want {
				t.Fatalf("root = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTaskCheckoutRootRejectsSymlinkedCheckout(t *testing.T) {
	f := newTaskCheckoutFixture(t, "7")
	// A symlink to a sibling checkout is still under <data>/tasks, but the
	// canonical path is not tasks/7, so it must be refused.
	if err := os.RemoveAll(f.checkout); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(f.tasks, "8"), f.checkout); err != nil {
		t.Fatal(err)
	}
	row := &db.TaskCheckout{TaskID: "7", Path: f.checkout, Status: "active"}
	if _, err := taskCheckoutRoot(f.base, "7", row); !errors.Is(err, errWorkspaceTaskRoot) {
		t.Fatalf("err = %v, want errWorkspaceTaskRoot", err)
	}
	// A symlink out of <data>/tasks is refused for the same reason.
	if err := os.RemoveAll(f.checkout); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.outside, f.checkout); err != nil {
		t.Fatal(err)
	}
	if _, err := taskCheckoutRoot(f.base, "7", row); !errors.Is(err, errWorkspaceTaskRoot) {
		t.Fatalf("outside symlink: err = %v, want errWorkspaceTaskRoot", err)
	}
}

func TestWorkspaceTaskScopeEscapes(t *testing.T) {
	f := newTaskCheckoutFixture(t, "7")
	if err := os.MkdirAll(filepath.Join(f.checkout, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.checkout, "ok.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(f.outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(f.checkout, "escape-file")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.outside, filepath.Join(f.checkout, "escape-dir")); err != nil {
		t.Fatal(err)
	}
	// "archives" is denied in the shared work dir, but a checkout keeps its own
	// same-named directory visible.
	if err := os.MkdirAll(filepath.Join(f.checkout, "archives"), 0o755); err != nil {
		t.Fatal(err)
	}

	realCheckout, err := resolveRealRoot(f.checkout)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{}
	scope := wsScope{root: realCheckout, taskID: "7"}
	for _, rel := range []string{
		"../8",
		"../../outside",
		"sub/../../outside",
		"escape-file",
		"escape-dir/secret.txt",
	} {
		if _, ok := s.wsResolveInScope(scope, rel); ok {
			t.Fatalf("wsResolveInScope(%q) succeeded, want refusal", rel)
		}
	}
	for _, rel := range []string{"", ".", "ok.txt", "archives"} {
		if _, ok := s.wsResolveInScope(scope, rel); !ok {
			t.Fatalf("wsResolveInScope(%q) refused a path inside the checkout", rel)
		}
	}

	// The shared work dir still hides the platform-internal subtrees.
	if err := os.MkdirAll(filepath.Join(f.base, "archives"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.wsResolveInScope(wsScope{root: f.base}, "archives"); ok {
		t.Fatal("shared root exposed archives")
	}
}

// TestWorkspaceTaskScopeHandlerRefusals proves every handler refuses a task id
// it cannot resolve before touching the requested path. Without PostgreSQL the
// checkout lookup cannot succeed, so all of them answer 404.
func TestWorkspaceTaskScopeHandlerRefusals(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newTestWorkspaceServer(dir)

	cases := []struct {
		name   string
		method string
		target string
		body   any
		h      http.HandlerFunc
	}{
		{"list", http.MethodGet, "/api/workspace/list?task_id=7", nil, s.wsList},
		{"read", http.MethodGet, "/api/workspace/read?task_id=7&path=file.txt", nil, s.wsRead},
		{"download", http.MethodGet, "/api/workspace/download?task_id=7&path=file.txt", nil, s.wsDownload},
		{"delete", http.MethodDelete, "/api/workspace/delete?task_id=7&path=file.txt", nil, s.wsDelete},
		{"upload", http.MethodPost, "/api/workspace/upload?task_id=7&path=", nil, s.wsUpload},
		{"write", http.MethodPost, "/api/workspace/write?task_id=7", map[string]string{"path": "file.txt", "content": "pwn"}, s.wsWrite},
		{"mkdir", http.MethodPost, "/api/workspace/mkdir?task_id=7", map[string]string{"path": "new"}, s.wsMkdir},
		{"non-numeric", http.MethodGet, "/api/workspace/list?task_id=abc", nil, s.wsList},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var rr *httptest.ResponseRecorder
			if tc.body != nil {
				rr = doJSONReq(t, tc.method, tc.target, tc.body, tc.h)
			} else {
				rr = wsDo(t, tc.method, tc.target, tc.h)
			}
			if rr.Code != http.StatusNotFound {
				t.Fatalf("%s: status = %d, want 404 (body %s)", tc.target, rr.Code, rr.Body)
			}
		})
	}

	// The shared root is untouched when no task_id is present.
	if rr := wsDo(t, http.MethodGet, "/api/workspace/list?path=", s.wsList); rr.Code != http.StatusOK {
		t.Fatalf("shared list: status = %d, want 200 (body %s)", rr.Code, rr.Body)
	}
}

func TestShareWorkspacePathWithExecutor(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "a", "f.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := &Server{}
	// Disabled: nothing to hand over, and a missing path is not an error.
	if err := s.shareWorkspacePathWithExecutor(root, "missing", false); err != nil {
		t.Fatalf("disabled: %v", err)
	}

	s.execPriv = ExecPrivilege{Enabled: true, UID: uint32(os.Getuid()), GID: uint32(os.Getgid())}
	if err := s.shareWorkspacePathWithExecutor(root, "a/f.txt", false); err != nil {
		t.Fatalf("file: %v", err)
	}
	if err := s.shareWorkspacePathWithExecutor(root, "a", true); err != nil {
		t.Fatalf("chain: %v", err)
	}
	if err := s.shareWorkspacePathWithExecutor(root, "missing", false); err == nil {
		t.Fatal("missing path: want error")
	}
	if err := s.shareWorkspacePathWithExecutor(root, "../escape", false); err == nil {
		t.Fatal("escaping path: want error")
	}
}

func TestParseGitStatus(t *testing.T) {
	in := []byte(" M a.txt\x00?? dir/\x00R  new.txt\x00old.txt\x00A  added.txt\x00")
	got := parseGitStatus(in, 0)
	want := []wsChange{
		{Path: "a.txt", Status: " M"},
		{Path: "dir/", Status: "??"},
		{Path: "new.txt", Status: "R "},
		{Path: "added.txt", Status: "A "},
	}
	if len(got) != len(want) {
		t.Fatalf("parseGitStatus = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("entry %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if capped := parseGitStatus(in, 2); len(capped) != 2 {
		t.Fatalf("cap = %d entries, want 2", len(capped))
	}
}

func TestGitWorkspaceChangesRepo(t *testing.T) {
	repo, _ := checkoutSourceRepo(t)
	ctx := context.Background()
	if changes := gitWorkspaceChanges(ctx, repo, ExecPrivilege{}); len(changes) != 0 {
		t.Fatalf("clean repo changes = %+v, want none", changes)
	}

	readme := filepath.Join(repo, "README.md")
	if err := os.WriteFile(readme, []byte("modified\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "new.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	changes := gitWorkspaceChanges(ctx, repo, ExecPrivilege{})
	byPath := map[string]string{}
	for _, c := range changes {
		byPath[c.Path] = c.Status
	}
	if byPath["README.md"] != " M" {
		t.Fatalf("README.md status = %q, want %q (all %+v)", byPath["README.md"], " M", changes)
	}
	if byPath["new.txt"] != "??" {
		t.Fatalf("new.txt status = %q, want %q (all %+v)", byPath["new.txt"], "??", changes)
	}

	// -z reports the new name first; the old name must not surface as an entry.
	mustGit(t, repo, "mv", "README.md", "renamed.md")
	changes = gitWorkspaceChanges(ctx, repo, ExecPrivilege{})
	byPath = map[string]string{}
	for _, c := range changes {
		byPath[c.Path] = c.Status
	}
	if _, ok := byPath["README.md"]; ok {
		t.Fatalf("rename kept the old path: %+v", changes)
	}
	if status, ok := byPath["renamed.md"]; !ok || !strings.HasPrefix(status, "R") {
		t.Fatalf("renamed.md = %q (present %v), want an R status (all %+v)", status, ok, changes)
	}
}
