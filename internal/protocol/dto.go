package protocol

import (
	"strings"
	"time"
)

// HTTP API path constants shared between swarxd and its clients.
const (
	PathHealth           = "/v2/health"
	PathProfiles         = "/v2/profiles"
	PathProfilesSet      = "/v2/profiles/set"
	PathProfilesAllow    = "/v2/profiles/allow"
	PathProfilesValidate = "/v2/profiles/validate"
	PathTasks            = "/v2/tasks"
	PathWorktrees        = "/v2/worktrees"
	PathEvents           = "/v2/events"
)

// CLIResponse is a uniform JSON envelope emitted by `swarx --json ...`.
type CLIResponse struct {
	OK    bool   `json:"ok"`
	Data  any    `json:"data,omitempty"`
	Error *Error `json:"error,omitempty"`
}

// HealthResponse is returned by GET /v2/health.
type HealthResponse struct {
	Status     string    `json:"status"` // "ok"
	APIVersion int       `json:"api_version"`
	Version    string    `json:"version,omitempty"`
	BuildID    string    `json:"build_id,omitempty"`
	PID        int       `json:"pid"`
	StartedAt  time.Time `json:"started_at"`
	SocketPath string    `json:"socket_path,omitempty"`
	DBPath     string    `json:"db_path,omitempty"`
}

// ListProfilesRequest filters authorized profiles for a repo/task context.
type ListProfilesRequest struct {
	Agent         string   `json:"agent,omitempty" mcp:"Limit presets and discovery to this driver." enum:"agy,codex,claude,opencode,pi"`
	WorkspacePath string   `json:"workspace_path,omitempty" mcp:"Project root directory path."`
	TaskID        string   `json:"task_id,omitempty" mcp:"Optional task ID to apply task-level profile allowlist."`
	LeadAgent     string   `json:"lead_agent,omitempty" mcp:"Foreground client identifier (agy, codex, claude, pi, or opencode) to include synthesized self."`
	TaskAllowlist []string `json:"task_allowlist,omitempty" mcp:"Optional profile ID allowlist filter."`
	IncludeDetect bool     `json:"include_detect,omitempty" mcp:"Include locally installed CLI candidates."`
	Refresh       bool     `json:"refresh,omitempty" mcp:"Refresh model choices, implies include_models."`
	IncludeModels bool     `json:"include_models,omitempty" mcp:"Include authorized model choices. Defaults to false."`
}

// ListProfilesResponse returns authorized profiles and detected local CLIs.
type ListProfilesResponse struct {
	Profiles   []ProfileView  `json:"profiles"`
	Candidates []DetectedCLI  `json:"candidates,omitempty"`
	Catalogs   []ModelCatalog `json:"catalogs,omitempty"`
}

// ModelCatalog reports driver model and thinking choices.
type ModelCatalog struct {
	Agent           string          `json:"agent"`
	ProfileID       string          `json:"profile_id,omitempty"`
	Models          []CatalogChoice `json:"models,omitempty"`
	DefaultModel    string          `json:"default_model,omitempty"`
	Thinking        []CatalogChoice `json:"thinking,omitempty"`
	DefaultThinking string          `json:"default_thinking,omitempty"`
	ObservedAt      time.Time       `json:"observed_at,omitzero"`
	Error           string          `json:"error,omitempty"`
}

type CatalogChoice struct {
	ID             string   `json:"id"`
	Name           string   `json:"name,omitempty"`
	ThinkingLevels []string `json:"thinking_levels,omitempty"`
}

