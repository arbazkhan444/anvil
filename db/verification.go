package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Code-task domain, specs and verification runs (migration 0032_verification.sql).

var (
	ErrSpecNotFound = errors.New("spec not found")
	ErrSpecApproved = errors.New("spec is already approved")
)

// AcceptanceCriterion is one testable statement from a spec. ID is stable across
// updates (the caller chooses it, e.g. "ac-1"); TestHint names the command, test
// or observable state that proves it.
type AcceptanceCriterion struct {
	ID       string `json:"id"`
	Text     string `json:"text"`
	TestHint string `json:"test_hint,omitempty"`
}

// Spec is the approved problem statement for a task. Status is draft, approved
// or superseded; only an approved spec can close a goal.
type Spec struct {
	ID         int64                 `json:"id"`
	TaskID     int64                 `json:"task_id"`
	Problem    string                `json:"problem"`
	Scope      string                `json:"scope"`
	Acceptance []AcceptanceCriterion `json:"acceptance"`
	TouchList  []string              `json:"touch_list"`
	Risks      string                `json:"risks"`
	Status     string                `json:"status"`
	ApprovedAt *time.Time            `json:"approved_at,omitempty"`
	CreatedAt  time.Time             `json:"created_at"`
	UpdatedAt  time.Time             `json:"updated_at"`
}

// NewSpec carries the editable fields of a spec. The caller supplies criterion
// ids; a criterion without one gets no stable identity and is refused.
type NewSpec struct {
	TaskID     int64
	Problem    string
	Scope      string
	Acceptance []AcceptanceCriterion
	TouchList  []string
	Risks      string
}

const specCols = `id, task_id, problem, scope, acceptance, touch_list, risks, status, approved_at, created_at, updated_at`

func scanSpec(sc interface{ Scan(...any) error }) (*Spec, error) {
	var (
		s                 Spec
		acceptance, touch []byte
		approved          sql.NullTime
	)
	if err := sc.Scan(&s.ID, &s.TaskID, &s.Problem, &s.Scope, &acceptance, &touch, &s.Risks,
		&s.Status, &approved, &s.CreatedAt, &s.UpdatedAt); err != nil {
		return nil, err
	}
	if len(acceptance) > 0 {
		if err := json.Unmarshal(acceptance, &s.Acceptance); err != nil {
			return nil, fmt.Errorf("decode spec acceptance: %w", err)
		}
	}
	if len(touch) > 0 {
		if err := json.Unmarshal(touch, &s.TouchList); err != nil {
			return nil, fmt.Errorf("decode spec touch list: %w", err)
		}
	}
	if s.Acceptance == nil {
		s.Acceptance = []AcceptanceCriterion{}
	}
	if s.TouchList == nil {
		s.TouchList = []string{}
	}
	if approved.Valid {
		t := approved.Time
		s.ApprovedAt = &t
	}
	return &s, nil
}

