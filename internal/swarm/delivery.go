package swarm

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/stillpluto/swarx/internal/protocol"
)

func deliveryNumbers(seq int64, group []int64) ([]int64, error) {
	if seq > 0 && len(group) == 0 {
		return []int64{seq}, nil
	}
	if seq != 0 || len(group) == 0 {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "provide delivery_seq or delivery_seqs")
	}
	seqs := slices.Clone(group)
	slices.Sort(seqs)
	if seqs[0] <= 0 || len(slices.Compact(seqs)) != len(seqs) {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "delivery numbers must be positive and unique")
	}
	return seqs, nil
}

func (c *Coordinator) submissionAssignment(ctx context.Context, w protocol.Worker, seq int64) (protocol.Assignment, error) {
	if seq > 0 {
		a, err := c.store.GetAssignment(ctx, w.TaskID, seq)
		if err != nil {
			return a, err
		}
		if a.Round != w.Round || a.WorkerID != w.ID || a.Status == protocol.DeliveryDiscard || a.Status == protocol.DeliverySuperseded || len(a.CoveredSubmits) > 0 {
			return protocol.Assignment{}, protocol.Errorf(protocol.ErrConflict, "assignment #%d cannot be submitted by this worker", seq)
		}
		return a, nil
	}
	items, err := c.store.ListAssignments(ctx, w.TaskID, w.Round)
	if err != nil {
		return protocol.Assignment{}, err
	}
	var candidates []protocol.Assignment
	for _, a := range items {
		if a.WorkerID == w.ID && len(a.CoveredSubmits) == 0 && (a.Status == protocol.DeliveryPending || a.Status == protocol.DeliveryFail) {
			candidates = append(candidates, a)
		}
	}
	if seq < 0 || len(candidates) != 1 {
		return protocol.Assignment{}, protocol.NewError(protocol.ErrInvalidArgument, "specify assignment_seq for one current assignment")
	}
	return candidates[0], nil
}

func (c *Coordinator) Submit(ctx context.Context, id string, req protocol.SubmitRequest) (protocol.SubmitResponse, error) {
	var out protocol.SubmitResponse
	req.Summary = strings.TrimSpace(req.Summary)
	if req.Summary == "" || len(req.Verifiers) > 1 {
		return out, protocol.NewError(protocol.ErrInvalidArgument, "provide a summary and at most one verifier")
	}
	t, ws, err := c.loadTaskWorkspace(ctx, id)
	if err != nil {
		return out, err
	}
	if t.Status.Closed() {
		return out, protocol.NewError(protocol.ErrConflict, "task is closed")
	}
	w, err := c.resolveTargetWorker(ctx, id, req.WorkerID, "")
	if err != nil {
		return out, err
	}
	var assignedSeq int64
	recordErr := func(err error) (protocol.SubmitResponse, error) {
		if err != nil {
			seq := assignedSeq
			if seq == 0 && req.AssignmentSeq > 0 {
				seq = req.AssignmentSeq
			}
			c.recordSubmitRejection(id, w.ID, seq, err)
		}
		return out, err
	}
	a, err := c.submissionAssignment(ctx, w, req.AssignmentSeq)
	if err != nil {
		return recordErr(err)
	}
	assignedSeq = a.Seq
	d := protocol.Delivery{AssignmentSeq: a.Seq, AssignmentType: a.Type, AuthorID: w.ID, AuthorName: w.Name,
		WorktreeScope: w.WorkspaceScope(), WorktreePath: w.WorktreePath, BranchName: w.BranchName,
		VersionKind: protocol.VersionReport, Summary: req.Summary}
	to := protocol.MemberLead
	verifier := a.VerifierID
	if len(req.Verifiers) > 0 {
		verifier = strings.TrimPrefix(strings.TrimSpace(req.Verifiers[0]), "@")
		if verifier == protocol.MemberUser {
			return recordErr(protocol.NewError(protocol.ErrForbidden, "use worker_ask_lead for user decisions"))
		}
		if verifier == "" {
			return recordErr(protocol.NewError(protocol.ErrInvalidArgument, "empty verifier"))
		}
	}
	if verifier != "" {
		v, err := c.resolveTargetWorker(ctx, id, verifier, "")
		if err != nil {
			return recordErr(err)
		}
		if v.Role != protocol.RoleVerifier || v.ID == w.ID || a.Type != protocol.AssignmentImplementation ||
			(a.VerifierID != "" || t.Isolated) && v.ID != a.VerifierID {
			return recordErr(protocol.NewError(protocol.ErrForbidden, "submit to the assigned verifier or lead"))
		}
		d.VerifierID, d.VerifierName, to = v.ID, v.Name, v.Name
	}
	meta := map[string]any{"worker_id": w.ID, "worker_name": w.Name, "assignment_seq": a.Seq, "assignment_type": string(a.Type),
		"worktree_path": w.WorktreePath, "branch_name": w.BranchName, "verify_commands": req.VerifyCommands, "sample_paths": req.SamplePaths}
	if req.PreviousDeliverySeq != 0 {
		if req.PreviousDeliverySeq != a.LatestSubmit {
			return recordErr(protocol.NewError(protocol.ErrConflict, "previous_delivery_seq does not match the current delivery"))
		}
		meta["previous_delivery_seq"] = req.PreviousDeliverySeq
	}
	if req.RevisionSeq != 0 {
		meta["revision_seq"] = req.RevisionSeq
	}
	if d.VerifierID != "" {
		meta["verifier_id"] = d.VerifierID
	}
	if a.Type == protocol.AssignmentImplementation {
		anchor, err := c.worktree.Anchor(ctx, ws.RootPath, worktreeHandleFromWorker(w, ws.RootPath))
		if err != nil {
			return recordErr(err)
		}
		d.VersionKind, d.VersionRef = anchor.VersionKind, anchor.HeadSHA
		if d.VersionKind == protocol.VersionUnversioned && w.TaskRootGitKind != "" || d.VersionKind != protocol.VersionUnversioned && d.VersionRef == "" {
			return recordErr(protocol.NewError(protocol.ErrConflict, "workspace is no longer available for versioned submission"))
		}
		meta["changed_files"], meta["patch_summary"] = anchor.ChangedFiles, cmp.Or(req.PatchSummary, anchor.PatchSummary)
		if d.WorktreeScope == protocol.WorktreeShared && d.VersionKind == protocol.VersionTree && !anchor.HasChanges {
			// A shared implementation can legitimately have nothing to edit.
			// Keep the actual tree, but surface exactly what was captured.
			d.WorkspaceWarning = "Snapshot matches HEAD. If edits were expected, check the assigned worktree_path before accepting."
			meta["workspace_warning"] = d.WorkspaceWarning
		}
	}
	if req.RefSHA != "" && req.RefSHA != d.VersionRef {
		return recordErr(protocol.NewError(protocol.ErrSHADrift, "supplied revision does not match the submitted version"))
	}
	meta["version_kind"] = string(d.VersionKind)
	p := protocol.BoardPost{TaskID: id, Round: t.Round, AuthorID: w.Name, Kind: protocol.PostSubmit,
		Recipients: []string{to}, Body: req.Summary, RefSHA: d.VersionRef, Metadata: meta}
	c.mergeMu.Lock()
	out.Post, out.Delivery, err = c.store.AppendDelivery(ctx, p, d, a.LatestSubmit)
	c.mergeMu.Unlock()
	if err != nil {
		return recordErr(err)
	}
	c.clearSubmitRejection(w.ID)
	if err := c.notifyBoardPost(ctx, out.Post); err != nil {
		return out, err
	}
	out.RefSHA = out.Delivery.VersionRef
	out.Worker, err = c.store.GetWorker(ctx, w.ID)
	return out, err
}

