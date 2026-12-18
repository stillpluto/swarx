// Package swarm coordinates tasks, member sessions, delivery and verification.
package swarm

import (
	"context"
	"path/filepath"
	"slices"
	"time"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/profile"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/store"
	"github.com/stillpluto/swarx/internal/worktree"
)

// MCPServerConfig describes a stdio MCP server injected into a worker session.
type MCPServerConfig = protocol.MCPServerConfig

// WorkerMCPArgs binds the Swarx MCP subprocess to a single worker and task.
func WorkerMCPArgs(socketPath, taskID, workerID string) []string {
	return []string{"--socket", socketPath, "mcp", "--mode=worker", "--task", taskID, "--worker", workerID}
}

// IsScopedWorkerMCP identifies the one server routed to this worker's daemon
// endpoint. Drivers may apply additional rules when installing the service.
func IsScopedWorkerMCP(servers []MCPServerConfig, taskID, workerID string) bool {
	if len(servers) != 1 {
		return false
	}
	server := servers[0]
	socketPath := server.Env[client.EnvSocketPath]
	return server.Name == "swarx" && server.Command != "" && socketPath != "" && server.Env[client.EnvWorkerToken] != "" &&
		slices.Equal(server.Args, WorkerMCPArgs(socketPath, taskID, workerID))
}

// ActivityHandler receives real-time read-only worker activity events for SSE
// streaming and idle-stall reset.
type ActivityHandler func(ev protocol.WorkerActivityEvent)

// SessionConfig configures how Runtime opens or resumes a background worker
// session.
type SessionConfig struct {
	OnCatalog       func(protocol.ModelCatalog) error
	TaskID          string
	WorkerID        string
	WorkerName      string
	Profile         profile.Profile
	ForegroundModel string
	Cwd             string
	ResumeSessionID string // non-empty prefers cross-process session/load
	MCPServers      []MCPServerConfig
	Env             map[string]string
	OnActivity      ActivityHandler
}

// TurnResult captures the outcome of a single Prompt turn on a WorkerSession.
type TurnResult struct {
	StopReason string
	Text       string
}

// WorkerSession represents one live background worker session.
type WorkerSession interface {
	NativeSessionID() string
	DriverName() string
	Prompt(ctx context.Context, text string) (TurnResult, error)
	Cancel(ctx context.Context) error
	Close() error
}

// Runtime opens or resumes background worker sessions.
type Runtime interface {
	OpenSession(ctx context.Context, cfg SessionConfig) (WorkerSession, error)
}

type (
	WorktreePrepareOptions = worktree.PrepareOptions
	WorktreeHandle         = worktree.Handle
	WorktreeAnchor         = worktree.Anchor
	WorktreeMergeOptions   = worktree.MergeOptions
	WorktreeMergeResult    = worktree.MergeResult
)

// WorktreeManager exposes only the Git operations available to a coordinator.
type WorktreeManager interface {
	Prepare(ctx context.Context, repoRoot string, opts WorktreePrepareOptions) (WorktreeHandle, error)
	Anchor(ctx context.Context, repoRoot string, handle WorktreeHandle) (WorktreeAnchor, error)
	VerifyAnchor(ctx context.Context, repoRoot string, handle WorktreeHandle, expectedSHA string) error
	Diff(ctx context.Context, repoRoot string, handle WorktreeHandle) (protocol.BranchDiff, error)
	Merge(ctx context.Context, repoRoot string, opts WorktreeMergeOptions) (WorktreeMergeResult, error)
}

// WorkerMCPConfigFunc optionally produces MCPServerConfig entries injected into
// newly opened worker sessions (e.g. `swarx mcp --mode=worker`).
type WorkerMCPConfigFunc func(taskID, workerID, workerToken string) []MCPServerConfig

// Config configures a swarm Coordinator.
type Config struct {
	Store               *store.Store
	StateDir            string
	Runtime             Runtime
	Worktree            WorktreeManager
	GlobalProfilesPath  string
	DisableGlobalConfig bool
	HomeDir             string
	LookPath            profile.LookPathFunc
	WorkerMCPConfig     WorkerMCPConfigFunc
	// MonitorInterval sets the inactivity duration before @monitor posts a
	// monitor_ping on an active task whose workers are all silent.
	// Defaults to 60s; set < 0 to disable background monitoring.
	MonitorInterval time.Duration
	// MonitorPollInterval sets how often the monitor checks for silence.
	// Defaults to MonitorInterval/4 (clamped between 10ms and 5s).
	MonitorPollInterval time.Duration
	// DefaultWaitTimeout is used when WaitRequest.TimeoutSeconds <= 0.
	// Defaults to 30s.
	DefaultWaitTimeout time.Duration
}

// sharedOnlyWorktreeManager is the safe fallback when no WorktreeManager is
// configured: all workers share the repository root without git mutations.
type sharedOnlyWorktreeManager struct{}

func (sharedOnlyWorktreeManager) Prepare(_ context.Context, repoRoot string, opts WorktreePrepareOptions) (WorktreeHandle, error) {
	if worktree.ShouldIsolate(opts.Mode, opts.ExistingActiveWriters) {
		return WorktreeHandle{}, protocol.NewError(protocol.ErrInvalidArgument, "isolated work requires a Git workspace")
	}
	return WorktreeHandle{
		TaskID:         opts.TaskID,
		WorkerID:       opts.WorkerID,
		WorkerName:     opts.WorkerName,
		Mode:           protocol.WorktreeOff,
		Shared:         true,
		FallbackReason: protocol.WorktreeReasonSharedOnly,
		Path:           filepath.Clean(repoRoot),
	}, nil
}

func (sharedOnlyWorktreeManager) Anchor(_ context.Context, _ string, handle WorktreeHandle) (WorktreeAnchor, error) {
	return WorktreeAnchor{VersionKind: protocol.VersionUnversioned}, nil
}

func (sharedOnlyWorktreeManager) VerifyAnchor(_ context.Context, _ string, handle WorktreeHandle, expectedSHA string) error {
	if expectedSHA != "" && handle.HeadSHA != "" && handle.HeadSHA != expectedSHA {
		return protocol.Errorf(protocol.ErrSHADrift, "anchor SHA drifted: expected %s, got %s", expectedSHA, handle.HeadSHA)
	}
	return nil
}

func (sharedOnlyWorktreeManager) Diff(_ context.Context, _ string, handle WorktreeHandle) (protocol.BranchDiff, error) {
	return protocol.BranchDiff{
		WorkerID:   handle.WorkerID,
		WorkerName: handle.WorkerName,
		BranchName: handle.BranchName,
		BaseSHA:    handle.BaseSHA,
		HeadSHA:    handle.HeadSHA,
	}, nil
}

func (sharedOnlyWorktreeManager) Merge(_ context.Context, _ string, opts WorktreeMergeOptions) (WorktreeMergeResult, error) {
	return WorktreeMergeResult{}, protocol.NewError(protocol.ErrInvalidArgument, "shared workspaces have no branch to merge")
}
