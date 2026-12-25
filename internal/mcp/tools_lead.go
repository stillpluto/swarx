package mcp

import (
	"context"
	"os"
	"strings"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/team"
)

func (s *Server) resolveMCPTaskID(taskID string) string {
	if trimmed := strings.TrimSpace(taskID); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(os.Getenv("SWARX_TASK_ID"))
}

// LeadToolNames returns the names exposed by the lead MCP server.
func LeadToolNames() []string {
	s := &Server{cfg: Config{Mode: ModeLead}}
	s.registerLeadTools()
	names := make([]string, 0, len(s.tools))
	for _, tool := range s.tools {
		names = append(names, tool.Name)
	}
	return names
}

func (s *Server) registerLeadTools() {
	registerTool(s, "swarm_list_profiles", "List authorized presets. For models, set include_models=true and optionally agent. Skip lookup for known IDs.",
		func(ctx context.Context, req protocol.ListProfilesRequest) (*protocol.ListProfilesResponse, error) {
			req.TaskID = s.resolveMCPTaskID(req.TaskID)
			if req.TaskID == "" {
				if req.WorkspacePath == "" {
					req.WorkspacePath = s.cfg.DefaultWorkspacePath
				}
				if req.LeadAgent == "" {
					req.LeadAgent = s.cfg.DefaultLeadAgent
				}
			}
			return s.backend.ListProfiles(ctx, req)
		})

	registerTool(s, "swarm_set_profile", "Save or replace a reusable preset with user authorization. Omitted settings reset to defaults. Use swarm_spawn for one-off choices.",
		func(ctx context.Context, req protocol.SetProfileRequest) (*protocol.ProfileView, error) {
			if req.Scope == "repo" && req.WorkspacePath == "" {
				req.WorkspacePath = s.cfg.DefaultWorkspacePath
			}
			return s.backend.SetProfile(ctx, req)
		})

	registerTool(s, "swarm_team", "Start a new two-member team with formal assignments. Defaults to separate, read-only reviews. Use fix only for authorized edits. Wait for results with swarm_wait.",
		func(ctx context.Context, req team.Request) (*team.Plan, error) {
			if id := s.resolveMCPTaskID(""); id != "" {
				return nil, protocol.Errorf(protocol.ErrConflict, "already in task %s. Use swarm_status and continue that task", id)
			}
			if req.WorkspacePath == "" {
				req.WorkspacePath = s.cfg.DefaultWorkspacePath
			}
			if req.LeadAgent == "" {
				req.LeadAgent = s.cfg.DefaultLeadAgent
			}
			plan, err := team.Prepare(ctx, s.backend, req)
			if err == nil && !req.DryRun {
				err = plan.Launch(ctx, s.backend)
			}
			return plan, err
		})

	registerTool(s, "swarm_create", "Create a task. To reuse an open task provide reuse_task_id. To start another round on a completed task also set reopen=true. isolated=true separates board visibility. Use worktree_mode=on for dedicated Git checkouts.",
		func(ctx context.Context, req protocol.CreateTaskRequest) (*protocol.CreateTaskResponse, error) {
			if req.WorkspacePath == "" {
				req.WorkspacePath = s.cfg.DefaultWorkspacePath
			}
			if req.Reopen && strings.TrimSpace(req.ReuseTaskID) == "" {
				return nil, protocol.NewError(protocol.ErrInvalidArgument, "reopen requires reuse_task_id")
			}
			if req.ReuseTaskID == "" && req.LeadAgent == "" {
				req.LeadAgent = s.cfg.DefaultLeadAgent
			}
			if strings.TrimSpace(req.WorkspacePath) == "" {
				return nil, protocol.NewError(protocol.ErrInvalidArgument, "workspace_path is required")
			}
			if strings.TrimSpace(req.Title) == "" {
				return nil, protocol.NewError(protocol.ErrInvalidArgument, "title is required")
			}
			if strings.TrimSpace(req.Goal) == "" {
				return nil, protocol.NewError(protocol.ErrInvalidArgument, "goal is required")
			}
			if req.WorktreeMode != "" && !req.WorktreeMode.Valid() {
				return nil, protocol.Errorf(protocol.ErrInvalidArgument, "invalid worktree_mode %q", req.WorktreeMode)
			}
			return s.backend.CreateTask(ctx, req)
		})
	registerTaskTool(s, "swarm_spawn", "Spawn with profile_id or agent and exact model. Use branch_name for required naming. Keep the assigned path and branch. Never ask workers to create or switch checkouts. Use initial_assignment=review for read-only reports (read-only reviews and verifiers do not occupy the shared writer slot and do not need worktree=on). For paired checks register a verifier first and pass its name in verifier.",
		func(ctx context.Context, taskID string, args protocol.SpawnWorkerRequest) (*protocol.SpawnWorkerResponse, error) {
			if !args.Role.Valid() {
				return nil, protocol.Errorf(protocol.ErrInvalidArgument, "invalid role %q", args.Role)
			}
			if strings.TrimSpace(args.ProfileID) == "" && (args.Agent == "" || args.Model == "") {
				return nil, protocol.NewError(protocol.ErrInvalidArgument, "profile_id or both agent and model are required")
			}
			if args.Worktree != "" && !args.Worktree.Valid() {
				return nil, protocol.Errorf(protocol.ErrInvalidArgument, "invalid worktree mode %q", args.Worktree)
			}
			args.ForegroundModel = strings.TrimSpace(args.ForegroundModel)
			args.Verifier = strings.TrimSpace(args.Verifier)
			return s.backend.SpawnWorker(ctx, taskID, args)
		})

	registerTool(s, "swarm_wait", "Wait instead of polling. Use task_ids to get one summary per ready task (events: [] on timeout), or task_id for a single summary. Each task resumes from its own cursor.", s.wait)

	registerTool(s, "swarm_status", "Use workspace_path to find open tasks, phases, missing deliveries and up to five recent archives, task_id for one task, or task_ids for a compact overview. For incremental updates pass next back as since_seqs, optionally with timeout_seconds. Never consumes wait notifications.", s.status)

	registerTaskTool(s, "swarm_board", "Read append-only message board posts for a task without advancing the lead's read cursor.",
		func(ctx context.Context, taskID string, q boardQuery) (*protocol.ListBoardResponse, error) {
			return s.listBoard(ctx, taskID, "", q)
		})

	registerTaskTool(s, "swarm_post", "Use revision with assignment_seq to redirect active work, assignment for new work, directed progress for live notes, reply for questions. Progress cannot replace worker_submit.",
		func(ctx context.Context, taskID string, req protocol.PostMessageRequest) (*protocol.PostMessageResponse, error) {
			if req.Kind == "" {
				req.Kind = protocol.PostProgress
			}
			switch req.Kind {
			case protocol.PostAssignment, protocol.PostRevision, protocol.PostReply, protocol.PostProgress:
			default:
				return nil, protocol.Errorf(protocol.ErrInvalidArgument, "invalid post kind %q", req.Kind)
			}
			req.AuthorID = protocol.MemberLead
			return s.backend.PostMessage(ctx, taskID, req)
		})
	registerTaskTool(s, "swarm_manage", "Archive inactive work to release its shared directory. Restore the same round without starting workers. Manage a worker by worker_id. Accept or discard a numbered delivery with a summary. Merge only on explicit user instruction with target_branch, expected_sha and user_authorized=true. New tasks can complete after unpaired submissions without accept. Assigned checks still apply.", s.manage)
}

