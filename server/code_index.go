package server

// Repo code index (ANV-060).
//
// POST /api/repos/{id}/index walks the repo's host path in the background and
// records files, symbols, import edges and packages in code_entities /
// code_edges. GET /api/repos/{id}/index reports the stored state plus the live
// job, so a caller can poll the same URL that started it. Jobs are in memory
// like clone jobs: they do not survive a restart, but the repo row does.
//
// A file is re-parsed only when its SHA-256 differs from the digest stored on
// its file entity; everything else is left alone. Files that disappeared are
// pruned after a complete walk.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	pathpkg "path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/arbaz-wft/anvil/db"
	"github.com/arbaz-wft/anvil/repopath"
)

const (
	// repoIndexJobTTL is how long a finished index job stays visible to GET.
	repoIndexJobTTL = time.Hour
	// repoIndexTimeout bounds one walk. It is detached from the request that
	// started it, so a slow repository cannot be killed by a client timeout.
	repoIndexTimeout = 10 * time.Minute
	// repoMemoryIngestTimeout bounds the follow-up memory extraction. Its
	// failure never fails the index, but it must not run forever either.
	repoMemoryIngestTimeout = 5 * time.Minute
	// maxIndexFiles caps one walk. A monorepo above this is truncated and
	// nothing is pruned, so a cap never deletes entries it did not re-walk.
	maxIndexFiles = 50_000
	// maxIndexFileBytes caps what is read and parsed. A larger file is skipped
	// entirely: it gets no file entity, and pruning drops any old rows.
	maxIndexFileBytes = 1 << 20
)

// repoIndexStatus follows the same forward-only lifecycle as a clone job:
// queued -> running -> done|error.
type repoIndexStatus string

const (
	indexQueued  repoIndexStatus = "queued"
	indexRunning repoIndexStatus = "running"
	indexDone    repoIndexStatus = "done"
	indexError   repoIndexStatus = "error"
)

// errIndexRepoBusy refuses a second walk of the same repo while the first is
// still queued or running: two walkers would race each other's prune.
var errIndexRepoBusy = errors.New("an index for this repository is already running")

// repoIndexJob is one background walk. Its fields are read and written only
// while the owning registry holds its mutex.
type repoIndexJob struct {
	repoID  int64
	created time.Time
	status  repoIndexStatus
	stats   *db.RepoIndexStats
	errMsg  string
}

// repoIndexJobView is the live half of GET /api/repos/{id}/index.
type repoIndexJobView struct {
	ID     string             `json:"job_id"`
	Status repoIndexStatus    `json:"status"`
	Stats  *db.RepoIndexStats `json:"stats,omitempty"`
	Error  string             `json:"error,omitempty"`
}

// repoIndexRegistry holds every live index job in memory. Finished jobs are
// pruned on write once older than repoIndexJobTTL. busy reserves a repo while
// its walk is unfinished.
type repoIndexRegistry struct {
	mu   sync.Mutex
	now  func() time.Time
	jobs map[string]*repoIndexJob
	busy map[int64]string
}

func newRepoIndexRegistry() *repoIndexRegistry {
	return &repoIndexRegistry{
		now:  time.Now,
		jobs: map[string]*repoIndexJob{},
		busy: map[int64]string{},
	}
}

// repoIndexJobs is the process-wide registry the handlers use.
var repoIndexJobs = newRepoIndexRegistry()

// pruneLocked drops jobs older than the TTL with their repo reservations.
func (r *repoIndexRegistry) pruneLocked(now time.Time) {
	for id, job := range r.jobs {
		if now.Sub(job.created) > repoIndexJobTTL {
			delete(r.jobs, id)
			if r.busy[job.repoID] == id {
				delete(r.busy, job.repoID)
			}
		}
	}
}

// add reserves repoID and registers a queued job, returning its random hex id.
func (r *repoIndexRegistry) add(repoID int64) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	r.pruneLocked(now)
	if _, busy := r.busy[repoID]; busy {
		return "", errIndexRepoBusy
	}
	var id string
	for {
		var err error
		// Same id rule as a clone job: 16 random bytes as hex.
		id, err = newCloneJobID()
		if err != nil {
			return "", err
		}
		if _, taken := r.jobs[id]; !taken {
			break
		}
	}
	r.jobs[id] = &repoIndexJob{repoID: repoID, created: now, status: indexQueued}
	r.busy[repoID] = id
	return id, nil
}

