package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/stillpluto/swarx/internal/agysession"
	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/codexsession"
	"github.com/stillpluto/swarx/internal/protocol"
)

func (a *invocation) resolveTaskIDFlag(_ context.Context, taskID string) (string, error) {
	if taskID = strings.TrimSpace(taskID); taskID != "" {
		return taskID, nil
	}
	return strings.TrimSpace(os.Getenv("SWARX_TASK_ID")), nil
}

func explicitFlags(fs *flag.FlagSet) map[string]bool {
	set := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	return set
}

func (a *invocation) taskFlagSet(name string, taskID *string) *flag.FlagSet {
	fs := a.newFlagSet(name)
	fs.StringVar(taskID, "task", "", "Task ID (defaults to the current task context)")
	return fs
}

func (a *invocation) parseTaskFlags(ctx context.Context, fs *flag.FlagSet, args []string, taskID *string, allowPositional bool) (int, bool) {
	if code, ok := a.parseFlags(fs, args); !ok {
		return code, false
	}
	if allowPositional && *taskID == "" {
		*taskID = fs.Arg(0)
	}
	resolved, err := a.resolveTaskIDFlag(ctx, *taskID)
	if err != nil {
		return a.fail(err), false
	}
	*taskID = resolved
	return a.requireNonEmpty("task", *taskID)
}

func (a *invocation) cmdCreate(ctx context.Context, args []string) int {
	var req protocol.CreateTaskRequest
	var approvalModeStr, worktreeStr string
	fs := a.newFlagSet("create")
	fs.StringVar(&req.WorkspacePath, "workspace", "", "Workspace root path (defaults to cwd)")
	fs.StringVar(&req.Title, "title", "", "Task title (required)")
	fs.StringVar(&req.Goal, "goal", "", "Task goal and acceptance criteria (required)")
	fs.StringVar(&req.LeadAgent, "lead-agent", "", "Foreground client identifier (required for new tasks, e.g. codex or agy)")
	fs.StringVar(&req.LeadProfile, "lead-profile", "", "Optional foreground lead profile ID")
	fs.StringVar(&approvalModeStr, "approval-mode", "", "Approval mode override: manual | lead_delegated | always_allow (defaults to policy.yaml)")
	fs.BoolVar(&req.AllowLeadMerge, "allow-lead-merge", false, "Authorize foreground lead to merge verified worktree branches (defaults to policy.yaml)")
	fs.StringVar(&worktreeStr, "worktree", string(protocol.WorktreeAuto), "Worktree mode: auto | on | off")
	fs.IntVar(&req.ReworkLimit, "rework-limit", 0, "Max verification rework rounds before escalation (default 3)")
	fs.StringVar(&req.ReuseTaskID, "reuse-task", "", "Upgrade an open task with no members in place (defaults to the current task context)")
	fs.Var((*repeatStringFlag)(&req.Conventions), "convention", "Task convention/constraint (repeatable)")
	fs.Var((*stringSliceFlag)(&req.AllowedProfiles), "allow-profile", "Task-scoped allowed profile IDs (repeatable or comma-separated)")

	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}
	explicit := explicitFlags(fs)

	if code, ok := a.requireNonEmpty("title", req.Title, "goal", req.Goal); !ok {
		return code
	}
	if !explicit["reuse-task"] {
		reuseTaskID, err := a.resolveTaskIDFlag(ctx, "")
		if err != nil {
			return a.fail(err)
		}
		req.ReuseTaskID = reuseTaskID
	}
	if strings.TrimSpace(req.ReuseTaskID) == "" && strings.TrimSpace(req.LeadAgent) == "" {
		return a.failArg("--lead-agent is required for a new task; pass the foreground client identifier (e.g. codex or agy)")
	}
	if explicit["approval-mode"] {
		req.LeadApprovalMode = protocol.ApprovalMode(approvalModeStr)
		if !req.LeadApprovalMode.Valid() {
			return a.failArg("invalid --approval-mode %q", approvalModeStr)
		}
	}
	req.WorktreeMode = protocol.WorktreeMode(worktreeStr)
	if !req.WorktreeMode.Valid() {
		return a.failArg("invalid --worktree %q", worktreeStr)
	}

	req.WorkspacePath = a.defaultWorkspace(req.WorkspacePath)
	req.ReuseTaskID = strings.TrimSpace(req.ReuseTaskID)
	if explicit["allow-lead-merge"] {
		req.AllowLeadMergeOverride = &req.AllowLeadMerge
	}
	// When upgrading an existing task, avoid overwriting
	// the session's existing policy settings unless explicitly passed.
	if req.ReuseTaskID != "" && !explicit["worktree"] {
		req.WorktreeMode = ""
	}

	resp, err := a.client().CreateTask(ctx, req)
	if err == nil {
		resp.View = a.openTaskView(ctx, resp.Task.ID, a.viewMode)
	}
	return a.result(resp, err, func(w io.Writer) {
		fmt.Fprintf(w, "Created task %s: %s (status=%s, approval=%s, allow_lead_merge=%v)\n",
			resp.Task.ID, resp.Task.Title, resp.Task.Status, resp.Task.LeadApprovalMode, resp.Task.AllowLeadMerge)
		printView(w, resp.View)
	})
}

func currentFrontendModel(agent string) (string, error) {
	var model string
	var err error
	switch agent {
	case protocol.AgentCodex:
		model, err = codexsession.CurrentModel()
	case protocol.AgentAntigravity:
		model, err = agysession.CurrentModel()
	default:
		return "", protocol.NewError(protocol.ErrInvalidArgument, "reading the foreground turn requires --lead-agent codex or agy")
	}
	if err != nil {
		return "", protocol.NewError(protocol.ErrInvalidArgument, err.Error())
	}
	return model, nil
}

