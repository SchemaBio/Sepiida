package collector

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/SchemaBio/Sepiida/internal/agent/parser"
	"github.com/SchemaBio/Sepiida/internal/agent/pathsafe"
	"github.com/SchemaBio/Sepiida/internal/agent/state"
	"github.com/SchemaBio/Sepiida/internal/common/model"
)

// uuidPattern matches standard UUID format: xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx
var uuidPattern = regexp.MustCompile(`^[a-fA-F0-9]{8}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{12}$`)

const (
	maxTaskLogBytes          = 1 << 20  // 1 MiB per stdout/stderr file
	maxWorkflowLogBytes      = 4 << 20  // 4 MiB tail cap for workflow.log
	maxOutputsJSONBytes      = 10 << 20 // 10 MiB for outputs.json
	maxErrorJSONBytes        = 1 << 20  // 1 MiB for the root error.json
	maxResolvedJSONFileBytes = 1 << 20  // 1 MiB per nested JSON manifest
	maxLastPointerBytes      = 4 << 10  // 4 KiB for _LAST file fallback
	maxJSONResolveDepth      = 32
)

// ProgressCollector collects workflow progress from output directories
type ProgressCollector struct {
	parser         *parser.LogParser
	watchDirs      []string
	agentID        string
	stateMgr       *state.StateManager
	archiveEnabled bool
}

// CollectResult represents the result of collection
type CollectResult struct {
	Progress             model.WorkflowProgress
	UUIDDir              string // UUID directory path (where state file is stored)
	ExecutionDir         string // Execution directory path (where workflow.log is)
	NeedPush             bool
	State                *state.WorkflowState // state snapshot to persist only after a successful push
	WorkflowLog          string
	WorkflowLogTruncated bool
	HasWorkflowLog       bool
}

// NewProgressCollector creates a new progress collector
func NewProgressCollector(parser *parser.LogParser, watchDirs []string, agentID string) *ProgressCollector {
	return &ProgressCollector{
		parser:    parser,
		watchDirs: watchDirs,
		agentID:   agentID,
		stateMgr:  state.NewStateManager(),
	}
}

// SetArchiveEnabled controls whether completed workflows should keep being
// returned until MarkArchived succeeds. When archiving is disabled, completed
// workflows should not be re-pushed on every poll solely because Archived=false.
func (c *ProgressCollector) SetArchiveEnabled(enabled bool) {
	c.archiveEnabled = enabled
}

// Collect collects progress from all watched directories
// Returns only workflows that need to be pushed (state changed)
func (c *ProgressCollector) Collect() ([]CollectResult, error) {
	var results []CollectResult
	var err error

	for _, dir := range c.watchDirs {
		results, err = c.collectFromDir(dir, results)
		if err != nil {
			return nil, err
		}
	}

	return results, nil
}

