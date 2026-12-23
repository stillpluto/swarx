package swarm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestWorkerActivityIsolationChunkFoldingAndThrottle(t *testing.T) {
	ctx := context.Background()
	coord, repoDir, _ := newTestCoordinator(t, nil, newStubWorktree(), -1)

	created := mustCreateTask(t, ctx, coord, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, WorktreeMode: protocol.WorktreeOff, Title: "Activity isolation", Goal: "Per-worker buffers and throttle", LeadAgent: protocol.AgentAntigravity,
	})
	taskID := created.Task.ID
	wA := mustSpawnWorker(t, ctx, coord, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer-a", Role: protocol.RoleFixer, ProfileID: "self", Brief: "a",
	})
	wB := mustSpawnWorker(t, ctx, coord, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer-b", Role: protocol.RoleFixer, ProfileID: "self", Brief: "b",
	})

	base := time.Now().UTC()

	// Worker A records 4 non-chunk events (tool_call, tool_call_update, warning, error),
	// then floods 50 thought_chunk + 100 large UTF-8 message_chunk events.
	for i, kind := range []string{"tool_call", "tool_call_update", "warning", "error"} {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		coord.recordWorkerActivity(taskID, protocol.WorkerActivityEvent{
			TaskID: taskID, WorkerID: wA.Worker.ID, WorkerName: wA.Worker.Name,
			Kind: kind, ToolName: "read_file", Text: kind, Timestamp: ts,
		})
	}
	for i := 0; i < 50; i++ {
		ts := base.Add(time.Duration(10+i) * time.Millisecond)
		coord.recordWorkerActivity(taskID, protocol.WorkerActivityEvent{
			TaskID: taskID, WorkerID: wA.Worker.ID, WorkerName: wA.Worker.Name,
			Kind: "thought_chunk", Text: "thinking...", Timestamp: ts,
		})
	}
	for i := 0; i < 100; i++ {
		ts := base.Add(time.Duration(100+i) * time.Millisecond)
		coord.recordWorkerActivity(taskID, protocol.WorkerActivityEvent{
			TaskID: taskID, WorkerID: wA.Worker.ID, WorkerName: wA.Worker.Name,
			Kind: "message_chunk", Text: "中文块-" + strings.Repeat("甲", 10) + "|", Timestamp: ts,
		})
	}
	// Worker B records 2 tool calls in parallel.
	for i := 0; i < 2; i++ {
		ts := base.Add(time.Duration(5+i) * time.Millisecond)
		coord.recordWorkerActivity(taskID, protocol.WorkerActivityEvent{
			TaskID: taskID, WorkerID: wB.Worker.ID, WorkerName: wB.Worker.Name,
			Kind: "tool_call", ToolName: "run_test", Text: "test", Timestamp: ts,
		})
	}

	snap := mustGetTaskSnapshot(t, ctx, coord, taskID)

	var aToolCount, aChunkCount, bToolCount int
	for _, ev := range snap.RecentActivities {
		if ev.WorkerID == wA.Worker.ID {
			if ev.Kind == "message_chunk" || ev.Kind == "thought_chunk" {
				aChunkCount++
				if len(ev.Text) > maxActivityChunkTextBytes {
					t.Fatalf("expected folded chunk <= %d bytes, got %d", maxActivityChunkTextBytes, len(ev.Text))
				}
				if !utf8.ValidString(ev.Text) {
					t.Fatalf("folded chunk truncated mid-UTF8 rune: %q", ev.Text)
				}
			} else {
				aToolCount++
			}
		}
		if ev.WorkerID == wB.Worker.ID && ev.Kind == "tool_call" {
			bToolCount++
		}
	}
	if aToolCount != 4 || aChunkCount != 1 || bToolCount != 2 {
		t.Fatalf("expected A tools=4 chunks=1 and B tools=2 (chunks must not evict tools), got A=(%d,%d) B=%d", aToolCount, aChunkCount, bToolCount)
	}
	// Verify chronological ascending order.
	for i := 1; i < len(snap.RecentActivities); i++ {
		if snap.RecentActivities[i].Timestamp.Before(snap.RecentActivities[i-1].Timestamp) {
			t.Fatalf("recent activities not sorted chronologically at index %d", i)
		}
	}

	// Verify touchWorkerActivity persistence throttle (chunks throttled >= 2s, persistNow=true immediate).
	t0 := base.Add(10 * time.Second)
	tHalf := t0.Add(500 * time.Millisecond)
	tLater := t0.Add(2500 * time.Millisecond)
	tTool := tLater.Add(100 * time.Millisecond)

	coord.touchWorkerActivity(taskID, wA.Worker.ID, t0, false)
	dbW, _ := coord.Store().GetWorker(ctx, wA.Worker.ID)
	if dbW.LastActivityAt == nil || !dbW.LastActivityAt.Equal(t0) {
		t.Fatalf("expected initial chunk persisted at t0=%v, got %v", t0, dbW.LastActivityAt)
	}

	coord.touchWorkerActivity(taskID, wA.Worker.ID, tHalf, false)
	dbW, _ = coord.Store().GetWorker(ctx, wA.Worker.ID)
	if !dbW.LastActivityAt.Equal(t0) {
		t.Fatalf("expected chunk at +500ms throttled in SQLite (stay %v), got %v", t0, dbW.LastActivityAt)
	}
	// In-memory snapshot MUST reflect tHalf immediately!
	snap2 := mustGetTaskSnapshot(t, ctx, coord, taskID)
	var memMerged *time.Time
	for _, w := range snap2.Workers {
		if w.ID == wA.Worker.ID {
			memMerged = w.LastActivityAt
		}
	}
	if memMerged == nil || !memMerged.Equal(tHalf) {
		t.Fatalf("expected TaskSnapshot.Workers.LastActivityAt merged to %v, got %v", tHalf, memMerged)
	}

	coord.touchWorkerActivity(taskID, wA.Worker.ID, tLater, false)
	dbW, _ = coord.Store().GetWorker(ctx, wA.Worker.ID)
	if !dbW.LastActivityAt.Equal(tLater) {
		t.Fatalf("expected chunk at +2.5s persisted to SQLite (%v), got %v", tLater, dbW.LastActivityAt)
	}

	coord.touchWorkerActivity(taskID, wA.Worker.ID, tTool, true)
	dbW, _ = coord.Store().GetWorker(ctx, wA.Worker.ID)
	if !dbW.LastActivityAt.Equal(tTool) {
		t.Fatalf("expected persistNow=true to persist immediately (%v), got %v", tTool, dbW.LastActivityAt)
	}

	// Cancelling the task clears activity tracking buffers and timestamps.
	if _, err := coord.CancelTask(ctx, taskID, protocol.CancelTaskRequest{Reason: "stop collecting"}); err != nil {
		t.Fatalf("CancelTask: %v", err)
	}
	if acts := coord.listRecentActivities(taskID); len(acts) != 0 {
		t.Fatalf("expected clearTaskTracking to purge workerActivities, got %d", len(acts))
	}
	coord.mu.Lock()
	_, hasActAt := coord.workerActivityAt[wA.Worker.ID]
	coord.mu.Unlock()
	if hasActAt {
		t.Fatal("expected clearTaskTracking to clear workerActivityAt")
	}
}