// A verifier receives either a direct delivery or a numbered assignment
// covering an exact set. Never infer a group version from the final files.
func (c *Coordinator) reviewFor(ctx context.Context, t protocol.Task, actor protocol.Worker, reviewSeq int64, seqs []int64) (protocol.Assignment, error) {
	if reviewSeq <= 0 {
		return protocol.Assignment{}, protocol.NewError(protocol.ErrInvalidArgument, "provide the review_assignment_seq that dispatched this combined check")
	}
	a, err := c.store.GetAssignment(ctx, t.ID, reviewSeq)
	if err != nil {
		return a, err
	}
	if a.Round != t.Round || a.WorkerID != actor.ID || a.Status != protocol.DeliveryPending || !slices.Equal(a.CoveredSubmits, seqs) {
		return protocol.Assignment{}, protocol.NewError(protocol.ErrConflict, "this review assignment is no longer current or covers different deliveries")
	}
	return a, nil
}

func (c *Coordinator) Verdict(ctx context.Context, id string, req protocol.VerdictRequest) (protocol.VerdictResponse, error) {
	var out protocol.VerdictResponse
	req.Summary = strings.TrimSpace(req.Summary)
	if !req.Result.Valid() || req.Summary == "" {
		return out, protocol.NewError(protocol.ErrInvalidArgument, "provide a verdict and summary")
	}
	if req.AssignmentSeq != 0 || req.ReplacementSeq != 0 {
		if req.ActorID != "" && req.ActorID != protocol.MemberLead {
			return out, protocol.NewError(protocol.ErrForbidden, "only lead can discard an assignment")
		}
		if req.Result != protocol.VerdictDiscard || req.AssignmentSeq <= 0 || req.ReplacementSeq < 0 || req.DeliverySeq != 0 || len(req.DeliverySeqs) > 0 || req.ReviewAssignmentSeq != 0 || req.RefSHA != "" {
			return out, protocol.NewError(protocol.ErrInvalidArgument, "use assignment_seq only to discard an unsubmitted assignment")
		}
		post, err := c.store.DiscardAssignment(ctx, id, req.AssignmentSeq, req.ReplacementSeq, req.Summary)
		if err != nil {
			return out, err
		}
		if err := c.notifyBoardPost(ctx, post); err != nil {
			return out, err
		}
		task, err := c.publishTaskUpdated(ctx, id)
		return protocol.VerdictResponse{Post: post, TaskStatus: task.Status}, err
	}
	seqs, err := deliveryNumbers(req.DeliverySeq, req.DeliverySeqs)
	if err != nil {
		return out, err
	}
	task, ws, err := c.loadTaskWorkspace(ctx, id)
	if err != nil {
		return out, err
	}
	if task.Status.Closed() {
		return out, protocol.NewError(protocol.ErrConflict, "task is closed")
	}
	workers, err := c.store.ListWorkers(ctx, id)
	if err != nil {
		return out, err
	}
	idx := indexWorkers(workers)
	actor := protocol.Worker{ID: protocol.MemberLead, Name: protocol.MemberLead}
	var review protocol.Assignment
	if req.ActorID != "" && req.ActorID != protocol.MemberLead {
		v := idx.lookup(req.ActorID)
		if v == nil || v.Role != protocol.RoleVerifier || req.Result == protocol.VerdictDiscard {
			return out, protocol.NewError(protocol.ErrForbidden, "only the assigned verifier may pass or fail a delivery; only lead can discard")
		}
		actor = *v
		if len(req.DeliverySeqs) > 0 {
			review, err = c.reviewFor(ctx, task, actor, req.ReviewAssignmentSeq, seqs)
			if err != nil {
				return out, err
			}
		}
	} else if len(seqs) > 1 && req.Result != protocol.VerdictDiscard {
		return out, protocol.NewError(protocol.ErrInvalidArgument, "dispatch a combined check to a verifier before evaluating a group")
	}
	if req.ReviewAssignmentSeq != 0 && review.Seq == 0 {
		return out, protocol.NewError(protocol.ErrInvalidArgument, "review_assignment_seq requires a combined worker verdict")
	}
	var targets []protocol.Delivery
	var owners, recipients []string
	var rework int
	for _, seq := range seqs {
		d, err := c.store.GetDelivery(ctx, id, seq)
		if err != nil {
			return out, err
		}
		w := idx.byID[d.AuthorID]
		if d.Round != task.Round || w == nil || d.Status == protocol.DeliverySuperseded || d.Status == protocol.DeliveryDiscard {
			return out, protocol.Errorf(protocol.ErrConflict, "delivery #%d is no longer current", seq)
		}
		if req.Result != protocol.VerdictDiscard && review.Seq == 0 && cmp.Or(d.VerifierID, protocol.MemberLead) != actor.ID {
			return out, protocol.Errorf(protocol.ErrForbidden, "delivery #%d belongs to another verifier", seq)
		}
		targets = append(targets, d)
		owners = append(owners, d.AuthorID)
		if req.Result == protocol.VerdictFail && !slices.Contains(recipients, w.Name) {
			rework = max(rework, w.ReworkCount+1)
			if w.ReworkCount+1 < task.ReworkLimit {
				recipients = append(recipients, w.Name)
			}
		}
	}
	first := targets[0]
	ref, kind := first.VersionRef, first.VersionKind
	if review.Seq > 0 {
		ref, kind = review.VersionRef, review.VersionKind
	}
	if req.RefSHA != "" && req.RefSHA != ref {
		return out, protocol.NewError(protocol.ErrSHADrift, "verdict revision does not match the assigned version")
	}
	if req.Result != protocol.VerdictDiscard && (kind == protocol.VersionCommit || kind == protocol.VersionTree) {
		if err := c.worktree.VerifyAnchor(ctx, ws.RootPath, deliveryHandle(first), ref); err != nil {
			return out, err
		}
	}
	out.Escalated = rework >= task.ReworkLimit
	if actor.ID != protocol.MemberLead && (req.Result == protocol.VerdictPass || out.Escalated) {
		recipients = append(recipients, protocol.MemberLead)
	}
	if req.Result == protocol.VerdictDiscard {
		ref = ""
	}
	meta := map[string]any{"worker_id": first.AuthorID, "worker_name": first.AuthorName, "target_worker_ids": owners, "delivery_seqs": seqs,
		"result": string(req.Result), "branch_name": first.BranchName, "review_assignment_seq": review.Seq}
	if len(seqs) == 1 {
		meta["delivery_seq"] = first.Seq
	}
	if req.Result == protocol.VerdictFail {
		meta["failed_tests"], meta["repro_steps"] = req.FailedTests, req.ReproSteps
		meta["rework_count"], meta["rework_limit"], meta["escalated"] = rework, task.ReworkLimit, out.Escalated
	}
	p := protocol.BoardPost{TaskID: id, Round: task.Round, AuthorID: actor.Name, Kind: protocol.PostVerdict,
		Recipients: recipients, Body: req.Summary, RefSHA: ref, Metadata: meta}
	c.mergeMu.Lock()
	out.Post, out.Deliveries, out.ReworkNum, err = c.store.AppendVerdict(ctx, p, targets, req.Result, actor.ID, review.Seq)
	c.mergeMu.Unlock()
	if err != nil {
		return out, err
	}
	if err := c.notifyBoardPost(ctx, out.Post); err != nil {
		return out, err
	}
	task, err = c.publishTaskUpdated(ctx, id)
	out.TaskStatus = task.Status
	return out, err
}