// SetProfileRequest adds or updates a profile in global or repo profiles.yaml.
type SetProfileRequest struct {
	Scope         string `json:"scope,omitempty" mcp:"Where to save this preset." enum:"repo,global" required:"nonblank"`
	WorkspacePath string `json:"workspace_path,omitempty" mcp:"For repo scope, defaults to the MCP workspace."`
	ID            string `json:"id" mcp:"Profile ID to use with profile_id." required:"nonblank"`
	Agent         string `json:"agent" mcp:"Worker driver." enum:"agy,codex,claude,opencode,pi" required:"nonblank"`
	Model         string `json:"model,omitempty" mcp:"Exact model ID or omit for driver default."`
	Thinking      string `json:"thinking,omitempty" mcp:"Thinking level."`
	BestFor       string `json:"best_for,omitempty" mcp:"Recommended use."`
	Fallback      string `json:"fallback,omitempty" mcp:"Fallback profile ID."`
}

// AllowProfilesRequest updates repo-level allow_profiles narrowing.
type AllowProfilesRequest struct {
	WorkspacePath string   `json:"workspace_path"`
	AllowProfiles []string `json:"allow_profiles"`
}

// ValidateProfilesRequest runs profile schema & availability checks.
type ValidateProfilesRequest struct {
	WorkspacePath   string   `json:"workspace_path,omitempty"`
	LeadAgent       string   `json:"lead_agent,omitempty"`
	TaskAllowlist   []string `json:"task_allowlist,omitempty"`
	IncludeUnlisted bool     `json:"include_unlisted,omitempty"`
}

// ValidateProfilesResponse reports profile validation results.
type ValidateProfilesResponse struct {
	Valid         bool           `json:"valid"`
	Profiles      []ProfileView  `json:"profiles"`
	Issues        []ProfileIssue `json:"issues,omitempty"`
	RepoAllowlist *[]string      `json:"repo_allowlist,omitempty"`
}

// CreateTaskRequest creates, reuses, or reopens a swarm task in a workspace.
type CreateTaskRequest struct {
	Reopen          bool         `json:"reopen,omitempty" mcp:"Explicitly start a new round on a completed reuse_task_id."`
	WorkspacePath   string       `json:"workspace_path" mcp:"Project root directory path (defaults to server working directory)."`
	Title           string       `json:"title" mcp:"Short human-readable task title." required:"true"`
	Goal            string       `json:"goal" mcp:"Detailed task goal and acceptance criteria." required:"true"`
	Conventions     []string     `json:"conventions,omitempty" mcp:"Project conventions and constraints workers must follow."`
	AllowedProfiles []string     `json:"allowed_profiles,omitempty" mcp:"Task-scoped profile ID allowlist."`
	LeadAgent       string       `json:"lead_agent" mcp:"Foreground client identifier (agy, codex, claude, pi, or opencode)."`
	LeadProfile     string       `json:"lead_profile,omitempty" mcp:"Optional foreground lead profile ID."`
	WorktreeMode    WorktreeMode `json:"worktree_mode,omitempty" mcp:"Use on for separate Git checkouts, including uncommitted drafts. Off shares the workspace." enum:"auto,on,off"`
	CheckWriterSlot bool         `json:"check_writer_slot,omitempty"` // Preflight team --fix before starting its verifier.
	Isolated        bool         `json:"isolated,omitempty" mcp:"Isolate member board visibility for independent review or competitive racing."`
	ReworkLimit     int          `json:"rework_limit,omitempty" mcp:"Maximum consecutive verification failures before escalating to lead (default 3)."`
	ReuseTaskID     string       `json:"reuse_task_id,omitempty" mcp:"Reuse an empty open task. For a completed task, also set reopen=true."`
}

// CreateTaskResponse returns the newly created task.
type CreateTaskResponse struct {
	Task Task `json:"task"`
}

// UpdateTaskRequest updates editable metadata on an existing task.
type UpdateTaskRequest struct {
	Title string `json:"title"`
}