// SpecByTask returns the task's spec, or nil when none exists.
func (d *DB) SpecByTask(ctx context.Context, taskID int64) (*Spec, error) {
	s, err := scanSpec(d.QueryRowContext(ctx, `SELECT `+specCols+` FROM specs WHERE task_id=$1`, taskID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("spec by task: %w", err)
	}
	return s, nil
}

// UpsertSpec creates or replaces a draft spec. An approved spec is immutable
// (ErrSpecApproved); superseding it is a later feature.
func (d *DB) UpsertSpec(ctx context.Context, in NewSpec) (*Spec, error) {
	if in.TaskID <= 0 {
		return nil, errors.New("upsert spec: task id is required")
	}
	seen := make(map[string]struct{}, len(in.Acceptance))
	for _, c := range in.Acceptance {
		c.ID = strings.TrimSpace(c.ID)
		if c.ID == "" {
			return nil, errors.New("upsert spec: every acceptance criterion needs an id")
		}
		if _, dup := seen[c.ID]; dup {
			return nil, fmt.Errorf("upsert spec: duplicate acceptance criterion id %q", c.ID)
		}
		seen[c.ID] = struct{}{}
		if strings.TrimSpace(c.Text) == "" {
			return nil, fmt.Errorf("upsert spec: acceptance criterion %q has no text", c.ID)
		}
	}
	acceptance, err := json.Marshal(in.Acceptance)
	if err != nil {
		return nil, fmt.Errorf("upsert spec: encode acceptance: %w", err)
	}
	touch, err := json.Marshal(in.TouchList)
	if err != nil {
		return nil, fmt.Errorf("upsert spec: encode touch list: %w", err)
	}
	s, err := scanSpec(d.QueryRowContext(ctx, `INSERT INTO specs (task_id, problem, scope, acceptance, touch_list, risks)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (task_id) DO UPDATE SET
  problem=EXCLUDED.problem, scope=EXCLUDED.scope, acceptance=EXCLUDED.acceptance,
  touch_list=EXCLUDED.touch_list, risks=EXCLUDED.risks, updated_at=now()
WHERE specs.status <> 'approved'
RETURNING `+specCols, in.TaskID, in.Problem, in.Scope, acceptance, touch, in.Risks))
	if errors.Is(err, sql.ErrNoRows) {
		// ON CONFLICT DO UPDATE ... WHERE skipped the row: the existing spec is approved.
		existing, lerr := d.SpecByTask(ctx, in.TaskID)
		if lerr != nil {
			return nil, lerr
		}
		if existing != nil && existing.Status == "approved" {
			return nil, ErrSpecApproved
		}
		return nil, ErrSpecNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("upsert spec: %w", err)
	}
	return s, nil
}

// ApproveSpec makes a draft spec the task's contract. Approving an already
// approved spec is idempotent and returns it.
func (d *DB) ApproveSpec(ctx context.Context, taskID int64) (*Spec, error) {
	s, err := scanSpec(d.QueryRowContext(ctx, `UPDATE specs SET status='approved', approved_at=COALESCE(approved_at, now()), updated_at=now()
WHERE task_id=$1 AND status='draft'
RETURNING `+specCols, taskID))
	if errors.Is(err, sql.ErrNoRows) {
		existing, lerr := d.SpecByTask(ctx, taskID)
		if lerr != nil {
			return nil, lerr
		}
		if existing != nil && existing.Status == "approved" {
			return existing, nil
		}
		return nil, ErrSpecNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("approve spec: %w", err)
	}
	return s, nil
}

// TaskDomain returns the task's workload domain; a missing column value reads as
// pentest so pre-migration rows keep their behavior.
func (d *DB) TaskDomain(ctx context.Context, taskID int64) (string, error) {
	var domain sql.NullString
	err := d.QueryRowContext(ctx, `SELECT domain FROM tasks WHERE id=$1`, taskID).Scan(&domain)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errors.New("task not found")
	}
	if err != nil {
		return "", fmt.Errorf("task domain: %w", err)
	}
	if !domain.Valid || strings.TrimSpace(domain.String) == "" {
		return "pentest", nil
	}
	return domain.String, nil
}

// SetTaskDomain changes a task's workload domain. Only the two known packs are
// accepted, so a typo cannot silently select the wrong prompt/tool policy.
func (d *DB) SetTaskDomain(ctx context.Context, taskID int64, domain string) error {
	domain = strings.ToLower(strings.TrimSpace(domain))
	if domain != "pentest" && domain != "code" {
		return fmt.Errorf("invalid task domain %q", domain)
	}
	res, err := d.ExecContext(ctx, `UPDATE tasks SET domain=$2 WHERE id=$1`, taskID, domain)
	if err != nil {
		return fmt.Errorf("set task domain: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set task domain: %w", err)
	}
	if n == 0 {
		return errors.New("task not found")
	}
	return nil
}

// VerificationEvidence is one stored artifact for a check (log, report,
// screenshot). The bytes live in the evidence store keyed by SHA256.
type VerificationEvidence struct {
	ID        int64           `json:"id"`
	TaskID    int64           `json:"task_id"`
	Kind      string          `json:"kind"`
	SHA256    string          `json:"sha256"`
	Size      int64           `json:"size"`
	MediaType string          `json:"media_type"`
	Meta      json.RawMessage `json:"meta"`
	CreatedAt time.Time       `json:"created_at"`
}

type NewVerificationEvidence struct {
	TaskID    int64
	Kind      string
	SHA256    string
	Size      int64
	MediaType string
	Meta      json.RawMessage
}

const verificationEvidenceCols = `id, task_id, kind, sha256, size, media_type, meta, created_at`

func scanVerificationEvidence(sc interface{ Scan(...any) error }) (*VerificationEvidence, error) {
	var e VerificationEvidence
	if err := sc.Scan(&e.ID, &e.TaskID, &e.Kind, &e.SHA256, &e.Size, &e.MediaType, &e.Meta, &e.CreatedAt); err != nil {
		return nil, err
	}
	return &e, nil
}