// setRunning marks a queued job as running. An unknown or finished job is left
// alone.
func (r *repoIndexRegistry) setRunning(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if job, ok := r.jobs[id]; ok && job.status == indexQueued {
		job.status = indexRunning
	}
}

// finish records the outcome. Only the first outcome counts. A stats value
// means success; nil means failure with errMsg. A terminal job releases its
// repo reservation.
func (r *repoIndexRegistry) finish(id string, stats *db.RepoIndexStats, errMsg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	job, ok := r.jobs[id]
	if !ok || job.status == indexDone || job.status == indexError {
		return
	}
	if r.busy[job.repoID] == id {
		delete(r.busy, job.repoID)
	}
	if stats != nil {
		job.status = indexDone
		job.stats = stats
		job.errMsg = ""
		return
	}
	job.status = indexError
	job.stats = nil
	job.errMsg = errMsg
}

// latest returns the newest job for repoID, so GET shows a just-started run.
func (r *repoIndexRegistry) latest(repoID int64) (repoIndexJobView, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var bestID string
	var best *repoIndexJob
	for id, job := range r.jobs {
		if job.repoID != repoID {
			continue
		}
		if best == nil || job.created.After(best.created) {
			best = job
			bestID = id
		}
	}
	if best == nil {
		return repoIndexJobView{}, false
	}
	return repoIndexJobView{ID: bestID, Status: best.status, Stats: best.stats, Error: best.errMsg}, true
}

// repoIndexStateView is the body GET /api/repos/{id}/index returns: the repo
// row's stored state, overlaid with the live job when one exists.
type repoIndexStateView struct {
	RepoID    int64           `json:"repo_id"`
	Status    string          `json:"status"`
	JobID     string          `json:"job_id,omitempty"`
	Stats     json.RawMessage `json:"stats"`
	IndexedAt *time.Time      `json:"indexed_at,omitempty"`
	Error     string          `json:"error,omitempty"`
}

// POST /api/repos/{id}/index
func (s *Server) startRepoIndex(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	ref, ok := repoRef(r)
	if !ok {
		writeErr(w, http.StatusNotFound, "repo not found")
		return
	}
	repo, err := s.repoByRef(r.Context(), pg, ref)
	if err != nil {
		writeRepoError(w, err)
		return
	}
	if repo == nil {
		writeErr(w, http.StatusNotFound, "repo not found")
		return
	}
	id, err := repoIndexJobs.add(repo.ID)
	if errors.Is(err, errIndexRepoBusy) {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "start index job: "+err.Error())
		return
	}
	if err := pg.SetRepoIndexState(r.Context(), repo.ID, db.IndexStatusQueued, nil); err != nil {
		repoIndexJobs.finish(id, nil, err.Error())
		writeRepoError(w, err)
		return
	}
	run := repoIndexRun{
		s:        s,
		pg:       pg,
		reg:      repoIndexJobs,
		id:       id,
		repoID:   repo.ID,
		hostPath: repo.HostPath,
	}
	go run.do(s.ctx)
	writeJSON(w, http.StatusAccepted, map[string]any{"job_id": id})
}

// GET /api/repos/{id}/index
func (s *Server) getRepoIndex(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	ref, ok := repoRef(r)
	if !ok {
		writeErr(w, http.StatusNotFound, "repo not found")
		return
	}
	repo, err := s.repoByRef(r.Context(), pg, ref)
	if err != nil {
		writeRepoError(w, err)
		return
	}
	if repo == nil {
		writeErr(w, http.StatusNotFound, "repo not found")
		return
	}
	status, indexedAt, stats, err := pg.RepoIndexState(r.Context(), repo.ID)
	if err != nil {
		writeRepoError(w, err)
		return
	}
	view := repoIndexStateView{RepoID: repo.ID, Status: status, Stats: stats, IndexedAt: indexedAt}
	if job, ok := repoIndexJobs.latest(repo.ID); ok {
		view.JobID = job.ID
		view.Status = string(job.Status)
		view.Error = job.Error
		if job.Stats != nil {
			if raw, err := json.Marshal(job.Stats); err == nil {
				view.Stats = raw
			}
		}
	}
	if len(view.Stats) == 0 {
		view.Stats = json.RawMessage(`{}`)
	}
	writeJSON(w, http.StatusOK, view)
}

