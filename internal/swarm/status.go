package swarm

import (
	"cmp"
	"context"
	"fmt"

	"github.com/stillpluto/swarx/internal/protocol"
)

// GetTaskSnapshot never blocks on a worker, invokes Git, or consumes a
// notification. CLI, MCP and the local viewer render this same state.
func (c *Coordinator) GetTaskSnapshot(ctx context.Context, id string) (protocol.TaskSnapshot, error) {
	var s protocol.TaskSnapshot
	var err error
	s.Task, s.Workspace, err = c.loadTaskWorkspace(ctx, id)
	if err != nil {
		return s, err
	}
	if s.Workers, err = c.store.ListWorkers(ctx, id); err != nil {
		return s, err
	}
	if s.MemberCursors, err = c.store.ListMemberCursors(ctx, id); err != nil {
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
	if s.LatestBoardSeq, err = c.store.LatestBoardSeq(ctx, id); err != nil {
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
			state.WaitingOn = protocol.MemberLead
			if v := roster.byID[reviewers[d.Seq]]; v != nil {
				state.WaitingOn = v.Name
			}
		}
		if w.Status.Blocked() {
			state.WaitingOn = protocol.MemberLead
		}
		s.WorkerStates = append(s.WorkerStates, state)
	}
	switch {
	case len(s.WaitingMerge) > 0:
		s.NextAction = fmt.Sprintf("Resolve the paused merge for @%s: %s. The branch is preserved.", s.WaitingMerge[0].WorkerName, s.WaitingMerge[0].Reason)
	case s.Task.Status.Closed():
		s.NextAction = ""
	case len(s.PendingClarifications) > 0:
		s.NextAction = fmt.Sprintf("Reply to question #%d from @%s.", s.PendingClarifications[0].Seq, s.PendingClarifications[0].AuthorID)
	case len(s.Workers) == 0:
		s.NextAction = "Spawn a member with a numbered assignment."
	default:
		s.NextAction = outstanding(s.Workers, s.Assignments, reviewers)
		if s.NextAction == "" {
			_, reason := verifiedCheckouts(s.Task, s.Deliveries)
			s.NextAction = cmp.Or(reason, "Review the accepted results and complete the task. Merge only with explicit user authorization.")
		}
	}
	return s, nil
}
