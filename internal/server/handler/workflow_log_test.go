package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/SchemaBio/Sepiida/internal/common/model"
	"github.com/SchemaBio/Sepiida/internal/server/service"
)

type workflowLogTestDB struct {
	*agentSessionDB
	workflows map[string]*model.Workflow
	logs      map[string]*model.WorkflowLog
}

func newWorkflowLogTestDB() *workflowLogTestDB {
	return &workflowLogTestDB{
		agentSessionDB: newAgentSessionDB(),
		workflows:      map[string]*model.Workflow{},
		logs:           map[string]*model.WorkflowLog{},
	}
}

func (f *workflowLogTestDB) GetWorkflow(_ context.Context, id string) (*model.Workflow, error) {
	return f.workflows[id], nil
}

func (f *workflowLogTestDB) GetWorkflowByUUID(_ context.Context, uuid string) (*model.Workflow, error) {
	var latest *model.Workflow
	for _, w := range f.workflows {
		if w.UUID == uuid && (latest == nil || w.CreatedAt.After(latest.CreatedAt)) {
			latest = w
		}
	}
	return latest, nil
}

func (f *workflowLogTestDB) GetWorkflowsByAgent(_ context.Context, agentID string) ([]*model.Workflow, error) {
	var out []*model.Workflow
	for _, w := range f.workflows {
		if w.AgentID == agentID {
			out = append(out, w)
		}
	}
	return out, nil
}

func (f *workflowLogTestDB) UpsertWorkflowLog(_ context.Context, entry *model.WorkflowLog) error {
	cp := *entry
	cp.UpdatedAt = time.Now().UTC()
	f.logs[entry.WorkflowID] = &cp
	return nil
}

func (f *workflowLogTestDB) GetWorkflowLog(_ context.Context, workflowID string) (*model.WorkflowLog, error) {
	return f.logs[workflowID], nil
}

func TestWorkflowLogUploadAndQuery(t *testing.T) {
	store := newWorkflowLogTestDB()
	uuid := "a1b2c3d4-e5f6-7890-abcd-ef1234567890"
	storageID := uuid + ":run-1"
	store.workflows[storageID] = &model.Workflow{
		ID:        storageID,
		UUID:      uuid,
		Name:      "SingleWES",
		Status:    model.WorkflowStatusRunning,
		AgentID:   "attempt-1",
		CreatedAt: time.Now().UTC(),
	}

	h := NewProgressHandler(service.NewWorkflowService(store))

	// Query before upload returns 404.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/workflow/log?uuid="+uuid+"&agent_id=attempt-1", nil)
	rec := httptest.NewRecorder()
	h.HandleGetWorkflowLog(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 before upload, got %d", rec.Code)
	}

	// Upload log (with NUL byte stripped).
	payload := model.WorkflowLogRequest{
		UUID:       uuid,
		WorkflowID: "run-1",
		AgentID:    "attempt-1",
		Content:    "line-1\x00\nline-2\n",
	}
	body, _ := json.Marshal(payload)
	req = httptest.NewRequest(http.MethodPost, "/api/v1/workflow/log", bytes.NewReader(body))
	rec = httptest.NewRecorder()
	h.HandleWorkflowLog(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on upload, got %d: %s", rec.Code, rec.Body.String())
	}

	// Query returns stored log in UTC.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/workflow/log?uuid="+uuid+"&agent_id=attempt-1", nil)
	rec = httptest.NewRecorder()
	h.HandleGetWorkflowLog(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on query, got %d: %s", rec.Code, rec.Body.String())
	}
	var got model.WorkflowLog
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.Content != "line-1\nline-2\n" || got.UUID != uuid || got.AgentID != "attempt-1" {
		t.Fatalf("unexpected workflow log: %+v", got)
	}
	if got.UpdatedAt.Location() != time.UTC {
		t.Fatalf("expected UTC updated_at, got %v", got.UpdatedAt.Location())
	}

	// Reject oversized log.
	oversized, _ := json.Marshal(model.WorkflowLogRequest{
		UUID:    uuid,
		AgentID: "attempt-1",
		Content: strings.Repeat("a", maxWorkflowLogBytes+1),
	})
	req = httptest.NewRequest(http.MethodPost, "/api/v1/workflow/log", bytes.NewReader(oversized))
	rec = httptest.NewRecorder()
	h.HandleWorkflowLog(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on oversized log, got %d", rec.Code)
	}
}
