package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
	if fs.NArg() > 0 && a.name != "post" && (!allowPositional || *taskID != "" || fs.NArg() > 1) {
		return a.failArg("unexpected positional argument %q", fs.Arg(0)), false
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
	var worktreeStr string
	fs := a.newFlagSet("create")
	fs.StringVar(&req.WorkspacePath, "workspace", "", "Workspace root path (defaults to cwd)")
	fs.StringVar(&req.Title, "title", "", "Task title (required)")
	fs.StringVar(&req.Goal, "goal", "", "Task goal and acceptance criteria (required)")
	fs.StringVar(&req.LeadAgent, "lead-agent", "", "Foreground client for new tasks: agy, codex, claude, pi or opencode")
	fs.StringVar(&req.LeadProfile, "lead-profile", "", "Optional foreground lead profile ID")
	fs.BoolVar(&req.Isolated, "isolated", false, "Limit each member to their own work and direct messages")
	fs.BoolVar(&req.Reopen, "reopen", false, "Start a new round on the completed --reuse-task-id")
	fs.StringVar(&worktreeStr, "worktree", string(protocol.WorktreeAuto), "Worktree mode: auto | on | off")
	fs.IntVar(&req.ReworkLimit, "rework-limit", 0, "Max verification rework rounds before escalation (default 3)")
	fs.StringVar(&req.ReuseTaskID, "reuse-task-id", "", "Explicit task to reuse or reopen")
	fs.Var((*repeatStringFlag)(&req.Conventions), "convention", "Task convention/constraint (repeatable)")
	fs.Var((*stringSliceFlag)(&req.AllowedProfiles), "allow-profile", "Task-scoped allowed profile IDs (repeatable or comma-separated)")

	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}
	explicit := explicitFlags(fs)

	if code, ok := a.requireNonEmpty("title", req.Title, "goal", req.Goal); !ok {
		return code
	}
	if fs.NArg() != 0 {
		return a.failArg("unexpected positional argument %q", fs.Arg(0))
	}
	if (explicit["reuse-task-id"] || req.Reopen) && strings.TrimSpace(req.ReuseTaskID) == "" {
		return a.failArg("--reuse-task-id is required for reuse or reopen")
	}
	if strings.TrimSpace(req.ReuseTaskID) == "" && strings.TrimSpace(req.LeadAgent) == "" {
		return a.failArg("--lead-agent is required for a new task (agy, codex, claude, pi or opencode)")
	}
	req.WorktreeMode = protocol.WorktreeMode(worktreeStr)
	if !req.WorktreeMode.Valid() {
		return a.failArg("invalid --worktree %q", worktreeStr)
	}

	req.WorkspacePath = a.defaultWorkspace(req.WorkspacePath)
	req.ReuseTaskID = strings.TrimSpace(req.ReuseTaskID)
	if req.ReuseTaskID != "" && !explicit["worktree"] {
		req.WorktreeMode = ""
	}

	resp, err := a.client().CreateTask(ctx, req)
	return a.result(resp, err, func(w io.Writer) {
		fmt.Fprintf(w, "Task %s: %s (status=%s, round=%d, isolated=%v)\n", resp.Task.ID, resp.Task.Title, resp.Task.Status, resp.Task.Round, resp.Task.Isolated)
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
	fs.Func("initial-assignment", "Initial assignment type: implementation or review", func(value string) error {
		req.InitialAssignment = protocol.AssignmentType(value)
		if !req.InitialAssignment.Valid() {
			return fmt.Errorf("invalid initial assignment %q", value)
		}
		return nil
	})
	fs.StringVar(&req.ProfileID, "profile-id", "", "Alias for --profile")
	fs.StringVar(&req.Brief, "brief", "", "Worker assignment brief (required)")
	fs.StringVar(&req.ForegroundModel, "foreground-model", "", "Model for the synthesized self worker; current reads the active foreground turn")
	fs.StringVar(&worktreeStr, "worktree", "", "Override worktree mode: auto | on | off (omit to inherit the task mode)")
	fs.StringVar(&req.BranchName, "branch-name", "", "New local Git branch for this worker (auto isolates, off conflicts)")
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
		if resp.Worker.BranchName != "" {
			fmt.Fprintf(w, "  Branch: %s\n", resp.Worker.BranchName)
		}
		if resp.AssignmentPost != nil {
			writeBoardPost(w, *resp.AssignmentPost)
		}
	})
}

