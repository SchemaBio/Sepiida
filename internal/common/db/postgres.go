package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/SchemaBio/Sepiida/internal/common/model"
	_ "github.com/lib/pq"
)

// PostgreSQL implements Database interface using PostgreSQL
type PostgreSQL struct {
	db *sql.DB
}

// NewPostgreSQL creates a new PostgreSQL database instance
func NewPostgreSQL(cfg Config) (*PostgreSQL, error) {
	connStr := cfg.DSN
	if connStr == "" {
		connStr = postgresURLDSN(cfg)
	}

	db, err := sql.Open("postgres", connStr)
	if err != nil {
		return nil, fmt.Errorf("failed to open postgres database: %w", err)
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)

	// Test connection
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to connect to postgres database: %w", err)
	}

	return &PostgreSQL{db: db}, nil
}

func postgresURLDSN(cfg Config) string {
	host := cfg.Host
	if host == "" {
		host = "localhost"
	}
	port := cfg.Port
	if port <= 0 {
		port = 5432
	}
	user := cfg.User
	if user == "" {
		user = "postgres"
	}

	u := &url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(user, cfg.Password),
		Host:   net.JoinHostPort(host, strconv.Itoa(port)),
		Path:   "/" + cfg.Database,
	}
	if escapedDatabase := url.PathEscape(cfg.Database); escapedDatabase != cfg.Database {
		u.RawPath = "/" + escapedDatabase
	}
	q := u.Query()
	q.Set("sslmode", "disable")
	u.RawQuery = q.Encode()
	return u.String()
}

