package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/SchemaBio/Sepiida/internal/agent/archiver"
	"github.com/SchemaBio/Sepiida/internal/agent/callback"
	"github.com/SchemaBio/Sepiida/internal/agent/collector"
	"github.com/SchemaBio/Sepiida/internal/agent/parser"
	"github.com/SchemaBio/Sepiida/internal/agent/sender"
	"github.com/SchemaBio/Sepiida/internal/agent/state"
	"github.com/SchemaBio/Sepiida/internal/common/model"
)

type progressCollector interface {
	Collect() ([]collector.CollectResult, error)
	SaveState(string, *state.WorkflowState) error
	MarkOutputsPushed(string) error
	MarkArchived(string) error
}

type progressSender interface {
	SendProgress(*model.WorkflowProgress) error
	SendOutput(string, string, string) error
	NotifyArchived(*model.ArchiveResult) error
}

type workflowArchiver interface {
	ArchiveWorkflowWithPrefix(context.Context, string, string, string, string) (*model.ArchiveResult, error)
}

func main() {
	// Command line flags
	showVersion := flag.Bool("version", false, "print agent build version and exit")
	showCapabilities := flag.Bool("capabilities", false, "print supported machine-readable capability names and exit")
	nodeCallback := flag.Bool("node-callback", false, "post one node callback from stdin and exit")
	nodeCallbackURL := flag.String("node-callback-url", "", "node callback HTTPS URL")
	nodeCallbackStateFile := flag.String("node-callback-state-file", "/run/schemabio-node-callback-route.json", "node callback route state file")
	serverURL := flag.String("s", defaultServerURL(), "server URL; env: SEPIIDA_SERVER_URL")
	privateAddr := flag.String("private-addr", os.Getenv("SEPIIDA_PRIVATE_ADDR"), "private HTTPS callback address (RFC1918 IPv4:port); env: SEPIIDA_PRIVATE_ADDR")
	credentialsPrivateAddr := flag.String("credentials-private-addr", os.Getenv("CVM_NODE_PRIVATE_ADDR"), "private HTTPS credential callback address (RFC1918 IPv4:port); env: CVM_NODE_PRIVATE_ADDR")
	apiKey := flag.String("key", os.Getenv("SEPIIDA_AGENT_KEY"), "API key for authentication; env: SEPIIDA_AGENT_KEY")
	agentID := flag.String("id", firstNonEmptyEnv("SEPIIDA_AGENT_ID", "HOSTNAME"), "agent identifier; env: SEPIIDA_AGENT_ID")
	interval := flag.Int("i", parsePositiveIntEnv("SEPIIDA_AGENT_INTERVAL", 60), "poll interval in seconds; env: SEPIIDA_AGENT_INTERVAL")
	watchDirs := flag.String("w", os.Getenv("SEPIIDA_WATCH_DIRS"), "watch directories (comma separated, should contain UUID directories); env: SEPIIDA_WATCH_DIRS")
	archivePath := flag.String("archive", os.Getenv("SEPIIDA_ARCHIVE_URL"), "archive destination (local path, s3://, oss://, cos://, or http(s)://minio); env: SEPIIDA_ARCHIVE_URL")
	archiveKeyID := flag.String("archive-key-id", os.Getenv("SEPIIDA_ARCHIVE_KEY_ID"), "access key ID for object storage (overrides provider env vars); env: SEPIIDA_ARCHIVE_KEY_ID")
	archiveKeySecret := flag.String("archive-key-secret", os.Getenv("SEPIIDA_ARCHIVE_KEY_SECRET"), "secret access key for object storage (overrides provider env vars); env: SEPIIDA_ARCHIVE_KEY_SECRET")
	archiveTimeout := flag.Duration("archive-timeout", defaultArchiveTimeout(), "archive timeout (for example 30m or 2h; env SEPIIDA_ARCHIVE_TIMEOUT)")
	archivePrefix := flag.String("archive-prefix", os.Getenv("SEPIIDA_ARCHIVE_PREFIX"), "object-storage prefix for this execution attempt (standard UUID); env: SEPIIDA_ARCHIVE_PREFIX")
	taskToken := flag.String("task-token", os.Getenv("SEPIIDA_TASK_TOKEN"), "pre-issued per-task write token; env: SEPIIDA_TASK_TOKEN")
	taskUUID := flag.String("task-uuid", os.Getenv("SEPIIDA_TASK_UUID"), "task UUID used for collection heartbeat; env: SEPIIDA_TASK_UUID")
	nodeSecret := flag.String("node-secret", firstNonEmptyEnv("SEPIIDA_NODE_SECRET", "CVM_NODE_SECRET"), "secret header for Cloudflare/edge bypass; env: SEPIIDA_NODE_SECRET")
	flag.Parse()
	if *showVersion {
		fmt.Println(agentVersion())
		return
	}
	if *showCapabilities {
		fmt.Println("private-callback-fallback-v1")
		fmt.Println("agent-heartbeat-v1")
		return
	}
	if *nodeCallback {
		os.Exit(runNodeCallback(*nodeCallbackURL, *privateAddr, *nodeCallbackStateFile))
	}

	// Parse watch directories
	dirs := parseWatchDirs(*watchDirs)
	if len(dirs) == 0 {
		dirs = []string{"./output"}
		log.Println("Warning: using default watch directory ./output. Please specify -w for production use.")
	}

	// Validate authentication configuration
	if *agentID == "" {
		*agentID = "agent-001"
	}
	if *serverURL == "" {
		*serverURL = "http://localhost:9090"
	}
	if strings.TrimSpace(*privateAddr) != "" {
		if err := callback.ValidatePrivateAddress(*privateAddr); err != nil {
			log.Fatalf("invalid private callback address: %v", err)
		}
		server, err := url.Parse(*serverURL)
		if err != nil || !strings.EqualFold(server.Scheme, "https") || server.Host == "" {
			log.Fatal("private callback routing requires an HTTPS server URL")
		}
	}
	if strings.TrimSpace(*credentialsPrivateAddr) != "" {
		if err := callback.ValidatePrivateAddress(*credentialsPrivateAddr); err != nil {
			log.Fatalf("invalid private credential callback address: %v", err)
		}
		if credentialsURL := strings.TrimSpace(os.Getenv("SEPIIDA_CREDENTIALS_URL")); credentialsURL != "" {
			credentials, err := url.Parse(credentialsURL)
			if err != nil || !strings.EqualFold(credentials.Scheme, "https") || credentials.Host == "" {
				log.Fatal("private credential callback routing requires an HTTPS credential URL")
			}
		}
	}
	if err := validateAgentCredentials(*apiKey, *taskToken); err != nil {
		log.Fatal(err)
	}
	if err := archiver.ValidateArchivePrefix(*archivePrefix); err != nil {
		log.Fatalf("invalid archive prefix: %v", err)
	}
	if *interval <= 0 {
		log.Fatal("Error: -i poll interval must be greater than 0 seconds.")
	}

	// Parse poll interval
	pollInterval := time.Duration(*interval) * time.Second

	log.Printf("Starting Sepiida Agent: %s (%s)", *agentID, agentVersion())
	log.Printf("Server URL: %s", redactURLForLog(*serverURL))
	log.Printf("Poll Interval: %v", pollInterval)
	log.Printf("Watch Dirs: %v", dirs)
	if *taskToken != "" {
		log.Printf("Authentication: pre-issued task token")
	} else {
		log.Printf("Authentication: static agent key")
	}
	if strings.TrimSpace(*nodeSecret) != "" {
		log.Printf("Edge Node Secret: configured")
	}
	route, err := callback.NewClient(*privateAddr)
	if err != nil {
		log.Fatalf("configure private callback route: %v", err)
	}
	credentialsRoute, err := callback.NewClient(*credentialsPrivateAddr)
	if err != nil {
		log.Fatalf("configure private credential callback route: %v", err)
	}
	if route.PrivateAddress() != "" {
		log.Printf("Private callback route: configured")
	}
	if credentialsRoute.PrivateAddress() != "" {
		log.Printf("Private credential callback route: configured")
	}

	// Create components
	logParser := parser.NewLogParser()
	progressCollector := collector.NewProgressCollector(logParser, dirs, *agentID)
	httpSender := sender.NewHTTPSenderWithTaskCredentialAndRoute(*serverURL, *apiKey, *agentID, *taskToken, "", route)
	if strings.TrimSpace(*nodeSecret) != "" {
		httpSender.SetNodeSecret(*nodeSecret)
	}

	// Create archiver if archive path is specified
	var arch *archiver.Archiver
	if *archivePath != "" {
		var err error
		nodeCredentials := archiver.NodeCredentialsFromEnv()
		nodeCredentials.TaskToken = *taskToken
		nodeCredentials.NodeSecret = *nodeSecret
		nodeCredentials.PrivateAddr = *credentialsPrivateAddr
		nodeCredentials.CallbackClient = credentialsRoute
		arch, err = archiver.NewFromPathWithNodeCredentials(*archivePath, *archiveKeyID, *archiveKeySecret, nodeCredentials)
		if err != nil {
			log.Fatalf("Failed to initialize archiver: %v", err)
		}
		defer arch.Close()
		log.Printf("Archive destination: %s", redactURLForLog(*archivePath))
		log.Printf("Archive timeout: %v", *archiveTimeout)
	}
	progressCollector.SetArchiveEnabled(arch != nil)
	// Keep a genuinely nil interface when archiving is disabled.  Passing a
	// typed nil *archiver.Archiver directly to runCollection would make the
	// interface non-nil and cause the collection loop to call through it.
	workflowArch := workflowArchiverFor(arch)

	// Start polling loop
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	// Run first collection immediately
	var heartbeat *model.AgentHeartbeat
	if strings.TrimSpace(*taskUUID) != "" {
		heartbeat = &model.AgentHeartbeat{UUID: strings.TrimSpace(*taskUUID), AgentID: *agentID,
			AgentVersion: agentVersion(), CollectionIntervalSeconds: *interval}
	}
	runCollection(progressCollector, httpSender, workflowArch, *archiveTimeout, *archivePrefix, heartbeat)

	// Then run on interval
	for range ticker.C {
		runCollection(progressCollector, httpSender, workflowArch, *archiveTimeout, *archivePrefix, heartbeat)
	}
}