type waitArgs struct {
	Detail  bool     `json:"detail,omitempty" mcp:"Include the full event for task_id. For task_ids, fetch details by seq from swarm_board."`
	TaskID  string   `json:"task_id,omitempty" mcp:"Single task ID. Omit when using task_ids."`
	TaskIDs []string `json:"task_ids,omitempty" mcp:"Wait for any listed task. Fetch details with swarm_board(task_id, seqs=[seq])."`
	protocol.WaitRequest
}

func (s *Server) wait(ctx context.Context, args waitArgs) (any, error) {
	if args.TaskIDs != nil {
		if len(args.TaskIDs) == 0 || args.TaskID != "" || args.SinceSeq != nil || args.Detail {
			return nil, protocol.NewError(protocol.ErrInvalidArgument, "provide nonempty task_ids without task_id, since_seq or detail")
		}
		return s.backend.WaitMany(ctx, protocol.WaitManyRequest{TaskIDs: args.TaskIDs, TimeoutSeconds: args.TimeoutSeconds})
	}
	id := s.resolveMCPTaskID(args.TaskID)
	if id == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "task_id or task_ids is required")
	}
	resp, err := s.backend.Wait(ctx, id, args.WaitRequest)
	if err != nil || args.Detail {
		return resp, err
	}
	return protocol.WaitResponse{Event: resp.Event.Compact()}, nil
}

