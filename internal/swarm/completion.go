package swarm

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/worktree"
)

// A delivery can name a reviewer when the initial assignment didn't. A
// later combined review takes precedence for the submissions it covers.
func pendingReviewers(assignments []protocol.Assignment, deliveries []protocol.Delivery) map[int64]string {
	reviewers := make(map[int64]string)
	for _, d := range deliveries {
		if d.Status == protocol.DeliveryPending {
			reviewers[d.Seq] = d.VerifierID
		}
	}
	for _, a := range assignments {
		if a.Status == protocol.DeliveryPending {
			for _, seq := range a.CoveredSubmits {
				reviewers[seq] = a.WorkerID
			}
		}
	}
	return reviewers
}

// Status and completion use the same priorities, without querying Git.
func outstanding(task protocol.Task, workers []protocol.Worker, assignments []protocol.Assignment, reviewers map[int64]string, idleWithoutDelivery map[int64]bool) string {
	reason := remainingWork(task, workers, assignments, reviewers, idleWithoutDelivery)
	if reason == "" {
		return ""
	}
	if slices.ContainsFunc(workers, func(w protocol.Worker) bool { return w.Status.Active() }) {
		return reason
	}
	roster := indexWorkers(workers)
	var ids []string
	var kept []protocol.Assignment
	for i, a := range assignments {
		if w := roster.byID[a.WorkerID]; w != nil && a.CanDiscard(*w) {
			if kept == nil {
				kept = slices.Clone(assignments)
			}
			kept[i].Status = protocol.DeliveryDiscard
			ids = append(ids, fmt.Sprint(a.Seq))
		}
	}
	if len(ids) > 0 && remainingWork(task, workers, kept, reviewers, idleWithoutDelivery) == "" {
		numbers := strings.Join(ids, ",")
		reason += fmt.Sprintf(" If other deliveries meet the goal, complete with discard_assignments=[%s] (CLI --discard-assignments %s) and explain why in summary.", numbers, numbers)
	}
	return reason
}