func TestMonitorOnlyPingsForUnreportedIdleWork(t *testing.T) {
	ctx := t.Context()
	c, repo, _ := newTestCoordinator(t, nil, nil, -1)
	c.cfg.MonitorInterval = time.Nanosecond
	id := mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Lead reviewing", LeadAgent: "agy"}).Task.ID
	w := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "qa", ProfileID: "self", InitialAssignment: protocol.AssignmentReview})
	d := mustSubmit(t, ctx, c, id, protocol.SubmitRequest{WorkerID: w.Worker.ID, Summary: "ready"})
	c.checkIdleTasks()
	if snap := mustGetTaskSnapshot(t, ctx, c, id); snap.LatestBoardSeq != d.Post.Seq {
		t.Fatal("waiting for lead caused a silence ping")
	}
	next := postHandoffAssignment(t, c, w.Worker, protocol.AssignmentReview, "followup")
	c.checkIdleTasks()
	c.checkIdleTasks()
	board, err := c.ReadBoard(ctx, id, "", next.Seq, 0, nil)
	testutil.NoError(t, err)
	if len(board.Posts) != 1 || board.Posts[0].MetaInt64("assignment_seq") != next.Seq || board.Posts[0].Kind != protocol.PostMonitorPing {
		t.Fatalf("expected one specific reminder: %+v", board.Posts)
	}
	finished := mustSubmit(t, ctx, c, id, protocol.SubmitRequest{WorkerID: w.Worker.ID, AssignmentSeq: next.Seq, Summary: "now finished"})
	ev, err := c.Wait(ctx, id, &next.Seq, time.Second)
	testutil.NoError(t, err)
	if ev.Seq != finished.Post.Seq {
		t.Fatal("stale stall reminder masked the new report")
	}
}

