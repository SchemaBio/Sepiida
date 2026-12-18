package sender

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/SchemaBio/Sepiida/internal/agent/callback"
	"github.com/SchemaBio/Sepiida/internal/common/model"
	"github.com/SchemaBio/Sepiida/internal/common/tasktoken"
)

const defaultHTTPTimeout = 30 * time.Second
const maxErrorBodyBytes = 4 << 10

// HTTPSender sends progress data to server via HTTP
type HTTPSender struct {
	serverURL       string
	apiKey          string
	agentID         string
	taskToken       string
	taskTokenSecret string
	nodeSecret      string
	client          *http.Client
}

// NewHTTPSender creates a new HTTP sender
func NewHTTPSender(serverURL, apiKey, agentID string) *HTTPSender {
	return newHTTPSender(serverURL, apiKey, agentID, callback.DirectClient())
}

func newHTTPSender(serverURL, apiKey, agentID string, route *callback.Client) *HTTPSender {
	if route == nil {
		route = callback.DirectClient()
	}
	return &HTTPSender{
		serverURL: serverURL,
		apiKey:    apiKey,
		agentID:   agentID,
		client: &http.Client{
			Timeout:   defaultHTTPTimeout,
			Transport: route,
			// Callbacks must reach the configured API directly. Redirects can
			// otherwise forward the node secret or turn a POST into a GET.
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// NewHTTPSenderWithTaskToken creates a sender that signs each write request with a per-task token.
func NewHTTPSenderWithTaskToken(serverURL, apiKey, agentID, taskTokenSecret string) *HTTPSender {
	s := NewHTTPSender(serverURL, apiKey, agentID)
	s.taskTokenSecret = taskTokenSecret
	return s
}

// NewHTTPSenderWithTaskCredential creates a sender that prefers a pre-issued
// task token and only falls back to signing locally when a legacy shared secret
// is explicitly configured. Production agents should receive taskToken rather
// than the signing secret.
func NewHTTPSenderWithTaskCredential(serverURL, apiKey, agentID, taskToken, taskTokenSecret string) *HTTPSender {
	s := NewHTTPSender(serverURL, apiKey, agentID)
	s.taskToken = strings.TrimSpace(taskToken)
	s.taskTokenSecret = taskTokenSecret
	return s
}

// NewHTTPSenderWithTaskCredentialAndRoute configures a sender to share the
// agent's private-first callback route with archive credential renewal.
func NewHTTPSenderWithTaskCredentialAndRoute(serverURL, apiKey, agentID, taskToken, taskTokenSecret string, route *callback.Client) *HTTPSender {
	s := newHTTPSender(serverURL, apiKey, agentID, route)
	s.taskToken = strings.TrimSpace(taskToken)
	s.taskTokenSecret = taskTokenSecret
	return s
}

// SetNodeSecret configures an edge bypass secret sent via the x-node-secret header.
func (s *HTTPSender) SetNodeSecret(secret string) {
	s.nodeSecret = strings.TrimSpace(secret)
}

// NodeSecret returns the configured edge bypass secret.
func (s *HTTPSender) NodeSecret() string {
	return s.nodeSecret
}

// SendProgress sends workflow progress to server
func (s *HTTPSender) SendProgress(progress *model.WorkflowProgress) error {
	endpoint, err := s.endpoint("/api/v1/progress")
	if err != nil {
		return err
	}

	body, compressed, err := marshalMaybeGzip(progress)
	if err != nil {
		return fmt.Errorf("failed to marshal progress: %w", err)
	}

	req, err := http.NewRequest("POST", endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	if compressed {
		req.Header.Set("Content-Encoding", "gzip")
	}
	if err := s.authorize(req, progress.UUID, progress.Workflow.ID); err != nil {
		return err
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return responseError(resp)
	}

	return nil
}

// SendHeartbeat reports collector liveness independently of progress changes.
func (s *HTTPSender) SendHeartbeat(heartbeat *model.AgentHeartbeat) error {
	endpoint, err := s.endpoint("/api/v1/agent/heartbeat")
	if err != nil {
		return err
	}
	body, err := json.Marshal(heartbeat)
	if err != nil {
		return fmt.Errorf("failed to marshal agent heartbeat: %w", err)
	}
	req, err := http.NewRequest("POST", endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("failed to create agent heartbeat request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if err := s.authorize(req, heartbeat.UUID, heartbeat.WorkflowID); err != nil {
		return err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send agent heartbeat: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return responseError(resp)
	}
	return nil
}

// NotifyArchived notifies the server that a workflow's outputs have been archived.
func (s *HTTPSender) NotifyArchived(result *model.ArchiveResult) error {
	endpoint, err := s.endpoint("/api/v1/workflow/archive")
	if err != nil {
		return err
	}
	if result.AgentID == "" {
		result.AgentID = s.agentID
	}

	body, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("failed to marshal archive notification: %w", err)
	}

	req, err := http.NewRequest("POST", endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	if err := s.authorize(req, result.UUID, result.WorkflowID); err != nil {
		return err
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return responseError(resp)
	}

	return nil
}

// SendOutput sends workflow output to server (with UUID)
func (s *HTTPSender) SendOutput(uuid string, workflowID string, outputsJSON string) error {
	endpoint, err := s.endpoint("/api/v1/workflow/output")
	if err != nil {
		return err
	}

	reqBody := model.WorkflowOutputRequest{
		UUID:        uuid,
		WorkflowID:  workflowID,
		AgentID:     s.agentID,
		OutputsJSON: outputsJSON,
	}

	body, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("failed to marshal output: %w", err)
	}

	req, err := http.NewRequest("POST", endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	if err := s.authorize(req, uuid, workflowID); err != nil {
		return err
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return responseError(resp)
	}

	return nil
}

// SendWorkflowLog uploads a workflow.log snapshot to the server.
func (s *HTTPSender) SendWorkflowLog(logReq *model.WorkflowLogRequest) error {
	if logReq == nil {
		return fmt.Errorf("workflow log request is required")
	}
	endpoint, err := s.endpoint("/api/v1/workflow/log")
	if err != nil {
		return err
	}
	payload := *logReq
	if payload.AgentID == "" {
		payload.AgentID = s.agentID
	}

	body, compressed, err := marshalMaybeGzip(&payload)
	if err != nil {
		return fmt.Errorf("failed to marshal workflow log: %w", err)
	}

	req, err := http.NewRequest("POST", endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("failed to create workflow log request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if compressed {
		req.Header.Set("Content-Encoding", "gzip")
	}
	if err := s.authorize(req, payload.UUID, payload.WorkflowID); err != nil {
		return err
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send workflow log request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return responseError(resp)
	}
	return nil
}

func marshalMaybeGzip(v interface{}) ([]byte, bool, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return nil, false, err
	}
	// Large embedded logs can stall public callbacks. Compress them without
	// dropping content or acknowledging only part of a report.
	if len(body) >= 32<<10 {
		var buf bytes.Buffer
		writer := gzip.NewWriter(&buf)
		if _, err := writer.Write(body); err != nil {
			return nil, false, err
		}
		if err := writer.Close(); err != nil {
			return nil, false, err
		}
		if buf.Len() < len(body) {
			return buf.Bytes(), true, nil
		}
	}
	return body, false, nil
}

func (s *HTTPSender) authorize(req *http.Request, uuid string, workflowID string) error {
	if s.nodeSecret != "" {
		req.Header.Set("x-node-secret", s.nodeSecret)
	}
	token := s.apiKey
	if s.taskToken != "" {
		token = s.taskToken
	} else if s.taskTokenSecret != "" {
		var err error
		token, err = tasktoken.GenerateForWorkflow(s.taskTokenSecret, uuid, s.agentID, workflowID, 24*time.Hour)
		if err != nil {
			return fmt.Errorf("failed to generate task token: %w", err)
		}
	}
	if strings.TrimSpace(token) == "" {
		return fmt.Errorf("authentication token is required")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return nil
}

func (s *HTTPSender) endpoint(apiPath string) (string, error) {
	rawBase := strings.TrimSpace(s.serverURL)
	if rawBase == "" ||
		strings.HasPrefix(rawBase, "//") ||
		strings.HasPrefix(rawBase, `\\`) ||
		strings.Contains(rawBase, `\`) ||
		strings.ContainsFunc(rawBase, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "", fmt.Errorf("invalid server URL %q", s.serverURL)
	}
	if !strings.HasPrefix(apiPath, "/") ||
		strings.HasPrefix(apiPath, "//") ||
		strings.Contains(apiPath, `\`) ||
		strings.ContainsFunc(apiPath, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "", fmt.Errorf("invalid API path %q", apiPath)
	}

	base, err := url.Parse(rawBase)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return "", fmt.Errorf("invalid server URL %q", s.serverURL)
	}
	if base.Scheme != "http" && base.Scheme != "https" {
		return "", fmt.Errorf("unsupported server URL scheme %q", base.Scheme)
	}
	if base.User != nil {
		return "", fmt.Errorf("server URL must not include username or password")
	}

	base.Path = strings.TrimRight(base.Path, "/") + apiPath
	base.RawPath = ""
	base.RawQuery = ""
	base.Fragment = ""
	return base.String(), nil
}

func responseError(resp *http.Response) error {
	if ray := resp.Header.Get("CF-Ray"); ray != "" {
		return fmt.Errorf("server returned error: %d (CF-Ray=%q) - %s", resp.StatusCode, ray, readErrorBody(resp.Body))
	}
	return fmt.Errorf("server returned error: %d - %s", resp.StatusCode, readErrorBody(resp.Body))
}

func readErrorBody(r io.Reader) []byte {
	data, err := io.ReadAll(io.LimitReader(r, maxErrorBodyBytes+1))
	if err != nil {
		return nil
	}
	if len(data) > maxErrorBodyBytes {
		return append(data[:maxErrorBodyBytes], []byte("...")...)
	}
	return data
}