// ReopenTaskRequest reopens a completed task for a new collaboration round.
type ReopenTaskRequest struct {
	Title       string   `json:"title,omitempty" mcp:"Optional updated task title for the new round."`
	Goal        string   `json:"goal,omitempty" mcp:"Optional updated task goal for the new round."`
	Conventions []string `json:"conventions,omitempty" mcp:"Optional updated project conventions for the new round."`
	Isolated    *bool    `json:"isolated,omitempty" mcp:"Set round board isolation (defaults to false)."`
	Reason      string   `json:"reason,omitempty" mcp:"Optional reason for starting the new collaboration round."`
}

// WorkerRuntimeState captures per-worker live activity, board cursor, and
// pending delivery state inside TaskSnapshot.
type WorkerRuntimeState struct {
	WorkerID             string               `json:"worker_id"`
	WorkerName           string               `json:"worker_name"`
	LastActivityAt       *time.Time           `json:"last_activity_at,omitempty"`
	LastActivity         *WorkerActivityEvent `json:"last_activity,omitempty"`
	Cursor               MemberCursor         `json:"cursor"`
	WaitingOn            string               `json:"waiting_on,omitempty"`
	UnverifiedSubmitSeq  int64                `json:"unverified_submit_seq,omitempty"`
	UnverifiedSubmitSHA  string               `json:"unverified_submit_sha,omitempty"`
	AssignedVerifierName string               `json:"assigned_verifier_name,omitempty"`
}

// TaskSnapshot is the single server-authoritative status view consumed by CLI,
// MCP (`swarm_status`), and the local read-only web viewer.
type TaskSnapshot struct {
	ReadyToComplete       bool                  `json:"ready_to_complete,omitempty"`
	Verification          string                `json:"verification"`
	Task                  Task                  `json:"task"`
	Workspace             Workspace             `json:"workspace"`
	Workers               []Worker              `json:"workers"`
	MemberCursors         []MemberCursor        `json:"member_cursors,omitempty"`
	WorkerStates          []WorkerRuntimeState  `json:"worker_states,omitempty"`
	Assignments           []Assignment          `json:"assignments,omitempty"`
	Deliveries            []Delivery            `json:"deliveries,omitempty"`
	PendingClarifications []BoardPost           `json:"pending_clarifications,omitempty"`
	WaitingMerge          []MergeConflictInfo   `json:"waiting_merge,omitempty"`
	RecentActivities      []WorkerActivityEvent `json:"recent_activities,omitempty"`
	LatestBoardSeq        int64                 `json:"latest_board_seq"`
	UnreadLeadCount       int                   `json:"unread_lead_count,omitempty"`
	NextAction            string                `json:"next_action,omitempty"`
}

// ListTasksResponse returns tasks matching a workspace/status filter.
type ListTasksResponse struct {
	Tasks []Task `json:"tasks"`
}

// CompleteTaskRequest marks a task completed after lead final review.
type CompleteTaskRequest struct {
	DiscardAssignments []int64 `json:"discard_assignments,omitempty"`
	Summary            string  `json:"summary,omitempty" mcp:"Final delivery summary."`
}

// CancelTaskRequest cancels a task while preserving worktrees and branches.
type CancelTaskRequest struct {
	Reason string `json:"reason"`
}

// SpawnWorkerRequest spawns a background worker on a task.
type SpawnWorkerRequest struct {
	InitialAssignment AssignmentType `json:"initial_assignment,omitempty" mcp:"Assignment type. Defaults to review for a verifier and implementation otherwise." enum:"implementation,review"`
	Name              string         `json:"name" mcp:"Short unique worker name within the task round." required:"nonblank"`
	Role              WorkerRole     `json:"role" mcp:"Worker role." required:"true" enum:"fixer,verifier,general"`
	ProfileID         string         `json:"profile_id,omitempty" mcp:"Allowlisted profile ID from swarm_list_profiles (e.g. self)."`
	Agent             string         `json:"agent,omitempty" mcp:"Driver name for a direct catalog selection."`
	Model             string         `json:"model,omitempty" mcp:"Exact catalog model ID. Supply with agent instead of profile_id."`
	Thinking          string         `json:"thinking,omitempty" mcp:"Optional thinking level for a direct catalog selection."`
	Brief             string         `json:"brief" mcp:"Assignment brief stating ownership, boundaries, and acceptance criteria." required:"nonblank"`
	Worktree          WorktreeMode   `json:"worktree,omitempty" mcp:"Override task mode. Use on for a dedicated checkout. Keep the assigned path and branch throughout delivery." enum:"auto,on,off"`
	BranchName        string         `json:"branch_name,omitempty" mcp:"New local Git branch, e.g. pluto/feat/export. Forces isolation in auto. Incompatible with off. Omit for default naming."`
	ForegroundModel   string         `json:"foreground_model,omitempty" mcp:"Optional exact foreground model ID for synthesized self."`
	Verifier          string         `json:"verifier,omitempty" mcp:"Optional paired verifier worker name for delivery routing."`
}

