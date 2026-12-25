package swarm

import (
	"cmp"
	"context"
	"strings"

	"github.com/stillpluto/swarx/internal/protocol"
)

// Resolve profiles before taking the short-lived workspace selection lock.
// Registration includes the assignment so a concurrent auto spawn sees the
// first writer even if its driver has not opened yet.
func (c *Coordinator) SpawnWorker(ctx context.Context, taskID string, req protocol.SpawnWorkerRequest) (protocol.SpawnWorkerResponse, error) {
	var out protocol.SpawnWorkerResponse
	req.Name = strings.TrimSpace(req.Name)
	req.Role = cmp.Or(req.Role, protocol.RoleGeneral)
	if req.Name == "" || strings.HasPrefix(req.Name, "@") || protocol.IsReservedMemberName(req.Name) || !req.Role.Valid() {
		return out, protocol.NewError(protocol.ErrInvalidArgument, "a unique non-reserved worker name and valid role are required")
	}
	if req.InitialAssignment == "" {
		req.InitialAssignment = protocol.AssignmentImplementation
		if req.Role == protocol.RoleVerifier {
			req.InitialAssignment = protocol.AssignmentReview
		}
	}
	if !req.InitialAssignment.Valid() || req.Role == protocol.RoleVerifier && req.InitialAssignment != protocol.AssignmentReview {
		return out, protocol.NewError(protocol.ErrInvalidArgument, "invalid initial assignment for this role")
	}
	task, ws, err := c.loadTaskWorkspace(ctx, taskID)
	if err != nil {
		return out, err
	}
	if task.Status.Closed() {
		return out, protocol.NewError(protocol.ErrConflict, "restore an archived task or explicitly reopen a completed task before spawning")
	}
	mode := cmp.Or(req.Worktree, task.ActiveWorktreeMode)
	if !mode.Valid() {
		return out, protocol.Errorf(protocol.ErrInvalidArgument, "invalid worktree mode %q", mode)
	}
	if req.BranchName != "" {
		if mode == protocol.WorktreeOff {
			return out, protocol.NewError(protocol.ErrInvalidArgument, "branch_name needs an isolated Git checkout. Set worktree=on to override off")
		}
		mode = protocol.WorktreeOn
	}
	resolved, _, err := c.resolveProfiles(ctx, ws.RootPath, taskID, task.LeadAgent, task.AllowedProfiles)
	if err != nil {
		return out, err
	}
	prof, err := c.resolveSelection(ctx, ws.RootPath, resolved, req)
	if err != nil {
		return out, err
	}
	share, err := c.hasWorkerContext(ctx, task)
	if err != nil {
		return out, err
	}

	c.checkoutMu.RLock()
	defer c.checkoutMu.RUnlock()
	current, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return out, err
	}
	if current.Status.Closed() || current.Round != task.Round {
		return out, protocol.NewError(protocol.ErrConflict, "task closed or round changed before spawn")
	}
	c.spawnMu.Lock()
	defer c.spawnMu.Unlock()
	roster, err := c.store.ListWorkers(ctx, taskID)
	if err != nil {
		return out, err
	}
	idx := indexWorkers(roster)
	if idx.lookup(req.Name) != nil {
		return out, protocol.Errorf(protocol.ErrConflict, "worker %q already exists", req.Name)
	}
	a, err := c.store.ListAssignments(ctx, taskID, task.Round)
	if err != nil {
		return out, err
	}
	activeWriters := 0
	for _, assignment := range a {
		if assignment.Type != protocol.AssignmentImplementation || assignment.Status == protocol.DeliveryDiscard {
			continue
		}
		if w := idx.byID[assignment.WorkerID]; w != nil && workerStatusRoutable(w.Status) {
			activeWriters++
			break
		}
	}
	w := protocol.Worker{TaskID: taskID, Round: task.Round, Name: req.Name, Role: req.Role, ProfileID: prof.ID, Driver: prof.Agent,
		WorktreeRequested: req.Worktree, WorktreeMode: mode, Status: protocol.WorkerIdle}
	if c.runtime != nil {
		w.Status = protocol.WorkerStarting
	}
	if prof.ID == "" {
		w.Model, w.Thinking = prof.Model, prof.Thinking
	}
	if prof.ID == "self" && prof.Source == "synthesized" {
		w.ForegroundModel = strings.TrimSpace(req.ForegroundModel)
	}
	if req.Verifier != "" {
		v := idx.lookup(strings.TrimPrefix(strings.TrimSpace(req.Verifier), "@"))
		if v == nil || v.Role != protocol.RoleVerifier || req.InitialAssignment != protocol.AssignmentImplementation {
			return out, protocol.NewError(protocol.ErrInvalidArgument, "pair implementation work with an existing verifier in this round")
		}
		w.AssignedVerifier = v.ID
	}
	prepareMode := mode
	if mode == protocol.WorktreeAuto && req.InitialAssignment == protocol.AssignmentReview {
		prepareMode = protocol.WorktreeOff
	}
	if req.InitialAssignment == protocol.AssignmentImplementation && prepareMode != protocol.WorktreeOn {
		git, err := c.checkSharedWriter(ctx, taskID, ws.RootPath)
		if err != nil {
			if !git || prepareMode != protocol.WorktreeAuto || !protocol.IsCode(err, protocol.ErrConflict) {
				return out, err
			}
			activeWriters++
		}
	}
	// A race must start every candidate from the same commit, even when
	// launches straddle an unrelated change to the foreground checkout.
	var base string
	if task.Isolated && prepareMode == protocol.WorktreeOn {
		for _, peer := range roster {
			if peer.WorkspaceScope() == protocol.WorktreeIsolated {
				base = peer.BaseSHA
				break
			}
		}
	}
	h, err := c.worktree.Prepare(ctx, ws.RootPath, WorktreePrepareOptions{
		TaskID: taskID, Round: w.Round, WorkerName: w.Name, Mode: prepareMode,
		ExistingActiveWriters: activeWriters, BaseSHA: base, BranchName: req.BranchName,
	})
	if err != nil {
		return out, err
	}
	w.WorktreePath, w.BranchName, w.BaseSHA, w.HeadSHA = h.Path, h.BranchName, h.BaseSHA, h.HeadSHA
	w.TaskRootGitKind, w.TaskRootBranch = h.TaskRootGitKind, h.TaskRootBranch
	w.WorktreeScope = protocol.WorktreeIsolated
	if h.Shared {
		w.WorktreeScope = protocol.WorktreeShared
	}
	switch {
	case req.BranchName != "":
		w.WorktreeReason = protocol.WorktreeReasonNamedBranch
	case prepareMode != mode:
		w.WorktreeReason = protocol.WorktreeReasonAutoVerifier
	case mode == protocol.WorktreeOn:
		w.WorktreeReason = protocol.WorktreeReasonModeOn
	case mode == protocol.WorktreeOff:
		w.WorktreeReason = protocol.WorktreeReasonModeOff
	case h.Shared:
		w.WorktreeReason = protocol.WorktreeReasonAutoNoWriters
	default:
		w.WorktreeReason = protocol.WorktreeReasonAutoOtherWriter
	}
	body := cmp.Or(strings.TrimSpace(req.Brief), task.Goal, task.Title)
	p := assignmentPost(w, req.InitialAssignment, body)
	w, p, err = c.store.CreateAssignedWorker(ctx, w, p, req.InitialAssignment)
	if err != nil {
		return out, err
	}
	grant := c.grantWorker(w.ID, share)
	c.touchTaskActivity(taskID)
	c.events.PublishStream(protocol.StreamWorkerUpdated, taskID, w)
	c.events.PublishStream(protocol.StreamBoardPosted, taskID, p)
	if c.runtime != nil {
		prompt := buildInitialWorkerPrompt(task, w, p, append(roster, w))
		c.launchWorkerRunner(w, prof, prompt, p.Seq, nil, false, grant)
	}
	return protocol.SpawnWorkerResponse{Worker: w, AssignmentPost: &p}, nil
}

// checkSharedWriter resolves the prospective shared directory without making a
// worktree. Managers that do not resolve Git paths use their supplied root.
func (c *Coordinator) checkSharedWriter(ctx context.Context, taskID, workspacePath string) (bool, error) {
	path, git := workspacePath, false
	if resolver, ok := c.worktree.(interface {
		SharedPath(string) (string, bool, error)
	}); ok {
		var err error
		path, git, err = resolver.SharedPath(workspacePath)
		if err != nil {
			return false, err
		}
	}
	return git, c.store.CheckSharedWriter(ctx, taskID, path)
}

func assignmentPost(w protocol.Worker, kind protocol.AssignmentType, body string) protocol.BoardPost {
	meta := map[string]any{"assignment_type": string(kind), "worktree_path": w.WorktreePath}
	if w.AssignedVerifier != "" {
		meta["paired_verifier_id"] = w.AssignedVerifier
	}
	return protocol.BoardPost{TaskID: w.TaskID, Round: w.Round, AuthorID: protocol.MemberLead, Kind: protocol.PostAssignment,
		Recipients: []string{w.Name}, Body: body, Metadata: meta}
}
