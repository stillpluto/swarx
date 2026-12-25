package swarm

import (
	"cmp"
	"context"
	"fmt"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
)

// GetTaskSnapshot never blocks on a worker, invokes Git, or consumes a
// notification. CLI, MCP and the local viewer render this same state.
func (c *Coordinator) GetTaskSnapshot(ctx context.Context, id string) (protocol.TaskSnapshot, error) {
	s, err := c.taskState(ctx, id)
	if err != nil {
		return s, err
	}
	if s.MemberCursors, err = c.store.ListMemberCursors(ctx, id); err != nil {
		return s, err
	}
	if s.UnreadLeadCount, err = c.store.UnreadLeadCount(ctx, s.Task); err != nil {
		return s, err
	}
	s.RecentActivities = c.listRecentActivities(id)
	roster := indexWorkers(s.Workers)
	reviewers := pendingReviewers(s.Assignments, s.Deliveries)
	cursors := map[string]protocol.MemberCursor{}
	for _, cur := range s.MemberCursors {
		cursors[cur.MemberID] = cur
	}
	pending := map[string]protocol.Delivery{}
	for _, d := range s.Deliveries {
		if d.Status == protocol.DeliveryPending {
			pending[d.AuthorID] = d
		}
	}
	for i := range s.Workers {
		w := &s.Workers[i]
		c.mu.Lock()
		at := c.workerActivityAt[w.ID]
		c.mu.Unlock()
		if !at.IsZero() && (w.LastActivityAt == nil || at.After(*w.LastActivityAt)) {
			w.LastActivityAt = &at
		}
		state := protocol.WorkerRuntimeState{WorkerID: w.ID, WorkerName: w.Name, LastActivityAt: w.LastActivityAt, LastActivity: c.latestWorkerActivity(id, w.ID, w.Name), Cursor: cursors[w.ID]}
		if verifier := roster.byID[w.AssignedVerifier]; verifier != nil {
			state.AssignedVerifierName = verifier.Name
		}
		if d, ok := pending[w.ID]; ok {
			state.UnverifiedSubmitSeq, state.UnverifiedSubmitSHA = d.Seq, d.VersionRef
			if v := roster.byID[reviewers[d.Seq]]; v != nil {
				state.WaitingOn = v.Name
			} else if !s.Task.LeadCompletion || reviewers[d.Seq] != "" {
				state.WaitingOn = protocol.MemberLead
			}
		}
		if w.Status.Blocked() {
			state.WaitingOn = protocol.MemberLead
		}
		s.WorkerStates = append(s.WorkerStates, state)
	}
	return s, nil
}

// Both status views use the same recorded checks and next action. Skip
// activity history, member cursors and unread counts for batch summaries.
func (c *Coordinator) taskState(ctx context.Context, id string) (protocol.TaskSnapshot, error) {
	var s protocol.TaskSnapshot
	var err error
	if s.LatestBoardSeq, err = c.store.LatestBoardSeq(ctx, id); err != nil {
		return s, err
	}
	s.Task, s.Workspace, err = c.loadTaskWorkspace(ctx, id)
	if err != nil {
		return s, err
	}
	if s.Workers, err = c.store.ListWorkers(ctx, id); err != nil {
		return s, err
	}
	if s.Assignments, err = c.store.ListAssignments(ctx, id, s.Task.Round); err != nil {
		return s, err
	}
	if s.Deliveries, err = c.store.ListDeliveries(ctx, id, s.Task.Round); err != nil {
		return s, err
	}
	if s.PendingClarifications, err = c.store.PendingQuestions(ctx, id, s.Task.Round); err != nil {
		return s, err
	}
	if s.WaitingMerge, err = c.store.ListWaitingMerges(ctx, id); err != nil {
		return s, err
	}
	var idleWithoutDelivery map[int64]bool
	if !s.Task.Status.Closed() && len(s.Workers) > 0 && len(s.PendingClarifications) == 0 && len(s.WaitingMerge) == 0 {
		idleWithoutDelivery, err = c.store.IdleWithoutDelivery(ctx, id, s.Task.Round)
		if err != nil {
			return s, err
		}
	}
	describeRound(&s, idleWithoutDelivery, time.Now())
	return s, nil
}

func describeRound(s *protocol.TaskSnapshot, idleWithoutDelivery map[int64]bool, now time.Time) {
	reviewers := pendingReviewers(s.Assignments, s.Deliveries)
	s.Verification = verificationStatus(s.Task, s.Assignments, reviewers)
	switch {
	case s.Task.Status == protocol.TaskArchived:
		s.NextAction = fmt.Sprintf("Restore this round with swarx restore --task %s.", s.Task.ID)
	case len(s.WaitingMerge) > 0:
		s.NextAction = fmt.Sprintf("Resolve the paused merge for @%s: %s. The branch is preserved.", s.WaitingMerge[0].WorkerName, s.WaitingMerge[0].Reason)
	case s.Task.Status.Closed():
		s.NextAction = ""
	case len(s.PendingClarifications) > 0:
		s.NextAction = fmt.Sprintf("Reply to question #%d from @%s.", s.PendingClarifications[0].Seq, s.PendingClarifications[0].AuthorID)
	case len(s.Workers) == 0:
		s.NextAction = "Spawn a member with a numbered assignment."
	default:
		s.NextAction = outstanding(s.Task, s.Workers, s.Assignments, reviewers, idleWithoutDelivery)
		if s.NextAction == "" {
			_, reason := verifiedCheckouts(s.Task, s.Deliveries)
			if reason != "" {
				s.Verification = "mixed"
			}
			s.ReadyToComplete = reason == ""
			s.NextAction = cmp.Or(reason, "Review the results and complete the task if the goal is met.")
		}
	}
	s.Task.TaskLifecycle = lifecycle(*s, now, reviewers)
}

// Describe recorded evidence without probing Git or treating closure as a pass.
func verificationStatus(task protocol.Task, assignments []protocol.Assignment, reviewers map[int64]string) string {
	var passed, pending, unverified bool
	for _, a := range assignments {
		switch a.Status {
		case protocol.DeliveryFail:
			return "failed"
		case protocol.DeliveryPass:
			passed = passed || a.LatestSubmit > 0
		case protocol.DeliveryPending:
			if len(a.CoveredSubmits) > 0 || a.LatestSubmit > 0 && (!task.LeadCompletion || reviewers[a.LatestSubmit] != "") {
				pending = true
			} else {
				unverified = true
			}
		case protocol.DeliveryUnverified:
			unverified = true
		}
	}
	switch {
	case pending:
		return "pending"
	case passed && unverified:
		return "mixed"
	case passed:
		return "passed"
	default:
		return "unverified"
	}
}
