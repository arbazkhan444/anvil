package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arbaz-wft/anvil/repopath"
)

// resolve returns the canonical path test expectations compare against.
func resolve(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", path, err)
	}
	return resolved
}

func mkdir(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", path, err)
	}
	return path
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", path, err)
	}
}

func TestValidateRepoPath(t *testing.T) {
	base := t.TempDir()
	root := mkdir(t, filepath.Join(base, "root"))
	repo := mkdir(t, filepath.Join(root, "repo"))
	mkdir(t, filepath.Join(repo, ".git"))
	worktree := mkdir(t, filepath.Join(root, "worktree"))
	writeFile(t, filepath.Join(worktree, ".git"), "gitdir: /somewhere\n")
	plain := mkdir(t, filepath.Join(root, "plain"))
	outside := mkdir(t, filepath.Join(base, "outside"))
	mkdir(t, filepath.Join(outside, ".git"))

	link := filepath.Join(root, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	regularFile := filepath.Join(root, "file.txt")
	writeFile(t, regularFile, "not a directory\n")

	cases := []struct {
		name    string
		roots   []string
		path    string
		want    string
		wantErr string
	}{
		{"valid path", []string{root}, repo, resolve(t, repo), ""},
		{"valid worktree with .git file", []string{root}, worktree, resolve(t, worktree), ""},
		{"outside root", []string{root}, outside, "", "outside the allowed repository roots"},
		{"dotdot escape", []string{root}, root + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "outside", "", "must not contain '..'"},
		{"symlink escape", []string{root}, link, "", "outside the allowed repository roots"},
		{"non-git directory", []string{root}, plain, "", "not a git repository"},
		{"empty roots", nil, repo, "", "ANVIL_REPO_ROOTS"},
		{"empty root entry", []string{""}, repo, "", "ANVIL_REPO_ROOTS"},
		{"relative path", []string{root}, "root/repo", "", "must be an absolute path"},
		{"regular file", []string{root}, regularFile, "", "is not a directory"},
		{"missing path", []string{root}, filepath.Join(root, "missing"), "", "does not exist"},
		{"root itself is not inside itself", []string{root}, root, "", "outside the allowed repository roots"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := ValidateRepoPath(c.roots, c.path)
			if c.wantErr != "" {
				if err == nil {
					t.Fatalf("ValidateRepoPath(%q) = %q, want an error containing %q", c.path, got, c.wantErr)
				}
				if !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("ValidateRepoPath(%q) error = %q, want it to contain %q", c.path, err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateRepoPath(%q) failed: %v", c.path, err)
			}
			if got != c.want {
				t.Fatalf("ValidateRepoPath(%q) = %q, want %q", c.path, got, c.want)
			}
		})
	}
}

// A root reached through a symlink is accepted once resolved: validation
// compares canonical paths, so /tmp -> /private/tmp does not split the allowlist.
func TestValidateRepoPathSymlinkedRoot(t *testing.T) {
	base := t.TempDir()
	root := mkdir(t, filepath.Join(base, "root"))
	repo := mkdir(t, filepath.Join(root, "repo"))
	mkdir(t, filepath.Join(repo, ".git"))
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	got, err := ValidateRepoPath([]string{alias}, filepath.Join(alias, "repo"))
	if err != nil {
		t.Fatalf("ValidateRepoPath through a symlinked root failed: %v", err)
	}
	if want := resolve(t, repo); got != want {
		t.Fatalf("ValidateRepoPath returned %q, want %q", got, want)
	}
}

func TestRepoRootsFromEnv(t *testing.T) {
	rootA := t.TempDir()
	rootB := t.TempDir()

	t.Setenv(repopath.EnvRepoRoots, "")
	if got := RepoRootsFromEnv(); got != nil {
		t.Fatalf("unset %s = %v, want nil", repopath.EnvRepoRoots, got)
	}

	t.Setenv(repopath.EnvRepoRoots, "  "+rootA+" , "+rootB+" ,,")
	got := RepoRootsFromEnv()
	if len(got) != 2 || got[0] != rootA || got[1] != rootB {
		t.Fatalf("%s = %v, want [%s %s]", repopath.EnvRepoRoots, got, rootA, rootB)
	}

	t.Setenv(repopath.EnvRepoRoots, rootA+",relative/path")
	got = RepoRootsFromEnv()
	if len(got) != 1 || got[0] != rootA {
		t.Fatalf("%s with a relative entry = %v, want only %s", repopath.EnvRepoRoots, got, rootA)
	}
}