// Initialize creates tables
func (p *PostgreSQL) Initialize(ctx context.Context) error {
	queries := []string{
		`CREATE TABLE IF NOT EXISTS workflows (
				id TEXT PRIMARY KEY,
				uuid TEXT NOT NULL,
				name TEXT NOT NULL,
				status TEXT NOT NULL,
				start_time TIMESTAMPTZ,
				end_time TIMESTAMPTZ,
				output_dir TEXT,
				outputs_json JSONB,
				agent_id TEXT,
				archived BOOLEAN DEFAULT FALSE,
				archived_at TIMESTAMPTZ,
				archive_base TEXT DEFAULT '',
				base_path TEXT DEFAULT '',
				outputs_resolved_key TEXT DEFAULT '',
				object_prefix TEXT DEFAULT '',
				key_prefix TEXT DEFAULT '',
				archived_count INTEGER DEFAULT 0,
				created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
				updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
			)`,
		`ALTER TABLE workflows ADD COLUMN IF NOT EXISTS archived BOOLEAN DEFAULT FALSE`,
		`ALTER TABLE workflows ADD COLUMN IF NOT EXISTS archived_at TIMESTAMPTZ`,
		// Older Sepiida deployments predate attempt-scoped workflow identity.
		// Add the nullable column before creating the scoped indexes and before
		// any read/write query references it. Existing rows are intentionally
		// left NULL so a later agent callback can claim a legacy row only when
		// its UUID and execution identity are unambiguous.
		`ALTER TABLE workflows ADD COLUMN IF NOT EXISTS agent_id TEXT`,
		`ALTER TABLE workflows ADD COLUMN IF NOT EXISTS archive_base TEXT DEFAULT ''`,
		`ALTER TABLE workflows ADD COLUMN IF NOT EXISTS base_path TEXT DEFAULT ''`,
		`ALTER TABLE workflows ADD COLUMN IF NOT EXISTS outputs_resolved_key TEXT DEFAULT ''`,
		`ALTER TABLE workflows ADD COLUMN IF NOT EXISTS object_prefix TEXT DEFAULT ''`,
		`ALTER TABLE workflows ADD COLUMN IF NOT EXISTS key_prefix TEXT DEFAULT ''`,
		`ALTER TABLE workflows ADD COLUMN IF NOT EXISTS archived_count INTEGER DEFAULT 0`,
		`CREATE INDEX IF NOT EXISTS idx_workflows_uuid ON workflows(uuid)`,
		`CREATE INDEX IF NOT EXISTS idx_workflows_agent_id ON workflows(agent_id)`,
		`CREATE INDEX IF NOT EXISTS idx_workflows_uuid_agent ON workflows(uuid, agent_id, created_at DESC)`,
		`CREATE TABLE IF NOT EXISTS tasks (
				id TEXT PRIMARY KEY,
				workflow_id TEXT NOT NULL,
				uuid TEXT NOT NULL,
				name TEXT NOT NULL,
				job_name TEXT NOT NULL,
				status TEXT NOT NULL,
				start_time TIMESTAMPTZ,
				end_time TIMESTAMPTZ,
				exit_code SMALLINT,
				output_dir TEXT,
				stdout TEXT,
				stderr TEXT,
				created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
				updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
				FOREIGN KEY (workflow_id) REFERENCES workflows(id)
			)`,
		`CREATE INDEX IF NOT EXISTS idx_tasks_uuid ON tasks(uuid)`,
		`CREATE INDEX IF NOT EXISTS idx_tasks_workflow_id ON tasks(workflow_id)`,
		`CREATE TABLE IF NOT EXISTS task_token_revocations (
				jti TEXT PRIMARY KEY,
				expires_at BIGINT NOT NULL,
				created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
			)`,
		`CREATE INDEX IF NOT EXISTS idx_task_token_revocations_expires_at ON task_token_revocations(expires_at)`,
		`CREATE TABLE IF NOT EXISTS agent_sessions (
				uuid TEXT NOT NULL,
				agent_id TEXT NOT NULL,
				workflow_id TEXT NOT NULL DEFAULT '',
				agent_version TEXT NOT NULL DEFAULT '',
				collection_interval_seconds INTEGER NOT NULL DEFAULT 0,
				last_collected_at TIMESTAMPTZ,
				last_progress_push_at TIMESTAMPTZ,
				last_collection_status TEXT NOT NULL DEFAULT 'unknown',
				last_error_code TEXT NOT NULL DEFAULT '',
				created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
				updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
				PRIMARY KEY (uuid, agent_id)
			)`,
		`CREATE INDEX IF NOT EXISTS idx_agent_sessions_attempt ON agent_sessions(uuid, agent_id)`,
		`CREATE TABLE IF NOT EXISTS workflow_logs (
				workflow_id TEXT PRIMARY KEY REFERENCES workflows(id) ON DELETE CASCADE,
				uuid TEXT NOT NULL,
				agent_id TEXT NOT NULL DEFAULT '',
				content TEXT NOT NULL DEFAULT '',
				byte_size BIGINT NOT NULL DEFAULT 0,
				truncated BOOLEAN NOT NULL DEFAULT FALSE,
				created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
				updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
			)`,
		`CREATE INDEX IF NOT EXISTS idx_workflow_logs_uuid ON workflow_logs(uuid, updated_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_workflow_logs_uuid_agent ON workflow_logs(uuid, agent_id, updated_at DESC)`,
	}

	for _, query := range queries {
		if _, err := p.db.ExecContext(ctx, query); err != nil {
			return fmt.Errorf("failed to create table: %w", err)
		}
	}
	return nil
}

// PersistTokenRevocation upserts a JTI and keeps the furthest expiration seen
// for it. Repeated terminal callbacks are therefore harmless.
func (p *PostgreSQL) PersistTokenRevocation(ctx context.Context, jti string, exp int64) error {
	if strings.TrimSpace(jti) == "" {
		return fmt.Errorf("jti is required")
	}
	if exp <= 0 {
		return fmt.Errorf("expiration must be positive")
	}
	_, err := p.db.ExecContext(ctx, `
		INSERT INTO task_token_revocations (jti, expires_at)
		VALUES ($1, $2)
		ON CONFLICT (jti) DO UPDATE SET expires_at = GREATEST(task_token_revocations.expires_at, EXCLUDED.expires_at)`, jti, exp)
	return err
}