func remainingWork(task protocol.Task, workers []protocol.Worker, assignments []protocol.Assignment, reviewers map[int64]string, idleWithoutDelivery map[int64]bool) string {
	roster := indexWorkers(workers)
	var waiting string
	var hasImplementation, deliveredImplementation, delivered bool
	for _, a := range assignments {
		hasImplementation = hasImplementation || a.Type == protocol.AssignmentImplementation
		reviewer, submitted := reviewers[a.LatestSubmit]
		// Only an unpaired submission may finish without a verdict. A
		// combined review or a selected verifier remains binding.
		optional := task.LeadCompletion && a.Status == protocol.DeliveryPending && submitted && reviewer == "" && a.VerifierID == ""
		if a.LatestSubmit > 0 && (a.Status == protocol.DeliveryPass || optional) {
			delivered = true
			deliveredImplementation = deliveredImplementation || a.Type == protocol.AssignmentImplementation
			continue
		}
		if a.Status == protocol.DeliveryFail {
			return fmt.Sprintf("Check rework on assignment #%d by @%s.", a.Seq, a.WorkerName)
		}
		if a.Status != protocol.DeliveryPending {
			continue
		}
		if a.LatestSubmit > 0 {
			v := roster.byID[reviewer]
			if v == nil {
				return fmt.Sprintf("Review delivery #%d from @%s and accept or discard it.", a.LatestSubmit, a.WorkerName)
			}
			if !workerStatusRoutable(v.Status) {
				if v.Status == protocol.WorkerQuotaExhausted {
					return fmt.Sprintf("@%s cannot check delivery #%d. %s", v.Name, a.LatestSubmit, v.FailureSummary())
				}
				return fmt.Sprintf("Retry @%s to check delivery #%d.", v.Name, a.LatestSubmit)
			}
			waiting = fmt.Sprintf("Wait for @%s to check delivery #%d.", v.Name, a.LatestSubmit)
			continue
		}
		if w := roster.byID[a.WorkerID]; w != nil && !workerStatusRoutable(w.Status) {
			if w.Role == protocol.RoleVerifier && len(a.CoveredSubmits) == 0 {
				// Prefer the queued submission over its standing instruction.
				waiting = cmp.Or(waiting, fmt.Sprintf("Retry @%s or switch profile for assignment #%d.", w.Name, a.Seq))
				continue
			}
			action := fmt.Sprintf("Retry @%s or switch profile for assignment #%d.", w.Name, a.Seq)
			if w.Status == protocol.WorkerQuotaExhausted {
				action = fmt.Sprintf("@%s cannot finish assignment #%d. %s", w.Name, a.Seq, w.FailureSummary())
			}
			if a.CanDiscard(*w) {
				action += " If replaced or unneeded, discard this assignment (optionally with replacement_seq)."
			}
			return action
		}
		if w := roster.byID[a.WorkerID]; w != nil && w.Status == protocol.WorkerIdle && idleWithoutDelivery[a.Seq] {
			return fmt.Sprintf("Ask @%s for the missing delivery on assignment #%d, or clarify the assignment.", a.WorkerName, a.Seq)
		}
		if len(a.CoveredSubmits) > 0 {
			waiting = fmt.Sprintf("Wait for @%s to finish combined review #%d.", a.WorkerName, a.Seq)
		} else {
			waiting = cmp.Or(waiting, fmt.Sprintf("Wait for @%s to finish assignment #%d.", a.WorkerName, a.Seq))
		}
	}
	if waiting != "" {
		return waiting
	}
	for _, w := range workers {
		if w.Status.Active() {
			return fmt.Sprintf("Wait for @%s to finish the current turn.", w.Name)
		}
	}
	// Discarding every candidate is not a successful outcome. A paired
	// verifier's standing instruction cannot replace the implementation.
	if hasImplementation && !deliveredImplementation {
		return "An implementation delivery is required before completion."
	}
	if len(assignments) > 0 && !delivered {
		return "A delivery is required before completion."
	}
	return ""
}

// Each branch, including the shared checkout (empty branch name), must have
// one accepted revision. Use only stored evidence here so status stays passive.
func verifiedCheckouts(t protocol.Task, deliveries []protocol.Delivery) (map[string]*protocol.Delivery, string) {
	latest := make(map[string]*protocol.Delivery)
	// ListDeliveries orders by sequence. Compare each earlier check with the newest.
	for i := len(deliveries) - 1; i >= 0; i-- {
		d := &deliveries[i]
		if d.Status != protocol.DeliveryPass || d.VersionKind == protocol.VersionReport || d.VersionKind == protocol.VersionUnversioned {
			continue
		}
		last := latest[d.BranchName]
		if last == nil {
			latest[d.BranchName] = d
		} else if last.VersionKind != d.VersionKind || last.VerifiedRef != d.VerifiedRef {
			return nil, recheckAdvice(t, deliveries, d, last)
		}
	}
	return latest, ""
}

func recheckAdvice(t protocol.Task, deliveries []protocol.Delivery, old, last *protocol.Delivery) string {
	if old.VersionKind != last.VersionKind {
		return fmt.Sprintf("Ask @%s to resubmit assignment #%d at the final version. Trees and commits require separate checks.", old.AuthorName, old.AssignmentSeq)
	}
	var seqs []string
	for _, d := range deliveries {
		if d.BranchName != last.BranchName || d.VersionKind != last.VersionKind || d.Status != protocol.DeliveryPass {
			continue
		}
		if t.Isolated && (d.VerifierID == "" || d.VerifierID != last.VerifierID) {
			return fmt.Sprintf("Ask @%s to resubmit assignment #%d for a fresh check. Delivery #%d was verified on a different version.", old.AuthorName, old.AssignmentSeq, old.Seq)
		}
		seqs = append(seqs, fmt.Sprint(d.Seq))
	}
	return fmt.Sprintf("Delivery #%d from @%s and #%d were verified on different versions. Assign a combined review with covered_submits=[%s].", old.Seq, old.AuthorName, last.Seq, strings.Join(seqs, ","))
}

