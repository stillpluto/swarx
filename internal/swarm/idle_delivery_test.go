package swarm

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestIdleWithoutDeliveryLifecycle(t *testing.T) {
	ctx := t.Context()
	prompts := make(chan string, 4)
	rt := newPromptRuntime(func(_ context.Context, _ SessionConfig, prompt string) (TurnResult, error) {
		prompts <- prompt
		return TurnResult{StopReason: "end_turn"}, nil
	})
	c, repo, _ := newTestCoordinator(t, rt, nil, -1)
	id := mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Review report", LeadAgent: "agy"}).Task.ID
	spawn := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "reviewer", ProfileID: "self", InitialAssignment: protocol.AssignmentReview})
	w, assignment := spawn.Worker, spawn.AssignmentPost.Seq
	recvWithin(t, prompts, time.Second, "initial turn")
	waitWorkersStatus(t, ctx, c, protocol.WorkerIdle, w.ID)
	checkNextAction := func() {
		t.Helper()
		snap := mustGetTaskSnapshot(t, ctx, c, id)
		if !strings.Contains(snap.NextAction, "missing delivery") || !strings.Contains(snap.NextAction, fmt.Sprintf("assignment #%d", assignment)) {
			t.Fatalf("missing lead action for idle worker: %s", snap.NextAction)
		}
	}
	checkNextAction()
	if snap := mustGetTaskSnapshot(t, ctx, c, id); snap.UnreadLeadCount != 1 || snap.Task.LeadWaitSeq != 0 {
		t.Fatalf("status consumed or missed the idle reminder: %+v", snap)
	}
	wait := func(since *int64, kind protocol.WaitEventType) protocol.WaitEvent {
		t.Helper()
		ev, err := c.Wait(ctx, id, since, 20*time.Millisecond)
		if err != nil || ev.Type != kind {
			t.Fatalf("expected %s, got %+v (%v)", kind, ev, err)
		}
		return ev
	}
	first := wait(nil, protocol.EventIdleWithoutDelivery)
	if first.WorkerID != w.ID || first.WorkerName != w.Name || first.AssignmentSeq != assignment || first.Post == nil || first.Post.MetaString("reason") != string(protocol.EventIdleWithoutDelivery) {
		t.Fatalf("idle reminder lost assignment or worker identity: %+v", first)
	}
	checkNextAction() // Consuming the event must not erase its guidance.
	if snap := mustGetTaskSnapshot(t, ctx, c, id); snap.UnreadLeadCount != 0 {
		t.Fatal("wait did not consume the reminder")
	}
	zero := int64(0)
	if ev := wait(&zero, protocol.EventIdleWithoutDelivery); ev.Seq != first.Seq {
		t.Fatalf("replay produced a different reminder: %+v", ev)
	}
	note := mustPostMessage(t, ctx, c, id, protocol.PostMessageRequest{Kind: protocol.PostProgress, Recipients: []string{w.Name}, Body: "Please report your results."})
	recvWithin(t, prompts, time.Second, "follow-up turn")
	waitHandoffProcessed(t, c, w, note.Post.Seq)
	waitWorkersStatus(t, ctx, c, protocol.WorkerIdle, w.ID)
	wait(nil, protocol.EventHeartbeat)
	if len(prompts) != 0 {
		t.Fatal("reminder woke the worker or triggered an automatic retry")
	}
	firstSubmit := mustSubmit(t, ctx, c, id, protocol.SubmitRequest{WorkerID: w.ID, AssignmentSeq: assignment, Summary: "Review outcome"})
	if ev := wait(&zero, protocol.EventReadyForLead); ev.Seq != firstSubmit.Post.Seq {
		t.Fatalf("obsolete reminder masked current delivery: %+v", ev)
	}
	wait(nil, protocol.EventReadyForLead)
	revised := mustPostMessage(t, ctx, c, id, protocol.PostMessageRequest{Kind: protocol.PostRevision, AssignmentSeq: assignment, Body: "Add reproducer."})
	recvWithin(t, prompts, time.Second, "revised turn")
	waitHandoffProcessed(t, c, w, revised.Post.Seq)
	waitWorkersStatus(t, ctx, c, protocol.WorkerIdle, w.ID)
	second := wait(nil, protocol.EventIdleWithoutDelivery)
	if second.Seq <= revised.Post.Seq || second.AssignmentSeq != assignment || second.Post.MetaInt64("trigger_seq") != revised.Post.Seq {
		t.Fatalf("revised assignment did not get its own reminder: %+v", second)
	}
	wait(nil, protocol.EventHeartbeat)
	_, err := c.StopWorker(ctx, id, w.ID, protocol.StopWorkerRequest{Reason: "Stop for now"})
	testutil.NoError(t, err)
	wait(&zero, protocol.EventHeartbeat)
	if snap := mustGetTaskSnapshot(t, ctx, c, id); !strings.Contains(snap.NextAction, "Retry @reviewer") {
		t.Fatalf("stopped worker retained idle guidance: %s", snap.NextAction)
	}
}

