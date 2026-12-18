package swarm

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/store"
)

func isStreamingChunkActivity(kind string) bool {
	return kind == "message_chunk" || kind == "thought_chunk"
}

func (c *Coordinator) recordWorkerActivity(taskID string, ev protocol.WorkerActivityEvent) {
	if taskID == "" {
		return
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	workerKey := nonEmpty(strings.TrimSpace(ev.WorkerID), strings.TrimSpace(ev.WorkerName))
	if workerKey == "" {
		workerKey = "_unknown"
	}

	c.activityMu.Lock()
	taskMap := c.workerActivities[taskID]
	if taskMap == nil {
		taskMap = make(map[string]*workerActivityBuffer)
		c.workerActivities[taskID] = taskMap
	}
	buf := taskMap[workerKey]
	if buf == nil {
		buf = &workerActivityBuffer{}
		taskMap[workerKey] = buf
	}
	c.activitySeq++
	seq := c.activitySeq

	if isStreamingChunkActivity(ev.Kind) {
		evCopy := ev
		if buf.lastChunk != nil && buf.lastChunk.Kind == ev.Kind && buf.lastChunkSeq > buf.lastEventSeq {
			evCopy.Text = truncateActivityChunkText(buf.lastChunk.Text+ev.Text, maxActivityChunkTextBytes)
		} else {
			evCopy.Text = truncateActivityChunkText(ev.Text, maxActivityChunkTextBytes)
		}
		buf.lastChunk = &evCopy
		buf.lastChunkSeq = seq
	} else {
		buf.events = append(buf.events, recordedActivity{ev: ev, seq: seq})
		if len(buf.events) > maxWorkerRecentActivities {
			trimmed := make([]recordedActivity, maxWorkerRecentActivities)
			copy(trimmed, buf.events[len(buf.events)-maxWorkerRecentActivities:])
			buf.events = trimmed
		}
		buf.lastEventSeq = seq
	}
	c.activityMu.Unlock()
}

func (c *Coordinator) listRecentActivities(taskID string) []protocol.WorkerActivityEvent {
	c.activityMu.RLock()
	taskMap := c.workerActivities[taskID]
	if len(taskMap) == 0 {
		c.activityMu.RUnlock()
		return nil
	}
	var collected []recordedActivity
	for _, buf := range taskMap {
		collected = append(collected, buf.events...)
		if buf.lastChunk != nil {
			collected = append(collected, recordedActivity{ev: *buf.lastChunk, seq: buf.lastChunkSeq})
		}
	}
	c.activityMu.RUnlock()

	if len(collected) == 0 {
		return nil
	}
	sort.Slice(collected, func(i, j int) bool {
		if !collected[i].ev.Timestamp.Equal(collected[j].ev.Timestamp) {
			return collected[i].ev.Timestamp.Before(collected[j].ev.Timestamp)
		}
		return collected[i].seq < collected[j].seq
	})
	out := make([]protocol.WorkerActivityEvent, len(collected))
	for i, item := range collected {
		out[i] = item.ev
	}
	return out
}

func (c *Coordinator) latestWorkerActivity(taskID, workerID, workerName string) *protocol.WorkerActivityEvent {
	c.activityMu.RLock()
	defer c.activityMu.RUnlock()
	taskMap := c.workerActivities[taskID]
	if len(taskMap) == 0 {
		return nil
	}
	buf := taskMap[workerID]
	if buf == nil && workerName != "" {
		buf = taskMap[workerName]
	}
	if buf == nil {
		return nil
	}
	if buf.lastChunk != nil && buf.lastChunkSeq > buf.lastEventSeq {
		cp := *buf.lastChunk
		return &cp
	}
	if len(buf.events) > 0 {
		cp := buf.events[len(buf.events)-1].ev
		return &cp
	}
	return nil
}

func (c *Coordinator) monitorLoop(poll time.Duration) {
	defer c.wg.Done()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	for {
		select {
		case <-c.monitorStop:
			return
		case <-ticker.C:
			c.checkIdleTasks()
		}
	}
}

func (c *Coordinator) checkIdleTasks() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tasks, err := c.store.ListTasks(ctx, store.TaskFilter{Status: protocol.TaskActive})
	if err != nil {
		log.Printf("monitor tasks: %v", err)
		return
	}
	now := time.Now().UTC()

	for _, task := range tasks {
		workers, err := c.store.ListWorkers(ctx, task.ID)
		if err != nil {
			log.Printf("monitor workers: %v", err)
			continue
		}
		if len(workers) == 0 {
			continue
		}

		// A busy peer must not mask an idle verifier.
		deliveries, err := c.store.ListDeliveries(ctx, task.ID, task.Round)
		if err != nil {
			log.Printf("monitor deliveries: %v", err)
			continue
		}
		roster := indexWorkers(workers)
		pingedVerifierThisRound := false
		for _, target := range deliveries {
			v := roster.byID[target.VerifierID]
			if target.Status != protocol.DeliveryPending || v == nil || !workerStatusRoutable(v.Status) || v.Status.Blocked() {
				continue
			}
			verifier := *v
			verifierLastAct := c.workerEffectiveLastActivity(verifier)
			since := target.CreatedAt
			if verifierLastAct.After(since) {
				since = verifierLastAct
			}
			if now.Sub(since) < c.cfg.MonitorInterval {
				continue
			}
			if !c.markSubmitMonitorPinged(task.ID, target.Seq) {
				continue
			}

			meta := map[string]any{
				"delivery_seq":       target.Seq,
				"author_worker_id":   target.AuthorID,
				"author_worker_name": target.AuthorName,
			}
			if wt := target.WorktreePath; wt != "" {
				meta["worktree_path"] = wt
			}
			body := fmt.Sprintf("Task %q has an unverified submission #%d from %s (%s) while @%s has been silent for %s. @%s please review and report verification.",
				task.Title, target.Seq, target.AuthorName, nonEmpty(target.VersionRef, "workspace"),
				verifier.Name, c.cfg.MonitorInterval.Round(time.Millisecond), verifier.Name)
			post, perr := c.store.AppendRoundPost(ctx, protocol.BoardPost{
				TaskID:     task.ID,
				AuthorID:   protocol.MemberMonitor,
				Kind:       protocol.PostMonitorPing,
				Recipients: []string{verifier.Name},
				RefSHA:     target.VersionRef,
				Body:       body,
				Metadata:   meta,
			}, task.Round)
			if perr != nil {
				log.Printf("monitor verifier reminder: %v", perr)
				c.mu.Lock()
				delete(c.monitorSubmitPinged[task.ID], target.Seq)
				c.mu.Unlock()
				continue
			}
			pingedVerifierThisRound = true
			if err := c.notifyBoardPost(ctx, post); err != nil {
				log.Printf("notify verifier: %v", err)
			}
		}

		// 2) Check whole-task silence only when no worker is active/blocked and no
		// targeted verifier ping was emitted in this round.
		anyBusy := false
		var summaryParts []string
		for _, w := range workers {
			if w.Status.Active() || w.Status.Blocked() {
				anyBusy = true
				break
			}
			summaryParts = append(summaryParts, fmt.Sprintf("%s=%s", w.Name, w.Status))
		}
		if anyBusy {
			c.touchTaskActivity(task.ID)
			continue
		}
		if pingedVerifierThisRound {
			continue
		}

		c.mu.Lock()
		if c.monitorPinged[task.ID] {
			c.mu.Unlock()
			continue
		}
		lastAct, tracked := c.taskActivityAt[task.ID]
		if !tracked {
			lastAct = task.UpdatedAt
			c.taskActivityAt[task.ID] = lastAct
		}
		if now.Sub(lastAct) < c.cfg.MonitorInterval {
			c.mu.Unlock()
			continue
		}
		c.monitorPinged[task.ID] = true
		c.mu.Unlock()

		body := fmt.Sprintf("Task %q is active but all members have been silent for %s (%s). Check status to proceed or complete.",
			task.Title, c.cfg.MonitorInterval.Round(time.Millisecond), strings.Join(summaryParts, ", "))
		post, err := c.store.AppendRoundPost(ctx, protocol.BoardPost{
			TaskID:     task.ID,
			AuthorID:   protocol.MemberMonitor,
			Kind:       protocol.PostMonitorPing,
			Recipients: []string{protocol.MemberLead},
			Body:       body,
		}, task.Round)
		if err != nil {
			log.Printf("monitor idle reminder: %v", err)
			c.mu.Lock()
			delete(c.monitorPinged, task.ID)
			c.mu.Unlock()
			continue
		}
		c.events.PublishStream(protocol.StreamBoardPosted, task.ID, post)
		c.events.PublishStream(protocol.StreamWaitEvent, task.ID, waitEvent(post))
	}
}