// MCP clients can read the model inside the foreground shell while routing
// daemon operations through the registered MCP connection.
func (a *invocation) cmdCurrentModel(_ context.Context, args []string) int {
	var agent string
	fs := a.newFlagSet("current-model")
	fs.StringVar(&agent, "lead-agent", "", "Foreground client identifier (codex or agy)")
	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}
	model, err := currentFrontendModel(agent)
	if err != nil {
		return a.fail(err)
	}
	return a.succeed(map[string]string{"model": model}, func(w io.Writer) { fmt.Fprintln(w, model) })
}

// Use the task's self driver since a nested host may inherit environment
// variables from another frontend.
func currentSelfModel(ctx context.Context, cli *client.Client, taskID, profileID string) (string, error) {
	if profileID == "self" {
		roster, err := cli.ListProfiles(ctx, protocol.ListProfilesRequest{TaskID: taskID})
		if err != nil {
			return "", err
		}
		for _, p := range roster.Profiles {
			if p.ID == "self" && p.Source == "synthesized" {
				return currentFrontendModel(p.Agent)
			}
		}
	}
	return "", protocol.NewError(protocol.ErrInvalidArgument, "--foreground-model current requires this task's synthesized self profile")
}

func (a *invocation) cmdSpawn(ctx context.Context, args []string) int {
	var req protocol.SpawnWorkerRequest
	var taskID, roleStr, worktreeStr string
	fs := a.taskFlagSet("spawn", &taskID)
	fs.StringVar(&req.Name, "name", "", "Worker name (required)")
	fs.StringVar(&roleStr, "role", string(protocol.RoleGeneral), "Worker role: fixer | verifier | general")
	fs.StringVar(&req.ProfileID, "profile", "", "Allowlisted preset ID (alternative to --agent and --model)")
	fs.StringVar(&req.Agent, "agent", "", "Driver from profiles list; pair with --model")
	fs.StringVar(&req.Model, "model", "", "Exact catalog model ID for this worker")
	fs.StringVar(&req.Thinking, "thinking", "", "Optional ACP thinking level for a catalog model")
	fs.Func("verify-path", "Shared-workspace verification input file or directory, including dependencies (literal, project-relative, repeatable; omit for whole workspace)", func(path string) error {
		req.VerifyPaths = append(req.VerifyPaths, path)
		return nil
	})
	fs.StringVar(&req.ProfileID, "profile-id", "", "Alias for --profile")
	fs.StringVar(&req.Brief, "brief", "", "Worker assignment brief (required)")
	fs.StringVar(&req.ForegroundModel, "foreground-model", "", "Model for the synthesized self worker; current reads the active foreground turn")
	fs.StringVar(&worktreeStr, "worktree", "", "Override worktree mode: auto | on | off (omit to inherit the task mode)")
	fs.StringVar(&req.Verifier, "verifier", "", "Optional paired verifier worker name")

	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, false); !ok {
		return code
	}
	if code, ok := a.requireNonEmpty("name", req.Name); !ok {
		return code
	}
	req.Role = protocol.WorkerRole(roleStr)
	if !req.Role.Valid() {
		return a.failArg("invalid --role %q", roleStr)
	}
	if strings.TrimSpace(req.ProfileID) == "" && (req.Agent == "" || req.Model == "") {
		return a.failArg("--profile or both --agent and --model are required")
	}
	if code, ok := a.requireNonEmpty("brief", req.Brief); !ok {
		return code
	}
	if worktreeStr != "" {
		req.Worktree = protocol.WorktreeMode(worktreeStr)
		if !req.Worktree.Valid() {
			return a.failArg("invalid --worktree %q", worktreeStr)
		}
	}

	cli := a.client()

	req.ForegroundModel = strings.TrimSpace(req.ForegroundModel)
	if req.ForegroundModel == "current" {
		current, err := currentSelfModel(ctx, cli, taskID, req.ProfileID)
		if err != nil {
			return a.fail(err)
		}
		req.ForegroundModel = current
	}

	req.Verifier = strings.TrimSpace(req.Verifier)
	resp, err := cli.SpawnWorker(ctx, taskID, req)
	return a.result(resp, err, func(w io.Writer) {
		fmt.Fprintf(w, "Spawned worker %s (%s, role=%s, profile=%s, status=%s)\n",
			resp.Worker.ID, resp.Worker.Name, resp.Worker.Role, resp.Worker.SelectionLabel(), resp.Worker.Status)
		printWorkerWorkspace(w, "  ", resp.Worker)
	})
}

var (
	worktreeScopeLabels = map[protocol.WorktreeScope]string{
		protocol.WorktreeShared:   "shared task directory",
		protocol.WorktreeIsolated: "isolated member worktree",
	}
	worktreeReasonLabels = map[protocol.WorktreeReason]string{
		protocol.WorktreeReasonModeOn:          "mode on enables isolation",
		protocol.WorktreeReasonModeOff:         "mode off uses the shared directory",
		protocol.WorktreeReasonAutoVerifier:    "verifier shares the task directory in inherited auto mode",
		protocol.WorktreeReasonAutoNoWriters:   "auto mode found no other active writer",
		protocol.WorktreeReasonAutoOtherWriter: "auto mode found another active writer",
		protocol.WorktreeReasonGitUnavailable:  "Git worktree unavailable",
		protocol.WorktreeReasonSharedOnly:      "only a shared directory is supported",
	}
	taskRootGitKindLabels = map[protocol.TaskRootGitKind]string{
		protocol.TaskRootGitCheckout:       "Git checkout",
		protocol.TaskRootGitLinkedWorktree: "linked Git worktree",
	}
)