func TestIdleWithoutDeliverySkipsWaitingAndInterruptedTurns(t *testing.T) {
	for _, tc := range []struct {
		name, stopReason string
		role             protocol.WorkerRole
		clarification    bool
	}{
		{name: "paired verifier standing instruction", role: protocol.RoleVerifier, stopReason: "end_turn"},
		{name: "cancelled", stopReason: "cancelled"},
		{name: "awaiting clarification", clarification: true, stopReason: "end_turn"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var c *Coordinator
			rt := newPromptRuntime(func(ctx context.Context, cfg SessionConfig, _ string) (TurnResult, error) {
				if tc.clarification {
					if _, err := c.AskLead(ctx, cfg.TaskID, protocol.AskLeadRequest{WorkerID: cfg.WorkerID, Question: "Which input?"}); err != nil {
						return TurnResult{}, err
					}
				}
				return TurnResult{StopReason: tc.stopReason}, nil
			})
			c, repo, _ := newTestCoordinator(t, rt, nil, -1)
			id := mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{WorkspacePath: repo, Title: tc.name, LeadAgent: "agy"}).Task.ID
			spawn := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "reviewer", Role: tc.role, ProfileID: "self", InitialAssignment: protocol.AssignmentReview})
			waitHandoffProcessed(t, c, spawn.Worker, spawn.AssignmentPost.Seq)
			wantStatus := protocol.WorkerIdle
			if tc.clarification {
				wantStatus = protocol.WorkerWaitingClarification
				ev, err := c.Wait(ctx, id, nil, time.Second)
				if err != nil || ev.Type != protocol.EventClarificationRequested {
					t.Fatalf("expected clarification: %+v (%v)", ev, err)
				}
			}
			waitWorkersStatus(t, ctx, c, wantStatus, spawn.Worker.ID)
			ev, err := c.Wait(ctx, id, nil, 20*time.Millisecond)
			if err != nil || ev.Type != protocol.EventHeartbeat {
				t.Fatalf("normal waiting or interrupted turn produced a reminder: %+v (%v)", ev, err)
			}
			snap := mustGetTaskSnapshot(t, ctx, c, id)
			if strings.Contains(snap.NextAction, "missing delivery") {
				t.Fatalf("false missing delivery status: %s", snap.NextAction)
			}
		})
	}
}

