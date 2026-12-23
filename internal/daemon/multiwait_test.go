package daemon

import (
	"strings"
	"testing"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/mcp"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestMultiWaitFromLeadMCP(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	a := h.createTask(protocol.CreateTaskRequest{Title: "First task"})
	b := h.createTask(protocol.CreateTaskRequest{Title: "Second task"})
	c := h.createTask(protocol.CreateTaskRequest{Title: "Unselected task"})
	memberA, workerA, _ := h.spawnWorker(a.ID, protocol.SpawnWorkerRequest{Name: "alice", InitialAssignment: protocol.AssignmentReview})
	memberB, workerB, _ := h.spawnWorker(b.ID, protocol.SpawnWorkerRequest{Name: "reviewer", InitialAssignment: protocol.AssignmentReview})
	memberC, workerC, _ := h.spawnWorker(c.ID, protocol.SpawnWorkerRequest{Name: "carol", InitialAssignment: protocol.AssignmentReview})
	// The fixture's initial turns end without submitting. Establish their
	// idle-reminder cursors before checking the subsequent progress notices.
	for _, member := range []protocol.SpawnWorkerResponse{memberA, memberC} {
		resp, err := h.lead.Wait(ctx, member.Worker.TaskID, protocol.WaitRequest{TimeoutSeconds: 1})
		testutil.NoError(t, err)
		if ev := resp.Event; ev.Type != protocol.EventIdleWithoutDelivery || ev.WorkerID != member.Worker.ID || ev.AssignmentSeq != member.AssignmentPost.Seq {
			t.Fatalf("expected initial idle reminder: %+v", ev)
		}
	}
	h.waitAllIdle(b.ID)
	post := func(worker *client.Client, taskID, body string) protocol.BoardPost {
		t.Helper()
		resp, err := worker.PostMessage(ctx, taskID, protocol.PostMessageRequest{Recipients: []string{protocol.MemberLead}, Body: body})
		testutil.NoError(t, err)
		return resp.Post
	}
	a1 := post(workerA, a.ID, "first update"+strings.Repeat(" details", 100))
	a2 := post(workerA, a.ID, "second update")
	b1, err := workerB.Submit(ctx, b.ID, protocol.SubmitRequest{AssignmentSeq: memberB.AssignmentPost.Seq, Summary: strings.Repeat("Review details. ", 100)})
	testutil.NoError(t, err)
	c1 := post(workerC, c.ID, "unselected update")

	// Even a worker's own task is unavailable through the lead-only batch wait.
	if _, err := workerA.WaitMany(ctx, protocol.WaitManyRequest{TaskIDs: []string{a.ID}, TimeoutSeconds: 1}); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("worker batch wait should be forbidden: %v", err)
	}
	if _, err := workerA.WaitMany(ctx, protocol.WaitManyRequest{TaskIDs: []string{a.ID, b.ID}, TimeoutSeconds: 1}); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("cross-task worker batch wait should be forbidden: %v", err)
	}
	srv, err := mcp.NewServer(h.lead, mcp.Config{Mode: mcp.ModeLead})
	testutil.NoError(t, err)
	waitMany := func(ids ...string) []protocol.WaitEvent {
		t.Helper()
		var result protocol.WaitManyResponse
		callWorkerMCP(t, srv, "swarm_wait", map[string]any{"task_ids": ids, "timeout_seconds": 1}, &result)
		return result.Events
	}
	checkNotice := func(event protocol.WaitEvent, p protocol.BoardPost, kind protocol.WaitEventType, summary string) {
		t.Helper()
		if event.Type != kind || event.TaskID != p.TaskID || event.Seq != p.Seq || event.WorkerName != p.AuthorID ||
			!event.Timestamp.Equal(p.CreatedAt) || !strings.Contains(event.Summary, summary) {
			t.Fatalf("incorrect notice for %s #%d: %+v", p.TaskID, p.Seq, event)
		}
		if event.Post != nil || event.Ready != nil || event.Merge != nil || event.Rework != nil {
			t.Fatalf("batch wait should return a compact notice: %+v", event)
		}
	}
	first := waitMany(a.ID, b.ID)
	if len(first) != 2 {
		t.Fatalf("expected one notice for each ready task, got %+v", first)
	}
	byTask := map[string]protocol.WaitEvent{}
	for _, event := range first {
		byTask[event.TaskID] = event
	}
	checkNotice(byTask[a.ID], a1, protocol.EventBoardMessage, "first update")
	checkNotice(byTask[b.ID], b1.Post, protocol.EventReadyForLead, "submitted")
	if strings.Contains(byTask[a.ID].Summary, a1.Body) || strings.Contains(byTask[b.ID].Summary, b1.Post.Body) {
		t.Fatalf("batch notice includes the full report: %+v", first)
	}
	if byTask[b.ID].WorkerID != memberB.Worker.ID {
		t.Fatalf("submission notice lost worker identity: %+v", byTask[b.ID])
	}

	second := waitMany(a.ID, b.ID)
	if len(second) != 1 {
		t.Fatalf("expected only the remaining notification, got %+v", second)
	}
	checkNotice(second[0], a2, protocol.EventBoardMessage, "second update")

	// Single-task waits share the batch cursor and still return the full event.
	a3 := post(workerA, a.ID, "third update")
	for _, p := range []protocol.BoardPost{a3, c1} {
		resp, err := h.lead.Wait(ctx, p.TaskID, protocol.WaitRequest{TimeoutSeconds: 1})
		testutil.NoError(t, err)
		if ev := resp.Event; ev.Type != protocol.EventBoardMessage || ev.TaskID != p.TaskID || ev.Seq != p.Seq || ev.Post == nil || ev.Post.Body != p.Body {
			t.Fatalf("expected full event for %s #%d, got %+v", p.TaskID, p.Seq, ev)
		}
	}
	if events := waitMany(a.ID, b.ID, c.ID); events == nil || len(events) != 0 {
		t.Fatalf("expected an empty events array after all notices were consumed: %#v", events)
	}
}