// repoIndexRun is one queued walk's work.
type repoIndexRun struct {
	s        *Server
	pg       *db.DB
	reg      *repoIndexRegistry
	id       string
	repoID   int64
	hostPath string
}

// do walks the repo, stores the outcome on the repo row, and only then feeds
// project memory. The walk is rooted at the server context, not r.Context().
func (run repoIndexRun) do(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, repoIndexTimeout)
	defer cancel()
	run.reg.setRunning(run.id)
	started := time.Now()
	stats, err := indexRepo(ctx, run.pg, run.repoID, run.hostPath)
	stats.DurationMS = time.Since(started).Milliseconds()
	if err != nil {
		slog.Error("[repos] index failed", "repo", run.repoID, "err", err)
		// The walk may have used its whole budget; recording the failure must
		// still happen.
		stateCtx, stateCancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		if serr := run.pg.SetRepoIndexState(stateCtx, run.repoID, db.IndexStatusError, nil); serr != nil {
			slog.Error("[repos] record index failure", "repo", run.repoID, "err", serr)
		}
		stateCancel()
		run.reg.finish(run.id, nil, err.Error())
		return
	}
	raw, merr := json.Marshal(stats)
	if merr != nil {
		slog.Error("[repos] encode index stats", "repo", run.repoID, "err", merr)
		raw = json.RawMessage(`{}`)
	}
	if err := run.pg.SetRepoIndexState(ctx, run.repoID, db.IndexStatusDone, raw); err != nil {
		slog.Error("[repos] record index result", "repo", run.repoID, "err", err)
		run.reg.finish(run.id, nil, err.Error())
		return
	}
	run.reg.finish(run.id, &stats, "")
	slog.Info("[repos] indexed", "repo", run.repoID, "files", stats.Files, "symbols", stats.Symbols, "edges", stats.Edges)
	run.ingestMemory(ctx)
}

// ingestMemory runs the project-memory extractor over the repo's Markdown. Its
// failure is logged only: the code index is already stored and useful.
func (run repoIndexRun) ingestMemory(ctx context.Context) {
	ingestCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), repoMemoryIngestTimeout)
	defer cancel()
	if err := run.s.ingestRepoMemory(ingestCtx, run.repoID); err != nil {
		slog.Warn("[repos] index memory ingest failed", "repo", run.repoID, "err", err)
	}
}

// indexRoot canonicalizes the host path the walk starts at. A path under
// ANVIL_REPO_ROOTS is re-validated with repopath, so a hand-edited row cannot
// walk outside the allowlist. A cloned repo lives under ANVIL_CLONE_ROOT,
// which is not an allowlist root, so Validate cannot succeed for it; its
// stored path is panel-owned and stands.
func indexRoot(hostPath string) (string, error) {
	p := strings.TrimSpace(hostPath)
	if p == "" {
		return "", errors.New("repo host path is empty")
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("repo host path %q must be absolute", p)
	}
	if roots := RepoRootsFromEnv(); len(roots) > 0 {
		if canonical, err := repopath.Validate(roots, p); err == nil {
			return canonical, nil
		}
	}
	canonical, err := filepath.EvalSymlinks(filepath.Clean(p))
	if err != nil {
		return "", fmt.Errorf("repo host path %q: %w", p, err)
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return "", fmt.Errorf("repo host path %q: %w", canonical, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("repo host path %q is not a directory", canonical)
	}
	base := filepath.Base(canonical)
	if base == string(filepath.Separator) || base == "." {
		return "", fmt.Errorf("repo host path %q must name a repository directory", canonical)
	}
	return canonical, nil
}

// indexSkipDirs are never descended into. Hidden directories are skipped too,
// so .git and .next are covered even if the list drifts.
var indexSkipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
	"dist":         true,
	"build":        true,
	".next":        true,
	"target":       true,
	"coverage":     true,
}

