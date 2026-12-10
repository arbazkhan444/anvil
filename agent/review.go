package agent

// The thresholded reviewer gate (ANV-045): a code change set that is large
// enough earns one strict second-opinion review from the task's planner model
// before prove_goal may close a goal. This file owns the pure pieces (diff
// sizing, verdict parsing, cache/latest-run checks), the one-shot review call,
// and the ToolSet/Planner wiring; the server-side reviewer runner lives in
// server/review.go.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/llm"
	acperm "github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
	"github.com/arbaz-wft/anvil/db"
)

// reviewVerdictPattern is the only accepted verdict syntax. It is matched
// case-insensitively and the FIRST occurrence wins, so a model that quotes the
// instructions ("VERDICT: PASS|FAIL") before answering is still judged by its
// first real verdict line.
var reviewVerdictPattern = regexp.MustCompile(`(?i)VERDICT:\s*(PASS|FAIL)\b`)

// reviewReasonTail bounds the fallback reason taken from a reply that carries
// no verdict, so a rambling answer cannot bloat a summary row.
const reviewReasonTail = 300

// DiffStat sizes the change set between a checkout's base commit and its
// working tree: file count, added+deleted line count, a content hash of the
// stat+patch (the review cache key), and the tracked diff text. Untracked files
// are counted too — a code worker often creates new files — and listed at the
// end of the patch because `git diff <base>` never shows them.
func DiffStat(ctx context.Context, checkoutPath, baseSHA string) (files int, lines int, diffSHA string, patch string, err error) {
	path := strings.TrimSpace(checkoutPath)
	if path == "" {
		return 0, 0, "", "", errors.New("diff stat: checkout path is required")
	}
	base := strings.TrimSpace(baseSHA)
	numstatArgs := []string{"diff", "--numstat"}
	patchArgs := []string{"diff", "--no-color", "--no-ext-diff"}
	if base != "" {
		numstatArgs = append(numstatArgs, base)
		patchArgs = append(patchArgs, base)
	}
	statOut, err := gitOutput(ctx, path, numstatArgs...)
	if err != nil {
		return 0, 0, "", "", fmt.Errorf("diff stat: %w", err)
	}
	statFiles, statLines, err := parseNumstat(string(statOut))
	if err != nil {
		return 0, 0, "", "", fmt.Errorf("diff stat: %w", err)
	}
	untrackedOut, err := gitOutput(ctx, path, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return 0, 0, "", "", fmt.Errorf("diff stat: %w", err)
	}
	untracked := splitNUL(untrackedOut)
	untrackedLines := 0
	for _, name := range untracked {
		n, cErr := countFileLines(filepath.Join(path, name))
		if cErr != nil {
			return 0, 0, "", "", fmt.Errorf("diff stat: count untracked %s: %w", name, cErr)
		}
		untrackedLines += n
	}
	diffOut, err := gitOutput(ctx, path, patchArgs...)
	if err != nil {
		return 0, 0, "", "", fmt.Errorf("diff stat: %w", err)
	}
	patch = string(diffOut)
	if len(untracked) > 0 {
		var b strings.Builder
		b.WriteString(patch)
		b.WriteString("\nUntracked files (not in diff):\n")
		for _, name := range untracked {
			b.WriteString(name)
			b.WriteByte('\n')
		}
		patch = b.String()
	}
	files = statFiles + len(untracked)
	lines = statLines + untrackedLines
	statText := fmt.Sprintf("files: %d\nlines: %d\n%s", files, lines, statOut)
	sum := sha256.Sum256([]byte(statText + "\n" + patch))
	return files, lines, hex.EncodeToString(sum[:]), patch, nil
}

// gitOutput runs one git command in dir with a per-command safe.directory
// override (the panel runs as root while the checkout belongs to the executor)
// and no terminal prompting. Arguments are separate: no shell is involved.
func gitOutput(ctx context.Context, dir string, args ...string) ([]byte, error) {
	full := append([]string{"-C", dir, "-c", "safe.directory=*"}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return nil, fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, msg)
		}
		return nil, fmt.Errorf("git %s: %v", strings.Join(args, " "), err)
	}
	return stdout.Bytes(), nil
}

// parseNumstat sums `git diff --numstat` output. Binary files report "-" for
// both counts and still count as one changed file.
func parseNumstat(out string) (files, lines int, err error) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) < 3 {
			return 0, 0, fmt.Errorf("unexpected numstat line %q", line)
		}
		files++
		if added, aErr := strconv.Atoi(fields[0]); aErr == nil {
			lines += added
		}
		if deleted, dErr := strconv.Atoi(fields[1]); dErr == nil {
			lines += deleted
		}
	}
	return files, lines, nil
}

// splitNUL splits NUL-delimited git path output, dropping the empty tail.
func splitNUL(out []byte) []string {
	parts := strings.Split(string(out), "\x00")
	names := parts[:0]
	for _, p := range parts {
		if p != "" {
			names = append(names, p)
		}
	}
	return names
}