func printWorkerWorkspace(w io.Writer, indent string, worker protocol.Worker) {
	scope := worktreeScopeLabels[worker.WorkspaceScope()]
	if scope == "" {
		if worker.WorktreeMode == "" {
			return
		}
		scope = "directory not prepared"
	}
	fmt.Fprintf(w, "%sWorkspace: %s", indent, scope)
	if worker.WorktreePath != "" {
		fmt.Fprintf(w, " %q", worker.WorktreePath)
	}
	if worker.WorktreeRequested != "" {
		fmt.Fprintf(w, " · requested %s", worker.WorktreeRequested)
	} else if worker.WorktreeMode != "" {
		fmt.Fprintf(w, " · inherited %s", worker.WorktreeMode)
	}
	if reason := worktreeReasonLabels[worker.WorktreeReason]; reason != "" {
		fmt.Fprintf(w, " · %s", reason)
	}
	fmt.Fprintln(w)

	rootKind, ok := taskRootGitKindLabels[worker.TaskRootGitKind]
	if !ok {
		return
	}
	fmt.Fprintf(w, "%sTask root at spawn: %s", indent, rootKind)
	if worker.TaskRootBranch == "" {
		fmt.Fprintln(w, " · detached HEAD")
	} else {
		fmt.Fprintf(w, " · branch=%q\n", worker.TaskRootBranch)
	}
}

func (a *invocation) cmdWait(ctx context.Context, args []string) int {
	var req protocol.WaitRequest
	var taskID string
	fs := a.taskFlagSet("wait", &taskID)
	fs.Int64Var(&req.SinceSeq, "since-seq", 0, "Wait for events after this board sequence")
	fs.IntVar(&req.TimeoutSeconds, "timeout", 60, "Timeout in seconds before heartbeat")

	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, false); !ok {
		return code
	}

	resp, err := a.client().Wait(ctx, taskID, req)
	return a.result(resp, err, func(w io.Writer) {
		ev := resp.Event
		fmt.Fprintf(w, "[%s] task=%s seq=%d worker=%s: %s\n", ev.Type, ev.TaskID, ev.Seq, ev.WorkerName, ev.Summary)
	})
}

func (a *invocation) cmdInbox(ctx context.Context, args []string) int {
	var (
		taskID   string
		memberID = protocol.MemberLead
	)
	fs := a.taskFlagSet("inbox", &taskID)
	fs.StringVar(&memberID, "member", memberID, "Member ID (defaults to lead)")

	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, false); !ok {
		return code
	}

	resp, err := a.client().Inbox(ctx, taskID, memberID)
	return a.result(resp, err, func(w io.Writer) {
		fmt.Fprintf(w, "Inbox for %s on task %s (cursor read=%d processed=%d):\n",
			resp.MemberID, resp.TaskID, resp.Cursor.LastReadSeq, resp.Cursor.LastProcessedSeq)
		fmt.Fprintf(w, "  Unread posts: %d | Pending permissions: %d | Waiting merges: %d\n",
			len(resp.UnreadPosts), len(resp.PendingPermissions), len(resp.WaitingMerge))
		for _, p := range resp.UnreadPosts {
			fmt.Fprintf(w, "  #%d [%s] %s: %s\n", p.Seq, p.Kind, p.AuthorID, p.Body)
		}
		for _, perm := range resp.PendingPermissions {
			fmt.Fprintf(w, "  [PERM %s] worker=%s tool=%s target=%q rule=%s\n",
				perm.ID, perm.WorkerID, perm.ToolName, perm.CommandOrPath, perm.MatchedRule)
		}
		for _, m := range resp.WaitingMerge {
			fmt.Fprintf(w, "  [MERGE %s] branch=%s reason=%s %s\n", m.WorkerName, m.BranchName, m.Reason, m.Message)
		}
	})
}

func (a *invocation) cmdAssign(ctx context.Context, args []string) int {
	var taskID, member, assignmentType, refSHA, body string
	fs := a.newFlagSet("assign")
	fs.StringVar(&taskID, "task", "", "Task ID (defaults to the current task context)")
	fs.StringVar(&member, "member", "", "One available member name or ID in the current round (required)")
	fs.StringVar(&assignmentType, "assignment-type", "", "Type of deliverable. Choose implementation or review (required).")
	fs.StringVar(&refSHA, "ref-sha", "", "Optional commit SHA reference for implementation. Swarx records the current workspace version for review.")
	fs.StringVar(&body, "body", "", "Deliverable and acceptance criteria (or positional args)")
	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, false); !ok {
		return code
	}
	body = resolveBodyArg(fs, body)
	if code, ok := a.requireNonEmpty("member", member); !ok {
		return code
	}
	kind := protocol.AssignmentType(assignmentType)
	if !kind.Valid() {
		return a.failArg("--assignment-type must be implementation or review")
	}
	if code, ok := a.requireNonEmpty("body", body); !ok {
		return code
	}
	cli := a.client()
	return a.postBoardMessage(ctx, cli, taskID, protocol.PostMessageRequest{
		AuthorID:       protocol.MemberLead,
		Kind:           protocol.PostAssignment,
		AssignmentType: kind,
		Recipients:     []string{member},
		RefSHA:         refSHA,
		Body:           body,
	})
}

