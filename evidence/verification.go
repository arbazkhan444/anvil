package evidence

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/arbaz-wft/anvil/db"
)

// Verification evidence is the artifact of one executed check (a build log, a
// test report, a screenshot). It shares the content-addressed blob tree with
// traffic evidence but has its own database table, so a check log can never be
// mistaken for a captured body.

// MaxVerificationBodyBytes caps one verification artifact. 8 MiB holds a full
// test log or screenshot; anything larger is almost certainly a wrong file and
// would make the panel (and the store) unresponsive.
const MaxVerificationBodyBytes = 8 << 20

var (
	// ErrVerificationTooLarge is returned when a body exceeds MaxVerificationBodyBytes.
	ErrVerificationTooLarge = errors.New("verification evidence exceeds the 8 MiB limit")
	// ErrVerificationNotFound covers an unknown row and a row whose blob is gone.
	ErrVerificationNotFound = errors.New("verification evidence not found")
)

// VerificationObject is one artifact to store. Body is capped at
// MaxVerificationBodyBytes; Meta is arbitrary JSON metadata (the command that
// produced the log, the page that was screenshotted, ...).
type VerificationObject struct {
	TaskID    int64
	Kind      string
	MediaType string
	Meta      map[string]any
	Body      []byte
}

// PutVerification writes the blob and records its row. The same bytes for the
// same task and kind are idempotent (the row and metadata are refreshed).
// A failed insert deliberately leaves the blob: it is unreferenced and garbage
// collection reaps it after the grace period.
func (s *Store) PutVerification(ctx context.Context, in VerificationObject) (*db.VerificationEvidence, error) {
	if in.TaskID <= 0 {
		return nil, errors.New("verification evidence: task id is required")
	}
	kind := strings.TrimSpace(in.Kind)
	if kind == "" {
		return nil, errors.New("verification evidence: kind is required")
	}
	if int64(len(in.Body)) > MaxVerificationBodyBytes {
		return nil, fmt.Errorf("%w (got %d bytes)", ErrVerificationTooLarge, len(in.Body))
	}
	hash, err := s.writeBody(bytes.NewReader(in.Body), int64(len(in.Body)), "")
	if err != nil {
		return nil, fmt.Errorf("verification evidence: %w", err)
	}
	meta := json.RawMessage(`{}`)
	if in.Meta != nil {
		if meta, err = json.Marshal(in.Meta); err != nil {
			return nil, fmt.Errorf("verification evidence: encode metadata: %w", err)
		}
	}
	ev, err := s.DB.CreateVerificationEvidence(ctx, db.NewVerificationEvidence{
		TaskID:    in.TaskID,
		Kind:      kind,
		SHA256:    hash,
		Size:      int64(len(in.Body)),
		MediaType: strings.TrimSpace(in.MediaType),
		Meta:      meta,
	})
	if err != nil {
		return nil, fmt.Errorf("verification evidence: %w", err)
	}
	return ev, nil
}

// OpenVerification loads the row, verifies the stored blob against its hash and
// size, and returns an open reader plus the row. The caller closes the reader.
func (s *Store) OpenVerification(ctx context.Context, id int64) (io.ReadCloser, *db.VerificationEvidence, error) {
	ev, err := s.verificationRow(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	path, err := hashPath(s.Dir, ev.SHA256)
	if err != nil {
		return nil, nil, err
	}
	if err := verifyFile(path, ev.SHA256, ev.Size); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, fmt.Errorf("%w: blob %s is missing", ErrVerificationNotFound, ev.SHA256)
		}
		return nil, nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	return f, ev, nil
}

// VerifyVerification re-hashes the stored blob and compares it with the row.
func (s *Store) VerifyVerification(ctx context.Context, id int64) error {
	ev, err := s.verificationRow(ctx, id)
	if err != nil {
		return err
	}
	path, err := hashPath(s.Dir, ev.SHA256)
	if err != nil {
		return err
	}
	return verifyFile(path, ev.SHA256, ev.Size)
}

func (s *Store) verificationRow(ctx context.Context, id int64) (*db.VerificationEvidence, error) {
	if id <= 0 {
		return nil, ErrVerificationNotFound
	}
	ev, err := s.DB.VerificationEvidenceByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if ev == nil {
		return nil, ErrVerificationNotFound
	}
	return ev, nil
}

// VerificationBlobRefs adds the hashes of every verification artifact to refs.
// The garbage collector walks the shared blob tree and must see both tables, or
// it would delete checks that are still referenced.
func (s *Store) VerificationBlobRefs(ctx context.Context, refs map[string]bool) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT sha256 FROM verification_evidence`)
	if err != nil {
		return fmt.Errorf("verification blob refs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			return fmt.Errorf("verification blob refs: %w", err)
		}
		refs[hash] = true
	}
	return rows.Err()
}