func (p *PostgreSQL) IsTaskTokenRevoked(ctx context.Context, jti string, now int64) (bool, error) {
	if strings.TrimSpace(jti) == "" {
		return false, nil
	}
	var exists bool
	err := p.db.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM task_token_revocations
			WHERE jti = $1 AND expires_at >= $2
		)`, jti, now).Scan(&exists)
	return exists, err
}

// UpsertAgentHeartbeat records one collector cycle using the database clock.
func (p *PostgreSQL) UpsertAgentHeartbeat(ctx context.Context, heartbeat *model.AgentHeartbeat) error {
	if heartbeat == nil || strings.TrimSpace(heartbeat.UUID) == "" || strings.TrimSpace(heartbeat.AgentID) == "" {
		return fmt.Errorf("uuid and agent_id are required")
	}
	_, err := p.db.ExecContext(ctx, `
		INSERT INTO agent_sessions
			(uuid, agent_id, workflow_id, agent_version, collection_interval_seconds,
			 last_collected_at, last_collection_status, last_error_code, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, CURRENT_TIMESTAMP, $6, $7, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		ON CONFLICT (uuid, agent_id) DO UPDATE SET
			workflow_id = COALESCE(NULLIF(EXCLUDED.workflow_id, ''), agent_sessions.workflow_id),
			agent_version = COALESCE(NULLIF(EXCLUDED.agent_version, ''), agent_sessions.agent_version),
			collection_interval_seconds = EXCLUDED.collection_interval_seconds,
			last_collected_at = CURRENT_TIMESTAMP,
			last_collection_status = EXCLUDED.last_collection_status,
			last_error_code = EXCLUDED.last_error_code,
			updated_at = CURRENT_TIMESTAMP`,
		heartbeat.UUID, heartbeat.AgentID, heartbeat.WorkflowID, heartbeat.AgentVersion,
		heartbeat.CollectionIntervalSeconds, heartbeat.CollectionStatus, heartbeat.ErrorCode)
	return err
}

// RecordAgentProgressPush uses server receive time and does not refresh the
// separate collection heartbeat timestamp.
func (p *PostgreSQL) RecordAgentProgressPush(ctx context.Context, uuid, agentID, workflowID string) error {
	_, err := p.db.ExecContext(ctx, `
		INSERT INTO agent_sessions (uuid, agent_id, workflow_id, last_progress_push_at, last_collection_status, created_at, updated_at)
		VALUES ($1, $2, $3, CURRENT_TIMESTAMP, 'unknown', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		ON CONFLICT (uuid, agent_id) DO UPDATE SET
			workflow_id = COALESCE(NULLIF(EXCLUDED.workflow_id, ''), agent_sessions.workflow_id),
			last_progress_push_at = CURRENT_TIMESTAMP,
			updated_at = CURRENT_TIMESTAMP`, uuid, agentID, workflowID)
	return err
}

func (p *PostgreSQL) GetAgentSession(ctx context.Context, uuid, agentID string) (*model.AgentSession, error) {
	row := p.db.QueryRowContext(ctx, `
		SELECT uuid, agent_id, workflow_id, agent_version, collection_interval_seconds,
		       last_collected_at, last_progress_push_at, last_collection_status,
		       last_error_code, created_at, updated_at
		FROM agent_sessions WHERE uuid = $1 AND agent_id = $2`, uuid, agentID)
	var session model.AgentSession
	var collectedAt, progressAt sql.NullTime
	if err := row.Scan(&session.UUID, &session.AgentID, &session.WorkflowID, &session.AgentVersion,
		&session.CollectionIntervalSeconds, &collectedAt, &progressAt,
		&session.LastCollectionStatus, &session.LastErrorCode, &session.CreatedAt, &session.UpdatedAt); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	if collectedAt.Valid {
		t := collectedAt.Time.UTC()
		session.LastCollectedAt = &t
	}
	if progressAt.Valid {
		t := progressAt.Time.UTC()
		session.LastProgressPushAt = &t
	}
	session.CreatedAt = session.CreatedAt.UTC()
	session.UpdatedAt = session.UpdatedAt.UTC()
	return &session, nil
}

// Close closes the database connection
func (p *PostgreSQL) Close() error {
	return p.db.Close()
}

// CreateWorkflow creates a new workflow record
func (p *PostgreSQL) CreateWorkflow(ctx context.Context, workflow *model.Workflow) error {
	query := `INSERT INTO workflows (id, uuid, name, status, start_time, end_time, output_dir, outputs_json, agent_id, archived, archived_at, archive_base, base_path, outputs_resolved_key, object_prefix, key_prefix, archived_count, created_at, updated_at)
			  VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19)
			  ON CONFLICT (id) DO UPDATE SET
				uuid=EXCLUDED.uuid,
				name=EXCLUDED.name,
				status=EXCLUDED.status,
				start_time=EXCLUDED.start_time,
				end_time=EXCLUDED.end_time,
				output_dir=EXCLUDED.output_dir,
				outputs_json=COALESCE(EXCLUDED.outputs_json, workflows.outputs_json),
				agent_id=EXCLUDED.agent_id,
				archived=(workflows.archived OR EXCLUDED.archived),
				archived_at=COALESCE(workflows.archived_at, EXCLUDED.archived_at),
				archive_base=CASE WHEN workflows.archived THEN workflows.archive_base ELSE EXCLUDED.archive_base END,
				base_path=CASE WHEN workflows.archived THEN workflows.base_path ELSE EXCLUDED.base_path END,
				outputs_resolved_key=CASE WHEN workflows.archived THEN workflows.outputs_resolved_key ELSE EXCLUDED.outputs_resolved_key END,
				object_prefix=CASE WHEN workflows.archived THEN workflows.object_prefix ELSE EXCLUDED.object_prefix END,
				key_prefix=CASE WHEN workflows.archived THEN workflows.key_prefix ELSE EXCLUDED.key_prefix END,
				archived_count=CASE WHEN workflows.archived THEN workflows.archived_count ELSE EXCLUDED.archived_count END,
				updated_at=EXCLUDED.updated_at
				WHERE workflows.uuid = EXCLUDED.uuid
				  AND (COALESCE(workflows.agent_id, '') = '' OR workflows.agent_id = EXCLUDED.agent_id)`
	now := time.Now().UTC()
	workflow.CreatedAt = now
	workflow.UpdatedAt = now

	result, err := p.db.ExecContext(ctx, query,
		workflow.ID, workflow.UUID, workflow.Name, workflow.Status,
		workflow.StartTime, workflow.EndTime, workflow.OutputDir,
		normalizeJSONB(workflow.OutputsJSON), workflow.AgentID, workflow.Archived, workflow.ArchivedAt,
		workflow.ArchiveBase, workflow.BasePath, workflow.OutputsResolvedKey,
		workflow.ObjectPrefix, workflow.KeyPrefix, workflow.ArchivedCount,
		workflow.CreatedAt, workflow.UpdatedAt)
	if err != nil {
		return err
	}
	if rows, rowsErr := result.RowsAffected(); rowsErr == nil && rows == 0 {
		return fmt.Errorf("workflow execution identity conflict for %s", workflow.ID)
	}
	return nil
}

// UpdateWorkflow updates an existing workflow record
func (p *PostgreSQL) UpdateWorkflow(ctx context.Context, workflow *model.Workflow) error {
	query := `UPDATE workflows SET uuid=$1, name=$2, status=$3, start_time=$4, end_time=$5, output_dir=$6, outputs_json=$7, agent_id=$8, archived=$9, archived_at=$10, archive_base=$11, base_path=$12, outputs_resolved_key=$13, object_prefix=$14, key_prefix=$15, archived_count=$16, updated_at=$17 WHERE id=$18 AND uuid=$19 AND ($20 = '' OR COALESCE(agent_id, '') = '' OR agent_id=$20)`
	workflow.UpdatedAt = time.Now().UTC()

	res, err := p.db.ExecContext(ctx, query,
		workflow.UUID, workflow.Name, workflow.Status, workflow.StartTime, workflow.EndTime,
		workflow.OutputDir, normalizeJSONB(workflow.OutputsJSON), workflow.AgentID, workflow.Archived, workflow.ArchivedAt,
		workflow.ArchiveBase, workflow.BasePath, workflow.OutputsResolvedKey,
		workflow.ObjectPrefix, workflow.KeyPrefix, workflow.ArchivedCount,
		workflow.UpdatedAt, workflow.ID, workflow.UUID, workflow.AgentID)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err == nil && rows == 0 {
		return fmt.Errorf("workflow execution identity conflict for %s", workflow.ID)
	}
	return nil
}

// MarkArchived marks a concrete workflow execution as archived. New agents send
// WorkflowID; UUID fallback is kept for compatibility with older agents.
func (p *PostgreSQL) MarkArchived(ctx context.Context, result *model.ArchiveResult) error {
	now := time.Now().UTC()
	query := `
		UPDATE workflows
		SET archived=$1, archived_at=$2, archive_base=$3, base_path=$4, outputs_resolved_key=$5, object_prefix=$6, key_prefix=$7, archived_count=$8, updated_at=$9,
			agent_id=CASE WHEN COALESCE(agent_id, '')='' THEN $10 ELSE agent_id END
		WHERE id=$11`
	workflowKey := result.WorkflowID
	if workflowKey == "" {
		query = `
			UPDATE workflows
			SET archived=$1, archived_at=$2, archive_base=$3, base_path=$4, outputs_resolved_key=$5, object_prefix=$6, key_prefix=$7, archived_count=$8, updated_at=$9,
				agent_id=CASE WHEN COALESCE(agent_id, '')='' THEN $10 ELSE agent_id END
			WHERE id = (
				SELECT id FROM workflows WHERE uuid=$11 ORDER BY created_at DESC LIMIT 1
			)`
		workflowKey = result.UUID
	}

	res, err := p.db.ExecContext(ctx, query,
		true, now, result.ArchiveBase, result.BasePath, result.OutputsResolvedKey,
		result.ObjectPrefix, result.KeyPrefix, result.ArchivedCount, now, result.AgentID, workflowKey)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err == nil && rows == 0 {
		return sql.ErrNoRows
	}
	return nil
}

const workflowSelectColumns = `id, uuid, name, status, start_time, end_time,
	COALESCE(output_dir, ''), COALESCE(outputs_json::text, ''), COALESCE(agent_id, ''),
	COALESCE(archived, FALSE), archived_at, COALESCE(archive_base, ''), COALESCE(base_path, ''),
	COALESCE(outputs_resolved_key, ''), COALESCE(object_prefix, ''), COALESCE(key_prefix, ''),
	COALESCE(archived_count, 0), created_at, updated_at`

// GetWorkflow retrieves a workflow by ID
func (p *PostgreSQL) GetWorkflow(ctx context.Context, id string) (*model.Workflow, error) {
	query := `SELECT ` + workflowSelectColumns + ` FROM workflows WHERE id=$1`
	row := p.db.QueryRowContext(ctx, query, id)

	workflow := &model.Workflow{}
	err := row.Scan(&workflow.ID, &workflow.UUID, &workflow.Name, &workflow.Status, &workflow.StartTime,
		&workflow.EndTime, &workflow.OutputDir, &workflow.OutputsJSON, &workflow.AgentID,
		&workflow.Archived, &workflow.ArchivedAt, &workflow.ArchiveBase, &workflow.BasePath,
		&workflow.OutputsResolvedKey, &workflow.ObjectPrefix, &workflow.KeyPrefix,
		&workflow.ArchivedCount, &workflow.CreatedAt, &workflow.UpdatedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	normalizeWorkflowTimesUTC(workflow)
	return workflow, nil
}

// GetWorkflowByUUID retrieves a workflow by UUID
func (p *PostgreSQL) GetWorkflowByUUID(ctx context.Context, uuid string) (*model.Workflow, error) {
	query := `SELECT ` + workflowSelectColumns + ` FROM workflows WHERE uuid=$1 ORDER BY created_at DESC LIMIT 1`
	row := p.db.QueryRowContext(ctx, query, uuid)

	workflow := &model.Workflow{}
	err := row.Scan(&workflow.ID, &workflow.UUID, &workflow.Name, &workflow.Status, &workflow.StartTime,
		&workflow.EndTime, &workflow.OutputDir, &workflow.OutputsJSON, &workflow.AgentID,
		&workflow.Archived, &workflow.ArchivedAt, &workflow.ArchiveBase, &workflow.BasePath,
		&workflow.OutputsResolvedKey, &workflow.ObjectPrefix, &workflow.KeyPrefix,
		&workflow.ArchivedCount, &workflow.CreatedAt, &workflow.UpdatedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	normalizeWorkflowTimesUTC(workflow)
	return workflow, nil
}

// ListWorkflowsByUUID returns every execution for a UUID.  It is intentionally
// separate from GetWorkflowByUUID (which returns only the newest row) so
// legacy rows without agent_id can be checked for ambiguity before a callback
// binds them to an execution agent.
func (p *PostgreSQL) ListWorkflowsByUUID(ctx context.Context, uuid string) ([]*model.Workflow, error) {
	query := `SELECT ` + workflowSelectColumns + ` FROM workflows WHERE uuid=$1 ORDER BY created_at DESC, id`
	rows, err := p.db.QueryContext(ctx, query, uuid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var workflows []*model.Workflow
	for rows.Next() {
		workflow := &model.Workflow{}
		if err := rows.Scan(&workflow.ID, &workflow.UUID, &workflow.Name, &workflow.Status, &workflow.StartTime,
			&workflow.EndTime, &workflow.OutputDir, &workflow.OutputsJSON, &workflow.AgentID,
			&workflow.Archived, &workflow.ArchivedAt, &workflow.ArchiveBase, &workflow.BasePath,
			&workflow.OutputsResolvedKey, &workflow.ObjectPrefix, &workflow.KeyPrefix,
			&workflow.ArchivedCount, &workflow.CreatedAt, &workflow.UpdatedAt); err != nil {
			return nil, err
		}
		normalizeWorkflowTimesUTC(workflow)
		workflows = append(workflows, workflow)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return workflows, nil
}

func (p *PostgreSQL) GetWorkflowByAttempt(ctx context.Context, uuid, agentID string) (*model.Workflow, error) {
	query := `SELECT ` + workflowSelectColumns + ` FROM workflows WHERE uuid=$1 AND agent_id=$2 ORDER BY created_at DESC LIMIT 1`
	row := p.db.QueryRowContext(ctx, query, uuid, agentID)

	workflow := &model.Workflow{}
	err := row.Scan(&workflow.ID, &workflow.UUID, &workflow.Name, &workflow.Status, &workflow.StartTime,
		&workflow.EndTime, &workflow.OutputDir, &workflow.OutputsJSON, &workflow.AgentID,
		&workflow.Archived, &workflow.ArchivedAt, &workflow.ArchiveBase, &workflow.BasePath,
		&workflow.OutputsResolvedKey, &workflow.ObjectPrefix, &workflow.KeyPrefix,
		&workflow.ArchivedCount, &workflow.CreatedAt, &workflow.UpdatedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	normalizeWorkflowTimesUTC(workflow)
	return workflow, nil
}

// GetWorkflowsByAgent retrieves workflows by agent ID
func (p *PostgreSQL) GetWorkflowsByAgent(ctx context.Context, agentID string) ([]*model.Workflow, error) {
	query := `SELECT ` + workflowSelectColumns + ` FROM workflows WHERE agent_id=$1 ORDER BY created_at DESC`
	rows, err := p.db.QueryContext(ctx, query, agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var workflows []*model.Workflow
	for rows.Next() {
		workflow := &model.Workflow{}
		err := rows.Scan(&workflow.ID, &workflow.UUID, &workflow.Name, &workflow.Status, &workflow.StartTime,
			&workflow.EndTime, &workflow.OutputDir, &workflow.OutputsJSON, &workflow.AgentID,
			&workflow.Archived, &workflow.ArchivedAt, &workflow.ArchiveBase, &workflow.BasePath,
			&workflow.OutputsResolvedKey, &workflow.ObjectPrefix, &workflow.KeyPrefix,
			&workflow.ArchivedCount, &workflow.CreatedAt, &workflow.UpdatedAt)
		if err != nil {
			return nil, err
		}
		normalizeWorkflowTimesUTC(workflow)
		workflows = append(workflows, workflow)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return workflows, nil
}

// ListWorkflows lists workflows with pagination
func (p *PostgreSQL) ListWorkflows(ctx context.Context, limit, offset int) ([]*model.Workflow, error) {
	query := `SELECT ` + workflowSelectColumns + ` FROM workflows ORDER BY created_at DESC LIMIT $1 OFFSET $2`
	rows, err := p.db.QueryContext(ctx, query, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var workflows []*model.Workflow
	for rows.Next() {
		workflow := &model.Workflow{}
		err := rows.Scan(&workflow.ID, &workflow.UUID, &workflow.Name, &workflow.Status, &workflow.StartTime,
			&workflow.EndTime, &workflow.OutputDir, &workflow.OutputsJSON, &workflow.AgentID,
			&workflow.Archived, &workflow.ArchivedAt, &workflow.ArchiveBase, &workflow.BasePath,
			&workflow.OutputsResolvedKey, &workflow.ObjectPrefix, &workflow.KeyPrefix,
			&workflow.ArchivedCount, &workflow.CreatedAt, &workflow.UpdatedAt)
		if err != nil {
			return nil, err
		}
		normalizeWorkflowTimesUTC(workflow)
		workflows = append(workflows, workflow)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return workflows, nil
}

// CreateTask creates a new task record
func (p *PostgreSQL) CreateTask(ctx context.Context, task *model.Task) error {
	query := `INSERT INTO tasks (id, workflow_id, uuid, name, job_name, status, start_time, end_time, exit_code, output_dir, stdout, stderr, created_at, updated_at)
			  VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
			  ON CONFLICT (id) DO UPDATE SET
				workflow_id=EXCLUDED.workflow_id,
				uuid=EXCLUDED.uuid,
				name=EXCLUDED.name,
				job_name=EXCLUDED.job_name,
				status=EXCLUDED.status,
				start_time=EXCLUDED.start_time,
				end_time=EXCLUDED.end_time,
				exit_code=EXCLUDED.exit_code,
				output_dir=EXCLUDED.output_dir,
				stdout=EXCLUDED.stdout,
				stderr=EXCLUDED.stderr,
				updated_at=EXCLUDED.updated_at`
	now := time.Now().UTC()
	task.CreatedAt = now
	task.UpdatedAt = now
	task.ID = task.GenerateID()

	_, err := p.db.ExecContext(ctx, query,
		task.ID, task.WorkflowID, task.UUID, task.Name, task.JobName, task.Status,
		task.StartTime, task.EndTime, task.ExitCode, task.OutputDir,
		task.Stdout, task.Stderr, task.CreatedAt, task.UpdatedAt)
	return err
}

// UpdateTask updates an existing task record
func (p *PostgreSQL) UpdateTask(ctx context.Context, task *model.Task) error {
	query := `UPDATE tasks SET workflow_id=$1, uuid=$2, name=$3, job_name=$4, status=$5, start_time=$6, end_time=$7, exit_code=$8, output_dir=$9, stdout=$10, stderr=$11, updated_at=$12 WHERE id=$13`
	task.UpdatedAt = time.Now().UTC()
	task.ID = task.GenerateID()

	_, err := p.db.ExecContext(ctx, query,
		task.WorkflowID, task.UUID, task.Name, task.JobName, task.Status,
		task.StartTime, task.EndTime, task.ExitCode, task.OutputDir,
		task.Stdout, task.Stderr, task.UpdatedAt, task.ID)
	return err
}

// GetTask retrieves a task by ID
func (p *PostgreSQL) GetTask(ctx context.Context, id string) (*model.Task, error) {
	query := `SELECT id, workflow_id, uuid, name, job_name, status, start_time, end_time, exit_code, output_dir, stdout, stderr, created_at, updated_at FROM tasks WHERE id=$1`
	row := p.db.QueryRowContext(ctx, query, id)

	task := &model.Task{}
	err := row.Scan(&task.ID, &task.WorkflowID, &task.UUID, &task.Name, &task.JobName, &task.Status,
		&task.StartTime, &task.EndTime, &task.ExitCode, &task.OutputDir,
		&task.Stdout, &task.Stderr, &task.CreatedAt, &task.UpdatedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	normalizeTaskTimesUTC(task)
	return task, nil
}

// GetTasksByWorkflow retrieves tasks by workflow ID
func (p *PostgreSQL) GetTasksByWorkflow(ctx context.Context, workflowID string) ([]*model.Task, error) {
	query := `SELECT id, workflow_id, uuid, name, job_name, status, start_time, end_time, exit_code, output_dir, stdout, stderr, created_at, updated_at FROM tasks WHERE workflow_id=$1 ORDER BY created_at ASC`
	rows, err := p.db.QueryContext(ctx, query, workflowID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var tasks []*model.Task
	for rows.Next() {
		task := &model.Task{}
		err := rows.Scan(&task.ID, &task.WorkflowID, &task.UUID, &task.Name, &task.JobName, &task.Status,
			&task.StartTime, &task.EndTime, &task.ExitCode, &task.OutputDir,
			&task.Stdout, &task.Stderr, &task.CreatedAt, &task.UpdatedAt)
		if err != nil {
			return nil, err
		}
		normalizeTaskTimesUTC(task)
		tasks = append(tasks, task)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tasks, nil
}

// UpsertWorkflowLog stores or replaces the latest workflow.log snapshot for a workflow execution.
func (p *PostgreSQL) UpsertWorkflowLog(ctx context.Context, entry *model.WorkflowLog) error {
	if entry == nil || strings.TrimSpace(entry.WorkflowID) == "" || strings.TrimSpace(entry.UUID) == "" {
		return fmt.Errorf("workflow_id and uuid are required")
	}
	now := time.Now().UTC()
	entry.UpdatedAt = now
	result, err := p.db.ExecContext(ctx, `
		INSERT INTO workflow_logs (workflow_id, uuid, agent_id, content, byte_size, truncated, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $7)
		ON CONFLICT (workflow_id) DO UPDATE SET
			uuid = EXCLUDED.uuid,
			agent_id = COALESCE(NULLIF(EXCLUDED.agent_id, ''), workflow_logs.agent_id),
			content = EXCLUDED.content,
			byte_size = EXCLUDED.byte_size,
			truncated = EXCLUDED.truncated,
			updated_at = EXCLUDED.updated_at
		WHERE workflow_logs.uuid = EXCLUDED.uuid
		  AND (COALESCE(workflow_logs.agent_id, '') = '' OR workflow_logs.agent_id = EXCLUDED.agent_id)`,
		entry.WorkflowID, entry.UUID, entry.AgentID, entry.Content, entry.ByteSize, entry.Truncated, now)
	if err != nil {
		return err
	}
	if rows, rowsErr := result.RowsAffected(); rowsErr == nil && rows == 0 {
		return fmt.Errorf("workflow log execution identity conflict for %s", entry.WorkflowID)
	}
	return nil
}

// GetWorkflowLog retrieves the stored workflow.log snapshot by workflow storage ID.
func (p *PostgreSQL) GetWorkflowLog(ctx context.Context, workflowID string) (*model.WorkflowLog, error) {
	row := p.db.QueryRowContext(ctx, `
		SELECT workflow_id, uuid, COALESCE(agent_id, ''), content, byte_size, truncated, updated_at
		FROM workflow_logs WHERE workflow_id = $1`, workflowID)
	var entry model.WorkflowLog
	if err := row.Scan(&entry.WorkflowID, &entry.UUID, &entry.AgentID, &entry.Content, &entry.ByteSize, &entry.Truncated, &entry.UpdatedAt); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	entry.UpdatedAt = entry.UpdatedAt.UTC()
	return &entry, nil
}

func normalizeTimePtrUTC(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	utc := value.UTC()
	return &utc
}

func normalizeWorkflowTimesUTC(workflow *model.Workflow) {
	if workflow == nil {
		return
	}
	workflow.StartTime = normalizeTimePtrUTC(workflow.StartTime)
	workflow.EndTime = normalizeTimePtrUTC(workflow.EndTime)
	workflow.ArchivedAt = normalizeTimePtrUTC(workflow.ArchivedAt)
	workflow.CreatedAt = workflow.CreatedAt.UTC()
	workflow.UpdatedAt = workflow.UpdatedAt.UTC()
}

func normalizeTaskTimesUTC(task *model.Task) {
	if task == nil {
		return
	}
	task.StartTime = normalizeTimePtrUTC(task.StartTime)
	task.EndTime = normalizeTimePtrUTC(task.EndTime)
	task.CreatedAt = task.CreatedAt.UTC()
	task.UpdatedAt = task.UpdatedAt.UTC()
}

func normalizeJSONB(raw string) interface{} {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if json.Valid([]byte(raw)) {
		return raw
	}
	quoted, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	return string(quoted)
}