func TestIdleWithoutDeliverySkipsUnprocessedAssignment(t *testing.T) {
	ctx := t.Context()
	started := make(chan SessionConfig, 2)
	finish := make(chan struct{})
	var c *Coordinator
	rt := newPromptRuntime(func(ctx context.Context, cfg SessionConfig, prompt string) (TurnResult, error) {
		if !strings.Contains(prompt, "second assignment") {
			if _, err := c.Submit(ctx, cfg.TaskID, protocol.SubmitRequest{WorkerID: cfg.WorkerID, Summary: "First report"}); err != nil {
				return TurnResult{}, err
			}
		}
		started <- cfg
		select {
		case <-finish:
			return TurnResult{StopReason: "end_turn"}, nil
		case <-ctx.Done():
			return TurnResult{}, ctx.Err()
		}
	})
	c, repo, _ := newTestCoordinator(t, rt, nil, -1)
	id := mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Two assignments", LeadAgent: "agy"}).Task.ID
	spawn := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "reviewer", ProfileID: "self", InitialAssignment: protocol.AssignmentReview, Brief: "first assignment"})
	recvWithin(t, started, time.Second, "first turn")
	second := postHandoffAssignment(t, c, spawn.Worker, protocol.AssignmentReview, "second assignment")
	finish <- struct{}{}
	recvWithin(t, started, time.Second, "second turn")
	ev, err := c.Wait(ctx, id, nil, time.Second)
	if err != nil || ev.Type != protocol.EventReadyForLead {
		t.Fatalf("first delivery did not reach lead: %+v (%v)", ev, err)
	}
	ev, err = c.Wait(ctx, id, nil, 20*time.Millisecond)
	if err != nil || ev.Type != protocol.EventHeartbeat {
		t.Fatalf("premature reminder for queued assignment: %+v (%v)", ev, err)
	}
	finish <- struct{}{}
	ev, err = c.Wait(ctx, id, nil, time.Second)
	testutil.NoError(t, err)
	if ev.Type != protocol.EventIdleWithoutDelivery || ev.AssignmentSeq != second.Seq {
		t.Fatalf("second assignment not identified after processing: %+v", ev)
	}
}

func TestIdleWithoutDeliveryIncludesLastSubmitRejectionAndUpdatesTaskTimestamp(t *testing.T) {
	ctx := t.Context()
	var c *Coordinator
	rt := newPromptRuntime(func(ctx context.Context, cfg SessionConfig, _ string) (TurnResult, error) {
		// Trigger a real submit rejection (invalid revision_seq on an unrevised assignment),
		// then end the turn without succeeding.
		_, err := c.Submit(ctx, cfg.TaskID, protocol.SubmitRequest{
			WorkerID:    cfg.WorkerID,
			RevisionSeq: 99,
			Summary:     "Attempted submit with wrong revision",
		})
		if err == nil {
			t.Error("expected submit with unknown revision_seq to fail")
		}
		return TurnResult{StopReason: "end_turn"}, nil
	})
	c, repo, _ := newTestCoordinator(t, rt, nil, -1)
	created := mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Submit rejection hint", LeadAgent: "codex"}).Task
	time.Sleep(15 * time.Millisecond)
	spawn := mustSpawnWorker(t, ctx, c, created.ID, protocol.SpawnWorkerRequest{Name: "writer", ProfileID: "self", InitialAssignment: protocol.AssignmentReview})

	ev, err := c.Wait(ctx, created.ID, nil, time.Second)
	testutil.NoError(t, err)
	if ev.Type != protocol.EventIdleWithoutDelivery || ev.AssignmentSeq != spawn.AssignmentPost.Seq {
		t.Fatalf("expected idle_without_delivery: %+v", ev)
	}
	if !strings.Contains(ev.Summary, "Last worker_submit failed (conflict)") || !strings.Contains(ev.Summary, "has no revision") {
		t.Fatalf("expected submit rejection detail in reminder: %+v", ev)
	}
	posts, err := c.ReadBoard(ctx, created.ID, protocol.MemberLead, 0, 10, nil)
	testutil.NoError(t, err)
	var ping protocol.BoardPost
	for _, p := range posts.Posts {
		if p.Kind == protocol.PostMonitorPing {
			ping = p
		}
	}
	if ping.MetaString("last_submit_error_code") != string(protocol.ErrConflict) || !strings.Contains(ping.MetaString("last_submit_error"), "has no revision") {
		t.Fatalf("expected submit rejection metadata on monitor_ping: %+v", ping.Metadata)
	}

	// Board activity updates tasks.updated_at, while monitor_ping alone does not advance it past the assignment post.
	after, err := c.Store().GetTask(ctx, created.ID)
	testutil.NoError(t, err)
	if !after.UpdatedAt.After(created.UpdatedAt) {
		t.Fatalf("expected task updated_at (%s) to advance after board post (created %s)", after.UpdatedAt, created.UpdatedAt)
	}
	if after.UpdatedAt.After(spawn.AssignmentPost.CreatedAt) {
		t.Fatalf("monitor_ping should not advance task updated_at past assignment post (%s > %s)", after.UpdatedAt, spawn.AssignmentPost.CreatedAt)
	}
}
