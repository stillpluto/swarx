package swarm

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
)

const (
	defaultStreamHistoryCap = 256
)

type streamSubscriber struct {
	kind   protocol.StreamEventType // empty receives all stream events
	taskID string                   // empty subscribes to all tasks
	ch     chan protocol.StreamEvent
}

// EventBus fans out real-time SSE StreamEvents (with Last-Event-ID replay) and
// wakes blocked waiters. Durable notifications live on the board.
type EventBus struct {
	mu           sync.Mutex
	nextStreamID uint64
	nextSubID    uint64
	history      []protocol.StreamEvent
	historyCap   int
	subs         map[uint64]*streamSubscriber
	closed       bool
}

// NewEventBus constructs an EventBus.
func NewEventBus() *EventBus {
	return &EventBus{
		historyCap: defaultStreamHistoryCap,
		subs:       make(map[uint64]*streamSubscriber),
	}
}

// PublishStream serializes payload and broadcasts a StreamEvent to all matching
// SSE subscribers, retaining it in the bounded replay buffer.
func (b *EventBus) PublishStream(evType protocol.StreamEventType, taskID string, payload any) protocol.StreamEvent {
	var raw json.RawMessage
	if payload != nil {
		if bts, err := json.Marshal(payload); err == nil {
			raw = bts
		}
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return protocol.StreamEvent{}
	}

	b.nextStreamID++
	ev := protocol.StreamEvent{
		ID:        strconv.FormatUint(b.nextStreamID, 10),
		Type:      evType,
		TaskID:    taskID,
		Timestamp: time.Now().UTC(),
		Payload:   raw,
	}

	b.history = append(b.history, ev)
	if len(b.history) > b.historyCap {
		b.history = b.history[len(b.history)-b.historyCap:]
	}

	for _, sub := range b.subs {
		if sub.taskID != "" && sub.taskID != taskID || sub.kind != "" && sub.kind != evType {
			continue
		}
		select {
		case sub.ch <- ev:
		default:
			// Drop oldest queued event for slow consumer rather than blocking coordinator.
			select {
			case <-sub.ch:
			default:
			}
			select {
			case sub.ch <- ev:
			default:
			}
		}
	}
	return ev
}

// Subscribe registers an SSE subscriber for taskID (empty for all tasks).
// If lastEventID is numeric, any buffered matching events with ID > lastEventID
// are returned immediately for replay before reading from ch.
func (b *EventBus) Subscribe(taskID string, lastEventID string, bufSize int) (ch <-chan protocol.StreamEvent, replay []protocol.StreamEvent, unsubscribe func()) {
	return b.subscribe(taskID, lastEventID, bufSize, "")
}

func (b *EventBus) subscribe(taskID, lastEventID string, bufSize int, kind protocol.StreamEventType) (ch <-chan protocol.StreamEvent, replay []protocol.StreamEvent, unsubscribe func()) {
	if bufSize <= 0 {
		bufSize = 64
	}
	var afterID uint64
	if lastEventID != "" {
		if v, err := strconv.ParseUint(lastEventID, 10, 64); err == nil {
			afterID = v
		}
	}

	b.mu.Lock()
	if afterID > 0 {
		for _, ev := range b.history {
			id, err := strconv.ParseUint(ev.ID, 10, 64)
			if err != nil || id <= afterID {
				continue
			}
			if taskID != "" && ev.TaskID != taskID || kind != "" && ev.Type != kind {
				continue
			}
			replay = append(replay, ev)
		}
	}

	subCh := make(chan protocol.StreamEvent, bufSize)
	if b.closed {
		close(subCh)
		b.mu.Unlock()
		return subCh, replay, func() {}
	}

	b.nextSubID++
	subID := b.nextSubID
	b.subs[subID] = &streamSubscriber{
		kind:   kind,
		taskID: taskID,
		ch:     subCh,
	}
	b.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			b.mu.Lock()
			if s, ok := b.subs[subID]; ok {
				delete(b.subs, subID)
				close(s.ch)
			}
			b.mu.Unlock()
		})
	}
	return subCh, replay, unsub
}

// Close closes all active SSE subscriber channels and unblocks waiting callers.
func (b *EventBus) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	for id, sub := range b.subs {
		delete(b.subs, id)
		close(sub.ch)
	}
}

// Board-backed wait events share their persisted identity and replay timestamp.
func postWaitEvent(post protocol.BoardPost, kind protocol.WaitEventType, workerID, workerName, summary string) protocol.WaitEvent {
	return protocol.WaitEvent{
		Type: kind, TaskID: post.TaskID, Seq: post.Seq, Timestamp: post.CreatedAt,
		Summary: summary, WorkerID: workerID, WorkerName: workerName, Post: &post,
	}
}

func boardMessageWaitEvent(post protocol.BoardPost, workerID string) protocol.WaitEvent {
	return postWaitEvent(post, protocol.EventBoardMessage, workerID, post.AuthorID, fmt.Sprintf("%s -> @lead: %s", post.AuthorID, truncateOneLine(post.Body, 120)))
}

func clarificationWaitEvent(post protocol.BoardPost, workerID, workerName, question string) protocol.WaitEvent {
	return postWaitEvent(post, protocol.EventClarificationRequested, workerID, workerName, fmt.Sprintf("worker %s asked @lead: %s", workerName, truncateOneLine(question, 100)))
}

