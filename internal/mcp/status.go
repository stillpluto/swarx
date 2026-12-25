package mcp

import (
	"context"
	"fmt"

	"github.com/stillpluto/swarx/internal/buildinfo"
	"github.com/stillpluto/swarx/internal/protocol"
)

var mcpBuildID = buildinfo.Current

func (s *Server) daemonWarning() string {
	b, ok := s.backend.(interface{ DaemonBuildID() string })
	if !ok {
		return ""
	}
	want, got := mcpBuildID(), b.DaemonBuildID()
	if want == "" || got == "" || got == want {
		return ""
	}
	return fmt.Sprintf("running swarxd (build %s) differs from this swarx binary (%s); restart swarxd when active tasks finish", got, want)
}

type statusArgs struct {
	TaskID string `json:"task_id,omitempty" mcp:"Single task ID. Omit for a multi-task overview."`
	Detail bool   `json:"detail,omitempty" mcp:"Return the full single-task snapshot. Defaults to compact status."`
	protocol.OverviewRequest
}

func (s *Server) status(ctx context.Context, args statusArgs) (any, error) {
	if args.WorkspacePath != "" || args.TaskIDs != nil || args.SinceSeqs != nil || args.TimeoutSeconds != 0 {
		if args.TaskID != "" || args.Detail {
			return nil, protocol.NewError(protocol.ErrInvalidArgument, "task_id and detail are for single-task status only")
		}
		resp, err := s.backend.Overview(ctx, args.OverviewRequest)
		if err == nil && resp != nil {
			resp.DaemonWarning = s.daemonWarning()
		}
		return resp, err
	}
	taskID := s.resolveMCPTaskID(args.TaskID)
	if taskID == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "provide task_id, task_ids or workspace_path")
	}
	snapshot, err := s.backend.GetTask(ctx, taskID)
	if err != nil || args.Detail {
		return snapshot, err
	}
	out := compactStatus(snapshot)
	out.DaemonWarning = s.daemonWarning()
	return out, nil
}

// Compact status projects the existing snapshot for the foreground MCP session.
// Board sequence numbers let the lead retrieve full assignments, submissions,
// verdicts and questions when needed.
type taskStatus struct {
	DaemonWarning string `json:"daemon_warning,omitempty"`
	Task          struct {
		protocol.TaskLifecycle
		ID                 string                `json:"id"`
		Status             protocol.TaskStatus   `json:"status"`
		Round              int                   `json:"round"`
		LeadCompletion     bool                  `json:"lead_completion"`
		Isolated           bool                  `json:"isolated,omitempty"`
		ActiveWorktreeMode protocol.WorktreeMode `json:"active_worktree_mode"`
	} `json:"task"`
	Workspace struct {
		ID       string `json:"id"`
		RootPath string `json:"root_path"`
	} `json:"workspace"`
	Workers               []workerStatus               `json:"workers"`
	Assignments           []assignmentStatus           `json:"assignments,omitempty"`
	Deliveries            []deliveryStatus             `json:"deliveries,omitempty"`
	PendingClarifications []clarificationStatus        `json:"pending_clarifications,omitempty"`
	WaitingMerge          []protocol.MergeConflictInfo `json:"waiting_merge,omitempty"`
	Verification          string                       `json:"verification"`
	ReadyToComplete       bool                         `json:"ready_to_complete,omitempty"`
	LatestBoardSeq        int64                        `json:"latest_board_seq"`
	UnreadLeadCount       int                          `json:"unread_lead_count"`
	NextAction            string                       `json:"next_action,omitempty"`
}

type workerStatus struct {
	ID               string                `json:"id"`
	Name             string                `json:"name"`
	Role             protocol.WorkerRole   `json:"role"`
	Status           protocol.WorkerStatus `json:"status"`
	LastError        string                `json:"last_error,omitempty"`
	WaitingOn        string                `json:"waiting_on,omitempty"`
	AssignedVerifier string                `json:"assigned_verifier,omitempty"`
	WorktreePath     string                `json:"worktree_path,omitempty"`
	BranchName       string                `json:"branch_name,omitempty"`
	VerifiedSHA      string                `json:"verified_sha,omitempty"`
}

type assignmentStatus struct {
	Seq            int64                   `json:"seq"`
	WorkerID       string                  `json:"worker_id"`
	Type           protocol.AssignmentType `json:"type"`
	VerifierID     string                  `json:"verifier_id,omitempty"`
	VersionKind    protocol.VersionKind    `json:"version_kind,omitempty"`
	VersionRef     string                  `json:"version_ref,omitempty"`
	CoveredSubmits []int64                 `json:"covered_submits,omitempty"`
	LatestSubmit   int64                   `json:"latest_submit_seq,omitempty"`
	Status         protocol.DeliveryStatus `json:"status"`
}

type deliveryStatus struct {
	WorkspaceWarning string `json:"workspace_warning,omitempty"`

	Seq           int64                   `json:"seq"`
	AssignmentSeq int64                   `json:"assignment_seq"`
	AuthorID      string                  `json:"author_id"`
	VerifierID    string                  `json:"verifier_id,omitempty"`
	VersionKind   protocol.VersionKind    `json:"version_kind,omitempty"`
	VersionRef    string                  `json:"version_ref,omitempty"`
	VerifiedRef   string                  `json:"verified_ref,omitempty"`
	Status        protocol.DeliveryStatus `json:"status"`
	VerdictSeq    int64                   `json:"verdict_seq,omitempty"`
	VerdictBy     string                  `json:"verdict_by,omitempty"`
}

