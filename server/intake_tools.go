package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	actool "github.com/Autumn-27/norma/tool"
	"github.com/arbaz-wft/anvil/agent"
	"github.com/arbaz-wft/anvil/db"
	"github.com/arbaz-wft/anvil/intercept"
)

// Intake tools (ANV-051/052). The intake agent grounds a request in the
// repository and writes the task's spec; these tools are its only way to talk
// back to the platform. They are appended by the ToolAugment hook for the
// code_intake agent only, and every one of them resolves the conversation from
// the run context and the code task bound to it (conversations.task_id).

// intakeStore is the slice of the platform database the intake tools need. It
// is an interface so the tools' validation can be tested without PostgreSQL.
type intakeStore interface {
	GetConversation(id int64) (*db.Conversation, error)
	TaskDomain(ctx context.Context, taskID int64) (string, error)
	AppendConvActivity(convID int64, a db.Activity) (int64, error)
	UpsertSpec(ctx context.Context, in db.NewSpec) (*db.Spec, error)
	SpecByTask(ctx context.Context, taskID int64) (*db.Spec, error)
	CheckoutByTask(ctx context.Context, taskID string) (*db.TaskCheckout, error)
}

// intakeTools returns request_clarification, write_spec and read_spec bound to
// the same database the server runs on.
func intakeTools(st intakeStore) []actool.CoreTool {
	if st == nil {
		return nil
	}
	return []actool.CoreTool{
		intakeRequestClarification(st),
		intakeWriteSpec(st),
		intakeReadSpec(st),
	}
}

// intakeTask resolves the intake run's conversation to the code task it is
// bound to. A non-empty string is the refusal shown to the model; zero and a
// message means the tool must stop.
func intakeTask(ctx context.Context, st intakeStore) (int64, string) {
	convID := intercept.ConvIDFromContext(ctx)
	if convID == 0 {
		return 0, "no intake conversation in this run; these tools only work inside a code task's intake conversation"
	}
	c, err := st.GetConversation(convID)
	if err != nil {
		return 0, "load conversation: " + err.Error()
	}
	if c == nil {
		return 0, "conversation not found"
	}
	if c.TaskID == nil {
		return 0, "this conversation is not bound to a task; start intake from a code task"
	}
	domain, err := st.TaskDomain(ctx, *c.TaskID)
	if err != nil {
		return 0, "load task: " + err.Error()
	}
	if domain != "code" {
		return 0, fmt.Sprintf("task %d is not a code task (domain %q)", *c.TaskID, domain)
	}
	return *c.TaskID, ""
}

type intakeQuestion struct {
	ID      string   `json:"id"`
	Text    string   `json:"text"`
	Options []string `json:"options,omitempty"`
}

// intakeRequestClarification records the intake agent's blocking questions as
// one conversation activity. The turn then ends naturally; the task stays
// paused until the human answers and the spec is approved.
func intakeRequestClarification(st intakeStore) actool.CoreTool {
	schema := objSchema(map[string]any{
		"questions": map[string]any{
			"type":        "array",
			"description": "1–5 questions that block the specification",
			"minItems":    1,
			"maxItems":    5,
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":      strParam("stable question id, e.g. q1"),
					"text":    strParam("the question to ask the user"),
					"options": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "optional answer choices"},
				},
				"required": []any{"text"},
			},
		},
	}, "questions")
	return wrTool("request_clarification",
		"Ask the human up to five questions that block the specification. The questions are recorded in the conversation and the task stays paused; never ask for anything you can find by reading the repository.",
		schema,
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			taskID, refusal := intakeTask(ctx, st)
			if refusal != "" {
				return actool.Errorf(refusal), nil
			}
			var req struct {
				Questions []intakeQuestion `json:"questions"`
			}
			if err := json.Unmarshal(in, &req); err != nil {
				return actool.Errorf("invalid arguments: " + err.Error()), nil
			}
			if n := len(req.Questions); n < 1 || n > 5 {
				return actool.Errorf(fmt.Sprintf("questions must contain between 1 and 5 entries (got %d)", n)), nil
			}
			questions := make([]intakeQuestion, 0, len(req.Questions))
			for i, q := range req.Questions {
				q.ID = strings.TrimSpace(q.ID)
				if q.ID == "" {
					q.ID = fmt.Sprintf("q%d", i+1)
				}
				q.Text = strings.TrimSpace(q.Text)
				if q.Text == "" {
					return actool.Errorf(fmt.Sprintf("question %q has no text", q.ID)), nil
				}
				opts := make([]string, 0, len(q.Options))
				for _, o := range q.Options {
					if o = strings.TrimSpace(o); o != "" {
						opts = append(opts, o)
					}
				}
				q.Options = opts
				questions = append(questions, q)
			}
			detail, err := json.Marshal(struct {
				TaskID    int64            `json:"task_id"`
				Questions []intakeQuestion `json:"questions"`
			}{TaskID: taskID, Questions: questions})
			if err != nil {
				return actool.Errorf("encode questions: " + err.Error()), nil
			}
			convID := intercept.ConvIDFromContext(ctx)
			if _, err := st.AppendConvActivity(convID, db.Activity{
				Worker:  agent.CodeIntakeKey,
				Kind:    "question",
				Summary: firstLine(questions[0].Text, 200),
				Detail:  string(detail),
			}); err != nil {
				return actool.Errorf("record questions: " + err.Error()), nil
			}
			return jsonResult(map[string]any{"recorded": len(questions)})
		})
}

