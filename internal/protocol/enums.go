// Package protocol defines the shared wire contract for swarxd and the swarx
// CLI / MCP server.
//
// All enums serialize as explicit lowercase snake_case strings in JSON and
// SQLite. Call Valid() on incoming values at API and config boundaries.
package protocol

import "strings"

// APIVersion is the single wire protocol version checked between CLI/MCP and swarxd.
const APIVersion = 2

// TaskStatus represents the lifecycle state of a swarm task.
type TaskStatus string

const (
	TaskActive              TaskStatus = "active"
	TaskWaitingConfirmation TaskStatus = "waiting_confirmation"
	TaskWaitingMerge        TaskStatus = "waiting_merge"
	TaskArchived            TaskStatus = "archived"
	TaskCompleted           TaskStatus = "completed"
	TaskFailed              TaskStatus = "failed"
	TaskCancelled           TaskStatus = "cancelled"
)

func (s TaskStatus) Valid() bool {
	switch s {
	case TaskActive, TaskWaitingConfirmation, TaskWaitingMerge, TaskArchived, TaskCompleted, TaskFailed, TaskCancelled:
		return true
	}
	return false
}

// Terminal reports whether a task has reached an irreversible terminal state
// (`failed` or `cancelled`). Completed tasks enter a standby state that may be
// reopened for another collaboration round.
func (s TaskStatus) Terminal() bool {
	return s == TaskFailed || s == TaskCancelled
}

// Closed excludes archived rounds from scheduling. Only Finished rounds
// can give up the checkout needed to resume a member.
func (s TaskStatus) Closed() bool {
	return s == TaskArchived || s.Finished()
}

func (s TaskStatus) Finished() bool {
	return s == TaskCompleted || s.Terminal()
}

// WorkerStatus represents the lifecycle state of a background worker.
type WorkerStatus string

const (
	WorkerStarting             WorkerStatus = "starting"
	WorkerRunning              WorkerStatus = "running"
	WorkerIdle                 WorkerStatus = "idle"
	WorkerWaitingClarification WorkerStatus = "waiting_clarification"
	WorkerFailed               WorkerStatus = "failed"
	WorkerQuotaExhausted       WorkerStatus = "quota_exhausted"
	WorkerStopped              WorkerStatus = "stopped"
)

func (s WorkerStatus) Valid() bool {
	switch s {
	case WorkerStarting, WorkerRunning, WorkerIdle, WorkerWaitingClarification,
		WorkerFailed, WorkerQuotaExhausted, WorkerStopped:
		return true
	}
	return false
}

// Active reports whether the worker is actively executing or starting a turn.
func (s WorkerStatus) Active() bool { return s == WorkerStarting || s == WorkerRunning }

// Blocked reports whether the worker is paused waiting for external input.
func (s WorkerStatus) Blocked() bool { return s == WorkerWaitingClarification }

// WorkerRole represents the responsibility assigned to a background worker.
type WorkerRole string

const (
	RoleFixer    WorkerRole = "fixer"
	RoleVerifier WorkerRole = "verifier"
	RoleGeneral  WorkerRole = "general"
)

func (r WorkerRole) Valid() bool {
	return r == RoleFixer || r == RoleVerifier || r == RoleGeneral
}

// PostKind classifies an append-only board post.
type PostKind string

const (
	PostMergePaused   PostKind = "merge_paused"
	PostAssignment    PostKind = "assignment"
	PostRevision      PostKind = "revision"
	PostProgress      PostKind = "progress"
	PostSubmit        PostKind = "submit"
	PostVerdict       PostKind = "verdict"
	PostTaskArchived  PostKind = "task_archived"
	PostTaskRestored  PostKind = "task_restored"
	PostTaskCompleted PostKind = "task_completed"
	PostTaskCancelled PostKind = "task_cancelled"
	PostTaskReopened  PostKind = "task_reopened"
	PostClarification PostKind = "clarification"
	PostReply         PostKind = "reply"
	PostEscalation    PostKind = "escalation"
	PostMonitorPing   PostKind = "monitor_ping"
)

func (k PostKind) Valid() bool {
	switch k {
	case PostMergePaused, PostAssignment, PostRevision, PostProgress, PostSubmit, PostVerdict,
		PostTaskArchived, PostTaskRestored, PostTaskCompleted, PostTaskCancelled, PostTaskReopened, PostClarification, PostReply,
		PostEscalation, PostMonitorPing:
		return true
	}
	return false
}

// AssignmentType distinguishes implementation and independent review work.
type AssignmentType string

const (
	AssignmentImplementation AssignmentType = "implementation"
	AssignmentReview         AssignmentType = "review"
)

func (a AssignmentType) Valid() bool {
	return a == AssignmentImplementation || a == AssignmentReview
}

// VerdictResult is the unified outcome of a verification, review, or candidate decision.
type VerdictResult string

const (
	VerdictPass    VerdictResult = "pass"
	VerdictFail    VerdictResult = "fail"
	VerdictDiscard VerdictResult = "discard"
)