// SpawnWorkerResponse returns the spawned worker and its initial post.
type SpawnWorkerResponse struct {
	AssignmentPost *BoardPost `json:"assignment_post,omitempty"`
	Worker         Worker     `json:"worker"`
}

// StopWorkerRequest stops a running or waiting worker.
type StopWorkerRequest struct {
	Reason string `json:"reason,omitempty"`
}

// RetryWorkerRequest retries a failed, stopped, or quota-exhausted worker.
type RetryWorkerRequest struct {
	Prompt string `json:"prompt,omitempty"`
}

// SwitchProfileRequest switches a worker to a new profile while preserving
// task context.
type SwitchProfileRequest struct {
	ProfileID string `json:"profile_id"`
	Reason    string `json:"reason,omitempty"`
}

// WorkerActionResponse returns the updated worker state after an operational command.
type WorkerActionResponse struct {
	Worker  Worker `json:"worker"`
	Resumed bool   `json:"resumed,omitempty"`
	Handoff string `json:"handoff,omitempty"`
}

// PostMessageRequest appends a coordination update, assignment, or clarification reply.
type PostMessageRequest struct {
	AssignmentSeq  int64          `json:"assignment_seq,omitempty" mcp:"Original assignment number, required for revision. The assignee is inferred." mcpWorker:""`
	AuthorID       string         `json:"author_id,omitempty"`
	Kind           PostKind       `json:"kind,omitempty" mcp:"Default progress. Use revision for changes to an existing assignment, assignment for new work, reply for a clarification." enum:"progress,assignment,revision,reply" mcpWorker:"Post kind (defaults to 'progress')." workerEnum:"progress"`
	AssignmentType AssignmentType `json:"assignment_type,omitempty" mcp:"Required when kind is 'assignment'." enum:"implementation,review" mcpWorker:""`
	Recipients     []string       `json:"to,omitempty" mcp:"Direct recipients to wake (worker names/IDs, lead, all, verifiers, fixers, generals). Omit for board-only note." mcpWorker:"Direct recipients to wake (worker names/IDs, lead, all, verifiers, fixers, generals). Omit for board-only note."`
	ReplyToSeq     int64          `json:"reply_to_seq,omitempty" mcp:"Clarification board sequence to answer (auto-resolves the waiting worker)." mcpWorker:""`
	CoveredSubmits []int64        `json:"covered_submits,omitempty" mcp:"For a combined review, list deliveries in one shared checkout or from one isolated branch. Include the latest submission on that branch. Verify the assigned worktree_path at ref_sha." mcpWorker:""`
	RefSHA         string         `json:"ref_sha,omitempty" mcp:"Optional Git revision reference." mcpWorker:"Optional Git revision reference."`
	Body           string         `json:"body" mcp:"Message body." required:"nonblank" mcpWorker:"Message body."`
	Metadata       map[string]any `json:"metadata,omitempty" mcp:"Optional structured metadata."`
}

// PostMessageResponse returns the persisted board post with its assigned seq.
type PostMessageResponse struct {
	Post BoardPost `json:"post"`
}

