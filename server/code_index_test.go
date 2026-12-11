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
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/arbaz-wft/anvil/db"
)

// codeIndexSymbolNames returns the symbol entities' names, sorted.
func codeIndexSymbolNames(ents []db.NewCodeEntity) []string {
	var names []string
	for _, e := range ents {
		if e.Kind == db.CodeEntitySymbol {
			names = append(names, e.Symbol)
		}
	}
	sort.Strings(names)
	return names
}

// codeIndexEdgeRefs returns the edges' to_ref values, sorted.
func codeIndexEdgeRefs(edges []db.NewCodeEdge) []string {
	var refs []string
	for _, e := range edges {
		refs = append(refs, e.ToRef)
	}
	sort.Strings(refs)
	return refs
}

func TestCodeIndexGoParser(t *testing.T) {
	src := `package demo

import (
	"fmt"
	"example.test/demo/sub"
)

type Widget struct{ Name string }

type widgetList[T any] struct{}

const DefaultName = "x"

var counter int

func NewWidget() *Widget { return &Widget{} }

func (w *Widget) Render() string { return fmt.Sprint(w.Name) }

func (w Widget) Value() int { return 0 }

func (ws *widgetList[T]) Add(v T) {}
`
	ents, edges := parseIndexFile("demo/widget.go", "go", []byte(src))
	want := []string{
		"DefaultName", "NewWidget", "Widget", "Widget.Render", "Widget.Value",
		"counter", "widgetList", "widgetList.Add",
	}
	if got := codeIndexSymbolNames(ents); !slices.Equal(got, want) {
		t.Fatalf("go symbols = %v, want %v", got, want)
	}
	for _, e := range ents {
		if e.Language != "go" || e.Line <= 0 || e.Path != "demo/widget.go" {
			t.Fatalf("go entity = %+v, want language go, line and path set", e)
		}
	}
	var imports, calls []db.NewCodeEdge
	for _, e := range edges {
		if e.FromPath != "demo/widget.go" {
			t.Fatalf("go edge = %+v, want the file as source", e)
		}
		switch e.Kind {
		case db.CodeEdgeImports:
			imports = append(imports, e)
		case db.CodeEdgeCalls:
			calls = append(calls, e)
		}
	}
	if got, want := codeIndexEdgeRefs(imports), []string{"example.test/demo/sub", "fmt"}; !slices.Equal(got, want) {
		t.Fatalf("go import edges = %v, want %v", got, want)
	}
	var lines []int
	for _, e := range imports {
		lines = append(lines, e.Line)
	}
	sort.Ints(lines)
	if !slices.Equal(lines, []int{4, 5}) {
		t.Fatalf("go import lines = %v, want 4 and 5", lines)
	}
	// fmt.Sprint(w.Name) records a call edge; composite literals do not.
	if got, want := codeIndexEdgeRefs(calls), []string{"Sprint"}; !slices.Equal(got, want) {
		t.Fatalf("go call edges = %v, want %v", got, want)
	}
}

func TestCodeIndexTSParser(t *testing.T) {
	src := `import React from 'react';
import {
  useState,
} from "react";
import './styles.css';

export interface Props {
  x: number;
}

export type Level = 'a' | 'b';

export class Store {
}

export function makeStore(): Store {
  return new Store();
}

function helper() {}
class Local {}
`
	ents, edges := parseIndexFile("web/app.ts", "typescript", []byte(src))
	want := []string{"Level", "Local", "Props", "Store", "helper", "makeStore"}
	if got := codeIndexSymbolNames(ents); !slices.Equal(got, want) {
		t.Fatalf("ts symbols = %v, want %v", got, want)
	}
	for _, e := range ents {
		if e.Language != "typescript" || e.Line <= 0 {
			t.Fatalf("ts entity = %+v, want language and line set", e)
		}
	}
	if got, want := codeIndexEdgeRefs(edges), []string{"./styles.css", "react", "react"}; !slices.Equal(got, want) {
		t.Fatalf("ts import edges = %v, want %v", got, want)
	}
	var lines []int
	for _, e := range edges {
		lines = append(lines, e.Line)
	}
	sort.Ints(lines)
	// A multi-line import reports the line it starts on.
	if !slices.Equal(lines, []int{1, 2, 5}) {
		t.Fatalf("ts import lines = %v, want 1, 2 and 5", lines)
	}

	// "important" and dynamic import.meta are not imports.
	ents, edges = parseIndexFile("web/odd.ts", "typescript", []byte("const important = 1\nimport.meta.url\n"))
	if len(ents) != 0 || len(edges) != 0 {
		t.Fatalf("non-import text produced %+v %+v", ents, edges)
	}
}