func reworkWaitEvent(post protocol.BoardPost, workerID, workerName, failure string, count, limit int) protocol.WaitEvent {
	ev := postWaitEvent(post, protocol.EventReworkEscalated, workerID, workerName, fmt.Sprintf("worker %s hit rework limit (%d/%d); escalated to lead", nonEmpty(workerName, "worker"), count, limit))
	ev.Rework = &protocol.ReworkEscalationInfo{
		WorkerID: workerID, WorkerName: workerName, ReworkCount: count, ReworkLimit: limit,
		LastRefSHA: post.RefSHA, LastFailure: failure, VerifierName: post.AuthorID, EscalationPost: post.Seq,
	}
	return ev
}

func readyWaitEvent(post protocol.BoardPost, message string, ready protocol.ReadyForLeadInfo) protocol.WaitEvent {
	ev := postWaitEvent(post, protocol.EventReadyForLead, ready.WorkerID, ready.WorkerName, message)
	ev.Ready = &ready
	return ev
}

func submissionWaitEvent(post protocol.BoardPost, workerID, workerName, branch, summary string, changed []string) protocol.WaitEvent {
	return readyWaitEvent(post, fmt.Sprintf("worker %s submitted a delivery for lead review", workerName), protocol.ReadyForLeadInfo{
		WorkerID: workerID, WorkerName: workerName, BranchName: branch,
		HeadSHA: post.RefSHA, Merged: branch == "", Summary: summary, Changed: changed,
	})
}

func verifiedWaitEvent(post protocol.BoardPost, workerID, workerName, branch, summary string) protocol.WaitEvent {
	return readyWaitEvent(post, fmt.Sprintf("verification passed for %s (%s); ready for lead final review", nonEmpty(workerName, "worker"), nonEmpty(post.RefSHA, "shared workspace")), protocol.ReadyForLeadInfo{
		WorkerID: workerID, WorkerName: workerName, BranchName: branch,
		HeadSHA: post.RefSHA, Merged: branch == "", Summary: summary,
	})
}

func waitEvent(p protocol.BoardPost) protocol.WaitEvent {
	id, name := p.MetaString("worker_id"), p.MetaString("worker_name")
	switch p.Kind {
	case protocol.PostSubmit:
		return submissionWaitEvent(p, id, name, p.MetaString("branch_name"), p.Body, p.MetaStrings("changed_files"))
	case protocol.PostVerdict:
		if p.MetaString("result") == "pass" {
			return verifiedWaitEvent(p, id, name, p.MetaString("branch_name"), p.Body)
		}
		if escalated, _ := p.Metadata["escalated"].(bool); escalated {
			return reworkWaitEvent(p, id, name, p.Body, int(p.MetaInt64("rework_count")), int(p.MetaInt64("rework_limit")))
		}
	case protocol.PostMergePaused:
		ev := postWaitEvent(p, protocol.EventMergeConflict, id, name, p.Body)
		ev.Merge = &protocol.MergeConflictInfo{WorkerID: id, WorkerName: name, BranchName: p.MetaString("branch_name"), BaseSHA: p.MetaString("base_sha"),
			HeadSHA: p.RefSHA, Reason: p.MetaString("reason"), ConflictedFiles: p.MetaStrings("conflicted_files"), Message: p.Body}
		return ev
	case protocol.PostClarification:
		return clarificationWaitEvent(p, id, name, p.Body)
	case protocol.PostMonitorPing:
		return postWaitEvent(p, protocol.EventMonitorPing, id, name, p.Body)
	}
	return boardMessageWaitEvent(p, id)
}

func (c *Coordinator) Wait(ctx context.Context, taskID string, sinceSeq *int64, timeout time.Duration) (protocol.WaitEvent, error) {
	if sinceSeq != nil && *sinceSeq < 0 || strings.TrimSpace(taskID) == "" {
		return protocol.WaitEvent{}, protocol.NewError(protocol.ErrInvalidArgument, "expected task_id and nonnegative since_seq")
	}
	if timeout <= 0 {
		timeout = c.waitWindow
	}
	// Subscribe before reading SQLite so a concurrent delivery cannot be
	// missed. Token streams and passive status updates never wake a wait.
	ch, _, unsubscribe := c.events.subscribe(taskID, "", 1, protocol.StreamWaitEvent)
	defer unsubscribe()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.WaitEvent{}, err
	}
	since := task.LeadWaitSeq
	if sinceSeq != nil {
		since = *sinceSeq
	}
	for {
		post, err := c.store.NextLeadPost(ctx, task.ID, task.Round, since)
		if err != nil {
			return protocol.WaitEvent{}, err
		}
		if post.Seq > 0 {
			if sinceSeq == nil {
				if err := c.store.UpdateTaskLeadWaitSeq(ctx, taskID, post.Seq); err != nil {
					return protocol.WaitEvent{}, err
				}
			}
			return waitEvent(post), nil
		}
		select {
		case _, ok := <-ch:
			if !ok {
				return protocol.WaitEvent{}, context.Canceled
			}
		case <-ctx.Done():
			return protocol.WaitEvent{}, ctx.Err()
		case <-timer.C:
			return protocol.WaitEvent{Type: protocol.EventHeartbeat, TaskID: taskID, Seq: since, Timestamp: time.Now().UTC(), Summary: "No actionable event within timeout."}, nil
		}
	}
}
