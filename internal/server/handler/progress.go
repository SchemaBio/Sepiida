package handler

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/SchemaBio/Sepiida/internal/common/model"
	"github.com/SchemaBio/Sepiida/internal/server/middleware"
	"github.com/SchemaBio/Sepiida/internal/server/service"
)

// ProgressHandler handles progress HTTP requests
type ProgressHandler struct {
	service *service.WorkflowService
}

const (
	defaultWorkflowListLimit = 100
	maxWorkflowListLimit     = 500
	maxJSONBodyBytes         = 10 << 20
	maxIdentifierBytes       = 255
	maxPathBytes             = 4096
	maxEmbeddedTaskLogBytes  = 1 << 20
	maxWorkflowLogBytes      = 4 << 20
	maxTasksPerProgress      = 2000
	maxArchivedCount         = 1000000
)

var safeIdentifierPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*$`)
var standardUUIDPattern = regexp.MustCompile(`^[a-fA-F0-9]{8}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{12}$`)
var schemeLikePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)
var windowsDrivePathPattern = regexp.MustCompile(`^[A-Za-z]:[\\/]`)

// NewProgressHandler creates a new progress handler
func NewProgressHandler(service *service.WorkflowService) *ProgressHandler {
	return &ProgressHandler{service: service}
}

// HandleProgress handles POST /api/v1/progress
func (h *ProgressHandler) HandleProgress(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var progress model.WorkflowProgress
	if !decodeJSONBody(w, r, &progress) {
		return
	}

	if progress.UUID == "" {
		http.Error(w, "missing uuid", http.StatusBadRequest)
		return
	}
	if progress.Workflow.ID == "" {
		http.Error(w, "missing workflow id", http.StatusBadRequest)
		return
	}
	if !validateUUID(w, "uuid", progress.UUID) ||
		!validateIdentifier(w, "agent_id", progress.AgentID) ||
		!validateIdentifier(w, "workflow.id", progress.Workflow.ID) {
		return
	}
	if !authorizeTaskToken(w, r, progress.UUID, &progress.AgentID, &progress.Workflow.ID) {
		return
	}
	if progress.AgentID == "" {
		http.Error(w, "missing agent_id", http.StatusBadRequest)
		return
	}
	if !validateWorkflowProgress(w, &progress) {
		return
	}

	if err := h.service.ProcessProgress(r.Context(), &progress); err != nil {
		http.Error(w, "failed to process progress", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "uuid": progress.UUID})
}

// HandleOutput handles POST /api/v1/workflow/output
func (h *ProgressHandler) HandleOutput(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req model.WorkflowOutputRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}

	if req.UUID == "" {
		http.Error(w, "missing uuid", http.StatusBadRequest)
		return
	}
	if !validateUUID(w, "uuid", req.UUID) ||
		!validateIdentifier(w, "agent_id", req.AgentID) ||
		(req.WorkflowID != "" && !validateIdentifier(w, "workflow_id", req.WorkflowID)) {
		return
	}
	if !authorizeTaskToken(w, r, req.UUID, &req.AgentID, &req.WorkflowID) {
		return
	}
	if !validateJSONString(w, "outputs_json", req.OutputsJSON) {
		return
	}

	if err := h.service.ProcessOutput(r.Context(), &req); err != nil {
		if errors.Is(err, service.ErrWorkflowNotFound) {
			http.Error(w, "workflow not found", http.StatusNotFound)
			return
		}
		http.Error(w, "failed to process output", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "uuid": req.UUID})
}

// HandleWorkflowLog handles POST /api/v1/workflow/log
func (h *ProgressHandler) HandleWorkflowLog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req model.WorkflowLogRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}

	if req.UUID == "" {
		http.Error(w, "missing uuid", http.StatusBadRequest)
		return
	}
	if !validateUUID(w, "uuid", req.UUID) ||
		!validateIdentifier(w, "agent_id", req.AgentID) ||
		(req.WorkflowID != "" && !validateIdentifier(w, "workflow_id", req.WorkflowID)) {
		return
	}
	if !authorizeTaskToken(w, r, req.UUID, &req.AgentID, &req.WorkflowID) {
		return
	}
	if len(req.Content) > maxWorkflowLogBytes {
		http.Error(w, "workflow log too large", http.StatusBadRequest)
		return
	}

	if err := h.service.ProcessWorkflowLog(r.Context(), &req); err != nil {
		if errors.Is(err, service.ErrWorkflowNotFound) {
			http.Error(w, "workflow not found", http.StatusNotFound)
			return
		}
		http.Error(w, "failed to store workflow log", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "uuid": req.UUID})
}

// HandleGetWorkflowLog handles GET /api/v1/workflow/log?uuid=...&agent_id=... or ?id=...
func (h *ProgressHandler) HandleGetWorkflowLog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	id := r.URL.Query().Get("id")
	uuid := r.URL.Query().Get("uuid")

	var workflow *model.Workflow
	var err error
	if uuid != "" {
		if !validateUUID(w, "uuid", uuid) {
			return
		}
		if agentID := r.URL.Query().Get("agent_id"); agentID != "" {
			if !validateIdentifier(w, "agent_id", agentID) {
				return
			}
			workflow, err = h.service.GetWorkflowByAttempt(r.Context(), uuid, agentID)
		} else {
			workflow, err = h.service.GetWorkflowByUUID(r.Context(), uuid)
		}
	} else if id != "" {
		if !validateIdentifier(w, "id", id) {
			return
		}
		workflow, err = h.service.GetWorkflow(r.Context(), id)
	} else {
		http.Error(w, "missing workflow id or uuid", http.StatusBadRequest)
		return
	}

	if err != nil {
		http.Error(w, "failed to get workflow", http.StatusInternalServerError)
		return
	}
	if !authorizeQueryWorkflowLookup(w, r, workflow, id, uuid) {
		return
	}
	if workflow == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "workflow not found"})
		return
	}

	entry, err := h.service.GetWorkflowLog(r.Context(), workflow.ID)
	if err != nil {
		http.Error(w, "failed to get workflow log", http.StatusInternalServerError)
		return
	}
	if entry == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "workflow log not found"})
		return
	}

	writeJSON(w, http.StatusOK, entry)
}

// HandleGetWorkflow handles GET /api/v1/workflow?id=xxx
func (h *ProgressHandler) HandleGetWorkflow(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	id := r.URL.Query().Get("id")
	uuid := r.URL.Query().Get("uuid")

	var workflow *model.Workflow
	var err error

	if uuid != "" {
		if !validateUUID(w, "uuid", uuid) {
			return
		}
		// Prefer UUID lookup
		if agentID := r.URL.Query().Get("agent_id"); agentID != "" {
			if !validateIdentifier(w, "agent_id", agentID) {
				return
			}
			workflow, err = h.service.GetWorkflowByAttempt(r.Context(), uuid, agentID)
		} else {
			workflow, err = h.service.GetWorkflowByUUID(r.Context(), uuid)
		}
	} else if id != "" {
		if !validateIdentifier(w, "id", id) {
			return
		}
		workflow, err = h.service.GetWorkflow(r.Context(), id)
	} else {
		http.Error(w, "missing workflow id or uuid", http.StatusBadRequest)
		return
	}

	if err != nil {
		http.Error(w, "failed to get workflow", http.StatusInternalServerError)
		return
	}

	if !authorizeQueryWorkflowLookup(w, r, workflow, id, uuid) {
		return
	}
	if workflow == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "workflow not found"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"workflow": workflow})
}

// HandleGetWorkflowTasks handles GET /api/v1/workflow/tasks?id=xxx
func (h *ProgressHandler) HandleGetWorkflowTasks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	id := r.URL.Query().Get("id")
	if id == "" {
		http.Error(w, "missing workflow id", http.StatusBadRequest)
		return
	}
	if !validateIdentifier(w, "id", id) {
		return
	}
	if !h.authorizeQueryWorkflowID(w, r, id) {
		return
	}

	tasks, err := h.service.GetWorkflowTasks(r.Context(), id)
	if err != nil {
		http.Error(w, "failed to get tasks", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"tasks": tasks,
		"total": len(tasks),
	})
}

// HandleArchive handles POST /api/v1/workflow/archive
func (h *ProgressHandler) HandleArchive(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req model.ArchiveResult
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.UUID == "" {
		http.Error(w, "missing uuid", http.StatusBadRequest)
		return
	}
	if !validateUUID(w, "uuid", req.UUID) ||
		!validateIdentifier(w, "agent_id", req.AgentID) ||
		(req.WorkflowID != "" && !validateIdentifier(w, "workflow_id", req.WorkflowID)) {
		return
	}
	if !authorizeTaskToken(w, r, req.UUID, &req.AgentID, &req.WorkflowID) {
		return
	}
	if !validateArchiveResult(w, &req) {
		return
	}

	if err := h.service.MarkArchived(r.Context(), &req); err != nil {
		if errors.Is(err, service.ErrWorkflowNotFound) {
			http.Error(w, "workflow not found", http.StatusNotFound)
			return
		}
		log.Printf("Failed to mark archived for UUID %s: %v", req.UUID, err)
		http.Error(w, "failed to mark archived", http.StatusInternalServerError)
		return
	}

	log.Printf("Workflow archived: UUID=%s, outputs_resolved_key=%s, archived_count=%d", req.UUID, req.OutputsResolvedKey, req.ArchivedCount)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "uuid": req.UUID})
}

func authorizeTaskToken(w http.ResponseWriter, r *http.Request, uuid string, agentID *string, workflowID *string) bool {
	claims, ok := middleware.TaskTokenClaims(r.Context())
	if !ok {
		return true
	}
	if claims.UUID != uuid {
		http.Error(w, "task token uuid mismatch", http.StatusForbidden)
		return false
	}
	if agentID != nil && *agentID == "" {
		*agentID = claims.AgentID
	}
	if agentID != nil && *agentID != claims.AgentID {
		http.Error(w, "task token agent_id mismatch", http.StatusForbidden)
		return false
	}
	if agentID != nil && !validateIdentifier(w, "agent_id", *agentID) {
		return false
	}
	if workflowID != nil && claims.WorkflowID != "" {
		if *workflowID == "" {
			*workflowID = claims.WorkflowID
		}
		if *workflowID != claims.WorkflowID {
			http.Error(w, "task token workflow_id mismatch", http.StatusForbidden)
			return false
		}
		if !validateIdentifier(w, "workflow_id", *workflowID) {
			return false
		}
	}
	return true
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst interface{}) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	switch strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding"))) {
	case "", "identity":
	case "gzip":
		reader, err := gzip.NewReader(r.Body)
		if err != nil {
			http.Error(w, "invalid compressed request body", http.StatusBadRequest)
			return false
		}
		defer reader.Close()
		// Bound both the wire body and decompressed JSON independently.
		r.Body = http.MaxBytesReader(w, reader, maxJSONBodyBytes)
	default:
		http.Error(w, "unsupported content encoding", http.StatusUnsupportedMediaType)
		return false
	}
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(dst); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return false
		}
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return false
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			http.Error(w, "request body must contain a single JSON value", http.StatusBadRequest)
			return false
		}
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return false
		}
		http.Error(w, "invalid trailing request body", http.StatusBadRequest)
		return false
	}
	return true
}

func validateIdentifier(w http.ResponseWriter, field, value string) bool {
	if value == "" {
		return true
	}
	if len(value) > maxIdentifierBytes || !safeIdentifierPattern.MatchString(value) {
		http.Error(w, "invalid "+field, http.StatusBadRequest)
		return false
	}
	return true
}

func validateUUID(w http.ResponseWriter, field, value string) bool {
	if value == "" {
		return true
	}
	if len(value) > maxIdentifierBytes || !standardUUIDPattern.MatchString(value) {
		http.Error(w, "invalid "+field, http.StatusBadRequest)
		return false
	}
	return true
}

func validateWorkflowProgress(w http.ResponseWriter, progress *model.WorkflowProgress) bool {
	if !validWorkflowStatus(progress.Workflow.Status) {
		http.Error(w, "invalid workflow.status", http.StatusBadRequest)
		return false
	}
	if !validateIdentifier(w, "workflow.name", progress.Workflow.Name) {
		return false
	}
	if !validatePathString(w, "workflow.output_dir", progress.Workflow.OutputDir) {
		return false
	}
	if !validateJSONString(w, "workflow.outputs_json", progress.Workflow.OutputsJSON) {
		return false
	}
	if len(progress.Tasks) > maxTasksPerProgress {
		http.Error(w, "too many tasks", http.StatusBadRequest)
		return false
	}
	for i := range progress.Tasks {
		task := &progress.Tasks[i]
		if task.JobName == "" {
			http.Error(w, "missing task.job_name", http.StatusBadRequest)
			return false
		}
		if !validateIdentifier(w, "task.job_name", task.JobName) ||
			!validateIdentifier(w, "task.name", task.Name) {
			return false
		}
		if !validTaskStatus(task.Status) {
			http.Error(w, "invalid task.status", http.StatusBadRequest)
			return false
		}
		if !validatePathString(w, "task.output_dir", task.OutputDir) {
			return false
		}
		if len(task.Stdout) > maxEmbeddedTaskLogBytes || len(task.Stderr) > maxEmbeddedTaskLogBytes {
			http.Error(w, "task log too large", http.StatusBadRequest)
			return false
		}
	}
	return true
}

func validateArchiveResult(w http.ResponseWriter, result *model.ArchiveResult) bool {
	if result.ArchivedCount < 0 || result.ArchivedCount > maxArchivedCount {
		http.Error(w, "invalid archived_count", http.StatusBadRequest)
		return false
	}
	return validateArchiveLocation(w, "archive_base", result.ArchiveBase) &&
		validateArchiveLocation(w, "base_path", result.BasePath) &&
		validateObjectKeyField(w, "outputs_resolved_key", result.OutputsResolvedKey) &&
		validateObjectKeyField(w, "object_prefix", result.ObjectPrefix) &&
		validateObjectKeyField(w, "key_prefix", result.KeyPrefix)
}

func validWorkflowStatus(status model.WorkflowStatus) bool {
	switch status {
	case model.WorkflowStatusRunning, model.WorkflowStatusSuccess, model.WorkflowStatusFailed:
		return true
	default:
		return false
	}
}

func validTaskStatus(status model.TaskStatus) bool {
	switch status {
	case model.TaskStatusPending, model.TaskStatusRunning, model.TaskStatusSuccess, model.TaskStatusFailed:
		return true
	default:
		return false
	}
}

func validateJSONString(w http.ResponseWriter, field string, value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return true
	}
	if len(value) > maxJSONBodyBytes || !json.Valid([]byte(value)) {
		http.Error(w, "invalid "+field, http.StatusBadRequest)
		return false
	}
	return true
}

func validatePathString(w http.ResponseWriter, field string, value string) bool {
	if value == "" {
		return true
	}
	if len(value) > maxPathBytes || strings.ContainsFunc(value, func(r rune) bool {
		return r < 0x20 || r == 0x7f
	}) {
		http.Error(w, "invalid "+field, http.StatusBadRequest)
		return false
	}
	return true
}

func validateArchiveLocation(w http.ResponseWriter, field string, value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return true
	}
	if len(value) > maxPathBytes || hasControlCharacter(value) {
		http.Error(w, "invalid "+field, http.StatusBadRequest)
		return false
	}
	if strings.HasPrefix(value, "//") || strings.HasPrefix(value, `\\`) {
		http.Error(w, "invalid "+field, http.StatusBadRequest)
		return false
	}

	if strings.Contains(value, "://") {
		u, err := url.Parse(value)
		if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			http.Error(w, "invalid "+field, http.StatusBadRequest)
			return false
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https", "s3", "oss", "cos":
		default:
			http.Error(w, "invalid "+field, http.StatusBadRequest)
			return false
		}
		if strings.Contains(u.Path, `\`) || hasUnsafePathSegments(u.EscapedPath(), true) {
			http.Error(w, "invalid "+field, http.StatusBadRequest)
			return false
		}
		return true
	}

	// Without "://", reject URI-like values such as "javascript:alert(1)".
	// Windows drive paths (for local development agents) remain accepted.
	if schemeLikePattern.MatchString(value) && !windowsDrivePathPattern.MatchString(value) {
		http.Error(w, "invalid "+field, http.StatusBadRequest)
		return false
	}
	if hasUnsafePathSegments(value, true) {
		http.Error(w, "invalid "+field, http.StatusBadRequest)
		return false
	}
	return true
}

func validateObjectKeyField(w http.ResponseWriter, field string, value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return true
	}
	if len(value) > maxPathBytes || hasControlCharacter(value) ||
		strings.HasPrefix(value, "/") || strings.HasPrefix(value, `\`) ||
		strings.Contains(value, `\`) || strings.Contains(value, "://") ||
		strings.ContainsAny(value, "?#") || hasUnsafePathSegments(value, false) {
		http.Error(w, "invalid "+field, http.StatusBadRequest)
		return false
	}
	return true
}

func hasControlCharacter(value string) bool {
	return strings.ContainsFunc(value, func(r rune) bool {
		return r < 0x20 || r == 0x7f
	})
}

func hasUnsafePathSegments(value string, allowEmpty bool) bool {
	decoded := strings.ReplaceAll(value, `\`, "/")
	for i := 0; i < 4; i++ {
		next, err := url.PathUnescape(decoded)
		if err != nil {
			return true
		}
		if next == decoded {
			break
		}
		decoded = next
	}
	for _, segment := range strings.Split(decoded, "/") {
		if segment == "" {
			if allowEmpty {
				continue
			}
			return true
		}
		if segment == "." || segment == ".." {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, value interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func authorizeQueryWorkflowLookup(w http.ResponseWriter, r *http.Request, workflow *model.Workflow, requestedID string, requestedUUID string) bool {
	scope, ok := middleware.QueryKeyScope(r.Context())
	if !ok || !scope.Restricted() {
		return true
	}
	if workflow != nil && scope.AllowsWorkflow(workflow.ID, workflow.UUID) {
		return true
	}
	// When a restricted key requests an unscoped identifier, return the same
	// authorization error whether the workflow exists or not. Otherwise callers
	// could enumerate other tenants' workflow IDs by distinguishing 403/404.
	if workflow == nil && scope.AllowsWorkflow(requestedID, requestedUUID) {
		return true
	}
	http.Error(w, "query key scope does not allow this workflow", http.StatusForbidden)
	return false
}

func (h *ProgressHandler) authorizeQueryList(w http.ResponseWriter, r *http.Request) bool {
	scope, ok := middleware.QueryKeyScope(r.Context())
	if !ok || !scope.Restricted() {
		return true
	}
	http.Error(w, "query key scope does not allow listing workflows", http.StatusForbidden)
	return false
}

func (h *ProgressHandler) authorizeQueryWorkflowID(w http.ResponseWriter, r *http.Request, workflowID string) bool {
	scope, ok := middleware.QueryKeyScope(r.Context())
	if !ok || !scope.Restricted() || scope.AllowsWorkflow(workflowID, "") {
		return true
	}

	workflow, err := h.service.GetWorkflow(r.Context(), workflowID)
	if err != nil {
		http.Error(w, "failed to get workflow", http.StatusInternalServerError)
		return false
	}
	if workflow != nil && scope.AllowsWorkflow(workflow.ID, workflow.UUID) {
		return true
	}

	http.Error(w, "query key scope does not allow this workflow", http.StatusForbidden)
	return false
}

// HandleListWorkflows handles GET /api/v1/workflows
func (h *ProgressHandler) HandleListWorkflows(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !h.authorizeQueryList(w, r) {
		return
	}

	limit := defaultWorkflowListLimit
	offset := 0

	// Parse query parameters
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	if limit > maxWorkflowListLimit {
		limit = maxWorkflowListLimit
	}
	if o := r.URL.Query().Get("offset"); o != "" {
		if parsed, err := strconv.Atoi(o); err == nil && parsed >= 0 {
			offset = parsed
		}
	}

	workflows, err := h.service.ListWorkflows(r.Context(), limit, offset)
	if err != nil {
		http.Error(w, "failed to list workflows", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"workflows": workflows,
		"total":     len(workflows),
	})
}