// collectFromDir collects progress from a specific directory
// The directory is expected to contain UUID directories
func (c *ProgressCollector) collectFromDir(dir string, results []CollectResult) ([]CollectResult, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return results, nil
		}
		return nil, err
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		// Validate UUID format
		uuid := entry.Name()
		if !isValidUUID(uuid) {
			continue // Skip non-UUID directories
		}

		uuidDir := filepath.Join(dir, uuid)
		info, err := os.Lstat(uuidDir)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			continue
		}

		// Check if _LAST symlink exists
		lastSymlink := filepath.Join(uuidDir, "_LAST")
		executionDir, err := resolveSymlink(lastSymlink, uuidDir)
		if err != nil {
			// No _LAST symlink, skip this UUID
			continue
		}

		// Find the workflow.log in the execution directory
		logFile := filepath.Join(executionDir, "workflow.log")
		logFileInfo, err := os.Stat(logFile)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			continue
		}

		// Parse log file
		workflow, tasks, err := c.parser.ParseLogFile(logFile)
		if err != nil || workflow == nil {
			continue
		}
		// MiniWDL writes this terminal marker in the concrete execution directory.
		// Check every poll, even when workflow.log has not changed; never inspect
		// a previous execution or a child task's error.json here.
		applyWorkflowError(executionDir, workflow)

		// Set UUID for workflow
		workflow.UUID = uuid

		// Read stdout/stderr for each task
		for i, task := range tasks {
			task.UUID = uuid
			if task.OutputDir != "" {
				stdout, stderr := readTaskLogs(task.OutputDir, executionDir)
				tasks[i].Stdout = stdout
				tasks[i].Stderr = stderr
			}
		}

		// Load previous state to check if outputs need resolving
		prevState, _ := c.stateMgr.LoadState(uuidDir)

		sameExecution := prevState != nil && prevState.ExecutionDir == executionDir && prevState.WorkflowID == workflow.ID

		// Read outputs.json if workflow is done and this concrete execution has
		// not pushed outputs yet. A UUID can point _LAST at a new execution.
		if workflow.Status == model.WorkflowStatusSuccess && (!sameExecution || !prevState.OutputsPushed) {
			outputsFile := filepath.Join(executionDir, "outputs.json")
			if resolved, err := resolveOutputsJSON(outputsFile, executionDir); err == nil {
				workflow.OutputsJSON = resolved
			}
		}

		// Check if state has changed
		needPush, newState := c.stateMgr.HasStateChanged(uuidDir, uuid, executionDir, workflow, tasks, logFileInfo, c.archiveEnabled)

		progress := model.WorkflowProgress{
			AgentID:  c.agentID,
			UUID:     uuid,
			Workflow: *workflow,
			Tasks:    tasks,
		}

		result := CollectResult{
			Progress:     progress,
			UUIDDir:      uuidDir,
			ExecutionDir: executionDir,
			NeedPush:     needPush,
			State:        newState,
		}

		// Only add to results if needs push
		if needPush {
			if newState == nil || !newState.LogPushed {
				if content, truncated, readErr := readWorkflowLogTail(executionDir, maxWorkflowLogBytes); readErr == nil {
					result.WorkflowLog = content
					result.WorkflowLogTruncated = truncated
					result.HasWorkflowLog = true
				}
			}
			results = append(results, result)
		}
	}

	return results, nil
}

func applyWorkflowError(executionDir string, workflow *model.Workflow) {
	path := filepath.Join(executionDir, "error.json")
	data, err := readRegularFileWithin(executionDir, path, maxErrorJSONBytes)
	if err != nil {
		return
	}
	var failure struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(data, &failure) != nil || strings.TrimSpace(failure.Error) == "" {
		return
	}
	workflow.Status = model.WorkflowStatusFailed
	if info, err := os.Stat(path); err == nil {
		finished := info.ModTime().UTC()
		workflow.EndTime = &finished
	}
}

// isValidUUID checks if the string is a valid UUID format
func isValidUUID(s string) bool {
	return uuidPattern.MatchString(s)
}

// resolveSymlink resolves a _LAST link, directory, or file pointer to a
// concrete execution directory that must stay inside rootDir.
func resolveSymlink(symlinkPath string, rootDir string) (string, error) {
	info, err := os.Lstat(symlinkPath)
	if err != nil {
		return "", err
	}

	target := symlinkPath
	if info.Mode()&os.ModeSymlink != 0 {
		target, err = os.Readlink(symlinkPath)
		if err != nil {
			return "", err
		}
	} else if !info.IsDir() {
		data, err := readRegularFileWithin(rootDir, symlinkPath, maxLastPointerBytes)
		if err != nil {
			return "", err
		}
		target = strings.TrimSpace(string(data))
		if target == "" {
			return "", fmt.Errorf("_LAST file is empty")
		}
	}

	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(symlinkPath), target)
	}

	executionDir, err := pathsafe.ResolveExistingWithin(rootDir, target)
	if err != nil {
		return "", err
	}
	if info, err := os.Stat(executionDir); err != nil || !info.IsDir() {
		if err != nil {
			return "", err
		}
		return "", fmt.Errorf("_LAST target is not a directory")
	}
	return executionDir, nil
}