func (a *invocation) cmdPost(ctx context.Context, args []string) int {
	var req protocol.PostMessageRequest
	var taskID, kindStr, assignmentType, result string
	fs := a.taskFlagSet("post", &taskID)
	fs.StringVar(&req.AuthorID, "author", protocol.MemberLead, "Author ID (default lead). For a worker thread post or review verdict, use the worker's name or ID and set SWARX_WORKER_TOKEN.")
	fs.StringVar(&kindStr, "kind", string(protocol.PostProgress), "Post kind. Use swarx assign to give an existing member a new deliverable.")
	fs.StringVar(&assignmentType, "assignment-type", "", "Required with --kind assignment (implementation or review)")
	fs.Var((*stringSliceFlag)(&req.Recipients), "to", "An assignment requires one available current worker name or ID. Review verdicts go to lead automatically. Repeat or comma-separate recipients for direct wakeups in addition to matching thread subscriptions. @names in --body are plain text.")
	fs.StringVar(&req.RefSHA, "ref-sha", "", "Optional commit SHA reference for ordinary posts. For a review verdict, use --review-seq to identify the version you reviewed.")
	fs.StringVar(&req.Body, "body", "", "Message body or review summary (or positional args)")
	fs.StringVar(&req.Thread, "thread", "", "Post to a named communication thread")
	fs.StringVar(&req.Content, "content", "", "Content type (observation, evidence, hypothesis, conclusion, artifact, or log)")
	fs.StringVar(&req.Evidence, "evidence", "", "Supporting material that can be shared separately from the message body")
	fs.Func("cites", "Cited board sequence numbers (repeatable or comma-separated)", func(raw string) error {
		seqs, err := parseBoardSeqs(raw)
		if err == nil {
			req.Cites = append(req.Cites, seqs...)
		}
		return err
	})
	fs.Int64Var(&req.AssignmentSeq, "assignment-seq", 0, "Review assignment board sequence (requires --result)")
	fs.Int64Var(&req.ReviewSeq, "review-seq", 0, "Board sequence of the review assignment or recheck notice you used (required after a recheck is requested)")
	fs.StringVar(&result, "result", "", "Review outcome: pass or fail (requires --assignment-seq)")

	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, false); !ok {
		return code
	}
	if misplaced := unparsedThreadFlag(fs, args, "thread", "content", "evidence", "cites"); misplaced != "" {
		return a.failArg("put --%s before the message body (use -- to include literal flags)", misplaced)
	}
	if explicitFlags(fs)["thread"] && strings.TrimSpace(req.Thread) == "" {
		return a.failArg("--thread must not be empty")
	}
	review := req.AssignmentSeq != 0 || result != "" || req.ReviewSeq != 0
	if req.Thread != "" || review {
		if misplaced := unparsedThreadFlag(fs, args, "author"); misplaced != "" {
			return a.failArg("put --%s before the message body (use -- to include literal flags)", misplaced)
		}
	}
	req.Body = resolveBodyArg(fs, req.Body)
	if code, ok := a.requireNonEmpty("body", req.Body); !ok {
		return code
	}
	req.Kind = protocol.PostKind(kindStr)
	req.AssignmentType = protocol.AssignmentType(assignmentType)
	req.Result = protocol.VerifyResult(result)
	if !req.Kind.Valid() {
		return a.failArg("invalid --kind %q", kindStr)
	}

	if req.Thread != "" || review {
		cli, err := a.threadActorClient(req.AuthorID, "author", review || req.AuthorID != protocol.MemberLead)
		if err != nil {
			return a.fail(err)
		}
		return a.postBoardMessage(ctx, cli, taskID, req)
	}
	return a.postBoardMessage(ctx, a.client(), taskID, req)
}

func (a *invocation) postBoardMessage(ctx context.Context, cli *client.Client, taskID string, req protocol.PostMessageRequest) int {
	resp, err := cli.PostMessage(ctx, taskID, req)
	return a.result(resp, err, func(w io.Writer) {
		if resp.Post.Thread != "" {
			fmt.Fprintf(w, "Posted #%d (%s) to thread %s in task %s\n", resp.Post.Seq, resp.Post.Kind, resp.Post.Thread, resp.Post.TaskID)
			return
		}
		fmt.Fprintf(w, "Posted #%d (%s) to task %s\n", resp.Post.Seq, resp.Post.Kind, resp.Post.TaskID)
	})
}

func (a *invocation) cmdReply(ctx context.Context, args []string) int {
	var req protocol.ReplyRequest
	var taskID string
	fs := a.taskFlagSet("reply", &taskID)
	fs.StringVar(&req.AuthorID, "author", protocol.MemberLead, "Author ID (lead or user)")
	fs.StringVar(&req.WorkerID, "worker-id", "", "Target worker ID")
	fs.StringVar(&req.WorkerName, "worker", "", "Target worker name")
	fs.Int64Var(&req.ReplyToSeq, "reply-to", 0, "Clarification post sequence number")
	fs.StringVar(&req.Body, "body", "", "Reply text (or positional args)")

	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, false); !ok {
		return code
	}
	req.Body = resolveBodyArg(fs, req.Body)
	if code, ok := a.requireNonEmpty("body", req.Body); !ok {
		return code
	}

	resp, err := a.client().Reply(ctx, taskID, req)
	return a.result(resp, err, func(w io.Writer) {
		fmt.Fprintf(w, "Replied #%d to task %s\n", resp.Post.Seq, taskID)
	})
}

