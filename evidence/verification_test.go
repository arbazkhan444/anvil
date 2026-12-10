package evidence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/arbaz-wft/anvil/db"
)

// verificationFixture opens the test database, creates one task, and returns a
// store rooted in a fresh temp dir. It skips without ARTEX_PG_DSN like the rest
// of the evidence suite.
func verificationFixture(t *testing.T) (*Store, int64) {
	t.Helper()
	dsn := os.Getenv("ARTEX_PG_DSN")
	if dsn == "" {
		t.Skip("ARTEX_PG_DSN is required for evidence integration tests")
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Close() })
	task, err := pg.CreateTask("verification evidence "+t.Name(), "local fixtures", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.DeleteTask(task.ID) })
	return New(pg, nil, t.TempDir()), task.ID
}

func readVerification(t *testing.T, s *Store, id int64) []byte {
	t.Helper()
	rc, ev, err := s.OpenVerification(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	body, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(body)) != ev.Size {
		t.Fatalf("row size=%d body=%d", ev.Size, len(body))
	}
	return body
}

func TestVerificationPutReadRoundTrip(t *testing.T) {
	store, taskID := verificationFixture(t)
	body := []byte("go build ./...\nok  \tgithub.com/arbaz-wft/anvil/evidence\n")
	want := sha256.Sum256(body)
	ev, err := store.PutVerification(context.Background(), VerificationObject{
		TaskID:    taskID,
		Kind:      "build-log",
		MediaType: "text/plain",
		Meta:      map[string]any{"command": "go build ./...", "exit_code": 0},
		Body:      body,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ev.ID <= 0 || ev.TaskID != taskID || ev.Kind != "build-log" || ev.MediaType != "text/plain" {
		t.Fatalf("unexpected row: %+v", ev)
	}
	if ev.SHA256 != hex.EncodeToString(want[:]) || ev.Size != int64(len(body)) {
		t.Fatalf("stored hash/size mismatch: %+v", ev)
	}
	var meta map[string]any
	if err := json.Unmarshal(ev.Meta, &meta); err != nil {
		t.Fatal(err)
	}
	if meta["command"] != "go build ./..." {
		t.Fatalf("metadata not preserved: %s", ev.Meta)
	}
	if got := readVerification(t, store, ev.ID); !bytes.Equal(got, body) {
		t.Fatalf("body round-trip mismatch: %q", got)
	}
	if err := store.VerifyVerification(context.Background(), ev.ID); err != nil {
		t.Fatal(err)
	}
	refs := map[string]bool{}
	if err := store.VerificationBlobRefs(context.Background(), refs); err != nil {
		t.Fatal(err)
	}
	if !refs[ev.SHA256] {
		t.Fatalf("stored blob hash is missing from GC refs: %v", refs)
	}
}

func TestVerificationSameBytesIdempotent(t *testing.T) {
	store, taskID := verificationFixture(t)
	in := VerificationObject{TaskID: taskID, Kind: "unit", MediaType: "text/plain", Body: []byte("PASS\n")}
	first, err := store.PutVerification(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	in.Meta = map[string]any{"retried": true}
	second, err := store.PutVerification(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID || first.SHA256 != second.SHA256 {
		t.Fatalf("same bytes produced two rows: %+v / %+v", first, second)
	}
	var refreshed map[string]any
	if err := json.Unmarshal(second.Meta, &refreshed); err != nil || refreshed["retried"] != true {
		t.Fatalf("metadata was not refreshed: %+v (%v)", second, err)
	}
	if second.MediaType != "text/plain" {
		t.Fatalf("media type not refreshed: %+v", second)
	}
	if got := readVerification(t, store, second.ID); !bytes.Equal(got, []byte("PASS\n")) {
		t.Fatalf("body changed: %q", got)
	}
}

func TestVerificationTamperedBlobRejected(t *testing.T) {
	store, taskID := verificationFixture(t)
	ev, err := store.PutVerification(context.Background(), VerificationObject{
		TaskID: taskID, Kind: "e2e", MediaType: "text/plain", Body: []byte("PASS\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	path, err := hashPath(store.Dir, ev.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	// Same length, different bytes: only the digest can catch this.
	if err := os.WriteFile(path, []byte("FAIL\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.OpenVerification(context.Background(), ev.ID); err == nil {
		t.Fatal("tampered blob was served")
	}
	if err := store.VerifyVerification(context.Background(), ev.ID); err == nil {
		t.Fatal("tampered blob verified")
	}
}

func TestVerificationOversizeRejected(t *testing.T) {
	store := &Store{Dir: t.TempDir()}
	body := make([]byte, MaxVerificationBodyBytes+1)
	_, err := store.PutVerification(context.Background(), VerificationObject{TaskID: 1, Kind: "unit", Body: body})
	if !errors.Is(err, ErrVerificationTooLarge) {
		t.Fatalf("oversize error = %v, want ErrVerificationTooLarge", err)
	}
	entries, readErr := os.ReadDir(store.Dir)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("oversize body wrote files: %v", entries)
	}
}

func TestVerificationMissingRow(t *testing.T) {
	store, _ := verificationFixture(t)
	if _, _, err := store.OpenVerification(context.Background(), 1<<60); !errors.Is(err, ErrVerificationNotFound) {
		t.Fatalf("open missing row error = %v", err)
	}
	if err := store.VerifyVerification(context.Background(), 1<<60); !errors.Is(err, ErrVerificationNotFound) {
		t.Fatalf("verify missing row error = %v", err)
	}
	if _, _, err := store.OpenVerification(context.Background(), 0); !errors.Is(err, ErrVerificationNotFound) {
		t.Fatalf("open zero id error = %v", err)
	}
}

func TestVerificationBlobSurvivesCollection(t *testing.T) {
	store, taskID := verificationFixture(t)
	ev, err := store.PutVerification(context.Background(), VerificationObject{
		TaskID: taskID, Kind: "integration", MediaType: "text/plain", Body: []byte("keep me\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	referenced, err := hashPath(store.Dir, ev.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(referenced, old, old); err != nil {
		t.Fatal(err)
	}
	junk := []byte("no row points at these bytes")
	sum := sha256.Sum256(junk)
	unreferenced, err := hashPath(store.Dir, hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(unreferenced), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unreferenced, junk, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(unreferenced, old, old); err != nil {
		t.Fatal(err)
	}
	if err := store.Collect(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(referenced); err != nil {
		t.Fatalf("referenced verification blob was reaped: %v", err)
	}
	if _, err := os.Stat(unreferenced); !os.IsNotExist(err) {
		t.Fatalf("unreferenced blob survived collection: %v", err)
	}
	if got := readVerification(t, store, ev.ID); !bytes.Equal(got, []byte("keep me\n")) {
		t.Fatalf("body unreadable after collection: %q", got)
	}
}

func TestVerificationMissingBlob(t *testing.T) {
	store, taskID := verificationFixture(t)
	ev, err := store.PutVerification(context.Background(), VerificationObject{TaskID: taskID, Kind: "lint", Body: []byte("ok\n")})
	if err != nil {
		t.Fatal(err)
	}
	path, err := hashPath(store.Dir, ev.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.OpenVerification(context.Background(), ev.ID); !errors.Is(err, ErrVerificationNotFound) {
		t.Fatalf("missing blob error = %v, want ErrVerificationNotFound", err)
	}
	if err := store.VerifyVerification(context.Background(), ev.ID); err == nil {
		t.Fatal("missing blob verified")
	}
}
