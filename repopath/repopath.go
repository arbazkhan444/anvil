// Package repopath is the single validation rule for repository paths that the
// panel binds, clones and mounts into a sandbox. Both the panel and the runner
// import it, so the allowlist cannot drift between them.
package repopath

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
)

// EnvRepoRoots is the comma-separated allowlist of absolute directories that may
// contain repositories. Unset or empty refuses every path.
const EnvRepoRoots = "ANVIL_REPO_ROOTS"

// RootsFromEnv reads EnvRepoRoots. Entries that are blank or not absolute are
// dropped with a log line, so a typo can only narrow what is allowed.
func RootsFromEnv() []string {
	raw := strings.TrimSpace(os.Getenv(EnvRepoRoots))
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
			log.Printf("[repos] ignoring %s entry %q: not an absolute path", EnvRepoRoots, part)
			continue
		}
		roots = append(roots, filepath.Clean(part))
	}
	return roots
}

// Validate checks path against the allowlisted roots and returns its canonical
// form: cleaned, with every symlink resolved. It rejects a relative path, any
// path with a ".." element, a path outside every root (including one that
// reaches outside through a symlink), a path that is not a directory, and a
// directory without a .git entry. A root that cannot be resolved is ignored, so
// an unreadable root never widens the allowlist.
//
// A path that contains a colon, newline or other control character is refused:
// the canonical form is used in Docker bind specs, where those characters would
// change the mount.
func Validate(roots []string, path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New("repo path is required")
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("repo path %q must be an absolute path", path)
	}
	if strings.ContainsAny(path, ":\n\r\x00") {
		return "", fmt.Errorf("repo path %q must not contain ':' or control characters", path)
	}
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if part == ".." {
			return "", fmt.Errorf("repo path %q must not contain '..'", path)
		}
	}

	usable := make([]string, 0, len(roots))
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" || !filepath.IsAbs(root) {
			continue
		}
		resolved, err := filepath.EvalSymlinks(filepath.Clean(root))
		if err != nil {
			log.Printf("[repos] ignoring %s entry %q: %v", EnvRepoRoots, root, err)
			continue
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.IsDir() {
			continue
		}
		usable = append(usable, resolved)
	}
	if len(usable) == 0 {
		return "", fmt.Errorf("no usable repository roots are configured; set %s to an absolute directory", EnvRepoRoots)
	}

	resolved, err := filepath.EvalSymlinks(filepath.Clean(path))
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
