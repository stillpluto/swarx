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

type leadTaskArgs struct {
	TaskID string `json:"task_id"`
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
	registerTool(s, "swarm_list_profiles", "List authorized member presets and runtime ACP model choices for a workspace or task.",
		func(ctx context.Context, req protocol.ListProfilesRequest) (*protocol.ListProfilesResponse, error) {
			req.IncludeModels = true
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

	registerTool(s, "swarm_team", "Start a new two-member team with formal assignments. Defaults to separate, read-only reviews. Use fix only for authorized edits. Follow task.id with swarm_status and swarm_board before final review."+taskViewDescription,
		func(ctx context.Context, args struct {
			team.Request
			taskViewArgs
		}) (CallToolResult, error) {
			if err := args.taskViewArgs.validate(); err != nil {
				return CallToolResult{}, err
			}
			if id := s.resolveMCPTaskID(""); id != "" {
				return CallToolResult{}, protocol.Errorf(protocol.ErrConflict, "already in task %s. Use swarm_status and continue that task", id)
			}
			req := args.Request
			if req.WorkspacePath == "" {
				req.WorkspacePath = s.cfg.DefaultWorkspacePath
			}
			if req.LeadAgent == "" {
				req.LeadAgent = s.cfg.DefaultLeadAgent
			}
			plan, err := team.Prepare(ctx, s.backend, req)
			if err != nil || req.DryRun {
				return toolJSONResult(plan), err
			}
			if err := plan.Launch(ctx, s.backend); err != nil {
				return CallToolResult{}, err
			}
			view, meta := s.taskView(ctx, plan.Task.ID, args.View)
			plan.View = view
			result := toolJSONResult(plan)
			result.Meta = meta
			return result, nil
		})

	registerTool(s, "swarm_create_task", "Create a task using the workspace policy. Without overrides, delegable permission requests are approved automatically and lead merge is disabled. Only the user can change these settings."+taskViewDescription,
		func(ctx context.Context, args struct {
			protocol.CreateTaskRequest
			taskViewArgs
		}) (CallToolResult, error) {
			if err := args.taskViewArgs.validate(); err != nil {
				return CallToolResult{}, err
			}
			req := args.CreateTaskRequest
			if req.LeadApprovalMode != "" || req.AllowLeadMerge || (req.AllowLeadMergeOverride != nil && *req.AllowLeadMergeOverride) {
				return CallToolResult{}, protocol.NewError(protocol.ErrForbidden, "foreground lead cannot set lead_approval_mode or allow_lead_merge via MCP; configure default_approval_mode / default_allow_lead_merge in policy.yaml or ask the user to run swarx approve-mode")
			}
			if req.WorkspacePath == "" {
				req.WorkspacePath = s.cfg.DefaultWorkspacePath
			}
			req.ReuseTaskID = s.resolveMCPTaskID(req.ReuseTaskID)
			if req.ReuseTaskID == "" && req.LeadAgent == "" {
				req.LeadAgent = s.cfg.DefaultLeadAgent
			}
			if strings.TrimSpace(req.WorkspacePath) == "" {
				return CallToolResult{}, protocol.NewError(protocol.ErrInvalidArgument, "workspace_path is required")
			}
			if strings.TrimSpace(req.Title) == "" {
				return CallToolResult{}, protocol.NewError(protocol.ErrInvalidArgument, "title is required")
			}
			if strings.TrimSpace(req.Goal) == "" {
				return CallToolResult{}, protocol.NewError(protocol.ErrInvalidArgument, "goal is required")
			}
			if req.WorktreeMode != "" && !req.WorktreeMode.Valid() {
				return CallToolResult{}, protocol.Errorf(protocol.ErrInvalidArgument, "invalid worktree_mode %q", req.WorktreeMode)
			}
			res, err := s.backend.CreateTask(ctx, req)
			if err != nil || res == nil {
				return toolJSONResult(res), err
			}
			response := *res
			view, meta := s.taskView(ctx, response.Task.ID, args.View)
			response.View = view
			result := toolJSONResult(response)
			result.Meta = meta
			return result, nil
		})

	registerTaskTool(s, "swarm_spawn", "Spawn a worker with an allowed profile_id or an agent and exact catalog model ID.",
		func(ctx context.Context, taskID string, args struct {
			protocol.SpawnWorkerRequest
			Profile string `json:"profile"` // ergonomic alias
		}) (*protocol.SpawnWorkerResponse, error) {
			if args.ProfileID == "" {
				args.ProfileID = args.Profile
			}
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
			return s.backend.SpawnWorker(ctx, taskID, args.SpawnWorkerRequest)
		})

	registerBackendTaskTool(s, "swarm_wait", "Block until the next actionable swarm event (permission_requested, clarification_requested, rework_escalated, merge_conflict, ready_for_lead, board_message, monitor_ping) or timeout heartbeat. When since_seq is omitted, the server deduplicates by the lead cursor and does not replay already-processed events.",
		Backend.Wait)

	registerTaskTool(s, "swarm_status", "Fetch the current task snapshot, including pending permissions and each worker's working directory and recorded worktree decision.",
		func(ctx context.Context, taskID string, _ struct{}) (*protocol.TaskSnapshot, error) {
			return s.backend.GetTask(ctx, taskID)
		})

	registerTaskTool(s, "swarm_board", "Read append-only message board posts for a task without advancing the lead's read cursor.",
		func(ctx context.Context, taskID string, q boardQuery) (*protocol.ListBoardResponse, error) {
			return s.listBoard(ctx, taskID, "", q)
		})

	registerBackendTaskTool(s, "swarm_thread", "List or manage communication threads for the task. Isolate before spawning members for an independent round. Use advance to record a lead decision to release a stalled barrier.",
		Backend.Thread)

	registerTaskTool(s, "swarm_inbox", "Fetch unread board posts, pending permission requests, and waiting merge conflicts for the lead (or specified member).",
		func(ctx context.Context, taskID string, args struct {
			MemberID string `json:"member_id" mcp:"Member ID to fetch inbox for (defaults to 'lead')."`
		}) (*protocol.InboxResponse, error) {
			if args.MemberID == "" {
				args.MemberID = protocol.MemberLead
			}
			return s.backend.Inbox(ctx, taskID, args.MemberID)
		})

	registerTaskTool(s, "swarm_assign", "Give one available member in the current task round a new implementation or independent review deliverable. Include the deliverable and acceptance criteria in body. Use swarm_post for coordination or follow-up on existing work.",
		func(ctx context.Context, taskID string, args struct {
			Member         string                  `json:"member" mcp:"One available member name or ID in the current task round." required:"nonblank"`
			AssignmentType protocol.AssignmentType `json:"assignment_type" mcp:"Type of deliverable." required:"true" enum:"implementation,review"`
			Body           string                  `json:"body" mcp:"Deliverable and acceptance criteria." required:"nonblank"`
			RefSHA         string                  `json:"ref_sha" mcp:"Optional Git commit SHA reference for an implementation assignment. Swarx records the current workspace version for a review assignment."`
		}) (*protocol.PostMessageResponse, error) {
			if !args.AssignmentType.Valid() {
				return nil, protocol.NewError(protocol.ErrInvalidArgument, "assignment_type must be implementation or review")
			}
			return s.backend.PostMessage(ctx, taskID, protocol.PostMessageRequest{
				AuthorID:       protocol.MemberLead,
				Kind:           protocol.PostAssignment,
				AssignmentType: args.AssignmentType,
				Recipients:     []string{args.Member},
				Body:           args.Body,
				RefSHA:         args.RefSHA,
			})
		})

	registerTaskTool(s, "swarm_post", "Post to the task board or to a named communication thread as the foreground lead. Use progress for coordination or follow-up, and swarm_assign to give an existing member a new deliverable.",
		func(ctx context.Context, taskID string, req protocol.PostMessageRequest) (*protocol.PostMessageResponse, error) {
			if req.Kind == "" {
				req.Kind = protocol.PostProgress
			}
			if !req.Kind.Valid() {
				return nil, protocol.Errorf(protocol.ErrInvalidArgument, "invalid post kind %q", req.Kind)
			}
			req.AuthorID = protocol.MemberLead
			req.AssignmentSeq, req.ReviewSeq, req.Result = 0, 0, ""
			return s.backend.PostMessage(ctx, taskID, req)
		})

	registerTaskTool(s, "swarm_reply", "Answer a worker's clarification. Resolve routine details from existing instructions. For unresolved business decisions, ask the user in this conversation first, then relay their answer using reply_to_seq.",
		func(ctx context.Context, taskID string, req protocol.ReplyRequest) (*protocol.PostMessageResponse, error) {
			req.AuthorID = protocol.MemberLead
			return s.backend.Reply(ctx, taskID, req)
		})

	registerTaskTool(s, "swarm_approve", "Resolve a delegated permission request. For manual mode or a non_delegable request, present the scope to the user in this conversation and have them decide via swarx approve. Never act as the user.",
		func(ctx context.Context, taskID string, args struct {
			PermissionID string `json:"permission_id" mcp:"Pending permission request ID." required:"nonblank"`
			protocol.ApprovePermissionRequest
		}) (*protocol.ApprovePermissionResponse, error) {
			if !args.Decision.Resolved() {
				return nil, protocol.Errorf(protocol.ErrInvalidArgument, "decision must be 'allow' or 'deny', got %q", args.Decision)
			}
			// Always stamp DecidedByLeadDelegated so the daemon enforces task approval mode
			// and preserves an accurate audit trail (never spoofing DecidedByUser).
			args.DecidedBy = protocol.DecidedByLeadDelegated
			return s.backend.ApprovePermission(ctx, taskID, args.PermissionID, args.ApprovePermissionRequest)
		})

	registerTaskTool(s, "swarm_merge", "Merge a verified worker worktree branch into the main branch/workspace (requires explicit user allow_lead_merge authorization).",
		func(ctx context.Context, taskID string, req protocol.MergeRequest) (*protocol.MergeResponse, error) {
			// Always stamp Actor=lead (and never AllowLeadFlag) so daemon enforces
			// explicit user authorization (task.AllowLeadMerge).
			req.Actor = protocol.MemberLead
			req.AllowLeadFlag = nil
			return s.backend.Merge(ctx, taskID, req)
		})

	registerTaskTool(s, "swarm_worker", "Manage an existing worker: stop a running/waiting worker, retry a failed/stopped worker, or switch its profile.",
		func(ctx context.Context, taskID string, args struct {
			WorkerID  string `json:"worker_id" mcp:"Target worker ID or name." required:"nonblank"`
			Action    string `json:"action" mcp:"Worker management action." required:"true" enum:"stop,retry,switch_profile"`
			ProfileID string `json:"profile_id" mcp:"New allowlisted profile ID (required when action is 'switch_profile')."`
			Reason    string `json:"reason" mcp:"Optional reason (for 'stop' or 'switch_profile')."`
			Prompt    string `json:"prompt" mcp:"Optional follow-up prompt (for 'retry')."`
		}) (*protocol.WorkerActionResponse, error) {
			switch args.Action {
			case "stop":
				return s.backend.StopWorker(ctx, taskID, args.WorkerID, protocol.StopWorkerRequest{Reason: args.Reason})
			case "retry":
				return s.backend.RetryWorker(ctx, taskID, args.WorkerID, protocol.RetryWorkerRequest{Prompt: args.Prompt})
			case "switch_profile":
				if strings.TrimSpace(args.ProfileID) == "" {
					return nil, protocol.NewError(protocol.ErrInvalidArgument, "profile_id is required for switch_profile")
				}
				return s.backend.SwitchProfile(ctx, taskID, args.WorkerID, protocol.SwitchProfileRequest{
					ProfileID: args.ProfileID,
					Reason:    args.Reason,
				})
			default:
				return nil, protocol.Errorf(protocol.ErrInvalidArgument, "invalid action %q (want stop, retry, or switch_profile)", args.Action)
			}
		})

	registerBackendTaskTool(s, "swarm_complete", "Complete a task after reviewing persisted board evidence. Without an explicit interruption the daemon rejects active workers or unresolved submissions.",
		Backend.CompleteTask)

	registerTaskTool(s, "swarm_reopen", "Reopen a completed task for a new collaboration round while preserving prior-round history and isolating same-name workers."+taskViewDescription,
		func(ctx context.Context, taskID string, args struct {
			protocol.ReopenTaskRequest
			taskViewArgs
		}) (CallToolResult, error) {
			if err := args.taskViewArgs.validate(); err != nil {
				return CallToolResult{}, err
			}
			res, err := s.backend.ReopenTask(ctx, taskID, args.ReopenTaskRequest)
			if err != nil || res == nil {
				return toolJSONResult(res), err
			}
			response := *res
			view, meta := s.taskView(ctx, response.Task.ID, args.View)
			response.View = view
			result := toolJSONResult(response)
			result.Meta = meta
			return result, nil
		})
}

func registerBackendTaskTool[Args, Res any](s *Server, name, description string, fn func(Backend, context.Context, string, Args) (Res, error)) {
	registerTaskTool(s, name, description, func(ctx context.Context, taskID string, args Args) (Res, error) {
		return fn(s.backend, ctx, taskID, args)
	})
}

type boardQuery struct {
	SinceSeq int64   `json:"since_seq" mcp:"Only return posts after this board sequence number." mcpWorker:"Return only posts with seq greater than since_seq."`
	Seqs     []int64 `json:"seqs" mcp:"Optional list of specific board sequence numbers to fetch (cannot be combined with since_seq)."`
	Limit    int     `json:"limit" mcp:"Maximum number of posts to return."`
	Thread   string  `json:"thread" mcp:"Only return posts from this thread. Does not advance the overall board read cursor."`
}

func (s *Server) listBoard(ctx context.Context, taskID, memberID string, q boardQuery) (*protocol.ListBoardResponse, error) {
	if len(q.Seqs) > 0 && q.SinceSeq > 0 {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "seqs and since_seq cannot be used together")
	}
	for _, seq := range q.Seqs {
		if seq <= 0 {
			return nil, protocol.NewError(protocol.ErrInvalidArgument, "seqs must contain positive integers")
		}
	}
	return s.backend.ListBoard(ctx, taskID, client.ListBoardOptions{
		MemberID: memberID, SinceSeq: q.SinceSeq, Seqs: q.Seqs, Limit: q.Limit, Thread: q.Thread,
	})
}