// --- Shared Helpers ---

func (c *Coordinator) touchTaskActivity(taskID string) {
	c.mu.Lock()
	c.taskActivityAt[taskID] = time.Now().UTC()
	delete(c.monitorPinged, taskID)
	c.mu.Unlock()
}

func (c *Coordinator) touchWorkerActivity(taskID, workerID string, at time.Time, persistNow bool) {
	if at.IsZero() {
		at = time.Now().UTC()
	}
	var shouldPersist bool
	c.mu.Lock()
	if taskID != "" {
		if prevTaskAt := c.taskActivityAt[taskID]; prevTaskAt.IsZero() || at.After(prevTaskAt) {
			c.taskActivityAt[taskID] = at
		}
		delete(c.monitorPinged, taskID)
	}
	if workerID != "" && !c.closed {
		if taskID != "" {
			c.workerTask[workerID] = taskID
		}
		if prev := c.workerActivityAt[workerID]; prev.IsZero() || at.After(prev) {
			c.workerActivityAt[workerID] = at
		}
		lastPersisted := c.workerPersistedAt[workerID]
		if lastPersisted.IsZero() || (at.After(lastPersisted) && (persistNow || at.Sub(lastPersisted) >= workerActivityPersistThrottle)) {
			c.workerPersistedAt[workerID] = at
			shouldPersist = true
		}
	}
	c.mu.Unlock()

	if shouldPersist && workerID != "" {
		if err := c.store.UpdateWorkerLastActivity(context.Background(), workerID, at); err != nil {
			log.Printf("persist worker activity: %v", err)
		}
	}
}

func (c *Coordinator) workerEffectiveLastActivity(w protocol.Worker) time.Time {
	latest := w.UpdatedAt
	if w.LastActivityAt != nil && w.LastActivityAt.After(latest) {
		latest = *w.LastActivityAt
	}
	c.mu.Lock()
	if mem, ok := c.workerActivityAt[w.ID]; ok && mem.After(latest) {
		latest = mem
	}
	c.mu.Unlock()
	return latest
}

func (c *Coordinator) markSubmitMonitorPinged(taskID string, submitSeq int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.monitorSubmitPinged[taskID]
	if m == nil {
		m = make(map[int64]bool)
		c.monitorSubmitPinged[taskID] = m
	}
	if m[submitSeq] {
		return false
	}
	m[submitSeq] = true
	return true
}