// CreateVerificationEvidence records an artifact. The same bytes for the same
// task and kind are idempotent (metadata is refreshed).
func (d *DB) CreateVerificationEvidence(ctx context.Context, in NewVerificationEvidence) (*VerificationEvidence, error) {
	if in.TaskID <= 0 || strings.TrimSpace(in.Kind) == "" || len(in.SHA256) != 64 {
		return nil, errors.New("create verification evidence: task, kind and sha256 are required")
	}
	if len(in.Meta) == 0 {
		in.Meta = json.RawMessage(`{}`)
	}
	e, err := scanVerificationEvidence(d.QueryRowContext(ctx, `INSERT INTO verification_evidence (task_id, kind, sha256, size, media_type, meta)
VALUES ($1,$2,$3,$4,$5,$6)
ON CONFLICT (task_id, sha256, kind) DO UPDATE SET meta=EXCLUDED.meta, media_type=EXCLUDED.media_type
RETURNING `+verificationEvidenceCols, in.TaskID, in.Kind, in.SHA256, in.Size, in.MediaType, in.Meta))
	if err != nil {
		return nil, fmt.Errorf("create verification evidence: %w", err)
	}
	return e, nil
}

// VerificationEvidenceByID loads one artifact row.
func (d *DB) VerificationEvidenceByID(ctx context.Context, id int64) (*VerificationEvidence, error) {
	e, err := scanVerificationEvidence(d.QueryRowContext(ctx, `SELECT `+verificationEvidenceCols+` FROM verification_evidence WHERE id=$1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("verification evidence by id: %w", err)
	}
	return e, nil
}

// VerificationRun is one executed check. CriterionID is empty until the worker
// links the run to a spec criterion with AssignVerificationCriterion.
type VerificationRun struct {
	ID          int64           `json:"id"`
	TaskID      int64           `json:"task_id"`
	IntentID    *int64          `json:"intent_id,omitempty"`
	CriterionID string          `json:"criterion_id"`
	Kind        string          `json:"kind"`
	Target      string          `json:"target"`
	Command     string          `json:"command"`
	Status      string          `json:"status"`
	ExitCode    *int            `json:"exit_code,omitempty"`
	DurationMS  int             `json:"duration_ms"`
	Summary     json.RawMessage `json:"summary"`
	EvidenceID  *int64          `json:"evidence_id,omitempty"`
	HeadSHA     string          `json:"head_sha"`
	CreatedAt   time.Time       `json:"created_at"`
}

type NewVerificationRun struct {
	TaskID      int64
	IntentID    *int64
	CriterionID string
	Kind        string
	Target      string
	Command     string
	Status      string
	ExitCode    *int
	DurationMS  int
	Summary     json.RawMessage
	EvidenceID  *int64
	HeadSHA     string
}

const verificationRunCols = `id, task_id, intent_id, criterion_id, kind, target, command, status, exit_code, duration_ms, summary, evidence_id, head_sha, created_at`

func scanVerificationRun(sc interface{ Scan(...any) error }) (*VerificationRun, error) {
	var r VerificationRun
	if err := sc.Scan(&r.ID, &r.TaskID, &r.IntentID, &r.CriterionID, &r.Kind, &r.Target, &r.Command,
		&r.Status, &r.ExitCode, &r.DurationMS, &r.Summary, &r.EvidenceID, &r.HeadSHA, &r.CreatedAt); err != nil {
		return nil, err
	}
	return &r, nil
}

// CreateVerificationRun records one check result.
func (d *DB) CreateVerificationRun(ctx context.Context, in NewVerificationRun) (*VerificationRun, error) {
	if in.TaskID <= 0 {
		return nil, errors.New("create verification run: task id is required")
	}
	if len(in.Summary) == 0 {
		in.Summary = json.RawMessage(`{}`)
	}
	r, err := scanVerificationRun(d.QueryRowContext(ctx, `INSERT INTO verification_runs
(task_id, intent_id, criterion_id, kind, target, command, status, exit_code, duration_ms, summary, evidence_id, head_sha)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
RETURNING `+verificationRunCols, in.TaskID, in.IntentID, in.CriterionID, in.Kind, in.Target, in.Command,
		in.Status, in.ExitCode, in.DurationMS, in.Summary, in.EvidenceID, in.HeadSHA))
	if err != nil {
		return nil, fmt.Errorf("create verification run: %w", err)
	}
	return r, nil
}

// ListVerificationRuns returns a task's runs in creation order.
func (d *DB) ListVerificationRuns(ctx context.Context, taskID int64) ([]VerificationRun, error) {
	rows, err := d.QueryContext(ctx, `SELECT `+verificationRunCols+` FROM verification_runs WHERE task_id=$1 ORDER BY id`, taskID)
	if err != nil {
		return nil, fmt.Errorf("list verification runs: %w", err)
	}
	defer rows.Close()
	out := make([]VerificationRun, 0, 16)
	for rows.Next() {
		r, err := scanVerificationRun(rows)
		if err != nil {
			return nil, fmt.Errorf("list verification runs: %w", err)
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// AssignVerificationCriterion links runs of this task to a spec criterion and
// returns how many rows changed. Runs from another task are never touched.
func (d *DB) AssignVerificationCriterion(ctx context.Context, taskID int64, runIDs []int64, criterionID string) (int, error) {
	if taskID <= 0 || len(runIDs) == 0 || strings.TrimSpace(criterionID) == "" {
		return 0, errors.New("assign criterion: task, run ids and criterion id are required")
	}
	res, err := d.ExecContext(ctx, `UPDATE verification_runs SET criterion_id=$1 WHERE task_id=$2 AND id = ANY($3)`,
		strings.TrimSpace(criterionID), taskID, runIDs)
	if err != nil {
		return 0, fmt.Errorf("assign criterion: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("assign criterion: %w", err)
	}
	return int(n), nil
}

// SpecListItem is one row of the specs overview: the spec joined with its task.
// The acceptance criteria are represented by their count; the list never needs
// the full criterion bodies, and the panel fetches those per task.
type SpecListItem struct {
	TaskID     int64      `json:"task_id"`
	TaskName   string     `json:"task_name"`
	Domain     string     `json:"domain"`
	Problem    string     `json:"problem"`
	Scope      string     `json:"scope"`
	Status     string     `json:"status"`
	Criteria   int        `json:"criteria"`
	TouchList  []string   `json:"touch_list"`
	UpdatedAt  time.Time  `json:"updated_at"`
	ApprovedAt *time.Time `json:"approved_at,omitempty"`
}

// ListSpecs returns specs across every live task, most recently updated first.
// status filters to one lifecycle state when non-empty; limit is clamped to
// 1..200, and a non-positive limit selects the 50-row default.
func (d *DB) ListSpecs(ctx context.Context, status string, limit int) ([]SpecListItem, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	q := `SELECT s.task_id, COALESCE(NULLIF(t.name, ''), t.description), t.domain,
       s.problem, s.scope, s.status, jsonb_array_length(s.acceptance), s.touch_list,
       s.updated_at, s.approved_at
FROM specs s
JOIN tasks t ON t.id = s.task_id
WHERE t.deleted_at IS NULL`
	args := make([]any, 0, 2)
	if status != "" {
		args = append(args, status)
		q += fmt.Sprintf(" AND s.status = $%d", len(args))
	}
	args = append(args, limit)
	q += fmt.Sprintf(" ORDER BY s.updated_at DESC, s.task_id DESC LIMIT $%d", len(args))
	rows, err := d.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list specs: %w", err)
	}
	defer rows.Close()
	out := make([]SpecListItem, 0, 16)
	for rows.Next() {
		var (
			it       SpecListItem
			touch    []byte
			approved sql.NullTime
		)
		if err := rows.Scan(&it.TaskID, &it.TaskName, &it.Domain, &it.Problem, &it.Scope, &it.Status,
			&it.Criteria, &touch, &it.UpdatedAt, &approved); err != nil {
			return nil, fmt.Errorf("list specs: %w", err)
		}
		it.TaskName = truncateRunes(it.TaskName, 200)
		if len(touch) > 0 {
			if err := json.Unmarshal(touch, &it.TouchList); err != nil {
				return nil, fmt.Errorf("decode spec touch list: %w", err)
			}
		}
		if it.TouchList == nil {
			it.TouchList = []string{}
		}
		if approved.Valid {
			t := approved.Time
			it.ApprovedAt = &t
		}
		out = append(out, it)
	}
	return out, rows.Err()
}