// indexFile is one walked regular file. rel is repo-relative with forward
// slashes, exactly the form code_entities stores.
type indexFile struct {
	rel string
	abs string
}

// repoScan is a complete walk: the files to inspect and the package names
// discovered from go.mod / package.json markers.
type repoScan struct {
	files     []indexFile
	packages  map[string]string // repo-relative directory -> package name
	truncated bool              // maxIndexFiles cut the walk short
	walkErrs  int               // entries that could not be inspected
}

// scanRepoFiles walks root without following symlinks. Its read errors are
// counted rather than fatal so one unreadable subtree cannot lose the index of
// everything else; a counted error also suppresses pruning.
func scanRepoFiles(root string) (*repoScan, error) {
	scan := &repoScan{packages: map[string]string{}}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == root {
				return err
			}
			scan.walkErrs++
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			scan.walkErrs++
			return nil
		}
		if rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			name := d.Name()
			if indexSkipDirs[name] || strings.HasPrefix(name, ".") {
				return fs.SkipDir
			}
			return nil
		}
		// WalkDir does not follow a symlinked directory, and a symlinked file
		// is not regular: neither can pull content in from outside the repo.
		if !d.Type().IsRegular() {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			scan.walkErrs++
			return nil
		}
		if info.Size() > maxIndexFileBytes {
			return nil
		}
		if name := d.Name(); name == "go.mod" || name == "package.json" {
			if pkg := markerPackageName(p, name); pkg != "" {
				scan.packages[pathpkg.Dir(rel)] = pkg
			}
		}
		if len(scan.files) >= maxIndexFiles {
			scan.truncated = true
			return fs.SkipAll
		}
		scan.files = append(scan.files, indexFile{rel: rel, abs: p})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return scan, nil
}

// markerPackageName reads the package name a marker file declares: the module
// path from go.mod or the name from package.json. "" means the fallback (the
// directory path) applies.
func markerPackageName(file, name string) string {
	f, err := os.Open(file)
	if err != nil {
		return ""
	}
	defer f.Close()
	src, err := io.ReadAll(io.LimitReader(f, 256<<10))
	if err != nil {
		return ""
	}
	switch name {
	case "go.mod":
		for _, line := range strings.Split(string(src), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[0] == "module" {
				return strings.Trim(fields[1], `"`)
			}
		}
	case "package.json":
		var pkg struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(src, &pkg); err == nil {
			return strings.TrimSpace(pkg.Name)
		}
	}
	return ""
}