// MarkOutputsPushed marks that outputs.json has been successfully pushed
func (c *ProgressCollector) MarkOutputsPushed(uuidDir string) error {
	return c.stateMgr.MarkOutputsPushed(uuidDir)
}

// SaveState persists a collected state snapshot after its corresponding server
// update succeeds. Failed pushes intentionally leave the previous state in
// place so the next polling cycle retries the update instead of dropping it.
func (c *ProgressCollector) SaveState(uuidDir string, workflowState *state.WorkflowState) error {
	if workflowState == nil {
		return nil
	}
	return c.stateMgr.SaveState(uuidDir, workflowState)
}

// LoadState loads the workflow state for a UUID directory.
func (c *ProgressCollector) LoadState(uuidDir string) (*state.WorkflowState, error) {
	return c.stateMgr.LoadState(uuidDir)
}

// MarkArchived marks that the workflow has been archived.
func (c *ProgressCollector) MarkArchived(uuidDir string) error {
	return c.stateMgr.MarkArchived(uuidDir)
}

// readTaskLogs reads stdout and stderr from task directory.
func readTaskLogs(dir string, executionDir string) (string, string) {
	var stdout, stderr string

	taskDir, err := pathsafe.ResolveExistingWithin(executionDir, dir)
	if err != nil {
		return stdout, stderr
	}

	if data, err := readRegularFileWithin(taskDir, "stdout.txt", maxTaskLogBytes); err == nil {
		stdout = string(data)
	}

	if data, err := readRegularFileWithin(taskDir, "stderr.txt", maxTaskLogBytes); err == nil {
		stderr = string(data)
	}

	return stdout, stderr
}

// readWorkflowLogTail reads workflow.log inside executionDir, keeping at most
// the trailing maxBytes (aligned to a line and UTF-8 boundary when truncated).
func readWorkflowLogTail(executionDir string, maxBytes int64) (string, bool, error) {
	realPath, err := pathsafe.ResolveExistingWithin(executionDir, "workflow.log")
	if err != nil {
		return "", false, err
	}
	info, err := os.Lstat(realPath)
	if err != nil {
		return "", false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", false, fmt.Errorf("refusing to follow symlink: %s", realPath)
	}
	if !info.Mode().IsRegular() {
		return "", false, fmt.Errorf("not a regular file: %s", realPath)
	}

	f, err := pathsafe.OpenRegular(realPath)
	if err != nil {
		return "", false, err
	}
	defer f.Close()

	truncated := false
	size := info.Size()
	if maxBytes > 0 && size > maxBytes {
		if _, err := f.Seek(size-maxBytes, io.SeekStart); err != nil {
			return "", false, err
		}
		truncated = true
	}

	limit := maxBytes
	if limit <= 0 {
		limit = size
	}
	data, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return "", false, err
	}
	if truncated {
		if nl := bytes.IndexByte(data, '\n'); nl >= 0 && nl+1 < len(data) {
			data = data[nl+1:]
		}
		for len(data) > 0 && !utf8.RuneStart(data[0]) {
			data = data[1:]
		}
	}
	data = bytes.ReplaceAll(data, []byte{0}, nil)
	return string(data), truncated, nil
}

// resolveOutputsJSON reads outputs.json and recursively resolves file path values.
// If a value is an absolute path to an existing file whose content is valid JSON,
// the value is replaced with the parsed JSON content. This handles the case where
// outputs.json points to a tmp file that contains the actual output manifest.
func resolveOutputsJSON(outputsPath string, executionDir string) (string, error) {
	outputsRealPath, err := pathsafe.ResolveExistingWithin(executionDir, outputsPath)
	if err != nil {
		return "", err
	}

	data, err := readRegularFile(outputsRealPath, maxOutputsJSONBytes)
	if err != nil {
		return "", err
	}

	resolved, changed := resolveJSONValues(data, executionDir)
	if !changed {
		return string(data), nil
	}

	// Marshal back to get a clean JSON string
	out, err := json.Marshal(resolved)
	if err != nil {
		return string(data), nil
	}
	return string(out), nil
}