func TestCodeIndexPythonParser(t *testing.T) {
	src := `import os
import sys, json as j
from pathlib import Path
from . import sibling

class Engine:
    def start(self):
        pass

async def run_all():
    pass

def helper():
    pass
`
	ents, edges := parseIndexFile("svc/engine.py", "python", []byte(src))
	want := []string{"Engine", "helper", "run_all", "start"}
	if got := codeIndexSymbolNames(ents); !slices.Equal(got, want) {
		t.Fatalf("python symbols = %v, want %v", got, want)
	}
	for _, e := range ents {
		if e.Language != "python" || e.Line <= 0 {
			t.Fatalf("python entity = %+v, want language and line set", e)
		}
	}
	if got, want := codeIndexEdgeRefs(edges), []string{".", "json", "os", "pathlib", "sys"}; !slices.Equal(got, want) {
		t.Fatalf("python import edges = %v, want %v", got, want)
	}
}

func TestCodeIndexWalkSkips(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "demo")
	mkdirAll := func(rel string) string {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", rel, err)
		}
		return p
	}
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", rel, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("WriteFile(%s): %v", rel, err)
		}
	}

	mkdirAll(".")
	write("go.mod", "module example.test/demo\n\ngo 1.26\n")
	write("main.go", "package main\n\nfunc main() {}\n")
	write("README.md", "# demo\n")
	write("pkg/package.json", `{"name":"demo-pkg"}`)
	write("pkg/deep/use.ts", "export function use() {}\n")
	write("bin.dat", "text\x00binary")
	write("big.txt", strings.Repeat("a", maxIndexFileBytes+1))
	write("node_modules/dep/index.js", "function dep() {}\n")
	write(".git/config", "[core]\n")
	write(".hidden/secret.go", "package hidden\n")
	write("dist/out.js", "function out() {}\n")
	write("build/out.js", "function out() {}\n")
	write(".next/out.js", "function out() {}\n")
	write("target/out.rs", "fn out() {}\n")
	write("coverage/out.js", "function out() {}\n")
	write("vendor/lib.go", "package lib\n")

	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "escape.go")
	if err := os.WriteFile(outsideFile, []byte("package escape\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(root, "link.go")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "linked_dir")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	scan, err := scanRepoFiles(root)
	if err != nil {
		t.Fatalf("scanRepoFiles: %v", err)
	}
	var got []string
	for _, f := range scan.files {
		got = append(got, f.rel)
	}
	sort.Strings(got)
	want := []string{"README.md", "bin.dat", "go.mod", "main.go", "pkg/deep/use.ts", "pkg/package.json"}
	if !slices.Equal(got, want) {
		t.Fatalf("walked files = %v, want %v", got, want)
	}
	if scan.truncated || scan.walkErrs != 0 {
		t.Fatalf("scan state = truncated %v, errors %d", scan.truncated, scan.walkErrs)
	}
	if pkg := scan.packages["."]; pkg != "example.test/demo" {
		t.Fatalf("root package = %q, want the go.mod module", pkg)
	}
	if pkg := scan.packages["pkg"]; pkg != "demo-pkg" {
		t.Fatalf("pkg package = %q, want the package.json name", pkg)
	}
	if dir, name := scan.packageFor("pkg/deep", "demo"); dir != "pkg" || name != "demo-pkg" {
		t.Fatalf("packageFor(pkg/deep) = %q, %q, want the nearest marker", dir, name)
	}
	// Without a marker anywhere, the directory path is the package name.
	empty := &repoScan{packages: map[string]string{}}
	if dir, name := empty.packageFor("other/dir", "demo"); dir != "other/dir" || name != "other/dir" {
		t.Fatalf("packageFor(fallback) = %q, %q, want the directory path", dir, name)
	}
	if dir, name := empty.packageFor(".", "demo"); dir != "." || name != "demo" {
		t.Fatalf("packageFor(root fallback) = %q, %q, want the repo name", dir, name)
	}
	if dir, name := scan.packageFor(".", "demo"); dir != "." || name != "example.test/demo" {
		t.Fatalf("packageFor(root) = %q, %q, want the root marker", dir, name)
	}

	// The binary file is walked but yields no digest; a text file hashes.
	if digest, _, err := readIndexFile(filepath.Join(root, "bin.dat")); err != nil || digest != "" {
		t.Fatalf("readIndexFile(binary) = %q, %v, want a skip", digest, err)
	}
	if digest, src, err := readIndexFile(filepath.Join(root, "main.go")); err != nil || len(digest) != 64 || !strings.Contains(string(src), "package main") {
		t.Fatalf("readIndexFile(main.go) = %q, %d bytes, %v", digest, len(src), err)
	}
}

func TestCodeIndexRegistry(t *testing.T) {
	reg := newRepoIndexRegistry()
	now := time.Unix(1000, 0)
	reg.now = func() time.Time { return now }

	id, err := reg.add(7)
	if err != nil || id == "" {
		t.Fatalf("add = %q, %v", id, err)
	}
	if _, err := reg.add(7); !errors.Is(err, errIndexRepoBusy) {
		t.Fatalf("second add error = %v, want the busy error", err)
	}
	reg.setRunning(id)
	if view, ok := reg.latest(7); !ok || view.ID != id || view.Status != indexRunning {
		t.Fatalf("latest running = %+v, %v", view, ok)
	}
	stats := &db.RepoIndexStats{Files: 2, Symbols: 3, Edges: 4, DurationMS: 5}
	reg.finish(id, stats, "")
	view, ok := reg.latest(7)
	if !ok || view.Status != indexDone || view.Stats == nil || view.Stats.Files != 2 {
		t.Fatalf("latest done = %+v, %v", view, ok)
	}
	// A late failure must not flip a finished job.
	reg.finish(id, nil, "late")
	if view, _ := reg.latest(7); view.Status != indexDone {
		t.Fatalf("finished job flipped to %q", view.Status)
	}

	// A finished job releases the repo for the next run.
	id2, err := reg.add(7)
	if err != nil || id2 == "" || id2 == id {
		t.Fatalf("add after finish = %q, %v", id2, err)
	}
	// The next add prunes the stale job.
	now = now.Add(2 * repoIndexJobTTL)
	if _, err := reg.add(8); err != nil {
		t.Fatalf("add(8): %v", err)
	}
	if _, ok := reg.latest(7); ok {
		t.Fatal("stale job survived pruning")
	}
	if _, ok := reg.latest(8); !ok {
		t.Fatal("fresh job was pruned")
	}
}

// codeIndexFixture writes a small multi-language repo and returns its root.
func codeIndexFixture(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "demo")
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", rel, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("WriteFile(%s): %v", rel, err)
		}
	}
	write("go.mod", "module example.test/demo\n")
	write("main.go", `package main

import "fmt"

func main() { fmt.Println(hello()) }

func hello() string { return "hi" }
`)
	write("lib/util.go", "package lib\n\nfunc Add(a, b int) int { return a + b }\n")
	write("web/app.ts", "import './style.css'\nimport { x } from './x'\n\nexport function boot() {}\n")
	write("README.md", "# demo\n")
	write("node_modules/dep/index.js", "function dep() {}\n")
	write(".git/config", "[core]\n")
	return root
}