var (
	worktreeScopeLabels = map[protocol.WorktreeScope]string{
		protocol.WorktreeShared:   "shared task directory",
		protocol.WorktreeIsolated: "isolated member worktree",
	}
	worktreeReasonLabels = map[protocol.WorktreeReason]string{
		protocol.WorktreeReasonNamedBranch:     "named branch requires isolation",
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
	} else if worker.WorktreeMode != "" && worker.WorktreeReason != protocol.WorktreeReasonNamedBranch {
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
	var taskIDs []string
	fs := a.newFlagSet("wait")
	fs.Func("task", "Task ID (repeatable or comma-separated; defaults to the current task context)", func(raw string) error {
		for _, taskID := range strings.Split(raw, ",") {
			taskIDs = append(taskIDs, strings.TrimSpace(taskID))
		}
		return nil
	})
	since := fs.Int64("since-seq", 0, "Replay after this sequence without advancing the server cursor (single task only). Omit to resume.")
	fs.IntVar(&req.TimeoutSeconds, "timeout", 60, "Timeout in seconds before heartbeat or empty event list")

	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.failArg("unexpected positional argument %q", fs.Arg(0))
	}

	explicitSince := explicitFlags(fs)["since-seq"]
	if len(taskIDs) > 1 {
		if explicitSince {
			return a.failArg("--since-seq is supported only for a single task")
		}
		resp, err := a.client().WaitMany(ctx, protocol.WaitManyRequest{
			TaskIDs:        taskIDs,
			TimeoutSeconds: req.TimeoutSeconds,
		})
		return a.result(resp, err, func(w io.Writer) {
			if len(resp.Events) == 0 {
				fmt.Fprintln(w, "[heartbeat] no actionable events")
			}
			for _, ev := range resp.Events {
				writeWaitEvent(w, ev)
			}
		})
	}

	var taskID string
	if len(taskIDs) == 1 {
		taskID = taskIDs[0]
	}
	taskID, err := a.resolveTaskIDFlag(ctx, taskID)
	if err != nil {
		return a.fail(err)
	}
	if code, ok := a.requireNonEmpty("task", taskID); !ok {
		return code
	}
	if explicitSince {
		req.SinceSeq = since
	}
	resp, err := a.client().Wait(ctx, taskID, req)
	return a.result(resp, err, func(w io.Writer) {
		writeWaitEvent(w, resp.Event)
	})
}

func writeWaitEvent(w io.Writer, ev protocol.WaitEvent) {
	fmt.Fprintf(w, "[%s] task=%s seq=%d worker=%s: %s\n", ev.Type, ev.TaskID, ev.Seq, ev.WorkerName, ev.Summary)
}