func (a *invocation) cmdStatus(ctx context.Context, args []string) int {
	var (
		taskID    string
		workspace string
		statusStr string
	)
	fs := a.newFlagSet("status")
	fs.StringVar(&taskID, "task", "", "Task ID (defaults to the current task context when no filters are given)")
	fs.StringVar(&workspace, "workspace", "", "Filter task list by workspace root path")
	fs.StringVar(&statusStr, "status", "", "Filter task list by status")

	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}
	if taskID == "" && fs.NArg() > 0 {
		taskID = fs.Arg(0)
	}
	if taskID == "" && strings.TrimSpace(workspace) == "" && strings.TrimSpace(statusStr) == "" {
		taskID, _ = a.resolveTaskIDFlag(ctx, "")
	}

	cli := a.client()

	if taskID != "" {
		snap, err := cli.GetTask(ctx, taskID)
		return a.result(snap, err, func(w io.Writer) {
			fmt.Fprintf(w, "Task %s: %s\n", snap.Task.ID, snap.Task.Title)
			fmt.Fprintf(w, "  Status: %s | Approval: %s | AllowLeadMerge: %v | BoardSeq: %d\n",
				snap.Task.Status, snap.Task.LeadApprovalMode, snap.Task.AllowLeadMerge, snap.LatestBoardSeq)
			if snap.Task.LeadOwner != "" {
				fmt.Fprintf(w, "  Lead owner: %s\n", snap.Task.LeadOwner)
			}
			if len(snap.Workers) > 0 {
				stateByWorker := make(map[string]protocol.WorkerRuntimeState, len(snap.WorkerStates))
				for _, st := range snap.WorkerStates {
					stateByWorker[st.WorkerID] = st
				}
				fmt.Fprintln(w, "  Workers:")
				for _, wk := range snap.Workers {
					fmt.Fprintf(w, "    %-14s id=%-10s role=%-8s profile=%-10s status=%-18s branch=%s sha=%s rework=%d\n",
						wk.Name, wk.ID, wk.Role, wk.SelectionLabel(), wk.Status, wk.BranchName, shortSHA(wk.HeadSHA), wk.ReworkCount)
					printWorkerWorkspace(w, "      ", wk)
					if st, ok := stateByWorker[wk.ID]; ok {
						lastAct := "-"
						if st.LastActivityAt != nil && !st.LastActivityAt.IsZero() {
							lastAct = st.LastActivityAt.UTC().Format(time.RFC3339)
						}
						extras := []string{
							fmt.Sprintf("last_activity=%s", lastAct),
							fmt.Sprintf("cursor=(%d/%d)", st.Cursor.LastReadSeq, st.Cursor.LastProcessedSeq),
						}
						if st.WaitingOn != "" {
							extras = append(extras, fmt.Sprintf("waiting_on=%s", st.WaitingOn))
						}
						if st.UnverifiedSubmitSeq > 0 {
							extras = append(extras, fmt.Sprintf("unverified_submit=#%d", st.UnverifiedSubmitSeq))
						}
						fmt.Fprintf(w, "      %s\n", strings.Join(extras, " "))
					}
				}
			}
			for _, p := range snap.PendingAssignments {
				fmt.Fprintf(w, "  Outstanding assignment #%d (%v) → %s: %s\n", p.Seq, p.Metadata["assignment_type"], strings.Join(p.Recipients, ", "), p.Body)
			}
			if len(snap.PendingPermissions) > 0 {
				fmt.Fprintf(w, "  Pending permissions: %d\n", len(snap.PendingPermissions))
				for _, p := range snap.PendingPermissions {
					fmt.Fprintf(w, "    %s worker=%s tool=%s target=%q\n", p.ID, p.WorkerID, p.ToolName, p.CommandOrPath)
				}
			}
		})
	}

	var status protocol.TaskStatus
	if statusStr != "" {
		status = protocol.TaskStatus(statusStr)
		if !status.Valid() {
			return a.failArg("invalid --status %q", statusStr)
		}
	}
	list, err := cli.ListTasks(ctx, client.ListTasksFilter{
		WorkspacePath: workspace,
		Status:        status,
	})
	return a.result(list, err, func(w io.Writer) {
		if len(list.Tasks) == 0 {
			fmt.Fprintln(w, "No tasks found.")
			return
		}
		for _, t := range list.Tasks {
			fmt.Fprintf(w, "%-14s %-20s %-14s %s\n", t.ID, t.Status, t.LeadApprovalMode, t.Title)
		}
	})
}