func TestMonitorTargetsPendingVerifierWhileWriterBusy(t *testing.T) {
	ctx := t.Context()
	c, repo, _ := newTestCoordinator(t, nil, nil, -1)
	id := mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "idle check", LeadAgent: "agy"}).Task.ID
	v := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "check", ProfileID: "self", Role: protocol.RoleVerifier}).Worker
	w := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "writer", ProfileID: "self", Verifier: v.Name}).Worker
	sub := mustSubmit(t, ctx, c, id, protocol.SubmitRequest{WorkerID: w.ID, Summary: "candidate"})
	testutil.NoError(t, c.setWorkerStatus(ctx, id, w.ID, protocol.WorkerRunning, ""))
	// Keep the monitor loop disabled and trigger two checks after the delivery.
	c.cfg.MonitorInterval = time.Nanosecond
	c.checkIdleTasks()
	c.checkIdleTasks()
	board, err := c.ReadBoard(ctx, id, v.ID, sub.Post.Seq, 0, nil)
	testutil.NoError(t, err)
	if len(board.Posts) != 1 || board.Posts[0].Kind != protocol.PostMonitorPing || board.Posts[0].MetaInt64("delivery_seq") != sub.Post.Seq || strings.Join(board.Posts[0].Recipients, ",") != v.Name {
		t.Fatalf("wrong or duplicate ping: %+v", board.Posts)
	}
	ev, err := c.Wait(ctx, id, nil, 10*time.Millisecond)
	if err != nil || ev.Type != protocol.EventHeartbeat {
		t.Fatalf("verifier ping leaked into lead queue: %+v %v", ev, err)
	}
}

func TestFailedOpenReplaysAssignmentAndPublishesActivityOnRetry(t *testing.T) {
	ctx := t.Context()
	var first atomic.Bool
	prompts := make(chan string, 2)
	rt := scriptedRuntime(func(_ context.Context, cfg SessionConfig) (WorkerSession, error) {
		if !first.Swap(true) {
			return nil, errors.New("session unavailable")
		}
		return &scriptedSession{id: "fresh", driver: cfg.Profile.Agent, onPrompt: func(_ context.Context, text string, _ *scriptedSession) (TurnResult, error) {
			cfg.OnActivity(protocol.WorkerActivityEvent{Kind: "tool_call", ToolName: "read_file"})
			prompts <- text
			return TurnResult{StopReason: "end_turn"}, nil
		}}, nil
	})
	c, repo, _ := newTestCoordinator(t, rt, nil, -1)
	id := mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "retry", LeadAgent: "agy"}).Task.ID
	spawn := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "reviewer", InitialAssignment: protocol.AssignmentReview, ProfileID: "self", Brief: "inspect the CSV input"})
	w := spawn.Worker
	waitWorkersStatus(t, ctx, c, protocol.WorkerFailed, w.ID)
	failure, err := c.Wait(ctx, id, nil, time.Second)
	if err != nil || failure.Post == nil || failure.Post.Kind != protocol.PostEscalation || failure.Post.MetaString("worker_id") != w.ID {
		t.Fatalf("failure did not reach lead: %+v %v", failure, err)
	}
	events, _, unsubscribe := c.Events().Subscribe(id, "", 16)
	defer unsubscribe()
	_, err = c.RetryWorker(ctx, id, w.ID, protocol.RetryWorkerRequest{Prompt: "use fixture fixtures/in.csv"})
	testutil.NoError(t, err)
	prompt := recvWithin(t, prompts, 2*time.Second, "retry prompt")
	requireHandoffText(t, prompt, "use fixture fixtures/in.csv", "worker_submit", fmt.Sprintf("#%d [assignment]", spawn.AssignmentPost.Seq))
	if strings.Count(prompt, "inspect the CSV input") != 1 || strings.Contains(prompt, "worker_search_context") {
		t.Fatalf("invalid replay: %s", prompt)
	}
	waitWorkersStatus(t, ctx, c, protocol.WorkerIdle, w.ID)
	snap := mustGetTaskSnapshot(t, ctx, c, id)
	if snap.UnreadLeadCount != 1 {
		t.Fatalf("expected only the new missing-delivery reminder: %d", snap.UnreadLeadCount)
	}
	replay := int64(0)
	idle, err := c.Wait(ctx, id, &replay, time.Second)
	if err != nil || idle.Type != protocol.EventIdleWithoutDelivery || idle.AssignmentSeq != spawn.AssignmentPost.Seq {
		t.Fatalf("successful retry left an obsolete failure reminder or missed the incomplete assignment: %+v (%v)", idle, err)
	}
	state := snap.WorkerStates[0]
	if state.Cursor.LastProcessedSeq != spawn.AssignmentPost.Seq || state.LastActivity == nil || state.LastActivity.ToolName != "read_file" {
		t.Fatalf("lost activity: %+v", state)
	}
	for {
		ev := recvWithin(t, events, time.Second, "worker activity event")
		if ev.Type != protocol.StreamWorkerActivity {
			continue
		}
		var activity protocol.WorkerActivityEvent
		testutil.NoError(t, json.Unmarshal(ev.Payload, &activity))
		if activity.TaskID != id || activity.WorkerID != w.ID || activity.WorkerName != w.Name || activity.ToolName != "read_file" {
			t.Fatalf("wrong activity scope: %+v", activity)
		}
		break
	}
}
