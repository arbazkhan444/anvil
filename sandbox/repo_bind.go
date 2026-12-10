package sandbox

import "github.com/arbaz-wft/anvil/repopath"

// ValidateRepoForBind applies the shared repository-path rule to a requested
// read-only reference mount. The runner calls it before creating a worker so a
// panel request can never widen ANVIL_REPO_ROOTS.
func ValidateRepoForBind(roots []string, path string) (string, error) {
	return repopath.Validate(roots, path)
}
