package swarm

import (
	"context"
	"log"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/store"
)

const (
	staleAfter   = 24 * time.Hour
	archiveAfter = 7 * staleAfter
)

// lifecycle describes what can happen next, independently of the task's verdict.
// Prefer actual execution when one member is blocked but peers are running.
func lifecycle(s protocol.TaskSnapshot, now time.Time, reviewers map[int64]string) protocol.TaskLifecycle {
	t := s.Task
	if t.Status.Closed() {
		return protocol.TaskLifecycle{Phase: string(t.Status)}
	}
	last, busy := store.RoundActivity(t, s.Workers)
	if busy {
		return protocol.TaskLifecycle{Phase: "running"}
	}
	l := protocol.TaskLifecycle{Stale: now.Sub(last) >= staleAfter}
	switch {
	case len(s.WaitingMerge) > 0 || t.Status == protocol.TaskWaitingMerge:
		l.Phase = "waiting_merge"
	case len(s.PendingClarifications) > 0:
		l.Phase = "waiting_confirmation"
	case len(s.Workers) == 0:
		l.Phase = "not_started"
	case s.ReadyToComplete:
		l.Phase = "ready_to_complete"
	case t.Status == protocol.TaskWaitingConfirmation:
		l.Phase = "waiting_confirmation"
	default:
		l.Phase = "needs_attention"
		roster := indexWorkers(s.Workers)
		for _, a := range s.Assignments {
			if a.Status != protocol.DeliveryPending && a.Status != protocol.DeliveryFail {
				continue
			}
			target := a.WorkerID
			if a.Status == protocol.DeliveryPending && a.LatestSubmit > 0 {
				target = reviewers[a.LatestSubmit]
				if target == "" {
					continue
				}
			}
			if w := roster.byID[target]; w != nil && !workerStatusRoutable(w.Status) {
				l.Phase = "interrupted"
				break
			}
		}
	}
	return l
}

func (c *Coordinator) ArchiveTask(ctx context.Context, id string, _ struct{}) (protocol.TaskSnapshot, error) {
	return c.changeArchive(ctx, id, false, time.Time{})
}

func (c *Coordinator) RestoreTask(ctx context.Context, id string, _ struct{}) (protocol.TaskSnapshot, error) {
	return c.changeArchive(ctx, id, true, time.Time{})
}

func (c *Coordinator) changeArchive(ctx context.Context, id string, restore bool, before time.Time) (protocol.TaskSnapshot, error) {
	c.checkoutMu.Lock()
	defer c.checkoutMu.Unlock()
	post, workers, err := c.store.ChangeArchive(ctx, id, restore, before)
	if err != nil {
		return protocol.TaskSnapshot{}, err
	}
	if restore {
		c.touchTaskActivity(id)
	} else {
		for _, w := range workers {
			c.stopWorkerRunner(w.ID)
		}
		c.clearTaskMemory(id)
	}
	c.events.PublishStream(protocol.StreamBoardPosted, id, post)
	if _, err = c.publishTaskUpdated(ctx, id); err != nil {
		return protocol.TaskSnapshot{}, err
	}
	if !before.IsZero() {
		return protocol.TaskSnapshot{}, nil
	}
	return c.GetTaskSnapshot(ctx, id)
}

func (c *Coordinator) archiveInactive(ctx context.Context, now time.Time) {
	before := now.Add(-archiveAfter)
	ids, err := c.store.InactiveCandidates(ctx, before)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("list inactive tasks: %v", err)
		}
		return
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if _, err := c.changeArchive(ctx, id, false, before); err != nil && !protocol.IsCode(err, protocol.ErrConflict) && ctx.Err() == nil {
			log.Printf("archive inactive task %s: %v", id, err)
		}
	}
}