// resolveJSONValues walks a parsed JSON structure and replaces any string value
// that is a file path pointing to a JSON file with the parsed content of that file.
// Returns the resolved value and whether any substitution was made.
func resolveJSONValues(data []byte, executionDir string) (interface{}, bool) {
	var raw interface{}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, false
	}

	return resolveValue(raw, executionDir, 0, make(map[string]struct{}))
}

// resolveValue recursively resolves a JSON value.
func resolveValue(v interface{}, executionDir string, depth int, seen map[string]struct{}) (interface{}, bool) {
	if depth > maxJSONResolveDepth {
		return v, false
	}
	switch val := v.(type) {
	case string:
		return resolveString(val, executionDir, depth, seen)
	case map[string]interface{}:
		changed := false
		for k, child := range val {
			resolved, childChanged := resolveValue(child, executionDir, depth+1, seen)
			if childChanged {
				val[k] = resolved
				changed = true
			}
		}
		return val, changed
	case []interface{}:
		changed := false
		for i, child := range val {
			resolved, childChanged := resolveValue(child, executionDir, depth+1, seen)
			if childChanged {
				val[i] = resolved
				changed = true
			}
		}
		return val, changed
	default:
		return v, false
	}
}

// resolveString checks if a string is a file path and resolves it.
// For all file paths: symlinks are resolved to real paths.
// For JSON files: content is parsed and recursively resolved.
func resolveString(s string, executionDir string, depth int, seen map[string]struct{}) (interface{}, bool) {
	if !pathsafe.IsAbsoluteLocalPath(s) {
		return s, false
	}

	realPath, err := pathsafe.ResolveExistingWithin(executionDir, s)
	if err != nil {
		return s, false
	}

	info, err := os.Stat(realPath)
	if err != nil || info.IsDir() {
		// Path resolved but not a file — return resolved path if it changed
		if realPath != filepath.Clean(s) {
			return realPath, true
		}
		return s, false
	}

	// Try reading as JSON for recursive resolution
	data, err := readRegularFile(realPath, maxResolvedJSONFileBytes)
	if err != nil {
		// Can't read, but still return resolved path if symlink changed
		if realPath != filepath.Clean(s) {
			return realPath, true
		}
		return s, false
	}

	var parsed interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		// Not JSON — return resolved path if symlink changed
		if realPath != filepath.Clean(s) {
			log.Printf("Resolved symlink: %s -> %s", s, realPath)
			return realPath, true
		}
		return s, false
	}

	// JSON file — recursively resolve its contents
	if _, ok := seen[realPath]; ok {
		if realPath != filepath.Clean(s) {
			return realPath, true
		}
		return s, false
	}
	seen[realPath] = struct{}{}
	defer delete(seen, realPath)

	resolved, _ := resolveValue(parsed, executionDir, depth+1, seen)
	log.Printf("Resolved outputs reference: %s -> %s", s, realPath)
	return resolved, true
}

func readRegularFileWithin(root, candidate string, maxBytes int64) ([]byte, error) {
	realPath, err := pathsafe.ResolveExistingWithin(root, candidate)
	if err != nil {
		return nil, err
	}
	return readRegularFile(realPath, maxBytes)
}

func readRegularFile(path string, maxBytes int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing to follow symlink: %s", path)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file: %s", path)
	}
	if maxBytes > 0 && info.Size() > maxBytes {
		return nil, fmt.Errorf("file too large: %s", path)
	}

	f, err := pathsafe.OpenRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	limit := maxBytes
	if limit <= 0 {
		limit = info.Size()
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file too large: %s", path)
	}
	return data, nil
}
