package db

import (
	"context"
	"fmt"
)

// CodeStats is the code-mode dashboard summary: live code tasks, their specs,
// the checks run against them, and the repo index. Counts never include
// soft-deleted tasks or tasks in the pentest domain; a run on a finished code
// task still counts because the task itself is live.
type CodeStats struct {
	OpenTasks     int64 `json:"open_tasks"`
	SpecsDraft    int64 `json:"specs_draft"`
	SpecsApproved int64 `json:"specs_approved"`
	ChecksTotal   int64 `json:"checks_total"`
	ChecksPass    int64 `json:"checks_pass"`
	ChecksFail    int64 `json:"checks_fail"`
	ReposTotal    int64 `json:"repos_total"`
	ReposIndexed  int64 `json:"repos_indexed"`
}

// CodeStats returns the code-mode dashboard counts in one round trip.
func (d *DB) CodeStats(ctx context.Context) (*CodeStats, error) {
	var s CodeStats
	err := d.QueryRowContext(ctx, `
SELECT
  (SELECT count(*) FROM tasks
    WHERE domain='code' AND deleted_at IS NULL AND status IN ('created','running','paused')),
  (SELECT count(*) FROM specs s JOIN tasks t ON t.id=s.task_id
    WHERE s.status='draft' AND t.domain='code' AND t.deleted_at IS NULL),
  (SELECT count(*) FROM specs s JOIN tasks t ON t.id=s.task_id
    WHERE s.status='approved' AND t.domain='code' AND t.deleted_at IS NULL),
  (SELECT count(*) FROM verification_runs r JOIN tasks t ON t.id=r.task_id
    WHERE t.domain='code' AND t.deleted_at IS NULL),
  (SELECT count(*) FROM verification_runs r JOIN tasks t ON t.id=r.task_id
    WHERE r.status='pass' AND t.domain='code' AND t.deleted_at IS NULL),
  (SELECT count(*) FROM verification_runs r JOIN tasks t ON t.id=r.task_id
    WHERE r.status='fail' AND t.domain='code' AND t.deleted_at IS NULL),
  (SELECT count(*) FROM repos),
  (SELECT count(*) FROM repos WHERE index_status='done')
`).Scan(
		&s.OpenTasks,
		&s.SpecsDraft,
		&s.SpecsApproved,
		&s.ChecksTotal,
		&s.ChecksPass,
		&s.ChecksFail,
		&s.ReposTotal,
		&s.ReposIndexed,
	)
	if err != nil {
		return nil, fmt.Errorf("code stats: %w", err)
	}
	return &s, nil
}
