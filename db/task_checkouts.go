package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// Per-task checkouts: one local clone per task (migration 0031_task_checkouts.sql).

var (
	ErrCheckoutExists   = errors.New("a checkout already exists for this task")
	ErrCheckoutNotFound = errors.New("task checkout not found")
)

// TaskCheckout is one row of task_checkouts. BaseSHA is the default-branch head
// the clone started from; HeadSHA is the task branch head (equal until the
// agent commits). Status is "active" or "abandoned".
type TaskCheckout struct {
	ID        int64     `json:"id"`
	RepoID    int64     `json:"repo_id"`
	TaskID    string    `json:"task_id"`
	Path      string    `json:"path"`
	Branch    string    `json:"branch"`
	BaseSHA   string    `json:"base_sha"`
	HeadSHA   string    `json:"head_sha"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

// NewCheckout holds the fields CreateCheckout writes. The caller has already
// cloned and validated the workspace; this only records it.
type NewCheckout struct {
	RepoID  int64
	TaskID  string
	Path    string
	Branch  string
	BaseSHA string
	HeadSHA string
}

const checkoutCols = `id, repo_id, task_id, path, branch, base_sha, head_sha, status, created_at`

func scanCheckout(sc interface{ Scan(...any) error }) (*TaskCheckout, error) {
	var c TaskCheckout
	if err := sc.Scan(&c.ID, &c.RepoID, &c.TaskID, &c.Path, &c.Branch, &c.BaseSHA, &c.HeadSHA, &c.Status, &c.CreatedAt); err != nil {
		return nil, err
	}
	return &c, nil
}

// checkoutConflict reports the unique violation CreateCheckout maps to
// ErrCheckoutExists. The constraint is named in the migration so the mapping
// cannot be broken by a differently spelled inline UNIQUE.
func checkoutConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "task_checkouts_task_id_key"
}

// CheckoutByTask returns the checkout recorded for taskID, or nil when there is
// none. An abandoned row is still returned so the history is visible.
func (d *DB) CheckoutByTask(ctx context.Context, taskID string) (*TaskCheckout, error) {
	c, err := scanCheckout(d.QueryRowContext(ctx,
		`SELECT `+checkoutCols+` FROM task_checkouts WHERE task_id=$1`, strings.TrimSpace(taskID)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("checkout by task: %w", err)
	}
	return c, nil
}

// CreateCheckout records a checkout. A duplicate task_id is ErrCheckoutExists.
func (d *DB) CreateCheckout(ctx context.Context, in NewCheckout) (*TaskCheckout, error) {
	taskID := strings.TrimSpace(in.TaskID)
	if taskID == "" {
		return nil, fmt.Errorf("create checkout: task id is required")
	}
	if strings.TrimSpace(in.Path) == "" || strings.TrimSpace(in.Branch) == "" {
		return nil, fmt.Errorf("create checkout: path and branch are required")
	}
	c, err := scanCheckout(d.QueryRowContext(ctx, `INSERT INTO task_checkouts (repo_id, task_id, path, branch, base_sha, head_sha)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING `+checkoutCols, in.RepoID, taskID, in.Path, in.Branch, in.BaseSHA, in.HeadSHA))
	if checkoutConflict(err) {
		return nil, ErrCheckoutExists
	}
	if err != nil {
		return nil, fmt.Errorf("create checkout: %w", err)
	}
	return c, nil
}

// SetCheckoutHead updates the recorded task branch head. ErrCheckoutNotFound
// means no checkout row exists for the task.
func (d *DB) SetCheckoutHead(ctx context.Context, taskID, sha string) error {
	res, err := d.ExecContext(ctx,
		`UPDATE task_checkouts SET head_sha=$2 WHERE task_id=$1`, strings.TrimSpace(taskID), strings.TrimSpace(sha))
	if err != nil {
		return fmt.Errorf("set checkout head: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set checkout head: %w", err)
	}
	if n == 0 {
		return ErrCheckoutNotFound
	}
	return nil
}

// AbandonCheckout marks the checkout abandoned, keeping the row for history.
// ErrCheckoutNotFound means no checkout row exists for the task.
func (d *DB) AbandonCheckout(ctx context.Context, taskID string) error {
	res, err := d.ExecContext(ctx,
		`UPDATE task_checkouts SET status='abandoned' WHERE task_id=$1`, strings.TrimSpace(taskID))
	if err != nil {
		return fmt.Errorf("abandon checkout: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("abandon checkout: %w", err)
	}
	if n == 0 {
		return ErrCheckoutNotFound
	}
	return nil
}