// packageFor returns the nearest package directory and name for a file's
// directory, falling back to the directory path itself (the repo's base name
// at the root). The returned directory is repo-relative, "." for the root.
func (scan *repoScan) packageFor(relDir, rootBase string) (string, string) {
	for dir := relDir; ; {
		if name, ok := scan.packages[dir]; ok {
			return dir, name
		}
		if dir == "." || dir == "" {
			break
		}
		parent := pathpkg.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	if relDir == "." || relDir == "" {
		return ".", rootBase
	}
	return relDir, relDir
}

// readIndexFile reads, hashes and binary-checks one file. An empty digest with
// no error means the file is not indexable (too large or binary).
func readIndexFile(name string) (string, []byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxIndexFileBytes {
		return "", nil, nil
	}
	src, err := io.ReadAll(io.LimitReader(f, maxIndexFileBytes+1))
	if err != nil {
		return "", nil, err
	}
	if len(src) > maxIndexFileBytes {
		return "", nil, nil
	}
	if bytes.IndexByte(src, 0) >= 0 {
		return "", nil, nil
	}
	sum := sha256.Sum256(src)
	return hex.EncodeToString(sum[:]), src, nil
}

// indexRepo brings the stored index up to date with root. Only files whose
// digest changed are parsed; a complete walk prunes entries for files that are
// gone.
func indexRepo(ctx context.Context, pg *db.DB, repoID int64, hostPath string) (db.RepoIndexStats, error) {
	var stats db.RepoIndexStats
	root, err := indexRoot(hostPath)
	if err != nil {
		return stats, err
	}
	scan, err := scanRepoFiles(root)
	if err != nil {
		return stats, fmt.Errorf("walk repo: %w", err)
	}
	known, err := pg.FileDigests(ctx, repoID)
	if err != nil {
		return stats, err
	}
	seen := make([]string, 0, len(scan.files))
	// Every file's package is collected, not only a changed file's: the prune
	// keeps exactly this set, so an unchanged tree cannot lose its packages.
	packages := make([]db.CodePackage, 0, len(scan.files))
	seenPackages := map[db.CodePackage]bool{}
	rootBase := filepath.Base(root)
	for _, f := range scan.files {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		pkgDir, pkgName := scan.packageFor(pathpkg.Dir(f.rel), rootBase)
		pkg := db.CodePackage{Path: pkgDir, Symbol: pkgName}
		if !seenPackages[pkg] {
			seenPackages[pkg] = true
			packages = append(packages, pkg)
		}
		digest, src, err := readIndexFile(f.abs)
		if err != nil {
			// Keep whatever the last good run recorded for an unreadable path:
			// a transient error must not drop a real file's symbols.
			seen = append(seen, f.rel)
			if !errors.Is(err, fs.ErrNotExist) {
				slog.Warn("[repos] index read failed", "repo", repoID, "path", f.rel, "err", err)
			}
			continue
		}
		if digest == "" {
			// Binary: it is not indexed, and any rows from when it was text are
			// pruned because the path is not kept.
			continue
		}
		seen = append(seen, f.rel)
		if known[f.rel] == digest {
			continue
		}
		language := languageForPath(f.rel)
		entities, edges := parseIndexFile(f.rel, language, src)
		entities = append(entities, db.NewCodeEntity{Kind: db.CodeEntityPackage, Path: pkg.Path, Symbol: pkg.Symbol})
		if err := pg.ReplaceFileIndex(ctx, repoID, f.rel, digest, language, entities, edges); err != nil {
			return stats, fmt.Errorf("index %s: %w", f.rel, err)
		}
	}
	if !scan.truncated && scan.walkErrs == 0 {
		if _, err := pg.PruneCodeIndex(ctx, repoID, seen, packages); err != nil {
			return stats, err
		}
	} else {
		slog.Warn("[repos] index walk incomplete; skipping prune", "repo", repoID,
			"truncated", scan.truncated, "walk_errors", scan.walkErrs)
	}
	counts, err := pg.RepoEntityCounts(ctx, repoID)
	if err != nil {
		return stats, err
	}
	edges, err := pg.RepoEdgeCount(ctx, repoID)
	if err != nil {
		return stats, err
	}
	stats.Files = counts[db.CodeEntityFile]
	stats.Symbols = counts[db.CodeEntitySymbol]
	stats.Edges = edges
	return stats, nil
}

// languageForPath maps an extension to the indexer's language. Only languages
// with a parser are named; everything else is a file entity with no language.
func languageForPath(p string) string {
	switch strings.ToLower(pathpkg.Ext(p)) {
	case ".go":
		return "go"
	case ".ts", ".tsx", ".mts", ".cts":
		return "typescript"
	case ".js", ".jsx", ".mjs", ".cjs":
		return "javascript"
	case ".py":
		return "python"
	}
	return ""
}

// parseIndexFile dispatches to the parser for language. An unsupported
// language yields no entities and no edges; the file entity is still written
// by ReplaceFileIndex.
func parseIndexFile(relPath, language string, src []byte) ([]db.NewCodeEntity, []db.NewCodeEdge) {
	switch language {
	case "go":
		return parseGoIndex(relPath, src)
	case "typescript", "javascript":
		return parseTSIndex(relPath, language, src)
	case "python":
		return parsePythonIndex(relPath, src)
	}
	return nil, nil
}

func symbolEntity(language, relPath, name string, line int) db.NewCodeEntity {
	return db.NewCodeEntity{
		Kind:     db.CodeEntitySymbol,
		Path:     relPath,
		Symbol:   name,
		Language: language,
		Line:     line,
	}
}

// parseGoIndex records funcs (methods as Receiver.Name), types, consts and
// vars, plus every import. A syntax error still yields whatever the parser
// recovered; a file that does not parse at all yields nothing.
func parseGoIndex(relPath string, src []byte) ([]db.NewCodeEntity, []db.NewCodeEdge) {
	fset := token.NewFileSet()
	file, _ := parser.ParseFile(fset, relPath, src, parser.SkipObjectResolution)
	if file == nil {
		return nil, nil
	}
	var entities []db.NewCodeEntity
	var edges []db.NewCodeEdge
	for _, imp := range file.Imports {
		ref, err := strconv.Unquote(imp.Path.Value)
		if err != nil || ref == "" {
			continue
		}
		edges = append(edges, db.NewCodeEdge{
			FromPath: relPath,
			Kind:     db.CodeEdgeImports,
			ToRef:    ref,
			Line:     fset.Position(imp.Path.Pos()).Line,
		})
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncDecl:
			if x.Name == nil {
				return true
			}
			name := x.Name.Name
			if x.Recv != nil && len(x.Recv.List) > 0 {
				if recv := goReceiverName(x.Recv.List[0].Type); recv != "" {
					name = recv + "." + name
				}
			}
			entities = append(entities, symbolEntity("go", relPath, name, fset.Position(x.Pos()).Line))
		case *ast.TypeSpec:
			if x.Name != nil && x.Name.Name != "_" {
				entities = append(entities, symbolEntity("go", relPath, x.Name.Name, fset.Position(x.Pos()).Line))
			}
		case *ast.ValueSpec:
			line := fset.Position(x.Pos()).Line
			for _, id := range x.Names {
				if id.Name == "" || id.Name == "_" {
					continue
				}
				entities = append(entities, symbolEntity("go", relPath, id.Name, line))
			}
		case *ast.CallExpr:
			// Call edges let find_references answer "who calls this symbol".
			if name := goCallName(x.Fun); name != "" {
				edges = append(edges, db.NewCodeEdge{
					FromPath: relPath, Kind: db.CodeEdgeCalls, ToRef: name,
					Line: fset.Position(x.Pos()).Line,
				})
			}
		}
		return true
	})
	return entities, edges
}