func (a *invocation) cmdBoard(ctx context.Context, args []string) int {
	var req client.ListBoardOptions
	var taskID, workerID, seqsStr string
	fs := a.taskFlagSet("board", &taskID)
	fs.Int64Var(&req.SinceSeq, "since-seq", 0, "Only list posts after this seq")
	fs.IntVar(&req.Limit, "limit", 0, "Maximum posts to return")
	fs.StringVar(&req.MemberID, "member", "", "Optional member filter")
	fs.StringVar(&workerID, "worker-id", "", "Read as this worker using SWARX_WORKER_TOKEN")
	fs.StringVar(&seqsStr, "seqs", "", "Comma-separated post seqs to fetch (e.g. 1,4)")
	fs.StringVar(&req.Thread, "thread", "", "Only list posts from this thread without advancing the overall read cursor")

	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, true); !ok {
		return code
	}
	if misplaced := unparsedThreadFlag(fs, args, "thread", "worker-id"); misplaced != "" {
		return a.failArg("put --%s before the positional task ID", misplaced)
	}
	explicit := explicitFlags(fs)
	if explicit["thread"] && strings.TrimSpace(req.Thread) == "" {
		return a.failArg("--thread must not be empty")
	}
	if explicit["worker-id"] && explicit["member"] {
		return a.failArg("--member is available for lead reads only")
	}

	if explicit["seqs"] {
		if explicit["since-seq"] || explicit["limit"] {
			return a.failArg("--seqs cannot be combined with --since-seq or --limit")
		}
		seqs, err := parseBoardSeqs(seqsStr)
		if err != nil {
			return a.failArg("invalid --seqs: %v", err)
		}
		req.Seqs = seqs
	}

	cli, err := a.threadActorClient(workerID, "worker-id", explicit["worker-id"])
	if err != nil {
		return a.fail(err)
	}
	resp, err := cli.ListBoard(ctx, taskID, req)
	return a.result(resp, err, func(w io.Writer) {
		for _, p := range resp.Posts {
			writeBoardPost(w, p)
		}
	})
}

// Go's flag parser stops at the first positional argument. A misplaced thread
// flag must not turn a scoped operation into an ordinary board operation.
func unparsedThreadFlag(fs *flag.FlagSet, args []string, names ...string) string {
	for _, arg := range fs.Args() {
		name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if !strings.HasPrefix(arg, "-") || !slices.Contains(names, name) {
			continue
		}
		// The parsed prefix can contain "--" as a flag value. Skip values to
		// find a real delimiter that explicitly makes the rest literal text.
		prefix := args[:len(args)-fs.NArg()]
		for i := 0; i < len(prefix); i++ {
			if prefix[i] == "--" {
				return ""
			}
			flagName, _, inlineValue := strings.Cut(strings.TrimLeft(prefix[i], "-"), "=")
			boolFlag, ok := fs.Lookup(flagName).Value.(interface{ IsBoolFlag() bool })
			if !inlineValue && !(ok && boolFlag.IsBoolFlag()) {
				i++
			}
		}
		return name
	}
	return ""
}

func parseBoardSeqs(raw string) ([]int64, error) {
	parts := strings.Split(raw, ",")
	seqs := make([]int64, 0, len(parts))
	for _, part := range parts {
		item := strings.TrimSpace(part)
		seq, err := strconv.ParseInt(item, 10, 64)
		if err != nil || seq <= 0 {
			return nil, fmt.Errorf("expected a positive board sequence, got %q", item)
		}
		seqs = append(seqs, seq)
	}
	return seqs, nil
}

func writeBoardPost(w io.Writer, post protocol.BoardPost) {
	fmt.Fprintf(w, "#%d (%s) %s", post.Seq, post.Kind, post.AuthorID)
	if len(post.Recipients) > 0 {
		fmt.Fprintf(w, " -> @%s", strings.Join(post.Recipients, " @"))
	}
	if post.RefSHA != "" {
		fmt.Fprintf(w, " [%s]", shortSHA(post.RefSHA))
	}
	if post.Thread != "" {
		fmt.Fprintf(w, " [thread=%s]", post.Thread)
	}
	if post.Content != "" {
		fmt.Fprintf(w, " [%s]", post.Content)
	}
	if post.SourceSeq > 0 {
		fmt.Fprintf(w, " [source=#%d]", post.SourceSeq)
	}
	fmt.Fprintf(w, ": %s\n", post.Body)
	if post.Evidence != "" && post.Evidence != post.Body {
		fmt.Fprintf(w, "  Evidence: %s\n", post.Evidence)
	}
	if len(post.Cites) > 0 {
		fmt.Fprintf(w, "  Cites: %v\n", post.Cites)
	}
}

func (a *invocation) cmdDiff(ctx context.Context, args []string) int {
	var req client.DiffOptions
	var taskID string
	var statOnly bool
	fs := a.taskFlagSet("diff", &taskID)
	fs.StringVar(&req.WorkerName, "worker", "", "Filter by worker name")
	fs.StringVar(&req.WorkerID, "worker-id", "", "Filter by worker ID")
	fs.BoolVar(&statOnly, "stat", false, "Print diff stat only in text mode")

	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, true); !ok {
		return code
	}

	resp, err := a.client().Diff(ctx, taskID, req)
	return a.result(resp, err, func(w io.Writer) {
		if len(resp.Diffs) == 0 {
			fmt.Fprintln(w, "No diffs available.")
			return
		}
		for _, d := range resp.Diffs {
			fmt.Fprintf(w, "=== %s (branch=%s %s..%s) ===\n", d.WorkerName, d.BranchName, shortSHA(d.BaseSHA), shortSHA(d.HeadSHA))
			if d.Stat != "" {
				fmt.Fprintln(w, d.Stat)
			}
			if !statOnly && d.Patch != "" {
				fmt.Fprintln(w, d.Patch)
			}
		}
	})
}

