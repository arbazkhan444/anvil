package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestReposCRUD(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		SkipPGUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })
	ctx := context.Background()

	name := fmt.Sprintf("repo-%d", time.Now().UnixNano())
	hostPath := "/home/operator/code/" + name
	checkCmds := json.RawMessage(`{"build":"go build ./...","test":"go test ./..."}`)
	repo, err := d.CreateRepo(ctx, NewRepo{
		Name:          "  " + name + "  ",
		HostPath:      hostPath,
		DefaultBranch: "",
		Language:      "go",
		SetupCmd:      "go mod download",
		CheckCmds:     checkCmds,
	})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	if repo.ID <= 0 || repo.Name != name || repo.HostPath != hostPath {
		t.Fatalf("created repo = %+v, want name %q path %q", repo, name, hostPath)
	}
	if repo.DefaultBranch != "main" {
		t.Fatalf("default branch = %q, want main", repo.DefaultBranch)
	}
	if repo.Language != "go" || repo.SetupCmd != "go mod download" {
		t.Fatalf("language/setup = %q/%q", repo.Language, repo.SetupCmd)
	}
	var cmds map[string]string
	if err := json.Unmarshal(repo.CheckCmds, &cmds); err != nil || cmds["build"] != "go build ./..." || cmds["test"] != "go test ./..." {
		t.Fatalf("check_cmds = %s (err %v), want the submitted commands", repo.CheckCmds, err)
	}

	if _, err := d.CreateRepo(ctx, NewRepo{Name: name, HostPath: hostPath}); !errors.Is(err, ErrRepoNameConflict) {
		t.Fatalf("duplicate CreateRepo error = %v, want %v", err, ErrRepoNameConflict)
	}
	if _, err := d.CreateRepo(ctx, NewRepo{Name: "  ", HostPath: hostPath}); !errors.Is(err, ErrRepoInvalid) {
		t.Fatalf("blank name CreateRepo error = %v, want %v", err, ErrRepoInvalid)
	}

	byName, err := d.RepoByName(ctx, name)
	if err != nil || byName == nil || byName.ID != repo.ID {
		t.Fatalf("RepoByName = %+v, %v", byName, err)
	}
	byID, err := d.RepoByID(ctx, repo.ID)
	if err != nil || byID == nil || byID.Name != name {
		t.Fatalf("RepoByID = %+v, %v", byID, err)
	}
	if missing, err := d.RepoByName(ctx, name+"-missing"); err != nil || missing != nil {
		t.Fatalf("RepoByName(missing) = %+v, %v, want nil, nil", missing, err)
	}
	if missing, err := d.RepoByID(ctx, repo.ID+1_000_000); err != nil || missing != nil {
		t.Fatalf("RepoByID(missing) = %+v, %v, want nil, nil", missing, err)
	}

	repos, err := d.ListRepos(ctx)
	if err != nil {
		t.Fatalf("ListRepos: %v", err)
	}
	found := false
	for _, r := range repos {
		if r.ID == repo.ID {
			found = true
			if r.Name != name || r.HostPath != hostPath {
				t.Fatalf("listed repo = %+v", r)
			}
		}
	}
	if !found {
		t.Fatalf("ListRepos did not include repo %d", repo.ID)
	}

	// A second repo with no check commands stores an empty object.
	name2 := name + "-empty"
	repo2, err := d.CreateRepo(ctx, NewRepo{Name: name2, HostPath: hostPath + "-2"})
	if err != nil {
		t.Fatalf("CreateRepo(defaults): %v", err)
	}
	if string(repo2.CheckCmds) != "{}" {
		t.Fatalf("default check_cmds = %s, want {}", repo2.CheckCmds)
	}
	if deleted, err := d.DeleteRepoByName(ctx, name2); err != nil || !deleted {
		t.Fatalf("DeleteRepoByName = %v, %v, want true, nil", deleted, err)
	}
	if deleted, err := d.DeleteRepoByName(ctx, name2); err != nil || deleted {
		t.Fatalf("DeleteRepoByName(again) = %v, %v, want false, nil", deleted, err)
	}

	if deleted, err := d.DeleteRepo(ctx, repo.ID); err != nil || !deleted {
		t.Fatalf("DeleteRepo = %v, %v, want true, nil", deleted, err)
	}
	if deleted, err := d.DeleteRepo(ctx, repo.ID); err != nil || deleted {
		t.Fatalf("DeleteRepo(again) = %v, %v, want false, nil", deleted, err)
	}
}