// Git runs outside SQLite. Keep this task's round and disposition stable
// from the initial merge checks until the Git result has been recorded.
func (c *Coordinator) beginRoundChange(id, operation string) error {
	if active, busy := c.roundChanges.LoadOrStore(id, operation); busy {
		return protocol.Errorf(protocol.ErrConflict, "task %s has a %s in progress", id, active)
	}
	return nil
}

func (c *Coordinator) CompleteTask(ctx context.Context, id string, req protocol.CompleteTaskRequest) (protocol.Task, error) {
	c.checkoutMu.RLock()
	defer c.checkoutMu.RUnlock()
	if err := c.beginRoundChange(id, "completion"); err != nil {
		return protocol.Task{}, err
	}
	defer c.roundChanges.Delete(id)
	t, ws, err := c.loadTaskWorkspace(ctx, id)
	if err != nil || t.Status == protocol.TaskCompleted {
		return t, err
	}
	if t.Status.Terminal() || t.Status == protocol.TaskArchived {
		return t, protocol.NewError(protocol.ErrConflict, "task is already closed")
	}
	checked, err := c.store.ListDeliveries(ctx, id, t.Round)
	if err != nil {
		return t, err
	}
	targets, reason := verifiedCheckouts(t, checked)
	if reason != "" {
		return t, protocol.NewError(protocol.ErrSHADrift, reason)
	}
	for _, d := range targets {
		if err := c.worktree.VerifyAnchor(ctx, ws.RootPath, deliveryHandle(*d), d.VerifiedRef); err != nil {
			return t, err
		}
	}
	body := strings.TrimSpace(req.Summary)
	if len(req.DiscardAssignments) > 0 && body == "" {
		return t, protocol.NewError(protocol.ErrInvalidArgument, "explain discarded assignments in the completion summary")
	}
	if body == "" {
		body = "Task completed"
	}
	p := protocol.BoardPost{TaskID: id, Round: t.Round, AuthorID: protocol.MemberLead, Kind: protocol.PostTaskCompleted, Body: body}
	idleWithoutDelivery, err := c.store.IdleWithoutDelivery(ctx, id, t.Round)
	if err != nil {
		return t, err
	}
	posts, workers, err := c.store.CompleteTask(ctx, p, func(round int, workers []protocol.Worker, assignments []protocol.Assignment, deliveries []protocol.Delivery) error {
		if t.Round != round || !slices.Equal(checked, deliveries) {
			return protocol.NewError(protocol.ErrConflict, "deliveries changed during completion; review the current round")
		}
		if reason := outstanding(t, workers, assignments, pendingReviewers(assignments, deliveries), idleWithoutDelivery); reason != "" {
			return protocol.NewError(protocol.ErrConflict, reason)
		}
		return nil
	}, req.DiscardAssignments...)
	if err != nil {
		return t, err
	}
	for _, post := range posts {
		c.events.PublishStream(protocol.StreamBoardPosted, id, post)
	}
	return c.finishTask(ctx, id, workers)
}

func deliveryHandle(d protocol.Delivery) WorktreeHandle {
	return WorktreeHandle{VersionKind: d.VersionKind, WorkerID: d.AuthorID, WorkerName: d.AuthorName, TaskID: d.TaskID, Path: d.WorktreePath, BranchName: d.BranchName, Shared: d.WorktreeScope == protocol.WorktreeShared}
}

func (c *Coordinator) CancelTask(ctx context.Context, id string, req protocol.CancelTaskRequest) (protocol.Task, error) {
	c.checkoutMu.RLock()
	defer c.checkoutMu.RUnlock()
	if err := c.beginRoundChange(id, "cancellation"); err != nil {
		return protocol.Task{}, err
	}
	defer c.roundChanges.Delete(id)
	post, workers, err := c.store.CancelTask(ctx, id, req.Reason)
	if err != nil {
		return protocol.Task{}, err
	}
	c.events.PublishStream(protocol.StreamBoardPosted, id, post)
	return c.finishTask(ctx, id, workers)
}