func (a *invocation) cmdApprove(ctx context.Context, args []string) int {
	var (
		taskID       string
		permID       string
		decisionStr  string
		allowFlag    bool
		denyFlag     bool
		decidedByStr = string(protocol.DecidedByUser)
		asLead       bool
		reason       string
	)
	fs := a.taskFlagSet("approve", &taskID)
	fs.StringVar(&permID, "id", "", "Permission request ID (required)")
	fs.StringVar(&permID, "permission", "", "Alias for --id")
	fs.StringVar(&decisionStr, "decision", "", "Decision: allow | deny")
	fs.BoolVar(&allowFlag, "allow", false, "Shortcut for --decision=allow")
	fs.BoolVar(&denyFlag, "deny", false, "Shortcut for --decision=deny")
	fs.StringVar(&decidedByStr, "decided-by", decidedByStr, "Audit actor: user | lead_delegated")
	fs.BoolVar(&asLead, "as-lead", false, "Set --decided-by=lead_delegated")
	fs.StringVar(&reason, "reason", "", "Optional audit reason")

	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, false); !ok {
		return code
	}
	if code, ok := a.requireNonEmpty("id", permID); !ok {
		return code
	}
	if allowFlag && denyFlag {
		return a.failArg("cannot specify both --allow and --deny")
	}
	if decisionStr == "" {
		switch {
		case allowFlag:
			decisionStr = string(protocol.DecisionAllow)
		case denyFlag:
			decisionStr = string(protocol.DecisionDeny)
		}
	}
	decision := protocol.Decision(decisionStr)
	if !decision.Resolved() {
		return a.failArg("specify --allow, --deny, or --decision=allow|deny")
	}
	if asLead {
		decidedByStr = string(protocol.DecidedByLeadDelegated)
	}
	decidedBy := protocol.DecidedBy(decidedByStr)
	if !decidedBy.Valid() {
		return a.failArg("invalid --decided-by %q", decidedByStr)
	}

	resp, err := a.client().ApprovePermission(ctx, taskID, permID, protocol.ApprovePermissionRequest{
		Decision:  decision,
		DecidedBy: decidedBy,
		Reason:    reason,
	})
	return a.result(resp, err, func(w io.Writer) {
		fmt.Fprintf(w, "Permission %s resolved: %s (by %s)\n",
			resp.Permission.ID, resp.Permission.Decision, resp.Permission.DecidedBy)
	})
}

func (a *invocation) cmdApproveMode(ctx context.Context, args []string) int {
	var (
		taskID    string
		modeStr   string
		updatedBy = protocol.MemberUser
	)
	fs := a.taskFlagSet("approve-mode", &taskID)
	fs.StringVar(&modeStr, "mode", "", "Approval mode: manual | lead_delegated | always_allow")
	fs.StringVar(&updatedBy, "by", updatedBy, "Actor updating approval mode: user | lead")

	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, false); !ok {
		return code
	}
	if modeStr == "" && fs.NArg() > 0 {
		modeStr = fs.Arg(0)
	}
	mode := protocol.ApprovalMode(modeStr)
	if !mode.Valid() {
		return a.failArg("invalid --mode %q (want manual, lead_delegated, or always_allow)", modeStr)
	}

	resp, err := a.client().SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{
		Mode:      mode,
		UpdatedBy: updatedBy,
	})
	return a.result(resp, err, func(w io.Writer) {
		fmt.Fprintf(w, "Task %s approval mode set to %s (auto-resolved %d pending)\n",
			resp.Task.ID, resp.Task.LeadApprovalMode, len(resp.AutoResolved))
	})
}

func (a *invocation) cmdMerge(ctx context.Context, args []string) int {
	var req protocol.MergeRequest
	var taskID string
	var authorizeLead optionalBoolFlag
	fs := a.taskFlagSet("merge", &taskID)
	fs.StringVar(&req.WorkerName, "worker", "", "Target worker name")
	fs.StringVar(&req.WorkerID, "worker-id", "", "Target worker ID")
	fs.StringVar(&req.ExpectedSHA, "expected-sha", "", "Expected verified commit SHA")
	fs.StringVar(&req.Actor, "actor", protocol.MemberUser, "Merge actor: user | lead")
	fs.BoolVar(&req.CleanupAfter, "cleanup", false, "Clean up worktree and branch after successful merge")
	fs.Var(&authorizeLead, "authorize-lead", "Explicitly update allow_lead_merge authorization (true/false)")

	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, false); !ok {
		return code
	}

	if authorizeLead.set {
		req.AllowLeadFlag = &authorizeLead.value
	}

	resp, err := a.client().Merge(ctx, taskID, req)
	return a.result(resp, err, func(w io.Writer) {
		if resp.Merged {
			fmt.Fprintf(w, "Merged branch %s -> %s (task_status=%s)\n", resp.BranchName, shortSHA(resp.MergedSHA), resp.TaskStatus)
		} else {
			fmt.Fprintf(w, "Merge paused (status=%s, reason=%s): %s\n", resp.TaskStatus, resp.WaitingReason, resp.Message)
		}
	})
}