// ListBoardResponse returns ordered board posts for a task.
type ListBoardResponse struct {
	TaskID    string      `json:"task_id"`
	Posts     []BoardPost `json:"posts"`
	LatestSeq int64       `json:"latest_seq"`
}

// SubmitRequest is used by `worker_submit` to deliver code changes or a review/investigation report.
type SubmitRequest struct {
	PreviousDeliverySeq int64  `json:"previous_delivery_seq,omitempty" mcp:"Only to intentionally replace an existing delivery while a newer assignment awaits a first submission. Provide the delivery being replaced."`
	RevisionSeq         int64  `json:"revision_seq,omitempty" mcp:"After a revision, include its latest post number for this assignment. Otherwise omit."`
	WorkerID            string `json:"worker_id,omitempty"`
	AssignmentSeq       int64  `json:"assignment_seq,omitempty" mcp:"Board sequence of the assignment being delivered (may be omitted if only one open assignment exists in this round)."`
	Summary             string `json:"summary" mcp:"Summary of changes, findings, and checks run." required:"nonblank"`

	Verifiers      []string `json:"verifiers,omitempty" mcp:"Optional single verifier. Cannot override a paired verifier. Defaults to the paired verifier or lead."`
	RefSHA         string   `json:"ref_sha,omitempty" mcp:"Optional pre-committed HEAD SHA anchor."`
	PatchSummary   string   `json:"patch_summary,omitempty" mcp:"Optional diff summary."`
	SamplePaths    []string `json:"sample_paths,omitempty" mcp:"Optional key file paths for verification."`
	VerifyCommands []string `json:"verify_commands,omitempty" mcp:"Optional verification commands run or recommended."`
}

// SubmitResponse returns the anchored version, delivery record, and board post.
type SubmitResponse struct {
	Worker   Worker    `json:"worker"`
	RefSHA   string    `json:"ref_sha,omitempty"`
	Delivery Delivery  `json:"delivery"`
	Post     BoardPost `json:"post"`
}

// VerdictRequest records a unified verdict (`pass`, `fail`, or `discard`) on one
// or more deliveries. Shared by `worker_verdict` and lead `swarm_manage`.
type VerdictRequest struct {
	ReplacementSeq      int64   `json:"replacement_seq,omitempty"`
	ReviewAssignmentSeq int64   `json:"review_assignment_seq,omitempty" mcp:"For delivery_seqs, the exact review assignment number that dispatched this combined check."`
	AssignmentSeq       int64   `json:"assignment_seq,omitempty"`
	ActorID             string  `json:"actor_id,omitempty"`
	DeliverySeq         int64   `json:"delivery_seq,omitempty" mcp:"Board sequence of the delivery being judged. Provide delivery_seq or delivery_seqs."`
	DeliverySeqs        []int64 `json:"delivery_seqs,omitempty" mcp:"Delivery numbers covered by review_assignment_seq."`

	RefSHA      string        `json:"ref_sha,omitempty" mcp:"Verified commit SHA or Git tree ID."`
	Result      VerdictResult `json:"result" mcp:"Verdict outcome." required:"true" enum:"pass,fail,discard" workerEnum:"pass,fail"`
	Summary     string        `json:"summary" mcp:"Verification evidence, findings, or discard reason." required:"nonblank"`
	FailedTests []string      `json:"failed_tests,omitempty" mcp:"Failed test cases (when result is 'fail')."`
	ReproSteps  string        `json:"repro_steps,omitempty" mcp:"Reproducible steps for failures."`
}

// VerdictResponse reports the verdict post and any escalation/status update.
type VerdictResponse struct {
	Post       BoardPost  `json:"post"`
	Deliveries []Delivery `json:"deliveries,omitempty"`
	Escalated  bool       `json:"escalated,omitempty"`
	ReworkNum  int        `json:"rework_num,omitempty"`
	TaskStatus TaskStatus `json:"task_status,omitempty"`
}

