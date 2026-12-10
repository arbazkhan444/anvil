package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
	"github.com/arbaz-wft/anvil/agent"
	"github.com/arbaz-wft/anvil/db"
	"github.com/arbaz-wft/anvil/intercept"
)

// fakeIntakeStore is an in-memory intakeStore for tool validation (no PG).
type fakeIntakeStore struct {
	conv       *db.Conversation
	domain     string
	activities []db.Activity
	spec       *db.Spec
	upsertErr  error
	upsertIn   db.NewSpec
}

func (f *fakeIntakeStore) GetConversation(int64) (*db.Conversation, error) { return f.conv, nil }
func (f *fakeIntakeStore) TaskDomain(context.Context, int64) (string, error) {
	return f.domain, nil
}
func (f *fakeIntakeStore) AppendConvActivity(_ int64, a db.Activity) (int64, error) {
	f.activities = append(f.activities, a)
	return int64(len(f.activities)), nil
}
func (f *fakeIntakeStore) UpsertSpec(_ context.Context, in db.NewSpec) (*db.Spec, error) {
	f.upsertIn = in
	if f.upsertErr != nil {
		return nil, f.upsertErr
	}
	return &db.Spec{ID: 9, TaskID: in.TaskID, Problem: in.Problem, Scope: in.Scope, Acceptance: in.Acceptance, TouchList: in.TouchList, Risks: in.Risks, Status: "draft"}, nil
}
func (f *fakeIntakeStore) SpecByTask(context.Context, int64) (*db.Spec, error) { return f.spec, nil }
func (f *fakeIntakeStore) CheckoutByTask(context.Context, string) (*db.TaskCheckout, error) {
	return nil, nil
}

func boundFake() *fakeIntakeStore {
	taskID := int64(42)
	return &fakeIntakeStore{
		conv:   &db.Conversation{ID: 7, AgentKey: agent.CodeIntakeKey, TaskID: &taskID},
		domain: "code",
	}
}

func callIntakeTool(t *testing.T, tools []actool.CoreTool, ctx context.Context, name, args string) actool.Result {
	t.Helper()
	for _, tool := range tools {
		if tool.Name() != name {
			continue
		}
		res, err := tool.Call(ctx, json.RawMessage(args), nil)
		if err != nil {
			t.Fatalf("%s call: %v", name, err)
		}
		return res
	}
	t.Fatalf("tool %q not registered", name)
	return actool.Result{}
}

func TestIntakeToolsRequireBoundCodeTask(t *testing.T) {
	ctx := intercept.WithConvID(context.Background(), 7)

	noTask := &fakeIntakeStore{conv: &db.Conversation{ID: 7, AgentKey: agent.CodeIntakeKey}, domain: "code"}
	tools := intakeTools(noTask)
	for _, name := range []string{"request_clarification", "write_spec", "read_spec"} {
		res := callIntakeTool(t, tools, ctx, name, `{}`)
		if !res.IsError || !strings.Contains(res.Flatten(), "not bound to a task") {
			t.Fatalf("%s unbound = %+v", name, res)
		}
	}

	// A bound pentest task is refused too.
	pentestTask := int64(11)
	pentest := &fakeIntakeStore{conv: &db.Conversation{ID: 7, TaskID: &pentestTask}, domain: "pentest"}
	tools = intakeTools(pentest)
	res := callIntakeTool(t, tools, ctx, "read_spec", `{}`)
	if !res.IsError || !strings.Contains(res.Flatten(), "not a code task") {
		t.Fatalf("pentest read_spec = %+v", res)
	}

	// No conversation in the context is refused instead of guessing.
	plainCtx := context.Background()
	res = callIntakeTool(t, intakeTools(boundFake()), plainCtx, "read_spec", `{}`)
	if !res.IsError || !strings.Contains(res.Flatten(), "no intake conversation") {
		t.Fatalf("context-free read_spec = %+v", res)
	}
}

