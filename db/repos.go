package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// Repos bound from an allowlisted host path (migration 0030_repos.sql).

var (
	ErrRepoNotFound     = errors.New("repo not found")
	ErrRepoNameConflict = errors.New("a repo with this name already exists")
	ErrRepoInvalid      = errors.New("invalid repo")
)

// Repo is one row of repos. HostPath is the canonical path the API validated
// against ANVIL_REPO_ROOTS; empty optional columns come back as "".
type Repo struct {
	ID            int64           `json:"id"`
	Name          string          `json:"name"`
	HostPath      string          `json:"host_path"`
	DefaultBranch string          `json:"default_branch"`
	Language      string          `json:"language,omitempty"`
	SetupCmd      string          `json:"setup_cmd,omitempty"`
	CheckCmds     json.RawMessage `json:"check_cmds"`
	CreatedAt     time.Time       `json:"created_at"`
}

// NewRepo holds the fields CreateRepo writes. Empty Language and SetupCmd are
// stored as NULL; an empty DefaultBranch means "main"; nil CheckCmds means {}.
type NewRepo struct {
	Name          string
	HostPath      string
	DefaultBranch string
	Language      string
	SetupCmd      string
	CheckCmds     json.RawMessage
}

const repoCols = `id, name, host_path, default_branch, COALESCE(language, ''), COALESCE(setup_cmd, ''), check_cmds, created_at`

func scanRepo(sc interface{ Scan(...any) error }) (*Repo, error) {
	var r Repo
	var checkCmds []byte
	if err := sc.Scan(&r.ID, &r.Name, &r.HostPath, &r.DefaultBranch, &r.Language, &r.SetupCmd, &checkCmds, &r.CreatedAt); err != nil {
		return nil, err
	}
	if len(checkCmds) == 0 {
		checkCmds = []byte(`{}`)
	}
	r.CheckCmds = json.RawMessage(checkCmds)
	return &r, nil
}

func repoNameConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "repos_name_key"
}

// ListRepos returns every repo ordered by name.
func (d *DB) ListRepos(ctx context.Context) ([]Repo, error) {
	rows, err := d.QueryContext(ctx, `SELECT `+repoCols+` FROM repos ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list repos: %w", err)
	}
	defer rows.Close()
	out := []Repo{}
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, fmt.Errorf("list repos: %w", err)
		}
		out = append(out, *r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list repos: %w", err)
	}
	return out, nil
}

// RepoByName returns the repo with exactly this name, or nil when there is none.
func (d *DB) RepoByName(ctx context.Context, name string) (*Repo, error) {
	r, err := scanRepo(d.QueryRowContext(ctx, `SELECT `+repoCols+` FROM repos WHERE name=$1`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("repo by name: %w", err)
	}
	return r, nil
}

// RepoByID returns the repo, or nil when there is none.
func (d *DB) RepoByID(ctx context.Context, id int64) (*Repo, error) {
	r, err := scanRepo(d.QueryRowContext(ctx, `SELECT `+repoCols+` FROM repos WHERE id=$1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("repo by id: %w", err)
	}
	return r, nil
}

// CreateRepo inserts a repo. The name is trimmed and must not be empty; the
// host path is stored as given — the caller validates it against the roots.
func (d *DB) CreateRepo(ctx context.Context, n NewRepo) (*Repo, error) {
	name := strings.TrimSpace(n.Name)
	hostPath := strings.TrimSpace(n.HostPath)
	if name == "" {
		return nil, fmt.Errorf("%w: name is required", ErrRepoInvalid)
	}
	if hostPath == "" {
		return nil, fmt.Errorf("%w: host_path is required", ErrRepoInvalid)
	}
	defaultBranch := strings.TrimSpace(n.DefaultBranch)
	if defaultBranch == "" {
		defaultBranch = "main"
	}
	checkCmds := n.CheckCmds
	if len(checkCmds) == 0 {
		checkCmds = json.RawMessage(`{}`)
	}
	r, err := scanRepo(d.QueryRowContext(ctx, `INSERT INTO repos (name, host_path, default_branch, language, setup_cmd, check_cmds)
VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''), $6::jsonb)
RETURNING `+repoCols, name, hostPath, defaultBranch, strings.TrimSpace(n.Language), strings.TrimSpace(n.SetupCmd), string(checkCmds)))
	if repoNameConflict(err) {
		return nil, ErrRepoNameConflict
	}
	if err != nil {
		return nil, fmt.Errorf("create repo: %w", err)
	}
	return r, nil
}

// DeleteRepo removes a repo by id and reports whether a row was deleted.
func (d *DB) DeleteRepo(ctx context.Context, id int64) (bool, error) {
	res, err := d.ExecContext(ctx, `DELETE FROM repos WHERE id=$1`, id)
	if err != nil {
		return false, fmt.Errorf("delete repo: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("delete repo: %w", err)
	}
	return n > 0, nil
}

// DeleteRepoByName removes a repo by name and reports whether a row was deleted.
func (d *DB) DeleteRepoByName(ctx context.Context, name string) (bool, error) {
	res, err := d.ExecContext(ctx, `DELETE FROM repos WHERE name=$1`, strings.TrimSpace(name))
	if err != nil {
		return false, fmt.Errorf("delete repo: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("delete repo: %w", err)
	}
	return n > 0, nil
}