func TestCodeIndexRepoRun(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		db.SkipPGUnavailable(t, err)
	}
	defer m.Close()
	ctx := context.Background()

	name := fmt.Sprintf("code-index-server-%d", time.Now().UnixNano())
	root := codeIndexFixture(t)
	repo, err := m.pg.CreateRepo(ctx, db.NewRepo{Name: name, HostPath: root})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	t.Cleanup(func() { _, _ = m.pg.DeleteRepo(context.Background(), repo.ID) })

	stats, err := indexRepo(ctx, m.pg, repo.ID, root)
	if err != nil {
		t.Fatalf("indexRepo: %v", err)
	}
	// 3 import edges (fmt + two TS imports) plus 2 Go call edges in main.go
	// (fmt.Println, hello).
	if stats.Files != 5 || stats.Symbols != 4 || stats.Edges != 5 {
		t.Fatalf("stats = %+v, want 5 files, 4 symbols, 5 edges", stats)
	}

	counts, err := m.pg.RepoEntityCounts(ctx, repo.ID)
	if err != nil {
		t.Fatalf("RepoEntityCounts: %v", err)
	}
	// Every file inherits the nearest marker, and the root go.mod covers the
	// whole repo, so there is exactly one package.
	if counts[db.CodeEntityPackage] != 1 {
		t.Fatalf("package count = %d, want 1 (the root module)", counts[db.CodeEntityPackage])
	}

	hits, err := m.pg.SearchCodeEntities(ctx, repo.ID, "ELLO", 10)
	if err != nil || len(hits) != 1 || hits[0].Symbol != "hello" {
		t.Fatalf("search ELLO = %+v, %v, want the hello symbol", hits, err)
	}
	// A path match returns the file's symbol before the file row itself.
	hits, err = m.pg.SearchCodeEntities(ctx, repo.ID, "util.go", 10)
	if err != nil || len(hits) != 2 || hits[0].Symbol != "Add" || hits[1].Kind != db.CodeEntityFile {
		t.Fatalf("search util.go = %+v, %v, want Add then the file", hits, err)
	}
	// Skipped directories left nothing behind.
	if hits, err := m.pg.SearchCodeEntities(ctx, repo.ID, "dep", 10); err != nil || len(hits) != 0 {
		t.Fatalf("search dep = %+v, %v, want node_modules skipped", hits, err)
	}

	// An unchanged tree is not re-parsed: the digest is the same and stats hold.
	digests, err := m.pg.FileDigests(ctx, repo.ID)
	if err != nil {
		t.Fatalf("FileDigests: %v", err)
	}
	before := digests["main.go"]
	if stats, err := indexRepo(ctx, m.pg, repo.ID, root); err != nil || stats.Symbols != 4 {
		t.Fatalf("second indexRepo = %+v, %v, want the same totals", stats, err)
	}
	digests, err = m.pg.FileDigests(ctx, repo.ID)
	if err != nil || digests["main.go"] != before {
		t.Fatalf("main.go digest changed on an unchanged tree: %q -> %q (%v)", before, digests["main.go"], err)
	}

	// A changed file is re-parsed and keeps its old symbols.
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte(`package main

import "fmt"

func main() { fmt.Println(hello()) }

func hello() string { return "hi" }

func extra() {}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	stats, err = indexRepo(ctx, m.pg, repo.ID, root)
	if err != nil || stats.Symbols != 5 {
		t.Fatalf("third indexRepo = %+v, %v, want 5 symbols", stats, err)
	}
	if hits, err := m.pg.SearchCodeEntities(ctx, repo.ID, "extra", 10); err != nil || len(hits) != 1 {
		t.Fatalf("search extra = %+v, %v, want the new symbol", hits, err)
	}

	// A deleted file is pruned with its symbols and edges.
	if err := os.Remove(filepath.Join(root, "web/app.ts")); err != nil {
		t.Fatal(err)
	}
	stats, err = indexRepo(ctx, m.pg, repo.ID, root)
	// Deleting web/app.ts drops its two imports; main.go keeps its import and
	// its two call edges.
	if err != nil || stats.Files != 4 || stats.Edges != 3 {
		t.Fatalf("fourth indexRepo = %+v, %v, want 4 files and 3 edges", stats, err)
	}
	if hits, err := m.pg.SearchCodeEntities(ctx, repo.ID, "boot", 10); err != nil || len(hits) != 0 {
		t.Fatalf("search boot after delete = %+v, %v, want nothing", hits, err)
	}
}

func TestCodeIndexHandlers(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		db.SkipPGUnavailable(t, err)
	}
	defer m.Close()

	name := fmt.Sprintf("code-index-handler-%d", time.Now().UnixNano())
	root := codeIndexFixture(t)
	repo, err := m.pg.CreateRepo(context.Background(), db.NewRepo{Name: name, HostPath: root})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	t.Cleanup(func() { _, _ = m.pg.DeleteRepo(context.Background(), repo.ID) })
	s := &Server{m: m, ctx: t.Context()}

	post := func(id string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/repos/"+id+"/index", nil)
		req.SetPathValue("id", id)
		rec := httptest.NewRecorder()
		s.startRepoIndex(rec, req)
		return rec
	}
	get := func(id string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/repos/"+id+"/index", nil)
		req.SetPathValue("id", id)
		rec := httptest.NewRecorder()
		s.getRepoIndex(rec, req)
		return rec
	}

	if rec := post("999999999"); rec.Code != http.StatusNotFound {
		t.Fatalf("POST missing repo = %d %s, want 404", rec.Code, rec.Body)
	}
	if rec := get("999999999"); rec.Code != http.StatusNotFound {
		t.Fatalf("GET missing repo = %d %s, want 404", rec.Code, rec.Body)
	}

	rec := post(fmt.Sprint(repo.ID))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST index = %d %s, want 202", rec.Code, rec.Body)
	}
	var started struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil || started.JobID == "" {
		t.Fatalf("POST body = %s (%v), want a job_id", rec.Body, err)
	}

	deadline := time.Now().Add(30 * time.Second)
	for {
		view, ok := repoIndexJobs.latest(repo.ID)
		if ok && view.Status == indexError {
			if view.Error != "" {
				t.Fatalf("index job failed: %s", view.Error)
			}
			t.Fatal("index job failed")
		}
		if ok && view.Status == indexDone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("index job did not finish, latest = %+v", view)
		}
		time.Sleep(10 * time.Millisecond)
	}

	rec = get(fmt.Sprint(repo.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET index = %d %s, want 200", rec.Code, rec.Body)
	}
	var state repoIndexStateView
	if err := json.Unmarshal(rec.Body.Bytes(), &state); err != nil {
		t.Fatalf("GET body = %s (%v)", rec.Body, err)
	}
	if state.RepoID != repo.ID || state.Status != string(indexDone) || state.JobID == "" {
		t.Fatalf("GET state = %+v, want done with the job id", state)
	}
	if state.IndexedAt == nil {
		t.Fatal("GET state has no indexed_at")
	}
	var stats db.RepoIndexStats
	if err := json.Unmarshal(state.Stats, &stats); err != nil || stats.Files != 5 || stats.Symbols != 4 {
		t.Fatalf("GET stats = %s (%v), want the indexed totals", state.Stats, err)
	}
	status, _, _, err := m.pg.RepoIndexState(context.Background(), repo.ID)
	if err != nil || status != db.IndexStatusDone {
		t.Fatalf("stored index status = %q, %v, want done", status, err)
	}
}