func TestIntakeRequestClarificationValidationAndActivity(t *testing.T) {
	ctx := intercept.WithConvID(context.Background(), 7)
	st := boundFake()
	tools := intakeTools(st)

	if res := callIntakeTool(t, tools, ctx, "request_clarification", `{"questions":[]}`); !res.IsError {
		t.Fatalf("empty questions accepted: %+v", res)
	}
	many, _ := json.Marshal(map[string]any{"questions": []map[string]string{
		{"text": "q1"}, {"text": "q2"}, {"text": "q3"}, {"text": "q4"}, {"text": "q5"}, {"text": "q6"},
	}})
	if res := callIntakeTool(t, tools, ctx, "request_clarification", string(many)); !res.IsError || !strings.Contains(res.Flatten(), "between 1 and 5") {
		t.Fatalf("six questions = %+v", res)
	}
	if res := callIntakeTool(t, tools, ctx, "request_clarification", `{"questions":[{"text":"   "}]}`); !res.IsError {
		t.Fatalf("blank question accepted: %+v", res)
	}

	res := callIntakeTool(t, tools, ctx, "request_clarification", `{"questions":[{"text":"Which API owns auth?"},{"id":"q2","text":"Is the old route still used?","options":["yes","no"]}]}`)
	if res.IsError {
		t.Fatalf("valid questions refused: %s", res.Flatten())
	}
	var out struct {
		Recorded int `json:"recorded"`
	}
	if err := json.Unmarshal([]byte(res.Flatten()), &out); err != nil || out.Recorded != 2 {
		t.Fatalf("recorded = %+v, %v", out, err)
	}
	if len(st.activities) != 1 {
		t.Fatalf("activities = %d, want 1", len(st.activities))
	}
	a := st.activities[0]
	if a.Kind != "question" || a.Worker != agent.CodeIntakeKey || a.Summary != "Which API owns auth?" {
		t.Fatalf("activity = %+v", a)
	}
	var detail struct {
		TaskID    int64 `json:"task_id"`
		Questions []struct {
			ID      string   `json:"id"`
			Text    string   `json:"text"`
			Options []string `json:"options"`
		} `json:"questions"`
	}
	if err := json.Unmarshal([]byte(a.Detail), &detail); err != nil {
		t.Fatalf("detail %q: %v", a.Detail, err)
	}
	if detail.TaskID != 42 || len(detail.Questions) != 2 || detail.Questions[0].ID != "q1" || detail.Questions[1].ID != "q2" || len(detail.Questions[1].Options) != 2 {
		t.Fatalf("detail = %+v", detail)
	}
}