type manageArgs struct {
	DiscardAssignments []int64 `json:"discard_assignments" mcp:"For complete only. Withdraw these numbered inactive unsubmitted unpaired assignments atomically with completion. Explain why in summary."`
	AssignmentSeq      int64   `json:"assignment_seq" mcp:"Discard an inactive, unsubmitted unpaired assignment. Stop an active worker first."`
	ReplacementSeq     int64   `json:"replacement_seq" mcp:"Optional delivery number of the same-type delivery replacing a discarded assignment."`
	Action             string  `json:"action" mcp:"Operation to perform." enum:"stop,retry,switch_profile,accept,discard,merge,complete,archive,restore" required:"nonblank"`
	ProfileID          string  `json:"profile_id" mcp:"New profile for switch_profile."`
	Prompt             string  `json:"prompt" mcp:"Optional retry prompt."`
	DeliverySeq        int64   `json:"delivery_seq" mcp:"Delivery number for accept or discard."`
	DeliverySeqs       []int64 `json:"delivery_seqs" mcp:"Candidate delivery numbers for a group discard."`
	RefSHA             string  `json:"ref_sha" mcp:"Verified version for accept."`
	Summary            string  `json:"summary" mcp:"Required evidence for accept, reason for discard, or optional completion summary."`
	Reason             string  `json:"reason" mcp:"Reason for stopping a worker or changing profile."`
	protocol.MergeRequest
}

func (s *Server) manage(ctx context.Context, id string, args manageArgs) (any, error) {
	if len(args.DiscardAssignments) > 0 && args.Action != "complete" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "discard_assignments requires complete")
	}
	if args.ReplacementSeq != 0 && args.Action != "discard" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "replacement_seq requires discard")
	}
	switch args.Action {
	case "archive", "restore":
		var snap *protocol.TaskSnapshot
		var err error
		if args.Action == "archive" {
			snap, err = s.backend.ArchiveTask(ctx, id)
		} else {
			snap, err = s.backend.RestoreTask(ctx, id)
		}
		if err != nil {
			return nil, err
		}
		return compactStatus(snap), nil
	case "stop":
		return s.backend.StopWorker(ctx, id, args.WorkerID, protocol.StopWorkerRequest{Reason: args.Reason})
	case "retry":
		return s.backend.RetryWorker(ctx, id, args.WorkerID, protocol.RetryWorkerRequest{Prompt: args.Prompt})
	case "switch_profile":
		if strings.TrimSpace(args.ProfileID) == "" {
			return nil, protocol.NewError(protocol.ErrInvalidArgument, "profile_id is required for switch_profile")
		}
		return s.backend.SwitchProfile(ctx, id, args.WorkerID, protocol.SwitchProfileRequest{ProfileID: args.ProfileID, Reason: args.Reason})
	case "accept", "discard":
		if strings.TrimSpace(args.Summary) == "" {
			return nil, protocol.NewError(protocol.ErrInvalidArgument, "summary is required")
		}
		result := protocol.VerdictPass
		if args.Action == "discard" {
			result = protocol.VerdictDiscard
		}
		return s.verdict(ctx, id, protocol.VerdictRequest{AssignmentSeq: args.AssignmentSeq, ReplacementSeq: args.ReplacementSeq, ActorID: protocol.MemberLead, DeliverySeq: args.DeliverySeq, DeliverySeqs: args.DeliverySeqs, RefSHA: args.RefSHA, Result: result, Summary: args.Summary})
	case "merge":
		return s.backend.Merge(ctx, id, args.MergeRequest)
	case "complete":
		if args.Reason != "" {
			return nil, protocol.NewError(protocol.ErrInvalidArgument, "complete does not accept a reason or interruption")
		}
		return s.backend.CompleteTask(ctx, id, protocol.CompleteTaskRequest{Summary: args.Summary, DiscardAssignments: args.DiscardAssignments})
	default:
		return nil, protocol.Errorf(protocol.ErrInvalidArgument, "invalid action %q", args.Action)
	}
}

type boardQuery struct {
	SinceSeq int64   `json:"since_seq" mcp:"Only return posts after this board sequence number." mcpWorker:"Return only posts with seq greater than since_seq."`
	Seqs     []int64 `json:"seqs" mcp:"Optional list of specific board sequence numbers to fetch (cannot be combined with since_seq or limit)."`
	Limit    int     `json:"limit" mcp:"Maximum number of posts to return."`
}

func (s *Server) listBoard(ctx context.Context, taskID, memberID string, q boardQuery) (*protocol.ListBoardResponse, error) {
	return s.backend.ListBoard(ctx, taskID, client.ListBoardOptions{
		MemberID: memberID, SinceSeq: q.SinceSeq, Seqs: q.Seqs, Limit: q.Limit,
	})
}