func (c *Coordinator) finishTask(ctx context.Context, id string, workers []protocol.Worker) (protocol.Task, error) {
	var errs []error
	for _, w := range workers {
		c.stopWorkerRunner(w.ID)
		if w.VerificationOutputDir != "" {
			if err := worktree.CleanupVerificationOutput(c.cfg.StateDir, w.WorktreePath, w.VerificationOutputDir); err != nil {
				errs = append(errs, err)
			}
		}
	}
	c.clearTaskMemory(id)
	t, err := c.publishTaskUpdated(ctx, id)
	return t, errors.Join(append(errs, err)...)
}

func (c *Coordinator) MergeWorker(ctx context.Context, id string, req protocol.MergeRequest) (protocol.MergeResponse, error) {
	c.checkoutMu.RLock()
	defer c.checkoutMu.RUnlock()
	var out protocol.MergeResponse
	if !req.UserAuthorized {
		return out, protocol.NewError(protocol.ErrMergeNotAuthorized, "confirm explicit user authorization for this target and version")
	}
	if strings.TrimSpace(req.ExpectedSHA) == "" || strings.TrimSpace(req.TargetBranch) == "" {
		return out, protocol.NewError(protocol.ErrInvalidArgument, "expected_sha and target_branch are required")
	}
	c.mergeMu.Lock()
	defer c.mergeMu.Unlock()
	if err := c.beginRoundChange(id, "merge"); err != nil {
		return out, err
	}
	defer c.roundChanges.Delete(id)
	t, ws, err := c.loadTaskWorkspace(ctx, id)
	if err != nil {
		return out, err
	}
	if t.Status.Terminal() || t.Status == protocol.TaskArchived {
		return out, protocol.NewError(protocol.ErrConflict, "cannot merge an archived, cancelled or failed task")
	}
	w, err := c.resolveTargetWorker(ctx, id, req.WorkerID, req.WorkerName)
	if err != nil {
		return out, err
	}
	if w.WorkspaceScope() != protocol.WorktreeIsolated {
		return out, protocol.NewError(protocol.ErrInvalidArgument, "only isolated branches can be merged")
	}
	if req.ExpectedSHA != w.VerifiedSHA || req.ExpectedSHA != w.HeadSHA {
		return out, protocol.NewError(protocol.ErrSHADrift, "expected_sha must match the latest verified submission")
	}
	if err := c.checkMergeDelivery(ctx, t, w); err != nil {
		return out, err
	}
	res, err := c.worktree.Merge(ctx, ws.RootPath, WorktreeMergeOptions{Handle: worktreeHandleFromWorker(w, ws.RootPath), ExpectedSHA: req.ExpectedSHA, TargetBranch: req.TargetBranch})
	if err != nil {
		return out, err
	}
	out = protocol.MergeResponse{Merged: res.Merged, BranchName: w.BranchName, MergedSHA: res.MergedSHA, Message: res.Message, ConflictedFiles: res.ConflictedFiles}
	if res.Conflict != nil {
		out.WaitingReason = res.Conflict.Reason
	}
	post, err := c.store.RecordMergeResult(context.WithoutCancel(ctx), w, res.Conflict)
	if err != nil {
		return out, err
	}
	if post.Seq > 0 {
		if err := c.notifyBoardPost(ctx, post); err != nil {
			return out, err
		}
	}
	updated, err := c.publishTaskUpdated(ctx, id)
	out.TaskStatus = updated.Status
	return out, err
}