func TestIntakeWriteSpecValidationAndResults(t *testing.T) {
	ctx := intercept.WithConvID(context.Background(), 7)
	st := boundFake()
	tools := intakeTools(st)

	if res := callIntakeTool(t, tools, ctx, "write_spec", `{"problem":"  ","acceptance":[{"id":"ac-1","text":"builds"}]}`); !res.IsError || !strings.Contains(res.Flatten(), "problem") {
		t.Fatalf("blank problem = %+v", res)
	}
	for name, args := range map[string]string{
		"missing id":   `{"problem":"p","acceptance":[{"text":"builds"}]}`,
		"missing text": `{"problem":"p","acceptance":[{"id":"ac-1"}]}`,
		"duplicate id": `{"problem":"p","acceptance":[{"id":"ac-1","text":"a"},{"id":" ac-1 ","text":"b"}]}`,
	} {
		res := callIntakeTool(t, tools, ctx, "write_spec", args)
		if !res.IsError {
			t.Fatalf("%s accepted: %+v", name, res)
		}
	}

	st.upsertErr = db.ErrSpecApproved
	res := callIntakeTool(t, tools, ctx, "write_spec", `{"problem":"p","acceptance":[{"id":"ac-1","text":"builds"}]}`)
	if !res.IsError || !strings.Contains(res.Flatten(), "approved") {
		t.Fatalf("approved spec = %+v", res)
	}

	st.upsertErr = nil
	res = callIntakeTool(t, tools, ctx, "write_spec", `{"problem":" fix labels ","scope":" settings ","acceptance":[{"id":" ac-1 ","text":" label reads Save ","test_hint":" component test "}],"touch_list":["web/src/**","  "],"risks":" i18n "}`)
	if res.IsError {
		t.Fatalf("valid spec refused: %s", res.Flatten())
	}
	var out struct {
		SpecID int64  `json:"spec_id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(res.Flatten()), &out); err != nil || out.SpecID != 9 || out.Status != "draft" {
		t.Fatalf("write result = %+v, %v", out, err)
	}
	in := st.upsertIn
	if in.TaskID != 42 || in.Problem != "fix labels" || in.Scope != "settings" || in.Risks != "i18n" {
		t.Fatalf("upsert input = %+v", in)
	}
	if len(in.Acceptance) != 1 || in.Acceptance[0].ID != "ac-1" || in.Acceptance[0].Text != "label reads Save" || in.Acceptance[0].TestHint != "component test" {
		t.Fatalf("criteria = %+v", in.Acceptance)
	}
	if len(in.TouchList) != 1 || in.TouchList[0] != "web/src/**" {
		t.Fatalf("touch list = %+v", in.TouchList)
	}
}

func TestIntakeReadSpecReturnsCurrentOrNull(t *testing.T) {
	ctx := intercept.WithConvID(context.Background(), 7)
	st := boundFake()
	tools := intakeTools(st)

	res := callIntakeTool(t, tools, ctx, "read_spec", `{}`)
	if res.IsError || strings.TrimSpace(res.Flatten()) != "null" {
		t.Fatalf("empty read_spec = %q", res.Flatten())
	}

	st.spec = &db.Spec{ID: 5, TaskID: 42, Problem: "p", Status: "draft"}
	res = callIntakeTool(t, tools, ctx, "read_spec", `{}`)
	if res.IsError {
		t.Fatalf("read_spec: %s", res.Flatten())
	}
	var spec db.Spec
	if err := json.Unmarshal([]byte(res.Flatten()), &spec); err != nil || spec.ID != 5 || spec.Problem != "p" {
		t.Fatalf("read_spec = %+v, %v", spec, err)
	}
}

func TestConversationTaskBindingHandler(t *testing.T) {
	skipWithoutDSN(t)
	dsn, _, err := db.DSN()
	if err != nil {
		db.SkipPGUnavailable(t, err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Close() })

	if a, err := pg.GetAgentByKey(agent.CodeIntakeKey); err != nil || a == nil {
		t.Fatalf("seeded intake agent = %+v, %v", a, err)
	}
	codeTask, err := pg.CreateTaskWithOptions("intake handler code", "goal", db.TaskCreateOptions{Domain: "code"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(codeTask.ID) })
	pentestTask, err := pg.CreateTaskWithOptions("intake handler pentest", "goal", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(pentestTask.ID) })

	s := &Server{m: &Manager{pg: pg, tasks: map[string]*Task{}}}
	post := func(body map[string]any) (*httptest.ResponseRecorder, *db.Conversation) {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/conversations", bytes.NewReader(b))
		rec := httptest.NewRecorder()
		s.pgCreateConversation(rec, req)
		var c db.Conversation
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &c); err != nil {
				t.Fatalf("decode %q: %v", rec.Body.String(), err)
			}
			t.Cleanup(func() { _ = pg.DeleteConversation(c.ID) })
		}
		return rec, &c
	}

	if rec, _ := post(map[string]any{"agent_key": agent.CodeIntakeKey, "task_id": -1}); rec.Code != http.StatusBadRequest {
		t.Fatalf("negative task_id status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec, _ := post(map[string]any{"agent_key": agent.CodeIntakeKey, "task_id": int64(999999999)}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "task not found") {
		t.Fatalf("missing task status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec, _ := post(map[string]any{"agent_key": agent.CodeIntakeKey, "task_id": pentestTask.ID}); rec.Code != http.StatusBadRequest {
		t.Fatalf("pentest task status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec, created := post(map[string]any{"agent_key": agent.CodeIntakeKey, "title": "intake", "task_id": codeTask.ID})
	if rec.Code != http.StatusOK {
		t.Fatalf("code task status=%d body=%s", rec.Code, rec.Body.String())
	}
	if created.TaskID == nil || *created.TaskID != codeTask.ID {
		t.Fatalf("created task_id = %v, want %d", created.TaskID, codeTask.ID)
	}
	got, err := pg.GetConversation(created.ID)
	if err != nil || got == nil || got.TaskID == nil || *got.TaskID != codeTask.ID {
		t.Fatalf("stored conversation = %+v, %v", got, err)
	}

	rec, plain := post(map[string]any{"agent_key": agent.CodeIntakeKey, "title": "plain"})
	if rec.Code != http.StatusOK {
		t.Fatalf("unbound status=%d body=%s", rec.Code, rec.Body.String())
	}
	if plain.TaskID != nil {
		t.Fatalf("unbound task_id = %v, want nil", plain.TaskID)
	}
}

// TestIntakeToolsBoundConversationPG exercises the tools end to end against the
// live database: a conversation bound to a code task writes, reads and finally
// cannot revise an approved spec.
func TestIntakeToolsBoundConversationPG(t *testing.T) {
	skipWithoutDSN(t)
	dsn, _, err := db.DSN()
	if err != nil {
		db.SkipPGUnavailable(t, err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Close() })

	task, err := pg.CreateTaskWithOptions("intake tools pg", "write the spec", db.TaskCreateOptions{Domain: "code"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	conv, err := pg.CreateConversationWithTask(agent.CodeIntakeKey, "intake tools pg", nil, false, &task.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteConversation(conv.ID) })

	ctx := intercept.WithConvID(t.Context(), conv.ID)
	tools := intakeTools(pg)

	res := callIntakeTool(t, tools, ctx, "write_spec", `{"problem":"p","scope":"s","acceptance":[{"id":"ac-1","text":"go build passes","test_hint":"go build ./..."}],"touch_list":["server/x.go"],"risks":"none"}`)
	if res.IsError {
		t.Fatalf("write_spec: %s", res.Flatten())
	}
	var written struct {
		SpecID int64  `json:"spec_id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(res.Flatten()), &written); err != nil || written.SpecID <= 0 || written.Status != "draft" {
		t.Fatalf("write_spec result = %+v, %v", written, err)
	}
	stored, err := pg.SpecByTask(ctx, task.ID)
	if err != nil || stored == nil || stored.Problem != "p" || stored.Acceptance[0].TestHint != "go build ./..." {
		t.Fatalf("stored spec = %+v, %v", stored, err)
	}

	res = callIntakeTool(t, tools, ctx, "read_spec", `{}`)
	var read db.Spec
	if err := json.Unmarshal([]byte(res.Flatten()), &read); err != nil || read.ID != written.SpecID {
		t.Fatalf("read_spec = %+v, %v", read, err)
	}

	res = callIntakeTool(t, tools, ctx, "request_clarification", `{"questions":[{"text":"Which package owns the API?"}]}`)
	if res.IsError {
		t.Fatalf("request_clarification: %s", res.Flatten())
	}
	acts, _, err := pg.ConvActivityList(conv.ID, 0, 10)
	if err != nil || len(acts) != 1 || acts[0].Kind != "question" || acts[0].Worker != agent.CodeIntakeKey {
		t.Fatalf("activities = %+v, %v", acts, err)
	}

	if _, err := pg.ApproveSpec(ctx, task.ID); err != nil {
		t.Fatalf("ApproveSpec: %v", err)
	}
	res = callIntakeTool(t, tools, ctx, "write_spec", `{"problem":"p2","acceptance":[{"id":"ac-1","text":"builds"}]}`)
	if !res.IsError || !strings.Contains(res.Flatten(), "approved") {
		t.Fatalf("write after approval = %+v", res)
	}
}
