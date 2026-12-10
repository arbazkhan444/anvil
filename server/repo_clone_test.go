package server

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arbaz-wft/anvil/db"
)

var cloneTestHosts = []string{"github.com", "gitlab.com", "bitbucket.org"}

func TestRepoCloneURLValidation(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		wantHost string
		wantName string
		wantErr  string
	}{
		{name: "github", raw: "https://github.com/arbaz-wft/anvil", wantHost: "github.com", wantName: "anvil"},
		{name: "dot git suffix", raw: "https://github.com/arbaz-wft/anvil.git", wantHost: "github.com", wantName: "anvil"},
		{name: "nested gitlab", raw: "https://gitlab.com/group/sub/proj", wantHost: "gitlab.com", wantName: "proj"},
		{name: "bitbucket", raw: "https://bitbucket.org/team/repo", wantHost: "bitbucket.org", wantName: "repo"},
		{name: "host case", raw: "https://GitHub.com/arbaz-wft/anvil", wantHost: "github.com", wantName: "anvil"},
		{name: "surrounding space", raw: " https://github.com/a/b ", wantHost: "github.com", wantName: "b"},
		{name: "trailing slash", raw: "https://github.com/a/b/", wantHost: "github.com", wantName: "b"},
		// The port does not change which host is contacted.
		{name: "explicit port", raw: "https://github.com:443/a/b", wantHost: "github.com", wantName: "b"},

		{name: "empty", raw: "", wantErr: "clone URL is required"},
		{name: "blank", raw: "   ", wantErr: "clone URL is required"},
		{name: "no scheme", raw: "github.com/a/b", wantErr: "must use https://"},
		{name: "http", raw: "http://github.com/a/b", wantErr: "must use https://"},
		{name: "file", raw: "file:///tmp/repo", wantErr: "must use https://"},
		{name: "ssh", raw: "ssh://git@github.com/a/b", wantErr: "must use https://"},
		{name: "git protocol", raw: "git://github.com/a/b", wantErr: "must use https://"},
		{name: "user and password", raw: "https://user:pass@github.com/a/b", wantErr: "must not contain credentials"},
		{name: "user only", raw: "https://user@github.com/a/b", wantErr: "must not contain credentials"},
		{name: "fragment", raw: "https://github.com/a/b#readme", wantErr: "must not contain a fragment"},
		{name: "empty fragment", raw: "https://github.com/a/b#", wantErr: "must not contain a fragment"},
		{name: "host not allowlisted", raw: "https://evil.example/a/b", wantErr: `clone host "evil.example" is not allowed`},
		{name: "allowlisted as suffix", raw: "https://github.com.evil.example/a/b", wantErr: "is not allowed"},
		{name: "allowlisted as prefix", raw: "https://evilgithub.com/a/b", wantErr: "is not allowed"},
		{name: "no path", raw: "https://github.com", wantErr: "must name a repository"},
		{name: "slash path", raw: "https://github.com/", wantErr: "must name a repository"},
		{name: "double slash path", raw: "https://github.com//", wantErr: "must name a repository"},
		{name: "dot dot path", raw: "https://github.com/a/..", wantErr: "must name a repository"},
		{name: "missing host", raw: "https:///a/b", wantErr: "must name a host"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, err := validateCloneURL(tc.raw, cloneTestHosts)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("validateCloneURL(%q) = %q, want error containing %q", tc.raw, u, tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("validateCloneURL(%q) error = %q, want it to contain %q", tc.raw, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateCloneURL(%q): %v", tc.raw, err)
			}
			if got := u.Hostname(); got != tc.wantHost {
				t.Errorf("hostname = %q, want %q", got, tc.wantHost)
			}
			if got := cloneNameFromURL(u); got != tc.wantName {
				t.Errorf("derived name = %q, want %q", got, tc.wantName)
			}
		})
	}
}

func TestRepoCloneURLValidationRejectsEverythingWithoutHosts(t *testing.T) {
	// A malformed ANVIL_CLONE_HOSTS can only narrow the allowlist.
	if _, err := validateCloneURL("https://github.com/a/b", nil); err == nil {
		t.Fatal("validateCloneURL accepted a URL with an empty host allowlist")
	}
}

