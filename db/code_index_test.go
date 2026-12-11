package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestCodeIndexPathValidation(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{in: "main.go", want: "main.go"},
		{in: "./src/app.ts", want: "src/app.ts"},
		{in: `src\win.go`, want: "src/win.go"},
		{in: "src//deep//x.go", want: "src/deep/x.go"},
		{in: ".", want: "."},
		{in: "..", wantErr: true},
		{in: "../evil.go", wantErr: true},
		{in: "src/../../evil.go", wantErr: true},
		{in: "/etc/passwd", wantErr: true},
		{in: "", wantErr: true},
		{in: "   ", wantErr: true},
	}
	for _, tc := range cases {
		got, err := normalizeIndexPath(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("normalizeIndexPath(%q) = %q, want an error", tc.in, got)
			} else if !errors.Is(err, ErrCodeIndexInvalid) {
				t.Errorf("normalizeIndexPath(%q) error = %v, want ErrCodeIndexInvalid", tc.in, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("normalizeIndexPath(%q): %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("normalizeIndexPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestCodeIndexLikeEscaping(t *testing.T) {
	if got := escapeLike(`50%_off\x`); got != `50\%\_off\\x` {
		t.Fatalf("escapeLike = %q", got)
	}
}

func TestCodeIndexDBRoundTrip(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		SkipPGUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })
	ctx := context.Background()

	name := fmt.Sprintf("code-index-%d", time.Now().UnixNano())
	repo, err := d.CreateRepo(ctx, NewRepo{Name: name, HostPath: "/home/operator/code/" + name})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	t.Cleanup(func() {
		if _, err := d.DeleteRepo(context.Background(), repo.ID); err != nil {
			t.Errorf("cleanup DeleteRepo: %v", err)
		}
	})

	if missing, err := d.FileDigests(ctx, repo.ID); err != nil || len(missing) != 0 {
		t.Fatalf("FileDigests(empty) = %v, %v, want empty map", missing, err)
	}

	digest := strings.Repeat("a", 64)
	if err := d.ReplaceFileIndex(ctx, repo.ID, "main.go", digest, "go", []NewCodeEntity{
		{Kind: CodeEntitySymbol, Symbol: "Worker", Line: 10, Language: "go"},
		{Kind: CodeEntitySymbol, Symbol: "helper", Line: 20, Language: "go"},
		{Kind: CodeEntitySymbol, Symbol: "workerLoop", Line: 30, Language: "go"},
	}, []NewCodeEdge{
		{Kind: CodeEdgeImports, ToRef: "fmt", Line: 3},
	}); err != nil {
		t.Fatalf("ReplaceFileIndex: %v", err)
	}

	digests, err := d.FileDigests(ctx, repo.ID)
	if err != nil {
		t.Fatalf("FileDigests: %v", err)
	}
	if got := digests["main.go"]; got != digest {
		t.Fatalf("FileDigests[main.go] = %q, want %q", got, digest)
	}

	// A replace is a full replacement of that path, not a merge.
	if err := d.ReplaceFileIndex(ctx, repo.ID, "main.go", strings.Repeat("b", 64), "go", []NewCodeEntity{
		{Kind: CodeEntitySymbol, Symbol: "Worker", Line: 11, Language: "go"},
	}, []NewCodeEdge{
		{Kind: CodeEdgeImports, ToRef: "os", Line: 4},
	}); err != nil {
		t.Fatalf("ReplaceFileIndex(replace): %v", err)
	}

	symbols, err := d.RepoEntities(ctx, repo.ID, CodeEntitySymbol, 0)
	if err != nil {
		t.Fatalf("RepoEntities(symbol): %v", err)
	}
	if len(symbols) != 1 || symbols[0].Symbol != "Worker" || symbols[0].Line != 11 {
		t.Fatalf("symbols after replace = %+v, want only Worker at line 11", symbols)
	}
	if symbols[0].Digest != "" {
		t.Fatalf("symbol digest = %q, want empty", symbols[0].Digest)
	}
	if string(symbols[0].Props) != "{}" {
		t.Fatalf("symbol props = %s, want {}", symbols[0].Props)
	}

	files, err := d.RepoEntities(ctx, repo.ID, CodeEntityFile, 0)
	if err != nil {
		t.Fatalf("RepoEntities(file): %v", err)
	}
	if len(files) != 1 || files[0].Path != "main.go" || files[0].Digest != strings.Repeat("b", 64) {
		t.Fatalf("file entities = %+v, want main.go with the new digest", files)
	}

	counts, err := d.RepoEntityCounts(ctx, repo.ID)
	if err != nil {
		t.Fatalf("RepoEntityCounts: %v", err)
	}
	if counts[CodeEntityFile] != 1 || counts[CodeEntitySymbol] != 1 {
		t.Fatalf("counts = %v, want 1 file and 1 symbol", counts)
	}
	if n, err := d.RepoEdgeCount(ctx, repo.ID); err != nil || n != 1 {
		t.Fatalf("RepoEdgeCount = %d, %v, want 1", n, err)
	}

	// Search is case-insensitive over symbol and path, symbols first.
	hits, err := d.SearchCodeEntities(ctx, repo.ID, "WORKER", 10)
	if err != nil {
		t.Fatalf("SearchCodeEntities(WORKER): %v", err)
	}
	if len(hits) != 1 || hits[0].Symbol != "Worker" {
		t.Fatalf("search WORKER = %+v, want the Worker symbol", hits)
	}
	hits, err = d.SearchCodeEntities(ctx, repo.ID, "MAIN.GO", 10)
	if err != nil {
		t.Fatalf("SearchCodeEntities(MAIN.GO): %v", err)
	}
	// Both rows carry path main.go, so the file's symbol comes first.
	if len(hits) != 2 || hits[0].Kind != CodeEntitySymbol || hits[1].Kind != CodeEntityFile {
		t.Fatalf("search MAIN.GO = %+v, want symbol then file", hits)
	}
	// A literal % must not act as a wildcard.
	hits, err = d.SearchCodeEntities(ctx, repo.ID, "%", 10)
	if err != nil {
		t.Fatalf("SearchCodeEntities(%%): %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("search %% = %+v, want no wildcard matches", hits)
	}
	if hits, err := d.SearchCodeEntities(ctx, repo.ID, "worker", 1); err != nil || len(hits) != 1 {
		t.Fatalf("search limit = %+v, %v, want exactly 1", hits, err)
	}

	// A bad entity kind fails before anything is deleted.
	before := len(symbols)
	if err := d.ReplaceFileIndex(ctx, repo.ID, "main.go", "d", "", []NewCodeEntity{{Kind: "bogus"}}, nil); !errors.Is(err, ErrCodeIndexInvalid) {
		t.Fatalf("ReplaceFileIndex(bogus kind) error = %v, want ErrCodeIndexInvalid", err)
	}
	if after, err := d.RepoEntities(ctx, repo.ID, CodeEntitySymbol, 0); err != nil || len(after) != before {
		t.Fatalf("symbols after rejected replace = %d, %v, want %d", len(after), err, before)
	}

	// A package entity lives at a directory path and outlives pruning.
	if err := d.ReplaceFileIndex(ctx, repo.ID, "lib/util.go", strings.Repeat("c", 64), "go", []NewCodeEntity{
		{Kind: CodeEntityPackage, Path: "lib", Symbol: "example.test/lib"},
	}, []NewCodeEdge{
		{Kind: CodeEdgeImports, ToRef: "strings", Line: 3},
	}); err != nil {
		t.Fatalf("ReplaceFileIndex(package): %v", err)
	}
	// A stale package row is dropped when its package is no longer walked.
	if err := d.ReplaceFileIndex(ctx, repo.ID, "old/file.go", strings.Repeat("e", 64), "go", []NewCodeEntity{
		{Kind: CodeEntityPackage, Path: "old", Symbol: "old-pkg"},
	}, nil); err != nil {
		t.Fatalf("ReplaceFileIndex(stale package): %v", err)
	}
	deleted, err := d.PruneCodeIndex(ctx, repo.ID, []string{"lib/util.go"}, []CodePackage{{Path: "lib", Symbol: "example.test/lib"}})
	if err != nil {
		t.Fatalf("PruneCodeIndex: %v", err)
	}
	if deleted == 0 {
		t.Fatal("PruneCodeIndex deleted nothing, want main.go and its edge removed")
	}
	if files, err := d.RepoEntities(ctx, repo.ID, CodeEntityFile, 0); err != nil || len(files) != 1 || files[0].Path != "lib/util.go" {
		t.Fatalf("files after prune = %+v, %v, want only lib/util.go", files, err)
	}
	if n, err := d.RepoEdgeCount(ctx, repo.ID); err != nil || n != 1 {
		t.Fatalf("edges after prune = %d, %v, want only the util import", n, err)
	}
	if pkgs, err := d.RepoEntities(ctx, repo.ID, CodeEntityPackage, 0); err != nil || len(pkgs) != 1 || pkgs[0].Path != "lib" {
		t.Fatalf("packages after prune = %+v, %v, want only the walked package", pkgs, err)
	}

	// Index state round-trips and nil stats keep the previous counts.
	stats := json.RawMessage(`{"files":1,"symbols":0,"edges":1,"duration_ms":5}`)
	if err := d.SetRepoIndexState(ctx, repo.ID, IndexStatusDone, stats); err != nil {
		t.Fatalf("SetRepoIndexState: %v", err)
	}
	status, at, got, err := d.RepoIndexState(ctx, repo.ID)
	if err != nil {
		t.Fatalf("RepoIndexState: %v", err)
	}
	if status != IndexStatusDone || at == nil {
		t.Fatalf("RepoIndexState = %q, %v, want done with a time", status, at)
	}
	var stored RepoIndexStats
	if err := json.Unmarshal(got, &stored); err != nil || stored.Files != 1 || stored.Edges != 1 || stored.DurationMS != 5 {
		t.Fatalf("RepoIndexState stats = %s (%v), want the stored object", got, err)
	}
	if err := d.SetRepoIndexState(ctx, repo.ID, IndexStatusQueued, nil); err != nil {
		t.Fatalf("SetRepoIndexState(queued): %v", err)
	}
	status, _, got, err = d.RepoIndexState(ctx, repo.ID)
	if err != nil || status != IndexStatusQueued {
		t.Fatalf("state after queued = %q, %v, want queued", status, err)
	}
	if err := json.Unmarshal(got, &stored); err != nil || stored.Files != 1 {
		t.Fatalf("stats after queued = %s (%v), want them kept", got, err)
	}
	if err := d.SetRepoIndexState(ctx, repo.ID, "bogus", nil); !errors.Is(err, ErrCodeIndexStatus) {
		t.Fatalf("SetRepoIndexState(bogus) error = %v, want ErrCodeIndexStatus", err)
	}
	if err := d.SetRepoIndexState(ctx, 0, IndexStatusQueued, nil); !errors.Is(err, ErrRepoNotFound) {
		t.Fatalf("SetRepoIndexState(missing) error = %v, want ErrRepoNotFound", err)
	}
	if _, _, _, err := d.RepoIndexState(ctx, 0); !errors.Is(err, ErrRepoNotFound) {
		t.Fatalf("RepoIndexState(missing) error = %v, want ErrRepoNotFound", err)
	}
}