// goCallName returns the symbol a call expression names: Foo() -> Foo,
// recv.Foo() -> Foo, generic instantiation G[T]() -> G. A function literal or a
// complex expression returns "".
func goCallName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		if e.Sel != nil {
			return e.Sel.Name
		}
	case *ast.IndexExpr:
		return goCallName(e.X)
	case *ast.IndexListExpr:
		return goCallName(e.X)
	}
	return ""
}

// goReceiverName renders a method receiver's base type: *T, T[P] and (T) all
// become T.
func goReceiverName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return goReceiverName(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr:
		return goReceiverName(t.X)
	case *ast.IndexListExpr:
		return goReceiverName(t.X)
	case *ast.ParenExpr:
		return goReceiverName(t.X)
	}
	return ""
}

var (
	tsFuncRE       = regexp.MustCompile(`(?m)^[ \t]*(?:export[ \t]+)?(?:default[ \t]+)?(?:async[ \t]+)?function[ \t]+([A-Za-z_$][\w$]*)`)
	tsClassRE      = regexp.MustCompile(`(?m)^[ \t]*(?:export[ \t]+)?(?:default[ \t]+)?(?:abstract[ \t]+)?class[ \t]+([A-Za-z_$][\w$]*)`)
	tsInterfaceRE  = regexp.MustCompile(`(?m)^[ \t]*(?:export[ \t]+)?(?:default[ \t]+)?interface[ \t]+([A-Za-z_$][\w$]*)`)
	tsTypeRE       = regexp.MustCompile(`(?m)^[ \t]*(?:export[ \t]+)?type[ \t]+([A-Za-z_$][\w$]*)[ \t]*=`)
	tsFromRE       = regexp.MustCompile(`\bfrom[ \t]*['"]([^'"]+)['"]`)
	tsBareImportRE = regexp.MustCompile(`^[ \t]*import[ \t]*['"]([^'"]+)['"]`)
)