// Other candidates may still be under review. Validate only the checkout
// named by the request, using the same version rule as status and completion.
func (c *Coordinator) checkMergeDelivery(ctx context.Context, t protocol.Task, w protocol.Worker) error {
	deliveries, err := c.store.ListDeliveries(ctx, t.ID, t.Round)
	if err != nil {
		return err
	}
	branch := slices.DeleteFunc(deliveries, func(d protocol.Delivery) bool { return d.BranchName != w.BranchName })
	targets, reason := verifiedCheckouts(t, branch)
	if reason != "" {
		return protocol.NewError(protocol.ErrSHADrift, reason)
	}
	d := targets[w.BranchName]
	if d == nil || d.AuthorID != w.ID || d.VersionKind != protocol.VersionCommit || d.VerifiedRef != w.VerifiedSHA {
		return protocol.NewError(protocol.ErrSHADrift, "merge requires a verified commit on this branch")
	}
	seqs := make([]int64, len(branch))
	for i, d := range branch {
		seqs[i] = d.Seq
	}
	return c.store.CheckPendingReviews(ctx, t.ID, t.Round, seqs)
}

// In a blind round only an independent worktree or an explicitly assigned
// submission can be inspected. Never fall back to the aggregate diff.
func (c *Coordinator) DiffForMember(ctx context.Context, taskID, actor, workerID, workerName string) (protocol.DiffResponse, error) {
	task, ws, err := c.loadTaskWorkspace(ctx, taskID)
	if err != nil {
		return protocol.DiffResponse{}, err
	}
	if actor != "" && task.Isolated {
		me, err := c.resolveTargetWorker(ctx, taskID, actor, "")
		if err != nil {
			return protocol.DiffResponse{}, err
		}
		if workerID == "" && workerName == "" {
			workerID = me.ID
		}
		target, err := c.resolveTargetWorker(ctx, taskID, workerID, workerName)
		if err != nil {
			return protocol.DiffResponse{}, err
		}
		permitted := target.ID == me.ID && target.WorkspaceScope() == protocol.WorktreeIsolated
		if !permitted && me.Role == protocol.RoleVerifier {
			deliveries, err := c.store.ListDeliveries(ctx, taskID, task.Round)
			if err != nil {
				return protocol.DiffResponse{}, err
			}
			assignments, err := c.store.ListAssignments(ctx, taskID, task.Round)
			if err != nil {
				return protocol.DiffResponse{}, err
			}
			reviewers := pendingReviewers(assignments, deliveries)
			for _, d := range deliveries {
				if d.AuthorID == target.ID && d.VerifierID == me.ID && reviewers[d.Seq] == me.ID {
					permitted = true
					break
				}
			}
		}
		if !permitted {
			return protocol.DiffResponse{}, protocol.NewError(protocol.ErrForbidden, "independent review cannot inspect other work")
		}
	}
	var workers []protocol.Worker
	if workerID != "" || workerName != "" {
		w, err := c.resolveTargetWorker(ctx, taskID, workerID, workerName)
		if err != nil {
			return protocol.DiffResponse{}, err
		}
		workers = []protocol.Worker{w}
	} else {
		workers, err = c.store.ListWorkers(ctx, taskID)
		if err != nil {
			return protocol.DiffResponse{}, err
		}
	}
	var diffs []protocol.BranchDiff
	if len(workers) == 0 {
		d, err := c.worktree.Diff(ctx, ws.RootPath, WorktreeHandle{
			TaskID: taskID,
			Shared: true,
			Path:   ws.RootPath,
		})
		if err != nil {
			return protocol.DiffResponse{}, err
		}
		diffs = append(diffs, d)
	} else {
		seenShared := false
		for _, w := range workers {
			handle := worktreeHandleFromWorker(w, ws.RootPath)
			if handle.Shared {
				if seenShared {
					continue
				}
				seenShared = true
			}
			d, err := c.worktree.Diff(ctx, ws.RootPath, handle)
			if err != nil {
				return protocol.DiffResponse{}, err
			}
			diffs = append(diffs, d)
		}
	}

	return protocol.DiffResponse{
		TaskID: taskID,
		Diffs:  diffs,
	}, nil
}