func workflowArchiverFor(arch *archiver.Archiver) workflowArchiver {
	if arch == nil {
		return nil
	}
	return arch
}

func defaultServerURL() string {
	return os.Getenv("SEPIIDA_SERVER_URL")
}

func validateAgentCredentials(apiKey, taskToken string) error {
	if (apiKey == "") == (taskToken == "") {
		return fmt.Errorf("configure exactly one of -key or -task-token for authentication")
	}
	return nil
}

func firstNonEmptyEnv(names ...string) string {
	for _, name := range names {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			return value
		}
	}
	return ""
}

func parsePositiveIntEnv(name string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		log.Printf("Warning: invalid %s=%q, using %d", name, raw, fallback)
		return fallback
	}
	return value
}

func defaultArchiveTimeout() time.Duration {
	const fallback = 30 * time.Minute

	raw := strings.TrimSpace(os.Getenv("SEPIIDA_ARCHIVE_TIMEOUT"))
	if raw == "" {
		return fallback
	}

	timeout, err := time.ParseDuration(raw)
	if err != nil {
		log.Printf("Warning: invalid SEPIIDA_ARCHIVE_TIMEOUT=%q, using %v", raw, fallback)
		return fallback
	}
	if timeout <= 0 {
		log.Printf("Warning: non-positive SEPIIDA_ARCHIVE_TIMEOUT=%q, using %v", raw, fallback)
		return fallback
	}
	return timeout
}