func (a *invocation) cmdWorker(ctx context.Context, args []string) int {
	var taskID, workerID, reason, prompt, profileID string
	fs := a.taskFlagSet(a.name, &taskID)
	workerHelp := "Worker ID or name (required)"
	if a.name == "switch" {
		workerHelp = "Worker ID (required)"
	}
	fs.StringVar(&workerID, "worker", "", workerHelp)
	fs.StringVar(&workerID, "worker-id", "", "Alias for --worker")
	switch a.name {
	case "stop":
		fs.StringVar(&reason, "reason", "", "Optional reason for stopping the worker")
	case "retry":
		fs.StringVar(&prompt, "prompt", "", "Optional prompt when retrying the worker")
	case "switch":
		fs.StringVar(&profileID, "profile", "", "New allowlisted profile ID (required)")
		fs.StringVar(&profileID, "profile-id", "", "Alias for --profile")
		fs.StringVar(&reason, "reason", "", "Reason for switching profile")
	}
	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, false); !ok {
		return code
	}
	if code, ok := a.requireNonEmpty("worker", workerID); !ok {
		return code
	}
	switch a.name {
	case "stop":
		resp, err := a.client().StopWorker(ctx, taskID, workerID, protocol.StopWorkerRequest{Reason: reason})
		return a.result(resp, err, func(w io.Writer) {
			fmt.Fprintf(w, "Stopped worker %s (status=%s)\n", resp.Worker.ID, resp.Worker.Status)
		})
	case "retry":
		resp, err := a.client().RetryWorker(ctx, taskID, workerID, protocol.RetryWorkerRequest{Prompt: prompt})
		return a.result(resp, err, func(w io.Writer) {
			fmt.Fprintf(w, "Retried worker %s (resumed=%v, status=%s)\n", resp.Worker.ID, resp.Resumed, resp.Worker.Status)
		})
	default: // switch
		if code, ok := a.requireNonEmpty("profile", profileID); !ok {
			return code
		}
		resp, err := a.client().SwitchProfile(ctx, taskID, workerID, protocol.SwitchProfileRequest{ProfileID: profileID, Reason: reason})
		return a.result(resp, err, func(w io.Writer) {
			fmt.Fprintf(w, "Switched worker %s to profile %s (handoff=%s, status=%s)\n",
				resp.Worker.ID, resp.Worker.SelectionLabel(), resp.Handoff, resp.Worker.Status)
		})
	}
}

func (a *invocation) cmdComplete(ctx context.Context, args []string) int {
	var req protocol.CompleteTaskRequest
	var taskID string
	fs := a.taskFlagSet("complete", &taskID)
	fs.StringVar(&req.Summary, "summary", "", "Final completion summary")
	fs.Func("accept-submit", "Accept a pending lead-routed board submission by sequence number (repeatable; requires --reason)", func(raw string) error {
		seq, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(raw), "#"), 10, 64)
		if err != nil || seq <= 0 {
			return fmt.Errorf("expected a positive board sequence number")
		}
		req.AcceptSubmits = append(req.AcceptSubmits, seq)
		return nil
	})
	fs.BoolVar(&req.Interrupt, "interrupt", false, "Explicitly interrupt members or leave submissions unresolved (requires --reason)")
	fs.StringVar(&req.Reason, "reason", "", "Reason for accepting submissions or interrupting completion")
	fs.BoolVar(&req.CleanupForced, "force-cleanup", false, "Force cleanup of temporary worktrees")

	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, true); !ok {
		return code
	}

	task, err := a.client().CompleteTask(ctx, taskID, req)
	return a.result(task, err, func(w io.Writer) {
		fmt.Fprintf(w, "Completed task %s (status=%s)\n", task.ID, task.Status)
	})
}

func (a *invocation) cmdReopen(ctx context.Context, args []string) int {
	var req protocol.ReopenTaskRequest
	var taskID string
	fs := a.taskFlagSet("reopen", &taskID)
	fs.StringVar(&req.Reason, "reason", "", "Reason for reopening the task into a new collaboration round")
	fs.StringVar(&req.Title, "title", "", "Optional updated task title")
	fs.StringVar(&req.Goal, "goal", "", "Optional updated task goal")
	fs.Var((*repeatStringFlag)(&req.Conventions), "convention", "Optional updated convention (repeatable)")

	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, true); !ok {
		return code
	}

	snap, err := a.client().ReopenTask(ctx, taskID, req)
	if err == nil {
		snap.View = a.openTaskView(ctx, snap.Task.ID, a.viewMode)
	}
	return a.result(snap, err, func(w io.Writer) {
		fmt.Fprintf(w, "Reopened task %s (status=%s, round=%d)\n", snap.Task.ID, snap.Task.Status, snap.Task.Round)
		printView(w, snap.View)
	})
}

func foregroundSessionSource() string {
	for _, pair := range [][2]string{
		{"external:", os.Getenv("SWARX_LEAD_SOURCE")},
		{"agy:", agysession.CurrentConversationID()},
		// A project plugin identifies the active OpenCode shell even when
		// the client was launched from a parent with its own thread ID.
		{"opencode:", os.Getenv("SWARX_OPENCODE_SESSION_ID")},
		{"pi:", os.Getenv("PI_SESSION_ID")},
		{"codex:", os.Getenv("CODEX_THREAD_ID")},
		{"claude:", os.Getenv("CLAUDE_CODE_SESSION_ID")},
		{"claude:", os.Getenv("CLAUDE_SESSION_ID")},
	} {
		if id := strings.TrimSpace(pair[1]); id != "" {
			return pair[0] + id
		}
	}
	return ""
}

func currentLeadSource() string {
	if source := foregroundSessionSource(); source != "" {
		return source
	}
	// A plain CLI invocation inherits its shell's session across commands.
	return terminalLeadSource()
}

func (a *invocation) cmdTakeover(ctx context.Context, args []string) int {
	fs := a.newFlagSet("takeover")
	task := fs.String("task", "", "Task ID (defaults to the current task context)")
	from := fs.String("from", "", "Current lead_owner shown by status (required)")
	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}
	if strings.TrimSpace(*from) == "" {
		return a.failArg("--from requires the current lead_owner shown by status")
	}
	taskID, err := a.resolveTaskIDFlag(ctx, *task)
	if err != nil {
		return a.fail(err)
	}
	result, err := a.client().Takeover(ctx, taskID, *from)
	return a.result(result, err, func(w io.Writer) { fmt.Fprintf(w, "Task %s lead owner: %s\n", result.ID, result.LeadOwner) })
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