// parseTSIndex records exported and local declarations plus import sources.
// The scans are line-oriented: one import statement may wrap across lines, so
// its lines are joined up to the first quote (or 30 lines) before matching.
func parseTSIndex(relPath, language string, src []byte) ([]db.NewCodeEntity, []db.NewCodeEdge) {
	text := string(src)
	var entities []db.NewCodeEntity
	for _, re := range []*regexp.Regexp{tsFuncRE, tsClassRE, tsInterfaceRE, tsTypeRE} {
		for _, loc := range re.FindAllStringSubmatchIndex(text, -1) {
			if loc[2] < 0 || loc[3] < 0 {
				continue
			}
			line := 1 + strings.Count(text[:loc[0]], "\n")
			entities = append(entities, symbolEntity(language, relPath, text[loc[2]:loc[3]], line))
		}
	}
	var edges []db.NewCodeEdge
	lines := strings.Split(text, "\n")
	for i := 0; i < len(lines); {
		trimmed := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(trimmed, "import") {
			i++
			continue
		}
		if len(trimmed) > len("import") {
			switch trimmed[len("import")] {
			case ' ', '\t', '{', '\'', '"', '(':
			default:
				i++ // "important", "import.meta", ...
				continue
			}
		}
		stmt := trimmed
		end := i
		for j := i + 1; j < len(lines) && j <= i+30 &&
			!strings.Contains(stmt, "'") && !strings.Contains(stmt, `"`); j++ {
			stmt += " " + strings.TrimSpace(lines[j])
			end = j
		}
		if m := tsFromRE.FindStringSubmatch(stmt); m != nil {
			edges = append(edges, db.NewCodeEdge{FromPath: relPath, Kind: db.CodeEdgeImports, ToRef: m[1], Line: i + 1})
		} else if m := tsBareImportRE.FindStringSubmatch(stmt); m != nil {
			edges = append(edges, db.NewCodeEdge{FromPath: relPath, Kind: db.CodeEdgeImports, ToRef: m[1], Line: i + 1})
		}
		i = end + 1
	}
	return entities, edges
}

var (
	pyDefRE    = regexp.MustCompile(`(?m)^[ \t]*(?:async[ \t]+)?def[ \t]+([A-Za-z_]\w*)`)
	pyClassRE  = regexp.MustCompile(`(?m)^[ \t]*class[ \t]+([A-Za-z_]\w*)`)
	pyImportRE = regexp.MustCompile(`(?m)^[ \t]*import[ \t]+([^\n#]+)`)
	pyFromRE   = regexp.MustCompile(`(?m)^[ \t]*from[ \t]+([.\w]+)[ \t]+import\b`)
)

// parsePythonIndex records defs, classes and module imports. A multi-module
// "import a, b as c" contributes one edge per module.
func parsePythonIndex(relPath string, src []byte) ([]db.NewCodeEntity, []db.NewCodeEdge) {
	text := string(src)
	var entities []db.NewCodeEntity
	for _, re := range []*regexp.Regexp{pyDefRE, pyClassRE} {
		for _, loc := range re.FindAllStringSubmatchIndex(text, -1) {
			line := 1 + strings.Count(text[:loc[0]], "\n")
			entities = append(entities, symbolEntity("python", relPath, text[loc[2]:loc[3]], line))
		}
	}
	var edges []db.NewCodeEdge
	for _, loc := range pyImportRE.FindAllStringSubmatchIndex(text, -1) {
		line := 1 + strings.Count(text[:loc[0]], "\n")
		for _, part := range strings.Split(text[loc[2]:loc[3]], ",") {
			fields := strings.Fields(part)
			if len(fields) == 0 || fields[0] == "" {
				continue
			}
			edges = append(edges, db.NewCodeEdge{FromPath: relPath, Kind: db.CodeEdgeImports, ToRef: fields[0], Line: line})
		}
	}
	for _, loc := range pyFromRE.FindAllStringSubmatchIndex(text, -1) {
		line := 1 + strings.Count(text[:loc[0]], "\n")
		edges = append(edges, db.NewCodeEdge{FromPath: relPath, Kind: db.CodeEdgeImports, ToRef: text[loc[2]:loc[3]], Line: line})
	}
	return entities, edges
}
