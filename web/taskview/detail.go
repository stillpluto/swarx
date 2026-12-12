package taskview

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
)

// Reader provides the daemon operations used to build a task view.
type Reader interface {
	GetTask(context.Context, string) (*protocol.TaskSnapshot, error)
	ListBoard(context.Context, string, client.ListBoardOptions) (*protocol.ListBoardResponse, error)
}

type taskView struct {
	ID          string              `json:"id"`
	Title       string              `json:"title"`
	Goal        string              `json:"goal"`
	Status      protocol.TaskStatus `json:"status"`
	WorkspaceID string              `json:"workspace_id"`
	LeadAgent   string              `json:"lead_agent"`
	Round       int                 `json:"round"`
	CreatedAt   time.Time           `json:"created_at"`
	UpdatedAt   time.Time           `json:"updated_at"`
}

type workerView struct {
	ID                   string                `json:"id"`
	Name                 string                `json:"name"`
	Role                 protocol.WorkerRole   `json:"role"`
	Status               protocol.WorkerStatus `json:"status"`
	Driver               string                `json:"driver"`
	Model                string                `json:"model"`
	BranchName           string                `json:"branch_name"`
	Round                int                   `json:"round"`
	WaitingOn            string                `json:"waiting_on"`
	LastActivityAt       *time.Time            `json:"last_activity_at,omitempty"`
	LastActivity         *activityView         `json:"last_activity,omitempty"`
	VerifiedSHA          string                `json:"verified_sha"`
	UnverifiedSubmitSHA  string                `json:"unverified_submit_sha"`
	AssignedVerifierName string                `json:"assigned_verifier_name"`
	Assignment           string                `json:"assignment"`
}