// AskLeadRequest is used by `worker_ask_lead` to raise a blocking question.
type AskLeadRequest struct {
	WorkerID string   `json:"worker_id,omitempty"`
	Question string   `json:"question" mcp:"Clear, concrete question for the lead." required:"nonblank"`
	Options  []string `json:"options,omitempty" mcp:"Optional candidate approaches or trade-offs."`
	Context  string   `json:"context,omitempty" mcp:"Relevant file paths or background context."`
}

// WaitRequest blocks until the next actionable WaitEvent or timeout heartbeat.
type WaitRequest struct {
	SinceSeq       *int64 `json:"since_seq,omitempty" mcp:"Single task only. Replay after this sequence without advancing the cursor."`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty" mcp:"Maximum seconds to wait for actionable events."`
}

// WaitResponse wraps the returned WaitEvent.
type WaitResponse struct {
	Event WaitEvent `json:"event"`
}

// WaitManyRequest resumes each task from its own stored lead cursor.
type WaitManyRequest struct {
	TaskIDs        []string `json:"task_ids"`
	TimeoutSeconds int      `json:"timeout_seconds,omitempty"`
}

func (r WaitManyRequest) Validate() error {
	if len(r.TaskIDs) == 0 {
		return NewError(ErrInvalidArgument, "task_ids is required")
	}
	seen := make(map[string]bool, len(r.TaskIDs))
	for _, id := range r.TaskIDs {
		if id == "" || id != strings.TrimSpace(id) || seen[id] {
			return NewError(ErrInvalidArgument, "expected distinct nonblank task IDs")
		}
		seen[id] = true
	}
	return nil
}

// WaitManyResponse contains one compact notification per ready task, or [] on timeout.
type WaitManyResponse struct {
	Events []WaitEvent `json:"events"`
}

// MergeRequest merges a verified isolated worktree branch into the main branch
// (fast-forward by default). Authorization stays in the foreground conversation.
type MergeRequest struct {
	UserAuthorized bool   `json:"user_authorized" mcp:"Set true only when the user explicitly authorized this merge into this target."`
	WorkerID       string `json:"worker_id,omitempty" mcp:"Target worker ID."`
	WorkerName     string `json:"worker_name,omitempty" mcp:"Target worker name."`
	ExpectedSHA    string `json:"expected_sha,omitempty" mcp:"Expected verified HEAD commit SHA to guard against drift."`
	TargetBranch   string `json:"target_branch,omitempty" mcp:"Required expected target branch name on the main workspace."`
}

// MergeResponse describes the outcome of a merge attempt.
type MergeResponse struct {
	Merged          bool       `json:"merged"`
	TaskStatus      TaskStatus `json:"task_status"`
	BranchName      string     `json:"branch_name,omitempty"`
	MergedSHA       string     `json:"merged_sha,omitempty"`
	WaitingReason   string     `json:"waiting_reason,omitempty"`
	ConflictedFiles []string   `json:"conflicted_files,omitempty"`
	Message         string     `json:"message,omitempty"`
}

// BranchDiff contains the diff summary and unified patch for a worker or workspace.
type BranchDiff struct {
	WorkerID     string   `json:"worker_id,omitempty"`
	WorkerName   string   `json:"worker_name,omitempty"`
	BranchName   string   `json:"branch_name,omitempty"`
	BaseSHA      string   `json:"base_sha,omitempty"`
	HeadSHA      string   `json:"head_sha,omitempty"`
	Stat         string   `json:"stat,omitempty"`
	Patch        string   `json:"patch,omitempty"`
	ChangedFiles []string `json:"changed_files,omitempty"`
}

// DiffResponse returns diffs for a task.
type DiffResponse struct {
	TaskID string       `json:"task_id"`
	Diffs  []BranchDiff `json:"diffs"`
}