func TestRepoCloneNameSanitize(t *testing.T) {
	long64 := strings.Repeat("a", 64)
	cases := []struct {
		name    string
		raw     string
		want    string
		wantErr string
	}{
		{name: "already clean", raw: "anvil", want: "anvil"},
		{name: "uppercase", raw: "AnVil", want: "anvil"},
		{name: "space padded", raw: "  Anvil  ", want: "anvil"},
		{name: "allowed punctuation", raw: "my.repo_1-x", want: "my.repo_1-x"},
		{name: "version like", raw: "v1.2.3", want: "v1.2.3"},
		{name: "64 characters", raw: long64, want: long64},

		{name: "empty", raw: "", wantErr: "does not name a repository"},
		{name: "blank", raw: "   ", wantErr: "does not name a repository"},
		{name: "leading dot", raw: ".hidden", wantErr: "must not start with"},
		{name: "leading dash", raw: "-dash", wantErr: "must not start with"},
		{name: "65 characters", raw: long64 + "a", wantErr: "at most 64"},
		{name: "space inside", raw: "repo name", wantErr: "may contain only"},
		{name: "slash", raw: "repo/name", wantErr: "may contain only"},
		{name: "backslash", raw: `repo\name`, wantErr: "may contain only"},
		{name: "colon", raw: "repo:name", wantErr: "may contain only"},
		{name: "at sign", raw: "repo@name", wantErr: "may contain only"},
		{name: "non ascii", raw: "Ünïcode", wantErr: "may contain only"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := sanitizeCloneName(tc.raw)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("sanitizeCloneName(%q) = %q, want error containing %q", tc.raw, got, tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("sanitizeCloneName(%q) error = %q, want it to contain %q", tc.raw, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("sanitizeCloneName(%q): %v", tc.raw, err)
			}
			if got != tc.want {
				t.Fatalf("sanitizeCloneName(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestRepoCloneNameDerivation(t *testing.T) {
	cases := []struct{ raw, want string }{
		{"https://github.com/arbaz-wft/anvil", "anvil"},
		{"https://github.com/arbaz-wft/anvil.git", "anvil"},
		{"https://github.com/arbaz-wft/anvil/", "anvil"},
		{"https://github.com/arbaz-wft/Anvil", "anvil"},
		{"https://gitlab.com/group/sub/proj.git", "proj"},
	}
	for _, tc := range cases {
		u, err := url.Parse(tc.raw)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", tc.raw, err)
		}
		// The sanitizer is what lowercases the derived name.
		got, err := sanitizeCloneName(cloneNameFromURL(u))
		if err != nil {
			t.Fatalf("derived name from %q: %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("derived name from %q = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestRepoCloneHostsFromEnv(t *testing.T) {
	cases := []struct {
		name string
		env  string
		want []string
	}{
		{name: "default", env: "", want: []string{"github.com", "gitlab.com", "bitbucket.org"}},
		{name: "custom", env: " example.com , gitlab.com ", want: []string{"example.com", "gitlab.com"}},
		{name: "one host", env: "gitlab.com", want: []string{"gitlab.com"}},
		{name: "blank list", env: ",", want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envCloneHosts, tc.env)
			got := cloneHostsFromEnv()
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("cloneHostsFromEnv() = %v, want %v", got, tc.want)
			}
		})
	}
	t.Run("custom list refuses the default hosts", func(t *testing.T) {
		t.Setenv(envCloneHosts, "example.com")
		if _, err := validateCloneURL("https://github.com/a/b", cloneHostsFromEnv()); err == nil {
			t.Fatal("github.com was accepted after ANVIL_CLONE_HOSTS replaced the defaults")
		}
	})
}

func TestRepoCloneTargetPath(t *testing.T) {
	root := filepath.Join(t.TempDir(), "repos")
	cases := []struct {
		name    string
		repo    string
		want    string
		wantErr bool
	}{
		{name: "simple", repo: "anvil", want: filepath.Join(root, "anvil")},
		{name: "allowed punctuation", repo: "my.repo_1-x", want: filepath.Join(root, "my.repo_1-x")},
		{name: "empty", repo: "", wantErr: true},
		{name: "dot", repo: ".", wantErr: true},
		{name: "dot dot", repo: "..", wantErr: true},
		{name: "parent escape", repo: "../escape", wantErr: true},
		{name: "nested", repo: "a/b", wantErr: true},
		{name: "absolute", repo: "/etc/passwd", wantErr: true},
		{name: "trailing slash", repo: "anvil/", wantErr: true},
		{name: "nul byte", repo: "anvil\x00", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := cloneTargetPath(root, tc.repo)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("cloneTargetPath(%q, %q) = %q, want an error", root, tc.repo, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("cloneTargetPath(%q, %q): %v", root, tc.repo, err)
			}
			if got != tc.want {
				t.Fatalf("cloneTargetPath(%q, %q) = %q, want %q", root, tc.repo, got, tc.want)
			}
			if !strings.HasPrefix(got, root+string(os.PathSeparator)) {
				t.Fatalf("cloneTargetPath(%q, %q) = %q is outside the root", root, tc.repo, got)
			}
		})
	}
}

func TestRepoCloneTargetTaken(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "dir")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		path string
		want bool
	}{
		{name: "absent", path: filepath.Join(base, "absent"), want: false},
		{name: "directory", path: dir, want: true},
		{name: "file", path: file, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := cloneTargetTaken(tc.path)
			if err != nil {
				t.Fatalf("cloneTargetTaken(%q): %v", tc.path, err)
			}
			if got != tc.want {
				t.Fatalf("cloneTargetTaken(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
	t.Run("dangling symlink", func(t *testing.T) {
		link := filepath.Join(base, "link")
		if err := os.Symlink(filepath.Join(base, "nowhere"), link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		got, err := cloneTargetTaken(link)
		if err != nil {
			t.Fatalf("cloneTargetTaken(%q): %v", link, err)
		}
		// Following it would put the clone outside the clone root.
		if !got {
			t.Fatalf("cloneTargetTaken(%q) = false, want true for a symlink", link)
		}
	})
}

func TestRepoCloneRoot(t *testing.T) {
	newServer := func(dir string) *Server { return &Server{m: &Manager{dir: dir}} }

	t.Run("default under data dir", func(t *testing.T) {
		t.Setenv(envCloneRoot, "")
		dataDir := t.TempDir()
		root, err := newServer(dataDir).repoCloneRoot()
		if err != nil {
			t.Fatalf("repoCloneRoot: %v", err)
		}
		if want := filepath.Join(dataDir, "repos"); root != want {
			t.Fatalf("repoCloneRoot = %q, want %q", root, want)
		}
		info, err := os.Stat(root)
		if err != nil || !info.IsDir() {
			t.Fatalf("clone root was not created: %v", err)
		}
		if perm := info.Mode().Perm(); perm&0o700 != 0o700 || perm&0o007 != 0 {
			t.Fatalf("clone root mode = %04o, want owner access only", perm)
		}
	})

	t.Run("env override", func(t *testing.T) {
		dataDir := t.TempDir()
		want := filepath.Join(t.TempDir(), "nested", "clones")
		t.Setenv(envCloneRoot, want)
		root, err := newServer(dataDir).repoCloneRoot()
		if err != nil {
			t.Fatalf("repoCloneRoot: %v", err)
		}
		if root != want {
			t.Fatalf("repoCloneRoot = %q, want %q", root, want)
		}
		if _, err := os.Stat(root); err != nil {
			t.Fatalf("env clone root was not created: %v", err)
		}
	})

	t.Run("relative env refused", func(t *testing.T) {
		t.Setenv(envCloneRoot, "repos")
		if root, err := newServer(t.TempDir()).repoCloneRoot(); err == nil {
			t.Fatalf("repoCloneRoot accepted a relative root %q", root)
		}
	})
}

func TestRepoCloneRegistry(t *testing.T) {
	reg := newRepoCloneRegistry()
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	reg.now = func() time.Time { return now }

	if _, ok := reg.get("missing"); ok {
		t.Fatal("get returned a job for an unknown id")
	}
	// Transitions on an unknown id must be no-ops, not panics.
	reg.setRunning("missing")
	reg.finish("missing", nil, "boom")

	first, err := reg.add("anvil")
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if len(first) != 32 {
		t.Fatalf("job id %q is %d characters, want 32 hex characters", first, len(first))
	}
	if strings.Trim(first, "0123456789abcdef") != "" {
		t.Fatalf("job id %q is not lowercase hex", first)
	}
	// One name, one clone: a second job for an unfinished name is refused so
	// two git processes never race for the same target directory.
	if _, err := reg.add("anvil"); !errors.Is(err, errCloneNameBusy) {
		t.Fatalf("add of a busy name = %v, want errCloneNameBusy", err)
	}
	view, ok := reg.get(first)
	if !ok || view.Status != cloneQueued {
		t.Fatalf("new job = %+v (found %v), want queued", view, ok)
	}
	if view.Repo != nil || view.Error != "" {
		t.Fatalf("queued job carries a result: %+v", view)
	}

	reg.setRunning(first)
	if view, _ = reg.get(first); view.Status != cloneRunning {
		t.Fatalf("status = %q, want running", view.Status)
	}

	repo := &db.Repo{ID: 7, Name: "anvil", HostPath: "/data/repos/anvil", DefaultBranch: "main"}
	reg.finish(first, repo, "")
	view, _ = reg.get(first)
	if view.Status != cloneDone || view.Repo == nil || view.Repo.ID != 7 {
		t.Fatalf("finished job = %+v, want done with the repo row", view)
	}
	if view.Error != "" {
		t.Fatalf("done job has an error: %q", view.Error)
	}
	// A finished job releases its name.
	reused, err := reg.add("anvil")
	if err != nil {
		t.Fatalf("add after a finished job: %v", err)
	}
	reg.finish(reused, nil, "released")
	// A late duplicate outcome must not overwrite the recorded success.
	reg.setRunning(first)
	reg.finish(first, nil, "late failure")
	if view, _ = reg.get(first); view.Status != cloneDone || view.Repo == nil || view.Error != "" {
		t.Fatalf("job after a duplicate finish = %+v, want the original success", view)
	}

	second, err := reg.add("other")
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if second == first {
		t.Fatal("two jobs share an id")
	}
	const stderr = "fatal: repository 'https://github.com/a/b/' not found"
	reg.setRunning(second)
	reg.finish(second, nil, stderr)
	view, _ = reg.get(second)
	if view.Status != cloneError {
		t.Fatalf("failed job status = %q, want error", view.Status)
	}
	if view.Error != stderr {
		t.Fatalf("failed job error = %q, want the exact git stderr %q", view.Error, stderr)
	}
	if view.Repo != nil {
		t.Fatalf("failed job carries a repo: %+v", view.Repo)
	}

	// An entry older than the TTL is pruned by the next write.
	now = now.Add(cloneJobTTL + time.Minute)
	third, err := reg.add("third")
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, ok := reg.get(first); ok {
		t.Fatal("expired job survived the prune")
	}
	if _, ok := reg.get(third); !ok {
		t.Fatal("the job that triggered the prune is missing")
	}

	// A job exactly at the TTL is still live.
	now = now.Add(cloneJobTTL)
	if _, ok := reg.get(third); !ok {
		t.Fatal("job at the TTL boundary was pruned")
	}
	now = now.Add(time.Second)
	fourth, err := reg.add("fourth")
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, ok := reg.get(third); ok {
		t.Fatal("job past the TTL was not pruned")
	}
	if _, ok := reg.get(fourth); !ok {
		t.Fatal("the newest job is missing")
	}
}

func TestRepoCloneJobFailureRemovesTarget(t *testing.T) {
	reg := newRepoCloneRegistry()
	id, err := reg.add("anvil")
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	target := filepath.Join(t.TempDir(), "anvil")
	const stderr = "fatal: could not read Username for 'https://github.com': terminal prompts disabled"
	var duringClone cloneStatus
	run := repoCloneRun{
		reg:    reg,
		id:     id,
		url:    "https://github.com/arbaz-wft/anvil",
		name:   "anvil",
		target: target,
		clone: func(_ context.Context, rawURL, got string) error {
			if rawURL != "https://github.com/arbaz-wft/anvil" {
				t.Errorf("clone URL = %q, want the validated URL", rawURL)
			}
			if got != target {
				t.Errorf("clone target = %q, want %q", got, target)
			}
			if err := os.MkdirAll(target, 0o750); err != nil {
				return err
			}
			view, ok := reg.get(id)
			if !ok {
				t.Error("job disappeared while running")
			} else {
				duringClone = view.Status
			}
			return errors.New(stderr)
		},
	}
	run.do(context.Background())
	if duringClone != cloneRunning {
		t.Fatalf("status during the clone = %q, want running", duringClone)
	}
	view, ok := reg.get(id)
	if !ok {
		t.Fatal("job disappeared after a failed clone")
	}
	if view.Status != cloneError {
		t.Fatalf("status = %q, want error", view.Status)
	}
	if view.Error != stderr {
		t.Fatalf("error = %q, want the exact git stderr %q", view.Error, stderr)
	}
	if view.Repo != nil {
		t.Fatalf("failed job carries a repo: %+v", view.Repo)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial clone survived the failure: %v", err)
	}
}