// countFileLines counts lines in one untracked file without loading it whole.
// A symlink or other non-regular entry contributes zero lines: the checkout is
// worker-controlled, and following a link could read outside it.
func countFileLines(path string) (int, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	buf := make([]byte, 32*1024)
	lines := 0
	sawByte := false
	var last byte = '\n'
	for {
		n, readErr := f.Read(buf)
		if n > 0 {
			sawByte = true
			for _, c := range buf[:n] {
				if c == '\n' {
					lines++
				}
			}
			last = buf[n-1]
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return 0, readErr
		}
	}
	if sawByte && last != '\n' {
		lines++
	}
	return lines, nil
}

// ParseVerdict reads the first VERDICT: PASS|FAIL line from a reviewer reply.
// A reply with no verdict is a failure (fail closed) whose reason is its tail.
// The text after the verdict line, when present, is returned as the reason.
func ParseVerdict(reply string) (pass bool, reason string) {
	reply = strings.TrimSpace(reply)
	m := reviewVerdictPattern.FindStringSubmatchIndex(reply)
	if m == nil {
		if reply == "" {
			return false, "the reviewer returned an empty reply"
		}
		return false, tailRunes(reply, reviewReasonTail)
	}
	pass = strings.EqualFold(reply[m[2]:m[3]], "PASS")
	after := strings.TrimSpace(reply[m[1]:])
	after = strings.TrimLeft(after, " :—–-.")
	after = strings.TrimSpace(after)
	if after != "" {
		return pass, tailRunes(after, reviewReasonTail)
	}
	return pass, ""
}

// tailRunes returns at most n trailing runes of s, cut on a rune boundary.
func tailRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return strings.TrimSpace(string(runes[len(runes)-n:]))
}

// ReviewChange makes the one-shot reviewer completion: no tools, one turn, no
// SDK background tasks, and a fresh session id so usage attribution and
// session-header endpoints work exactly as for a real agent run. The provider
// carries the model; the model argument is kept for call-site symmetry with the
// planner runtime.
func ReviewChange(ctx context.Context, prov llm.Provider, model string, maxTokens int, system, user string) (string, error) {
	if prov == nil {
		return "", errors.New("review: no LLM provider is configured")
	}
	_ = model
	ctx = transcript.WithSessionID(ctx, "review-"+transcript.NewSessionID())
	sess := newSession(agentcore.Options{
		Provider:               prov,
		SystemPrompt:           []string{strings.TrimSpace(system)},
		DynamicBoundary:        1,
		Tools:                  []actool.CoreTool{}, // not nil: nil means the SDK's unconfined file and shell tools
		PermissionMode:         acperm.ModeBypass,
		MaxTurns:               1,
		MaxTokens:              maxTokens,
		NonStreaming:           true,
		DisableBackgroundTasks: true,
	})
	defer sess.Close()
	reply, _, err := captureRunSession(ctx, sess, user, nil)
	if err != nil {
		return "", fmt.Errorf("review: %w", err)
	}
	reply = strings.TrimSpace(reply)
	if reply == "" {
		return "", errors.New("review: the model returned an empty reply")
	}
	return reply, nil
}

// ReviewCached reports whether a reviewer run already judged this exact diff,
// so a repeated prove_goal does not spend another model call and a FAIL stays
// FAIL until the worker changes the code.
func ReviewCached(runs []db.VerificationRun, diffSHA string) bool {
	if strings.TrimSpace(diffSHA) == "" {
		return false
	}
	for _, r := range runs {
		if r.Target != reviewerTarget {
			continue
		}
		var summary struct {
			DiffSHA string `json:"diff_sha"`
		}
		if json.Unmarshal(r.Summary, &summary) == nil && summary.DiffSHA == diffSHA {
			return true
		}
	}
	return false
}

// reviewerTarget marks the verification run a reviewer produced. Its Kind stays
// "manual" because the run schema's kinds describe executed checks.
const reviewerTarget = "reviewer"

// reviewerPassed reports whether the LATEST reviewer run approved the current
// change: a later FAIL supersedes an earlier PASS, and a verdict for another
// head or diff does not count.
func reviewerPassed(runs []db.VerificationRun, head, diffSHA string) bool {
	var latest *db.VerificationRun
	for i := range runs {
		if runs[i].Target == reviewerTarget {
			latest = &runs[i]
		}
	}
	if latest == nil || latest.Status != "pass" {
		return false
	}
	if head != "" && latest.HeadSHA != head {
		return false
	}
	var summary struct {
		DiffSHA  string `json:"diff_sha"`
		Required *bool  `json:"required"`
	}
	if json.Unmarshal(latest.Summary, &summary) != nil {
		return false
	}
	// A below-threshold attestation is a pass row, not a review: it must never
	// satisfy the gate after the threshold or the diff changes.
	if summary.Required != nil && !*summary.Required {
		return false
	}
	if diffSHA != "" && (summary.DiffSHA == "" || summary.DiffSHA != diffSHA) {
		return false
	}
	return true
}

// SetReviewChange wires the reviewer callback prove_goal calls when a change set
// crosses the threshold. nil = no reviewer (the gate never fires).
func (t *ToolSet) SetReviewChange(fn func(ctx context.Context, taskID int64) error) {
	t.reviewChange = fn
}

// SetReviewThreshold sets the line threshold above which a reviewer pass is
// required. 0 disables the reviewer gate.
func (t *ToolSet) SetReviewThreshold(n int) { t.reviewThreshold = n }