func parseWatchDirs(dirStr string) []string {
	if dirStr == "" {
		return nil
	}

	// Support comma separated directories
	dirs := strings.Split(dirStr, ",")

	// Clean up paths (remove quotes if present)
	cleaned := make([]string, 0, len(dirs))
	for i, dir := range dirs {
		dirs[i] = strings.Trim(strings.TrimSpace(dir), "\"'")
		if dirs[i] != "" {
			cleaned = append(cleaned, dirs[i])
		}
	}

	return cleaned
}

func redactURLForLog(raw string) string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return raw
	}
	if u.User != nil {
		username := u.User.Username()
		if _, hasPassword := u.User.Password(); hasPassword {
			u.User = url.UserPassword(username, "xxxxx")
		} else {
			u.User = url.User(username)
		}
	}
	query := u.Query()
	changed := false
	for _, key := range []string{"access_key", "access_key_id", "accesskey", "secret", "secret_key", "secret_access_key", "token", "password", "pass", "pwd"} {
		if query.Has(key) {
			query.Set(key, "xxxxx")
			changed = true
		}
	}
	if changed {
		u.RawQuery = query.Encode()
	}
	return u.String()
}

func runCollection(collector progressCollector, sender progressSender, arch workflowArchiver, archiveTimeout time.Duration, archivePrefix string, heartbeat *model.AgentHeartbeat) {
	log.Println("Collecting workflow progress...")

	results, err := collector.Collect()
	if heartbeat != nil {
		cycle := *heartbeat
		if err != nil {
			cycle.CollectionStatus = "error"
			cycle.ErrorCode = "collection_failed"
		} else {
			cycle.CollectionStatus = "ok"
			cycle.ErrorCode = ""
			for _, result := range results {
				if result.Progress.UUID == cycle.UUID {
					cycle.WorkflowID = result.Progress.Workflow.ID
					break
				}
			}
		}
		if heartbeatSender, ok := sender.(interface {
			SendHeartbeat(*model.AgentHeartbeat) error
		}); ok {
			if heartbeatErr := heartbeatSender.SendHeartbeat(&cycle); heartbeatErr != nil {
				log.Printf("Agent collection heartbeat delivery failed (%s)", cycle.CollectionStatus)
			}
		}
	}
	if err != nil {
		log.Printf("Failed to collect progress: %v", err)
		return
	}

	if len(results) == 0 {
		log.Println("No workflows found or no changes to push")
		return
	}

	pushedCount := 0
	for _, result := range results {
		if !result.NeedPush {
			continue
		}

		uuid := result.Progress.UUID
		workflowID := result.Progress.Workflow.ID
		log.Printf("Sending progress: UUID=%s, Workflow=%s, Status=%s", uuid, workflowID, result.Progress.Workflow.Status)

		if err := sender.SendProgress(&result.Progress); err != nil {
			log.Printf("Failed to send progress for UUID %s: %v", uuid, err)
		} else {
			log.Printf("Successfully sent progress for UUID %s", uuid)
			pushedCount++
			if err := collector.SaveState(result.UUIDDir, result.State); err != nil {
				log.Printf("Failed to save push state for UUID %s: %v", uuid, err)
			}

			if result.HasWorkflowLog && (result.State == nil || !result.State.LogPushed) {
				if logSender, ok := sender.(interface {
					SendWorkflowLog(*model.WorkflowLogRequest) error
				}); ok {
					logReq := &model.WorkflowLogRequest{
						UUID:       uuid,
						WorkflowID: workflowID,
						AgentID:    result.Progress.AgentID,
						Content:    result.WorkflowLog,
						Truncated:  result.WorkflowLogTruncated,
					}
					if err := logSender.SendWorkflowLog(logReq); err != nil {
						log.Printf("Failed to send workflow log for UUID %s: %v", uuid, err)
					} else if result.State != nil {
						result.State.LogPushed = true
						if err := collector.SaveState(result.UUIDDir, result.State); err != nil {
							log.Printf("Failed to save workflow log state for UUID %s: %v", uuid, err)
						}
					}
				}
			}

			// Mark outputs as pushed if workflow is done and outputs were sent.
			if result.Progress.Workflow.Status == "success" && result.Progress.Workflow.OutputsJSON != "" {
				if err := sender.SendOutput(uuid, workflowID, result.Progress.Workflow.OutputsJSON); err != nil {
					log.Printf("Failed to send output for UUID %s: %v", uuid, err)
				} else {
					log.Printf("Successfully sent output for UUID %s", uuid)
					if err := collector.MarkOutputsPushed(result.UUIDDir); err != nil {
						log.Printf("Failed to mark outputs pushed: %v", err)
					}
				}
			}
		}

		// Archive if configured — independent of server push
		if arch != nil && result.Progress.Workflow.Status == "success" {
			state := result.State
			if state != nil && !state.Archived {
				// Once the object upload succeeds, retain its manifest in the local
				// state before notifying the server.  If the callback is lost or the
				// agent restarts, the next poll can resend the same manifest without
				// re-uploading the execution.
				archiveResult := state.ArchiveResult
				if archiveResult == nil {
					ctx, cancel := context.WithTimeout(context.Background(), archiveTimeout)
					uploaded, err := arch.ArchiveWorkflowWithPrefix(ctx, uuid, workflowID, archivePrefix, result.ExecutionDir)
					cancel()
					if err != nil {
						log.Printf("Failed to archive for UUID %s: %v", uuid, err)
						continue
					}
					archiveResult = uploaded
					state.ArchiveResult = archiveResult
					if err := collector.SaveState(result.UUIDDir, state); err != nil {
						// The callback remains useful even when the local state store is
						// temporarily unavailable.  MarkArchived below will retry the
						// local write; a later poll may upload again if this write never
						// recovered, and the archive key is idempotent.
						log.Printf("Failed to persist archive manifest for UUID %s: %v", uuid, err)
					}
					log.Printf("Successfully archived %d items for UUID %s", archiveResult.ArchivedCount, uuid)
				}

				// Archived is an acknowledgement marker, not an upload marker.  Do
				// not set it until the server accepts the callback; otherwise a lost
				// callback would make the agent stop retrying forever.
				if err := sender.NotifyArchived(archiveResult); err != nil {
					log.Printf("WARNING: failed to notify server of archive for UUID %s: %v", uuid, err)
					continue
				}
				if err := collector.MarkArchived(result.UUIDDir); err != nil {
					log.Printf("Failed to mark archived: %v", err)
				}
			}
		}
	}

	if pushedCount > 0 {
		log.Printf("Pushed %d workflow updates", pushedCount)
	}
}
