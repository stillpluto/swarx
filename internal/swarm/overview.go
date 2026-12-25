package swarm

import (
	"cmp"
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
)

// Overview is independent of the shared wait cursor. Subscribe before
// reading the board so a submission during the initial read cannot be lost.
func (c *Coordinator) Overview(ctx context.Context, req protocol.OverviewRequest) (protocol.OverviewResponse, error) {
	ids, err := req.IDs()
	if err != nil {
		return protocol.OverviewResponse{}, err
	}
	if req.WorkspacePath != "" {
		if !filepath.IsAbs(req.WorkspacePath) {
			return protocol.OverviewResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "workspace_path must be absolute")
		}
		root := filepath.Clean(req.WorkspacePath)
		ids, err = c.store.OpenTaskIDs(ctx, root)
		if err != nil {
			return protocol.OverviewResponse{}, err
		}
		out, err := c.readOverview(ctx, ids, nil)
		if err != nil {
			return protocol.OverviewResponse{}, err
		}
		out.Archived, err = c.store.ArchivedTasks(ctx, root)
		if err != nil {
			return out, err
		}
		for i := range out.Archived {
			out.Archived[i].Title = truncateOneLine(out.Archived[i].Title, 120)
		}
		out.Reservations, err = c.store.CheckoutReservations(ctx, overviewCheckout(root))
		return out, err
	}
	if req.TimeoutSeconds == 0 || len(ids) != len(req.SinceSeqs) {
		return c.readOverview(ctx, ids, req.SinceSeqs)
	}
	ch, _, unsubscribe := c.events.subscribe(ids, "", 1, protocol.StreamBoardPosted, protocol.StreamTaskUpdated, protocol.StreamWorkerUpdated)
	defer unsubscribe()
	first, err := c.readOverview(ctx, ids, req.SinceSeqs)
	if err != nil {
		return first, err
	}
	if !maps.Equal(first.Next, req.SinceSeqs) {
		return first, nil
	}
	timer := time.NewTimer(time.Duration(req.TimeoutSeconds) * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return protocol.OverviewResponse{}, ctx.Err()
		case _, ok := <-ch:
			if !ok {
				return protocol.OverviewResponse{}, context.Canceled
			}
		case <-timer.C:
			out, err := c.readOverview(ctx, ids, req.SinceSeqs)
			out.TimedOut = maps.Equal(out.Next, req.SinceSeqs)
			return out, err
		}
		// A worker going from starting to running requires no decision.
		// Recheck durable posts even if their wakeup was coalesced.
		out, err := c.readOverview(ctx, ids, req.SinceSeqs)
		if err != nil || !maps.Equal(out.Next, req.SinceSeqs) {
			return out, err
		}
		for i, t := range out.Tasks {
			prev := first.Tasks[i]
			if t.TaskLifecycle != prev.TaskLifecycle || t.NextAction != prev.NextAction || t.Status != prev.Status || !slices.EqualFunc(t.Workers, prev.Workers, sameWorkerState) {
				return out, nil
			}
		}
	}
}

// Task discovery uses the registered workspace. For reservations, find the
// nearest checkout without invoking Git, even for an unregistered subfolder.
// Linked worktrees and submodules have a .git file instead of a directory.
func overviewCheckout(root string) string {
	path, err := filepath.EvalSymlinks(root)
	if err != nil {
		return root
	}
	for dir := path; ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir
		} else if !os.IsNotExist(err) || dir == filepath.Dir(dir) {
			return path
		}
	}
}

func sameWorkerState(a, b protocol.OverviewWorker) bool {
	return a.ID == b.ID && (a.Status == b.Status || a.Status.Active() && b.Status.Active())
}

const overviewPageSize = 5