func (a *invocation) cmdPost(ctx context.Context, args []string) int {
	var req protocol.PostMessageRequest
	var taskID, kind, assignment string
	fs := a.taskFlagSet("post", &taskID)
	fs.StringVar(&kind, "kind", "progress", "progress, assignment, revision or reply")
	fs.Int64Var(&req.AssignmentSeq, "assignment-seq", 0, "Original assignment number for --kind revision")
	fs.StringVar(&assignment, "assignment-type", "", "Required for assignment: implementation or review")
	fs.Var((*stringSliceFlag)(&req.Recipients), "to", "Direct recipients. Repeat or comma-separate. @names in body are plain text.")
	fs.StringVar(&req.RefSHA, "ref-sha", "", "Git revision reference")
	fs.StringVar(&req.Body, "body", "", "Message body (or positional arguments)")
	fs.Int64Var(&req.ReplyToSeq, "reply-to-seq", 0, "Question sequence to answer with --kind reply")
	fs.Func("covered-submits", "Comma-separated delivery numbers for combined verification", func(raw string) error {
		seqs, err := parseBoardSeqs(raw)
		req.CoveredSubmits = append(req.CoveredSubmits, seqs...)
		return err
	})
	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, false); !ok {
		return code
	}
	if misplaced := unparsedFlag(fs, args); misplaced != "" {
		return a.failArg("put --%s before the message body (use -- to include literal flags)", misplaced)
	}
	if req.Body != "" && fs.NArg() != 0 {
		return a.failArg("provide either --body or positional text")
	}
	req.Body = resolveBodyArg(fs, req.Body)
	if code, ok := a.requireNonEmpty("body", req.Body); !ok {
		return code
	}
	req.AuthorID = protocol.MemberLead
	req.Kind = protocol.PostKind(kind)
	req.AssignmentType = protocol.AssignmentType(assignment)
	if req.Kind != protocol.PostProgress && req.Kind != protocol.PostAssignment && req.Kind != protocol.PostRevision && req.Kind != protocol.PostReply {
		return a.failArg("invalid --kind %q", kind)
	}
	resp, err := a.client().PostMessage(ctx, taskID, req)
	return a.result(resp, err, func(w io.Writer) { writeBoardPost(w, resp.Post) })
}

func (a *invocation) cmdVerdict(ctx context.Context, args []string) int {
	req := protocol.VerdictRequest{ActorID: protocol.MemberLead}
	var taskID, result string
	fs := a.taskFlagSet("verdict", &taskID)
	fs.Int64Var(&req.AssignmentSeq, "assignment-seq", 0, "Discard an unsubmitted independent review or isolated candidate by assignment number")
	fs.Int64Var(&req.ReplacementSeq, "replacement-seq", 0, "Optional delivery number of the review replacing a discarded assignment")
	fs.Int64Var(&req.DeliverySeq, "delivery-seq", 0, "Delivery number")
	fs.Func("delivery-seqs", "Comma-separated delivery numbers for a group discard", func(raw string) error {
		seqs, err := parseBoardSeqs(raw)
		req.DeliverySeqs = append(req.DeliverySeqs, seqs...)
		return err
	})
	fs.StringVar(&result, "result", "", "pass, fail or discard")
	fs.StringVar(&req.Summary, "summary", "", "Evidence or discard reason")
	fs.StringVar(&req.RefSHA, "ref-sha", "", "Verified version")
	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, false); !ok {
		return code
	}
	if code, ok := a.requireNonEmpty("summary", req.Summary); !ok {
		return code
	}
	req.Result = protocol.VerdictResult(result)
	if !req.Result.Valid() {
		return a.failArg("invalid --result %q", result)
	}
	resp, err := a.client().Verdict(ctx, taskID, req)
	return a.result(resp, err, func(w io.Writer) { writeBoardPost(w, resp.Post) })
}