func (r VerdictResult) Valid() bool {
	return r == VerdictPass || r == VerdictFail || r == VerdictDiscard
}

// DeliveryStatus tracks the materialized state of a delivery.
type DeliveryStatus string

const (
	DeliveryPending    DeliveryStatus = "pending"
	DeliveryUnverified DeliveryStatus = "unverified"
	DeliveryPass       DeliveryStatus = "pass"
	DeliveryFail       DeliveryStatus = "fail"
	DeliveryDiscard    DeliveryStatus = "discard"
	DeliverySuperseded DeliveryStatus = "superseded"
)

// VersionKind identifies what revision anchor a delivery or verification binds to.
type VersionKind string

const (
	VersionCommit      VersionKind = "commit"
	VersionTree        VersionKind = "tree"
	VersionReport      VersionKind = "report"
	VersionUnversioned VersionKind = "unversioned"
)

// WorktreeMode selects whether workers share the workspace or get isolated git
// worktrees.
type WorktreeMode string

const (
	WorktreeAuto WorktreeMode = "auto"
	WorktreeOn   WorktreeMode = "on"
	WorktreeOff  WorktreeMode = "off"
)

func (m WorktreeMode) Valid() bool {
	return m == WorktreeAuto || m == WorktreeOn || m == WorktreeOff
}

// WorktreeScope describes the working directory prepared for a member.
type WorktreeScope string

const (
	WorktreeShared   WorktreeScope = "shared"
	WorktreeIsolated WorktreeScope = "isolated"
)

// TaskRootGitKind identifies the task checkout from which a member was spawned.
type TaskRootGitKind string

const (
	TaskRootGitCheckout       TaskRootGitKind = "checkout"
	TaskRootGitLinkedWorktree TaskRootGitKind = "linked_worktree"
)

// WorktreeReason records the decision made when preparing a member's workspace.
type WorktreeReason string

const (
	WorktreeReasonNamedBranch     WorktreeReason = "named_branch"
	WorktreeReasonModeOn          WorktreeReason = "mode_on"
	WorktreeReasonModeOff         WorktreeReason = "mode_off"
	WorktreeReasonAutoVerifier    WorktreeReason = "auto_verifier"
	WorktreeReasonAutoNoWriters   WorktreeReason = "auto_no_active_writers"
	WorktreeReasonAutoOtherWriter WorktreeReason = "auto_other_active_writer"
	WorktreeReasonGitUnavailable  WorktreeReason = "git_unavailable"
	WorktreeReasonSharedOnly      WorktreeReason = "shared_only"
)

// WaitEventType classifies an event returned by swarm_wait.
type WaitEventType string

const (
	EventClarificationRequested WaitEventType = "clarification_requested"
	EventReworkEscalated        WaitEventType = "rework_escalated"
	EventMergeConflict          WaitEventType = "merge_conflict"
	EventReadyForLead           WaitEventType = "ready_for_lead"
	EventMonitorPing            WaitEventType = "monitor_ping"
	EventIdleWithoutDelivery    WaitEventType = "idle_without_delivery"
	EventBoardMessage           WaitEventType = "board_message"
	EventHeartbeat              WaitEventType = "heartbeat"
)

func (t WaitEventType) Valid() bool {
	switch t {
	case EventClarificationRequested, EventReworkEscalated, EventMergeConflict,
		EventReadyForLead, EventMonitorPing, EventIdleWithoutDelivery, EventBoardMessage, EventHeartbeat:
		return true
	}
	return false
}

// NeedsLead reports whether this wait event requires attention from the lead,
// rather than being a periodic timeout heartbeat.
func (t WaitEventType) NeedsLead() bool { return t.Valid() && t != EventHeartbeat }

// StreamEventType classifies real-time daemon SSE events pushed to clients.
type StreamEventType string

const (
	StreamTaskUpdated     StreamEventType = "task_updated"
	StreamTaskListUpdated StreamEventType = "task_list_updated"
	StreamWorkerUpdated   StreamEventType = "worker_updated"
	StreamWorkerActivity  StreamEventType = "worker_activity"
	StreamBoardPosted     StreamEventType = "board_posted"
	StreamWaitEvent       StreamEventType = "wait_event"
	StreamKeepalive       StreamEventType = "keepalive"
)

// Well-known official CLI agent identifiers used in profiles.yaml.
const (
	AgentAntigravity = "agy"
	AgentCodex       = "codex"
	AgentPi          = "pi"
	AgentOpenCode    = "opencode"
	AgentClaude      = "claude"
)

// Well-known board participant identifiers.
const (
	MemberLead    = "lead"
	MemberMonitor = "monitor"
	MemberUser    = "user"
	MemberAll     = "all"
)

// IsReservedMemberName reports whether name collides (case-insensitively) with
// a built-in board participant or role-group mention alias.
func IsReservedMemberName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case MemberLead, MemberAll, MemberUser, MemberMonitor,
		"verifiers", "fixers", "generals":
		return true
	default:
		return false
	}
}

// DefaultReworkLimit is the default number of failed verification rounds before
// rework escalates to the foreground lead.
const DefaultReworkLimit = 3