type clarificationStatus struct {
	Seq      int64  `json:"seq"`
	AuthorID string `json:"author_id"`
	WorkerID string `json:"worker_id,omitempty"`
}

func compactStatus(s *protocol.TaskSnapshot) taskStatus {
	out := taskStatus{
		Workers:         make([]workerStatus, 0, len(s.Workers)),
		Verification:    s.Verification,
		ReadyToComplete: s.ReadyToComplete,
		LatestBoardSeq:  s.LatestBoardSeq,
		UnreadLeadCount: s.UnreadLeadCount,
		NextAction:      s.NextAction,
	}
	out.Task.ID = s.Task.ID
	out.Task.TaskLifecycle = s.Task.TaskLifecycle
	out.Task.Status = s.Task.Status
	out.Task.Round = s.Task.Round
	out.Task.LeadCompletion = s.Task.LeadCompletion
	out.Task.Isolated = s.Task.Isolated
	out.Task.ActiveWorktreeMode = s.Task.ActiveWorktreeMode
	out.Workspace.ID = s.Workspace.ID
	out.Workspace.RootPath = s.Workspace.RootPath
	waitingOn := make(map[string]string, len(s.WorkerStates))
	for _, state := range s.WorkerStates {
		waitingOn[state.WorkerID] = state.WaitingOn
	}
	for _, w := range s.Workers {
		out.Workers = append(out.Workers, workerStatus{
			ID: w.ID, Name: w.Name, Role: w.Role,
			Status: w.Status, LastError: w.FailureSummary(), WaitingOn: waitingOn[w.ID], AssignedVerifier: w.AssignedVerifier,
			WorktreePath: w.WorktreePath, BranchName: w.BranchName, VerifiedSHA: w.VerifiedSHA,
		})
	}
	for _, a := range s.Assignments {
		out.Assignments = append(out.Assignments, assignmentStatus{
			Seq: a.Seq, WorkerID: a.WorkerID, Type: a.Type,
			VerifierID: a.VerifierID, VersionKind: a.VersionKind, VersionRef: a.VersionRef,
			CoveredSubmits: a.CoveredSubmits, LatestSubmit: a.LatestSubmit, Status: a.Status,
		})
	}
	for _, d := range s.Deliveries {
		if d.Status == protocol.DeliverySuperseded {
			continue
		}
		out.Deliveries = append(out.Deliveries, compactDelivery(d))
	}
	for _, p := range s.PendingClarifications {
		out.PendingClarifications = append(out.PendingClarifications, clarificationStatus{
			Seq: p.Seq, AuthorID: p.AuthorID, WorkerID: p.MetaString("worker_id"),
		})
	}
	for _, m := range s.WaitingMerge {
		m.ConflictedFiles = nil
		m.Message = ""
		out.WaitingMerge = append(out.WaitingMerge, m)
	}
	return out
}

func compactDelivery(d protocol.Delivery) deliveryStatus {
	if d.VerifiedRef == d.VersionRef {
		d.VerifiedRef = ""
	}
	return deliveryStatus{
		WorkspaceWarning: d.WorkspaceWarning,
		Seq:              d.Seq, AssignmentSeq: d.AssignmentSeq, AuthorID: d.AuthorID, VerifierID: d.VerifierID,
		VersionKind: d.VersionKind, VersionRef: d.VersionRef, VerifiedRef: d.VerifiedRef,
		Status: d.Status, VerdictSeq: d.VerdictSeq, VerdictBy: d.VerdictBy,
	}
}

// Writes acknowledge routing and recorded versions. The caller already has
// the submitted report, and can retrieve the persisted copy by post number.
type postReceipt struct {
	Seq        int64             `json:"seq"`
	Kind       protocol.PostKind `json:"kind"`
	Recipients []string          `json:"recipients,omitempty"`
}

type submitReceipt struct {
	Post     postReceipt    `json:"post"`
	Delivery deliveryStatus `json:"delivery"`
	RefSHA   string         `json:"ref_sha,omitempty"`
}

func (s *Server) submit(ctx context.Context, req protocol.SubmitRequest) (submitReceipt, error) {
	req.WorkerID = s.cfg.WorkerID
	resp, err := s.backend.Submit(ctx, s.cfg.TaskID, req)
	if err != nil {
		return submitReceipt{}, err
	}
	return submitReceipt{Post: postReceipt{resp.Post.Seq, resp.Post.Kind, resp.Post.Recipients}, Delivery: compactDelivery(resp.Delivery), RefSHA: resp.RefSHA}, nil
}

type verdictReceipt struct {
	Post       postReceipt         `json:"post"`
	Deliveries []deliveryStatus    `json:"deliveries,omitempty"`
	Escalated  bool                `json:"escalated,omitempty"`
	ReworkNum  int                 `json:"rework_num,omitempty"`
	TaskStatus protocol.TaskStatus `json:"task_status,omitempty"`
}

func (s *Server) verdict(ctx context.Context, id string, req protocol.VerdictRequest) (verdictReceipt, error) {
	resp, err := s.backend.Verdict(ctx, id, req)
	if err != nil {
		return verdictReceipt{}, err
	}
	out := verdictReceipt{Post: postReceipt{resp.Post.Seq, resp.Post.Kind, resp.Post.Recipients}, Escalated: resp.Escalated, ReworkNum: resp.ReworkNum, TaskStatus: resp.TaskStatus}
	for _, d := range resp.Deliveries {
		out.Deliveries = append(out.Deliveries, compactDelivery(d))
	}
	return out, nil
}