func (a *invocation) cmdStatus(ctx context.Context, args []string) int {
	var (
		batch     protocol.OverviewRequest
		workspace string
		statusStr string
	)
	fs := a.newFlagSet("status")
	fs.Func("task", "Task ID (repeat or comma-separate for an overview)", func(raw string) error {
		for _, id := range strings.Split(raw, ",") {
			batch.TaskIDs = append(batch.TaskIDs, strings.TrimSpace(id))
		}
		return nil
	})
	overview := fs.Bool("overview", false, "Show a compact overview of selected tasks or all open tasks with --workspace")
	fs.Func("since-seqs", "JSON object mapping task IDs to board positions (use next from the last overview)", func(raw string) error {
		return json.Unmarshal([]byte(raw), &batch.SinceSeqs)
	})
	fs.IntVar(&batch.TimeoutSeconds, "timeout", 0, "With --since-seqs, wait for a board or worker state change")
	fs.StringVar(&workspace, "workspace", "", "Filter task list by workspace root path")
	fs.StringVar(&statusStr, "status", "", "Filter by stored status, including archived")
	phase := fs.String("phase", "", "Filter by phase, e.g. running, interrupted, needs_attention or ready_to_complete")
	stale := fs.Bool("stale", false, "Only inactive open tasks with no activity for at least 24 hours")

	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}
	if len(batch.TaskIDs) == 0 && fs.NArg() > 0 {
		batch.TaskIDs = fs.Args()
	}
	if (*phase != "" || *stale) && (len(batch.TaskIDs) != 0 || *overview || batch.SinceSeqs != nil || batch.TimeoutSeconds != 0) {
		return a.failArg("--phase and --stale are list filters only")
	}
	if len(batch.TaskIDs) == 0 && batch.SinceSeqs == nil && *phase == "" && !*stale && strings.TrimSpace(workspace) == "" && strings.TrimSpace(statusStr) == "" {
		if id, _ := a.resolveTaskIDFlag(ctx, ""); id != "" {
			batch.TaskIDs = []string{id}
		}
	}

	cli := a.client()
	if *overview || len(batch.TaskIDs) > 1 || batch.SinceSeqs != nil || batch.TimeoutSeconds != 0 {
		if statusStr != "" {
			return a.failArg("--status is a list filter only")
		}
		if workspace != "" {
			path, err := filepath.Abs(workspace)
			if err != nil {
				return a.failArg("resolve workspace: %v", err)
			}
			batch.WorkspacePath = path
		}
		resp, err := cli.Overview(ctx, batch)
		return a.result(resp, err, func(w io.Writer) { printOverview(w, resp) })
	}
	if len(batch.TaskIDs) == 1 {
		snap, err := cli.GetTask(ctx, batch.TaskIDs[0])
		return a.result(snap, err, func(w io.Writer) {
			printSnapshot(w, snap)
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
	if err == nil && (*phase != "" || *stale) {
		for _, t := range list.Tasks {
			if t.Phase == "" {
				return a.fail(protocol.NewError(protocol.ErrConflict, "restart swarxd to enable task lifecycle filters"))
			}
		}
		list.Tasks = slices.DeleteFunc(list.Tasks, func(t protocol.Task) bool { return *stale && !t.Stale || *phase != "" && t.Phase != *phase })
	}
	return a.result(list, err, func(w io.Writer) {
		if len(list.Tasks) == 0 {
			fmt.Fprintln(w, "No tasks found.")
			return
		}
		for _, t := range list.Tasks {
			fmt.Fprintf(w, "%-14s %-20s %s\n", t.ID, t.Label(t.Status), t.Title)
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
	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, true); !ok {
		return code
	}
	explicit := explicitFlags(fs)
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

	cli, err := a.boardClient(workerID, explicit["worker-id"])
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

func (a *invocation) boardClient(workerID string, workerRequested bool) (*client.Client, error) {
	token := strings.TrimSpace(os.Getenv(client.EnvWorkerToken))
	if !workerRequested && token == "" {
		return a.client(), nil
	}
	workerID = strings.TrimSpace(workerID)
	if workerID == "" || workerID == protocol.MemberLead || workerID == protocol.MemberUser {
		return nil, protocol.Errorf(protocol.ErrInvalidArgument, "--worker-id must identify the current worker")
	}
	if token == "" {
		return nil, protocol.Errorf(protocol.ErrUnauthorized, "%s is required for worker access", client.EnvWorkerToken)
	}
	return a.openClient(a.globalOpts, func(opts *client.Options) {
		opts.WorkerID = workerID
		opts.WorkerToken = token
	}), nil
}

// A trailing routing option must not silently become part of the post.
func unparsedFlag(fs *flag.FlagSet, args []string) string {
	for _, arg := range fs.Args() {
		name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if !strings.HasPrefix(arg, "-") || fs.Lookup(name) == nil {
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
	fmt.Fprintf(w, ": %s\n", post.Body)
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

func (a *invocation) cmdMerge(ctx context.Context, args []string) int {
	var req protocol.MergeRequest
	var taskID string

	fs := a.taskFlagSet("merge", &taskID)
	fs.StringVar(&req.WorkerName, "worker", "", "Target worker name")
	fs.StringVar(&req.WorkerID, "worker-id", "", "Target worker ID")
	fs.StringVar(&req.ExpectedSHA, "expected-sha", "", "Expected verified commit SHA")
	fs.StringVar(&req.TargetBranch, "target-branch", "", "Required target branch")
	fs.BoolVar(&req.UserAuthorized, "user-authorized", false, "Confirm explicit user authorization for this merge")
	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, false); !ok {
		return code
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
	fs.StringVar(&req.Summary, "summary", "", "Final completion summary and reason for any discarded assignments")
	fs.Func("discard-assignments", "Comma-separated inactive, unsubmitted, unpaired assignment numbers to withdraw only if completion succeeds", func(raw string) error {
		seqs, err := parseBoardSeqs(raw)
		req.DiscardAssignments = append(req.DiscardAssignments, seqs...)
		return err
	})
	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, true); !ok {
		return code
	}

	task, err := a.client().CompleteTask(ctx, taskID, req)
	return a.result(task, err, func(w io.Writer) {
		fmt.Fprintf(w, "Completed task %s (status=%s)\n", task.ID, task.Status)
	})
}

func (a *invocation) cmdCancel(ctx context.Context, args []string) int {
	var req protocol.CancelTaskRequest
	var taskID string
	fs := a.taskFlagSet("cancel", &taskID)
	fs.StringVar(&req.Reason, "reason", "", "Required reason for permanently cancelling the task")
	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, true); !ok {
		return code
	}
	if code, ok := a.requireNonEmpty("reason", req.Reason); !ok {
		return code
	}
	task, err := a.client().CancelTask(ctx, taskID, req)
	return a.result(task, err, func(w io.Writer) {
		fmt.Fprintf(w, "Cancelled task %s (status=%s)\n", task.ID, task.Status)
	})
}

func (a *invocation) cmdArchive(ctx context.Context, args []string) int {
	var id string
	fs := a.taskFlagSet(a.name, &id)
	if code, ok := a.parseTaskFlags(ctx, fs, args, &id, true); !ok {
		return code
	}
	action := a.client().ArchiveTask
	if a.name == "restore" {
		action = a.client().RestoreTask
	}
	snap, err := action(ctx, id)
	return a.result(snap, err, func(w io.Writer) { printSnapshot(w, snap) })
}

func (a *invocation) cmdReopen(ctx context.Context, args []string) int {
	var req protocol.ReopenTaskRequest
	var taskID string
	fs := a.taskFlagSet("reopen", &taskID)
	isolated := fs.Bool("isolated", false, "Isolate members for the new round")
	fs.StringVar(&req.Reason, "reason", "", "Reason for reopening the task into a new collaboration round")
	fs.StringVar(&req.Title, "title", "", "Optional updated task title")
	fs.StringVar(&req.Goal, "goal", "", "Optional updated task goal")
	fs.Var((*repeatStringFlag)(&req.Conventions), "convention", "Optional updated convention (repeatable)")

	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, true); !ok {
		return code
	}

	if explicitFlags(fs)["isolated"] {
		req.Isolated = isolated
	}
	snap, err := a.client().ReopenTask(ctx, taskID, req)
	return a.result(snap, err, func(w io.Writer) {
		fmt.Fprintf(w, "Reopened task %s (status=%s, round=%d)\n", snap.Task.ID, snap.Task.Status, snap.Task.Round)

	})
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func printOverview(w io.Writer, overview *protocol.OverviewResponse) {
	for _, t := range overview.Archived {
		fmt.Fprintf(w, "Archived: %s (swarx restore --task %s)\n", t.Title, t.TaskID)
	}
	for _, r := range overview.Reservations {
		fmt.Fprintf(w, "Checkout reserved by %s @%s (%s), assignment #%d", r.TaskID, r.WorkerName, r.WorkerStatus, r.AssignmentSeq)
		if r.LatestSubmit == 0 {
			fmt.Fprintln(w, ", no delivery")
		} else {
			fmt.Fprintf(w, ", delivery #%d (%s)\n", r.LatestSubmit, r.Status)
		}
	}
	if len(overview.Tasks) == 0 && len(overview.Reservations) == 0 {
		fmt.Fprintln(w, "No open tasks found.")
	}
	for _, t := range overview.Tasks {
		fmt.Fprintf(w, "%s [%s, round %d, %s] %s\n", t.TaskID, t.Label(t.Status), t.Round, t.Verification, t.Title)
		for _, worker := range t.Workers {
			fmt.Fprintf(w, "  @%s (%s) %s, last active %ds ago", worker.Name, worker.ID, worker.Status, worker.SecondsSinceActivity)
			if worker.Activity != "" {
				fmt.Fprint(w, " ", worker.Activity)
			}
			if len(worker.Missing) > 0 {
				fmt.Fprint(w, " assignments=", worker.Missing)
			}
			if len(worker.Checking) > 0 {
				fmt.Fprint(w, " checking=", worker.Checking)
			}
			if worker.LastError != "" {
				fmt.Fprint(w, " ", worker.LastError)
			}
			fmt.Fprintln(w)
		}
		if t.Earlier {
			fmt.Fprintln(w, "  Earlier notices omitted. Use --since-seqs with 0 to replay.")
		}
		for _, e := range t.Updates {
			fmt.Fprintf(w, "  #%d %s\n", e.Seq, e.Summary)
		}
		if t.More {
			fmt.Fprintln(w, "  More updates available.")
		}
		if t.NextAction != "" {
			fmt.Fprintln(w, "  Next:", t.NextAction)
		}
	}
	if len(overview.Next) > 0 {
		next, _ := json.Marshal(overview.Next)
		fmt.Fprintf(w, "--since-seqs '%s'\n", next)
	}
}

func printSnapshot(w io.Writer, snap *protocol.TaskSnapshot) {
	fmt.Fprintf(w, "Task %s: %s\n", snap.Task.ID, snap.Task.Title)
	fmt.Fprintf(w, "  Status: %s | Round: %d | Isolated: %v | BoardSeq: %d\n", snap.Task.Label(snap.Task.Status), snap.Task.Round, snap.Task.Isolated, snap.LatestBoardSeq)
	if snap.Verification != "" {
		fmt.Fprintln(w, "  Verification:", snap.Verification)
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
			if issue := wk.FailureSummary(); issue != "" {
				fmt.Fprintln(w, "      "+issue)
			}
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
	for _, a := range snap.Assignments {
		fmt.Fprintf(w, "  Assignment #%d (%s, %s) → %s: %s\n", a.Seq, a.Type, a.Status, fallback(a.WorkerName, a.WorkerID), a.Body)
	}
	for _, d := range snap.Deliveries {
		fmt.Fprintf(w, "  Delivery #%d from %s [%s %s %s]: %s\n", d.Seq, fallback(d.AuthorName, d.AuthorID), d.Status, d.VersionKind, d.VersionRef, d.Summary)
		if d.WorkspaceWarning != "" {
			fmt.Fprintf(w, "    %s (%s)\n", d.WorkspaceWarning, d.WorktreePath)
		}
		if d.VerifiedRef != "" && d.VerifiedRef != d.VersionRef {
			fmt.Fprintf(w, "    Verified %s: %s\n", d.VersionKind, d.VerifiedRef)
		}
		if d.VerdictNote != "" {
			fmt.Fprintf(w, "    Verdict #%d: %s\n", d.VerdictSeq, d.VerdictNote)
		}
	}
	for _, p := range snap.PendingClarifications {
		writeBoardPost(w, p)
	}
	for _, m := range snap.WaitingMerge {
		fmt.Fprintf(w, "  Merge paused for %s: %s %s\n", m.WorkerName, m.Reason, m.Message)
	}
	if snap.NextAction != "" {
		fmt.Fprintln(w, "  Next:", snap.NextAction)
	}

}
