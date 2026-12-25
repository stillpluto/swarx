package protocol

import (
	"strings"
	"time"
)

// EnvWorkerToolsReady is a per-launch acknowledgement path for the scoped
// OpenCode MCP process. It carries no credentials.
const EnvWorkerToolsReady = "SWARX_WORKER_TOOLS_READY"

// MCPServerConfig describes a stdio MCP server injected into a worker session.
type MCPServerConfig struct {
	Name    string            `json:"name"`
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// Workspace maps uniquely to a working directory on disk.
type Workspace struct {
	ID        string    `json:"id"`
	RootPath  string    `json:"root_path"`
	CreatedAt time.Time `json:"created_at"`
}

// TaskLifecycle is a read projection of the current round. Status remains
// the persisted contract for older clients and authorization checks.
type TaskLifecycle struct {
	Phase string `json:"phase,omitempty"`
	Stale bool   `json:"stale,omitempty"`
}

func (l TaskLifecycle) Label(status TaskStatus) string {
	phase := l.Phase
	if phase == "" {
		phase = string(status)
	}
	if l.Stale {
		return phase + " (stale)"
	}
	return phase
}

// Task represents a collaborative swarm task inside a workspace.
type Task struct {
	TaskLifecycle
	ID                 string       `json:"id"`
	WorkspaceID        string       `json:"workspace_id"`
	Title              string       `json:"title"`
	Goal               string       `json:"goal"`
	Conventions        []string     `json:"conventions,omitempty"`
	AllowedProfiles    []string     `json:"allowed_profiles,omitempty"`
	LeadAgent          string       `json:"lead_agent"`
	LeadProfile        string       `json:"lead_profile"`
	Status             TaskStatus   `json:"status"`
	Round              int          `json:"round,omitempty"`
	Isolated           bool         `json:"isolated,omitempty"`
	ActiveWorktreeMode WorktreeMode `json:"active_worktree_mode"`
	ReworkLimit        int          `json:"rework_limit"`
	LeadCompletion     bool         `json:"lead_completion"` // New tasks allow completion without a verdict on unpaired submissions.
	LeadWaitSeq        int64        `json:"lead_wait_seq,omitempty"`
	CreatedAt          time.Time    `json:"created_at"`
	UpdatedAt          time.Time    `json:"updated_at"`
}

// Worker represents a background member spawned for a task.
type Worker struct {
	ID                    string          `json:"id"`
	TaskID                string          `json:"task_id"`
	Round                 int             `json:"round,omitempty"`
	Name                  string          `json:"name"`
	Role                  WorkerRole      `json:"role"`
	ProfileID             string          `json:"profile_id"`
	Driver                string          `json:"driver"`
	Model                 string          `json:"model,omitempty"`
	Thinking              string          `json:"thinking,omitempty"`
	ForegroundModel       string          `json:"foreground_model,omitempty"`
	NativeSessionID       string          `json:"native_session_id,omitempty"`
	WorktreePath          string          `json:"worktree_path,omitempty"`
	WorktreeRequested     WorktreeMode    `json:"worktree_requested,omitempty"`
	WorktreeMode          WorktreeMode    `json:"worktree_mode,omitempty"`
	WorktreeScope         WorktreeScope   `json:"worktree_scope,omitempty"`
	WorktreeReason        WorktreeReason  `json:"worktree_reason,omitempty"`
	TaskRootGitKind       TaskRootGitKind `json:"task_root_git_kind,omitempty"`
	TaskRootBranch        string          `json:"task_root_branch,omitempty"`
	BranchName            string          `json:"branch_name,omitempty"`
	BaseSHA               string          `json:"base_sha,omitempty"`
	HeadSHA               string          `json:"head_sha,omitempty"`
	VerifiedSHA           string          `json:"verified_sha,omitempty"`
	AssignedVerifier      string          `json:"assigned_verifier,omitempty"`
	VerificationOutputDir string          `json:"verification_output_dir,omitempty"`
	Status                WorkerStatus    `json:"status"`
	ReworkCount           int             `json:"rework_count"`
	LastError             string          `json:"last_error,omitempty"`
	LastActivityAt        *time.Time      `json:"last_activity_at,omitempty"`
	UpdatedAt             time.Time       `json:"updated_at"`
}

// FailureSummary is safe to include in compact status and durable notices.
// Never forward arbitrary driver output, RPC data or a stop reason.
func (w Worker) FailureSummary() string {
	if w.Status == WorkerQuotaExhausted {
		if raw, ok := strings.CutPrefix(w.LastError, "quota_exhausted: provider quota exhausted until "); ok {
			if reset, err := time.Parse(time.RFC3339, raw); err == nil {
				return "Quota exhausted. Retry after " + reset.UTC().Format(time.RFC3339) + " or switch profile."
			}
		}
		return "Quota exhausted. Retry after reset or switch profile."
	}
	if w.Status != WorkerFailed {
		return ""
	}
	switch {
	case strings.Contains(w.LastError, "Unknown model ID:"):
		return "Driver rejected the model. Refresh the catalog or switch profile."
	case strings.Contains(w.LastError, "OpenCode worker mode"):
		return "OpenCode worker mode unavailable. Check the client configuration and retry."
	case strings.Contains(w.LastError, "OpenCode worker tools"):
		return "OpenCode worker tools unavailable. Check MCP startup and retry."
	case strings.HasPrefix(w.LastError, "unauthorized:"):
		return "Check driver authentication before retrying."
	case strings.HasPrefix(w.LastError, "timeout:"):
		return "Driver timed out. Check status before retrying."
	default:
		return "Check detailed status before retrying or switching profile."
	}
}

// WorkspaceScope returns the effective working directory scope for a worker.
func (w Worker) WorkspaceScope() WorktreeScope {
	if w.WorktreeScope != "" {
		return w.WorktreeScope
	}
	if w.BranchName != "" {
		return WorktreeIsolated
	}
	if w.WorktreePath != "" {
		return WorktreeShared
	}
	return ""
}

// SelectionLabel identifies both named presets and worker-scoped selections in status views.
func (w Worker) SelectionLabel() string {
	if w.ProfileID != "" || w.Model == "" {
		return w.ProfileID
	}
	label := w.Driver + "/" + w.Model
	if w.Thinking != "" {
		label += " (" + w.Thinking + ")"
	}
	return label
}

// BoardPost is an immutable entry in a task's append-only message board.
// Seq is strictly monotonically increasing per task starting at 1.
type BoardPost struct {
	// Audience is internal. A nil audience is visible to every member in the round.
	Audience   []string       `json:"-"`
	ID         string         `json:"id"`
	TaskID     string         `json:"task_id"`
	Round      int            `json:"round,omitempty"`
	Seq        int64          `json:"seq"`
	AuthorID   string         `json:"author_id"`
	Kind       PostKind       `json:"kind"`
	Recipients []string       `json:"recipients,omitempty"`
	RefSHA     string         `json:"ref_sha,omitempty"`
	Body       string         `json:"body"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	CreatedAt  time.Time      `json:"created_at"`
}

// MetaInt64 reads a sequence number from an in-memory or JSON-decoded post.
func (p *BoardPost) MetaInt64(key string) int64 {
	switch v := p.Metadata[key].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	default:
		return 0
	}
}

// MetaString returns the trimmed metadata string, or an empty string if absent.
func (p *BoardPost) MetaString(key string) string {
	v, _ := p.Metadata[key].(string)
	return strings.TrimSpace(v)
}

// MetaStrings reads metadata strings from an in-memory or JSON-decoded post.
func (p *BoardPost) MetaStrings(key string) []string {
	switch raw := p.Metadata[key].(type) {
	case []string:
		return raw
	case []any:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// Delivery is the materialized state of a worker submission and its latest verdict.
type Delivery struct {
	WorkspaceWarning string `json:"workspace_warning,omitempty"`

	VerifiedRef    string         `json:"verified_ref,omitempty"` // a combined check can verify a later tree or commit
	Seq            int64          `json:"seq"`
	TaskID         string         `json:"task_id"`
	Round          int            `json:"round"`
	AssignmentSeq  int64          `json:"assignment_seq"`
	AssignmentType AssignmentType `json:"assignment_type,omitempty"`
	AuthorID       string         `json:"author_id"`
	AuthorName     string         `json:"author_name,omitempty"`
	VerifierID     string         `json:"verifier_id,omitempty"`
	VerifierName   string         `json:"verifier_name,omitempty"`
	WorktreeScope  WorktreeScope  `json:"worktree_scope,omitempty"`
	WorktreePath   string         `json:"worktree_path,omitempty"`
	BranchName     string         `json:"branch_name,omitempty"`
	VersionKind    VersionKind    `json:"version_kind,omitempty"`
	VersionRef     string         `json:"version_ref,omitempty"`
	Summary        string         `json:"summary"`
	Status         DeliveryStatus `json:"status"`
	VerdictSeq     int64          `json:"verdict_seq,omitempty"`
	VerdictBy      string         `json:"verdict_by,omitempty"`
	VerdictNote    string         `json:"verdict_note,omitempty"`
	CreatedAt      time.Time      `json:"created_at"`
	UpdatedAt      time.Time      `json:"updated_at"`
}

// Assignment tracks a formal work item issued to a worker in the current round.
type Assignment struct {
	CoveredSubmits []int64        `json:"covered_submits,omitempty"`
	Seq            int64          `json:"seq"`
	TaskID         string         `json:"task_id"`
	Round          int            `json:"round"`
	WorkerID       string         `json:"worker_id"`
	WorkerName     string         `json:"worker_name,omitempty"`
	Type           AssignmentType `json:"type"`
	VerifierID     string         `json:"verifier_id,omitempty"`
	VersionKind    VersionKind    `json:"version_kind,omitempty"`
	VersionRef     string         `json:"version_ref,omitempty"`
	Body           string         `json:"body"`
	LatestSubmit   int64          `json:"latest_submit_seq,omitempty"`
	Status         DeliveryStatus `json:"status"` // pending, pass, fail, discard
	CreatedAt      time.Time      `json:"created_at"`
	UpdatedAt      time.Time      `json:"updated_at"`
}

// CanDiscard reports whether an inactive member's assignment can be
// explicitly withdrawn without skipping an assigned review or a delivery.
func (a Assignment) CanDiscard(w Worker) bool {
	return w.ID == a.WorkerID && w.Round == a.Round && w.TaskID == a.TaskID &&
		(w.Status == WorkerIdle || w.Status == WorkerStopped || w.Status == WorkerFailed || w.Status == WorkerQuotaExhausted) &&
		a.LatestSubmit == 0 && a.Status == DeliveryPending && a.VerifierID == "" && len(a.CoveredSubmits) == 0 &&
		(a.Type == AssignmentImplementation || a.Type == AssignmentReview && w.Role != RoleVerifier)
}

// MemberCursor tracks per-member read and processed board sequence positions
// to prevent duplicate wakeup on already-handled messages.
type MemberCursor struct {
	TaskID           string    `json:"task_id"`
	MemberID         string    `json:"member_id"`
	LastReadSeq      int64     `json:"last_read_seq"`
	LastProcessedSeq int64     `json:"last_processed_seq"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// ProfileView is the wire representation of an authorized member profile
// exposed to leads and CLI users.
type ProfileView struct {
	ID          string   `json:"id"`
	Agent       string   `json:"agent"`
	Model       string   `json:"model,omitempty"`
	Thinking    string   `json:"thinking,omitempty"`
	BestFor     string   `json:"best_for,omitempty"`
	Fallback    string   `json:"fallback,omitempty"`
	Source      string   `json:"source,omitempty"`
	Available   bool     `json:"available"`
	CommandHint string   `json:"command_hint,omitempty"`
	Warnings    []string `json:"warnings,omitempty"`
}

// DetectedCLI describes a locally installed official CLI found via PATH lookup
// without executing it.
type DetectedCLI struct {
	Agent        string `json:"agent"`
	Binary       string `json:"binary"`
	Path         string `json:"path,omitempty"`
	Installed    bool   `json:"installed"`
	ACPBinary    string `json:"acp_binary,omitempty"`
	ACPPath      string `json:"acp_path,omitempty"`
	ACPAvailable bool   `json:"acp_available"`
	ViaFallback  bool   `json:"via_fallback,omitempty"`
	Authorized   bool   `json:"authorized"`
}

// ProfileIssue reports an error or warning from `swarx profiles validate`.
type ProfileIssue struct {
	ProfileID string `json:"profile_id,omitempty"`
	Severity  string `json:"severity"` // "error" or "warning"
	Code      string `json:"code"`
	Message   string `json:"message"`
}