// intakeWriteSpec creates or replaces the bound task's draft spec. Approval is
// a human action in the Checks tab; an approved spec is immutable here.
func intakeWriteSpec(st intakeStore) actool.CoreTool {
	schema := objSchema(map[string]any{
		"problem": strParam("the observable behavior that is wrong or missing, grounded in the repository"),
		"scope":   strParam("what is in scope and what is deliberately out"),
		"acceptance": map[string]any{
			"type":        "array",
			"description": "testable acceptance criteria, each with a command or observable proof",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":        strParam("stable criterion id, e.g. ac-1"),
					"text":      strParam("the testable statement"),
					"test_hint": strParam("the command or observable state that proves it"),
				},
				"required": []any{"id", "text"},
			},
		},
		"touch_list": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "files or globs the change is expected to modify"},
		"risks":      strParam("migrations, API-shape changes and anything the checks cannot prove"),
	}, "problem")
	return wrTool("write_spec",
		"Write or replace the current draft specification for this task. The human approves it in the Checks tab; an approved spec cannot be changed.",
		schema,
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			taskID, refusal := intakeTask(ctx, st)
			if refusal != "" {
				return actool.Errorf(refusal), nil
			}
			var req struct {
				Problem    string                   `json:"problem"`
				Scope      string                   `json:"scope"`
				Acceptance []db.AcceptanceCriterion `json:"acceptance"`
				TouchList  []string                 `json:"touch_list"`
				Risks      string                   `json:"risks"`
			}
			if err := json.Unmarshal(in, &req); err != nil {
				return actool.Errorf("invalid arguments: " + err.Error()), nil
			}
			req.Problem = strings.TrimSpace(req.Problem)
			if req.Problem == "" {
				return actool.Errorf("problem must not be empty"), nil
			}
			acceptance, err := normalizeAcceptance(req.Acceptance)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			// The checkout's absolute panel path is an implementation detail: the
			// sandbox sees /workspace, and a spec citing the panel path would make
			// every test hint wrong. Strip it before persisting.
			checkoutPath := ""
			if co, err := st.CheckoutByTask(ctx, strconv.FormatInt(taskID, 10)); err == nil && co != nil {
				checkoutPath = co.Path
			}
			relative := func(s string) string {
				if checkoutPath != "" {
					s = strings.ReplaceAll(s, checkoutPath+"/", "")
					s = strings.ReplaceAll(s, checkoutPath, "the repository root")
				}
				s = strings.ReplaceAll(s, "/workspace/", "")
				s = strings.ReplaceAll(s, "/workspace", "the repository root")
				return s
			}
			req.Problem, req.Scope, req.Risks = relative(req.Problem), relative(req.Scope), relative(req.Risks)
			for i := range acceptance {
				acceptance[i].Text = relative(acceptance[i].Text)
				acceptance[i].TestHint = relative(acceptance[i].TestHint)
			}
			touch := make([]string, 0, len(req.TouchList))
			for _, p := range req.TouchList {
				if p = strings.TrimSpace(p); p != "" {
					touch = append(touch, relative(p))
				}
			}
			spec, err := st.UpsertSpec(ctx, db.NewSpec{
				TaskID:     taskID,
				Problem:    req.Problem,
				Scope:      strings.TrimSpace(req.Scope),
				Acceptance: acceptance,
				TouchList:  touch,
				Risks:      strings.TrimSpace(req.Risks),
			})
			switch {
			case errors.Is(err, db.ErrSpecApproved):
				return actool.Errorf("the spec is already approved and immutable; it cannot be revised through write_spec"), nil
			case errors.Is(err, db.ErrSpecNotFound):
				return actool.Errorf("the spec is not editable"), nil
			case err != nil:
				return actool.Errorf("write spec: " + err.Error()), nil
			}
			return jsonResult(map[string]any{"spec_id": spec.ID, "status": spec.Status})
		})
}

// intakeReadSpec returns the bound task's current spec (null when none exists)
// so a draft can be revised without guessing what was written before.
func intakeReadSpec(st intakeStore) actool.CoreTool {
	return roTool("read_spec",
		"Read the current specification for this task (null when no spec has been written yet).",
		objSchema(map[string]any{}),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			taskID, refusal := intakeTask(ctx, st)
			if refusal != "" {
				return actool.Errorf(refusal), nil
			}
			spec, err := st.SpecByTask(ctx, taskID)
			if err != nil {
				return actool.Errorf("read spec: " + err.Error()), nil
			}
			return jsonResult(spec)
		})
}