type activityView struct {
	Kind      string    `json:"kind"`
	ToolName  string    `json:"tool_name,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

type postView struct {
	Seq           int64             `json:"seq"`
	Round         int               `json:"round,omitempty"`
	Thread        string            `json:"thread,omitempty"`
	AuthorID      string            `json:"author_id"`
	Kind          protocol.PostKind `json:"kind"`
	Recipients    []string          `json:"recipients"`
	Body          string            `json:"body"`
	CreatedAt     time.Time         `json:"created_at"`
	RefSHA        string            `json:"ref_sha"`
	FailedTests   []string          `json:"failed_tests"`
	ReproSteps    []string          `json:"repro_steps"`
	SubmitPostSeq int64             `json:"submit_post_seq"`
}

type permissionView struct {
	WorkerID string `json:"worker_id"`
	ToolName string `json:"tool_name"`
}

// Detail is the read-only view of a single task.
type Detail struct {
	Snapshot           bool             `json:"snapshot"`
	Task               taskView         `json:"task"`
	Workers            []workerView     `json:"workers"`
	Posts              []postView       `json:"posts"`
	PendingPermissions []permissionView `json:"pending_permissions"`
}

// Read fetches and projects only the requested task, without marking its board read.
func Read(ctx context.Context, c Reader, taskID string, sinceSeq int64) (*Detail, error) {
	if sinceSeq < 0 {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "since_seq must be nonnegative")
	}
	if !validTaskID(taskID) {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "invalid task ID")
	}
	snapshot, err := c.GetTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if snapshot.Task.ID != taskID {
		return nil, protocol.NewError(protocol.ErrInternal, "unexpected task ID in snapshot")
	}
	// Only fetch newly delivered posts. A full reread on every activity event
	// would write duplicate read audits for the entire thread history.
	// Omitting MemberID leaves the lead's own read cursor untouched.
	board, err := c.ListBoard(ctx, taskID, client.ListBoardOptions{SinceSeq: sinceSeq})
	if err != nil {
		return nil, err
	}
	if board.TaskID != "" && board.TaskID != taskID {
		return nil, protocol.NewError(protocol.ErrInternal, "unexpected task ID in board")
	}
	result := &Detail{
		Task:               viewTask(snapshot.Task),
		Workers:            make([]workerView, 0, len(snapshot.Workers)),
		Posts:              make([]postView, 0, len(board.Posts)),
		PendingPermissions: make([]permissionView, 0, len(snapshot.PendingPermissions)),
	}
	states := make(map[string]protocol.WorkerRuntimeState, len(snapshot.WorkerStates))
	for _, state := range snapshot.WorkerStates {
		states[state.WorkerID] = state
	}
	currentWorkers := make(map[string]bool, len(snapshot.Workers))
	for _, worker := range snapshot.Workers {
		// Older records with no round remain visible, as in the daemon.
		if snapshot.Task.Round > 0 && worker.Round > 0 && worker.Round != snapshot.Task.Round {
			continue
		}
		currentWorkers[worker.ID] = true
		state := states[worker.ID]
		activity := state.LastActivityAt
		if activity == nil {
			activity = worker.LastActivityAt
		}
		var lastActivity *activityView
		if event := state.LastActivity; event != nil {
			lastActivity = &activityView{Kind: event.Kind, ToolName: event.ToolName, Timestamp: event.Timestamp}
		}
		result.Workers = append(result.Workers, workerView{
			ID:                   worker.ID,
			Name:                 worker.Name,
			Role:                 worker.Role,
			Status:               worker.Status,
			Driver:               worker.Driver,
			Model:                worker.Model,
			BranchName:           worker.BranchName,
			Round:                worker.Round,
			WaitingOn:            state.WaitingOn,
			LastActivityAt:       activity,
			LastActivity:         lastActivity,
			VerifiedSHA:          worker.VerifiedSHA,
			UnverifiedSubmitSHA:  state.UnverifiedSubmitSHA,
			AssignedVerifierName: state.AssignedVerifierName,
			Assignment:           latestAssignment(worker, snapshot.PendingAssignments),
		})
	}
	for _, post := range board.Posts {
		reproSteps := []string{}
		if steps := post.MetaString("repro_steps"); steps != "" {
			reproSteps = strings.Split(steps, "\n")
		}
		result.Posts = append(result.Posts, postView{
			Seq:           post.Seq,
			Round:         post.Round,
			Thread:        post.Thread,
			AuthorID:      post.AuthorID,
			Kind:          post.Kind,
			Recipients:    append([]string{}, post.Recipients...),
			Body:          post.Body,
			CreatedAt:     post.CreatedAt,
			RefSHA:        post.RefSHA,
			FailedTests:   append([]string{}, post.MetaStrings("failed_tests")...),
			ReproSteps:    reproSteps,
			SubmitPostSeq: post.MetaInt64("submit_post_seq"),
		})
	}
	for _, permission := range snapshot.PendingPermissions {
		if currentWorkers[permission.WorkerID] {
			result.PendingPermissions = append(result.PendingPermissions, permissionView{
				WorkerID: permission.WorkerID, ToolName: permission.ToolName,
			})
		}
	}
	return result, nil
}

func validTaskID(taskID string) bool {
	return taskID != "" && taskID != "." && taskID != ".." && strings.TrimSpace(taskID) == taskID && !strings.Contains(taskID, "/")
}

func latestAssignment(worker protocol.Worker, assignments []protocol.BoardPost) string {
	// The daemon derives pending assignments from board posts in sequence order.
	for _, assignment := range slices.Backward(assignments) {
		if id := assignment.MetaString("target_worker_id"); id != "" {
			if id == worker.ID {
				return assignment.Body
			}
			continue
		}
		target := assignment.MetaString("target_worker_name")
		if target == "" && len(assignment.Recipients) == 1 {
			target = strings.TrimPrefix(strings.TrimSpace(assignment.Recipients[0]), "@")
		}
		if target != "" && (target == worker.Name || target == worker.ID) {
			return assignment.Body
		}
	}
	return ""
}

func viewTask(task protocol.Task) taskView {
	return taskView{
		ID: task.ID, Title: task.Title, Goal: task.Goal, Status: task.Status, WorkspaceID: task.WorkspaceID,
		LeadAgent: task.LeadAgent, Round: task.Round, CreatedAt: task.CreatedAt, UpdatedAt: task.UpdatedAt,
	}
}