func (c *Coordinator) readOverview(ctx context.Context, ids []string, since map[string]int64) (protocol.OverviewResponse, error) {
	out := protocol.OverviewResponse{Tasks: make([]protocol.TaskOverview, 0, len(ids)), Next: make(map[string]int64, len(ids))}
	for _, id := range ids {
		s, err := c.taskState(ctx, id)
		if err != nil {
			return protocol.OverviewResponse{}, err
		}
		start, continued := since[id]
		if start > s.LatestBoardSeq {
			return protocol.OverviewResponse{}, protocol.Errorf(protocol.ErrInvalidArgument, "since_seqs for %s is ahead of the board", id)
		}
		t := protocol.TaskOverview{
			TaskLifecycle: s.Task.TaskLifecycle, TaskID: id, Title: truncateOneLine(s.Task.Title, 120), Round: s.Task.Round, Status: s.Task.Status,
			Verification: s.Verification, NextAction: s.NextAction, ReadyToComplete: s.ReadyToComplete,
		}
		if s.Task.Status.Closed() {
			// Show the terminal state once and drop it from the next batch.
			out.Tasks = append(out.Tasks, t)
			continue
		}
		t.Workers = c.overviewWorkers(s)
		out.Next[id] = s.LatestBoardSeq
		if start < s.LatestBoardSeq {
			posts, err := c.store.LeadUpdates(ctx, id, s.Task.Round, start, s.LatestBoardSeq, !continued, overviewPageSize+1)
			if err != nil {
				return protocol.OverviewResponse{}, err
			}
			if len(posts) > overviewPageSize {
				posts = posts[:overviewPageSize]
				if continued {
					t.More = true
					out.Next[id] = posts[len(posts)-1].Seq
				} else {
					t.Earlier = true
				}
			}
			if !continued {
				slices.Reverse(posts)
			}
			for _, p := range posts {
				t.Updates = append(t.Updates, waitEvent(p).Compact())
			}
		}
		out.Tasks = append(out.Tasks, t)
	}
	return out, nil
}

// Do not repeat idle members with completed work, raw tool arguments, or
// entire reports. Assignment and delivery numbers link to the original posts.
func (c *Coordinator) overviewWorkers(s protocol.TaskSnapshot) []protocol.OverviewWorker {
	roster := indexWorkers(s.Workers)
	missing := make(map[string][]int64)
	checking := make(map[string][]int64)
	reviewers := pendingReviewers(s.Assignments, s.Deliveries)
	for _, a := range s.Assignments {
		if a.Status == protocol.DeliveryFail {
			missing[a.WorkerID] = append(missing[a.WorkerID], a.Seq)
			continue
		}
		if a.Status != protocol.DeliveryPending {
			continue
		}
		if a.LatestSubmit > 0 {
			if v := reviewers[a.LatestSubmit]; v != "" {
				checking[v] = append(checking[v], a.LatestSubmit)
			}
			continue
		}
		if w := roster.byID[a.WorkerID]; w != nil && w.Role == protocol.RoleVerifier && len(a.CoveredSubmits) == 0 && workerStatusRoutable(w.Status) {
			continue
		}
		missing[a.WorkerID] = append(missing[a.WorkerID], a.Seq)
	}
	var workers []protocol.OverviewWorker
	for _, w := range s.Workers {
		if !w.Status.Active() && !w.Status.Blocked() && len(missing[w.ID]) == 0 && len(checking[w.ID]) == 0 {
			continue
		}
		item := protocol.OverviewWorker{
			ID: w.ID, Name: w.Name, Status: w.Status, Missing: missing[w.ID],
			Checking: checking[w.ID], LastError: w.FailureSummary(),
			SecondsSinceActivity: max(0, int64(time.Since(c.workerEffectiveLastActivity(w))/time.Second)),
		}
		if ev := c.latestWorkerActivity(s.Task.ID, w.ID, w.Name); ev != nil {
			item.Activity = truncateOneLine(cmp.Or(ev.ToolName, ev.Kind), 80)
		}
		workers = append(workers, item)
	}
	return workers
}
