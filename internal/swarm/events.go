package swarm

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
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
	kinds   []protocol.StreamEventType // empty receives all stream events
	taskIDs []string                   // empty subscribes to all tasks
	ch      chan protocol.StreamEvent
}

func (s *streamSubscriber) matches(id string, kind protocol.StreamEventType) bool {
	return (len(s.kinds) == 0 || slices.Contains(s.kinds, kind)) && (len(s.taskIDs) == 0 || slices.Contains(s.taskIDs, id))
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
		if !sub.matches(taskID, evType) {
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
	var ids []string
	if taskID != "" {
		ids = []string{taskID}
	}
	return b.subscribe(ids, lastEventID, bufSize)
}

func (b *EventBus) subscribe(taskIDs []string, lastEventID string, bufSize int, kinds ...protocol.StreamEventType) (ch <-chan protocol.StreamEvent, replay []protocol.StreamEvent, unsubscribe func()) {
	if bufSize <= 0 {
		bufSize = 64
	}
	sub := &streamSubscriber{kinds: kinds, taskIDs: taskIDs, ch: make(chan protocol.StreamEvent, bufSize)}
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
			if !sub.matches(ev.TaskID, ev.Type) {
				continue
			}
			replay = append(replay, ev)
		}
	}

	if b.closed {
		close(sub.ch)
		b.mu.Unlock()
		return sub.ch, replay, func() {}
	}

	b.nextSubID++
	subID := b.nextSubID
	b.subs[subID] = sub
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
	return sub.ch, replay, unsub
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
	ev := readyWaitEvent(post, fmt.Sprintf("worker %s submitted a delivery", workerName), protocol.ReadyForLeadInfo{
		WorkerID: workerID, WorkerName: workerName, BranchName: branch,
		HeadSHA: post.RefSHA, Merged: branch == "", Summary: summary, Changed: changed,
	})
	ev.AssignmentSeq = post.MetaInt64("assignment_seq")
	if warning := post.MetaString("workspace_warning"); warning != "" {
		ev.Summary += ". " + warning
	}
	return ev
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
	case protocol.PostEscalation:
		ev := postWaitEvent(p, protocol.EventBoardMessage, id, name, p.Body)
		ev.ErrorCode = protocol.ErrorCode(p.MetaString("error_code"))
		if retry, ok := p.Metadata["retryable"].(bool); ok {
			ev.Retryable = &retry
		}
		return ev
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
		if p.MetaString("reason") == string(protocol.EventIdleWithoutDelivery) {
			ev := postWaitEvent(p, protocol.EventIdleWithoutDelivery, id, name, p.Body)
			ev.AssignmentSeq = p.MetaInt64("assignment_seq")
			return ev
		}
		ev := postWaitEvent(p, protocol.EventMonitorPing, id, name, p.Body)
		ev.AssignmentSeq = p.MetaInt64("assignment_seq")
		return ev
	}
	return boardMessageWaitEvent(p, id)
}

func (c *Coordinator) Wait(ctx context.Context, taskID string, sinceSeq *int64, timeout time.Duration) (protocol.WaitEvent, error) {
	if sinceSeq != nil && *sinceSeq < 0 || strings.TrimSpace(taskID) == "" {
		return protocol.WaitEvent{}, protocol.NewError(protocol.ErrInvalidArgument, "expected task_id and nonnegative since_seq")
	}
	posts, err := c.waitPosts(ctx, []string{taskID}, sinceSeq, timeout)
	if err != nil {
		return protocol.WaitEvent{}, err
	}
	if len(posts) != 0 {
		return waitEvent(posts[0]), nil
	}
	var since int64
	if sinceSeq != nil {
		since = *sinceSeq
	} else {
		task, err := c.store.GetTask(ctx, taskID)
		if err != nil {
			return protocol.WaitEvent{}, err
		}
		since = task.LeadWaitSeq
	}
	return protocol.WaitEvent{Type: protocol.EventHeartbeat, TaskID: taskID, Seq: since, Timestamp: time.Now().UTC(), Summary: "No actionable event within timeout."}, nil
}

// WaitMany returns one notification per ready task in request order. Fetch the
// original post by task and sequence only when the summary isn't enough.
func (c *Coordinator) WaitMany(ctx context.Context, taskIDs []string, timeout time.Duration) ([]protocol.WaitEvent, error) {
	if err := (protocol.WaitManyRequest{TaskIDs: taskIDs}).Validate(); err != nil {
		return nil, err
	}
	posts, err := c.waitPosts(ctx, taskIDs, nil, timeout)
	if err != nil {
		return nil, err
	}
	events := make([]protocol.WaitEvent, 0, len(posts))
	for _, p := range posts {
		events = append(events, waitEvent(p).Compact())
	}
	return events, nil
}

func (c *Coordinator) waitPosts(ctx context.Context, ids []string, sinceSeq *int64, timeout time.Duration) ([]protocol.BoardPost, error) {
	if timeout <= 0 {
		timeout = c.waitWindow
	}
	// Subscribe first. One wakeup covers every selected task, including any
	// notifications coalesced while we were reading the durable queues.
	ch, _, unsubscribe := c.events.subscribe(ids, "", 1, protocol.StreamWaitEvent)
	defer unsubscribe()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		var posts []protocol.BoardPost
		for _, id := range ids {
			task, err := c.store.GetTask(ctx, id)
			if err != nil {
				return nil, err
			}
			since := task.LeadWaitSeq
			if sinceSeq != nil {
				since = *sinceSeq
			}
			post, err := c.store.NextLeadPost(ctx, id, task.Round, since)
			if err != nil {
				return nil, err
			}
			if post.Seq > 0 {
				posts = append(posts, post)
			}
		}
		if len(posts) > 0 {
			if sinceSeq != nil {
				return posts, nil
			}
			claimed, err := c.store.ClaimLeadPosts(ctx, posts)
			if err != nil || len(claimed) > 0 {
				return claimed, err
			}
			// Another waiter consumed these posts. Check for a queued successor.
			continue
		}
		select {
		case _, ok := <-ch:
			if !ok {
				return nil, context.Canceled
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, nil
		}
	}
}
