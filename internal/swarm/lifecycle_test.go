package swarm

import (
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestLifecycleActivityAndArchiveCutoff(t *testing.T) {
	ctx := t.Context()
	c, repo, _ := newTestCoordinator(t, nil, nil, -1)
	id := mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Resume a check", LeadAgent: "agy"}).Task.ID
	snapshot := func() protocol.TaskSnapshot { return mustGetTaskSnapshot(t, ctx, c, id) }
	if snapshot().Task.Phase != "not_started" {
		t.Fatal("empty task shown as executing")
	}
	w := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "qa", ProfileID: "self", InitialAssignment: protocol.AssignmentReview}).Worker
	testutil.NoError(t, c.setWorkerStatus(ctx, id, w.ID, protocol.WorkerRunning, ""))
	later := time.Now().Add(8 * 24 * time.Hour)
	c.archiveInactive(ctx, later)
	if _, err := c.ArchiveTask(ctx, id, struct{}{}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("archive running worker: %v", err)
	}
	if got := snapshot().Task; got.Phase != "running" || got.Stale {
		t.Fatalf("running task: %+v", got)
	}
	testutil.NoError(t, c.setWorkerStatus(ctx, id, w.ID, protocol.WorkerFailed, "failed"))
	s := snapshot()
	last := s.Workers[0].UpdatedAt
	if s.Task.Phase != "interrupted" || s.ReadyToComplete || lifecycle(s, last.Add(24*time.Hour-time.Nanosecond), nil).Stale || !lifecycle(s, last.Add(24*time.Hour), nil).Stale {
		t.Fatal("missing interruption or 24h warning")
	}
	c.archiveInactive(ctx, last.Add(7*24*time.Hour-time.Second))
	if snapshot().Task.Status.Closed() {
		t.Fatal("archived before seven days")
	}
	// An update between candidate selection and the transaction must win.
	mustPostMessage(t, ctx, c, id, protocol.PostMessageRequest{Body: "Keep this round open."})
	if _, _, err := c.store.ChangeArchive(ctx, id, false, last); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("stale candidate archived: %v", err)
	}
	s = snapshot()
	c.archiveInactive(ctx, s.Task.UpdatedAt.Add(7*24*time.Hour))
	c.archiveInactive(ctx, later)
	archived := snapshot()
	if archived.Task.Status != protocol.TaskArchived || archived.LatestBoardSeq != s.LatestBoardSeq+1 || archived.Workers[0].Status != protocol.WorkerFailed {
		t.Fatalf("expected one archive preserving failure: %+v", archived)
	}
	restored, err := c.RestoreTask(ctx, id, struct{}{})
	testutil.NoError(t, err)
	if restored.Task.Phase != "interrupted" || restored.Task.Stale || restored.Task.Round != 1 || restored.Assignments[0].Seq != s.Assignments[0].Seq {
		t.Fatalf("lost interruption: %+v", restored)
	}
}

func TestArchivePendingQuestionPreservesWaitAcrossRestart(t *testing.T) {
	ctx := t.Context()
	c, repo, _ := newTestCoordinator(t, nil, nil, -1)
	id := mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Question", LeadAgent: "agy"}).Task.ID
	w := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "qa", ProfileID: "self", InitialAssignment: protocol.AssignmentReview}).Worker
	question, err := c.AskLead(ctx, id, protocol.AskLeadRequest{WorkerID: w.ID, Question: "Which format?"})
	testutil.NoError(t, err)
	_, err = c.StopWorker(ctx, id, w.ID, protocol.StopWorkerRequest{})
	testutil.NoError(t, err)
	c.archiveInactive(ctx, time.Now().Add(8*24*time.Hour))
	db := c.store.Path()
	testutil.NoError(t, c.Close())
	c = openStoredTestCoordinator(t, ctx, db, Config{MonitorInterval: -1})
	overview, err := c.Overview(ctx, protocol.OverviewRequest{WorkspacePath: repo})
	testutil.NoError(t, err)
	if len(overview.Tasks) != 0 || len(overview.Next) != 0 || len(overview.Archived) != 1 || overview.Archived[0].TaskID != id {
		t.Fatalf("archive discovery: %+v", overview)
	}
	reply := protocol.PostMessageRequest{Kind: protocol.PostReply, ReplyToSeq: question.Post.Seq, Body: "CSV"}
	if _, err = c.PostMessage(ctx, id, reply); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("archived reply: %v", err)
	}
	restored, err := c.RestoreTask(ctx, id, struct{}{})
	testutil.NoError(t, err)
	if restored.Task.Status != protocol.TaskWaitingConfirmation || restored.Task.Phase != "waiting_confirmation" || len(restored.PendingClarifications) != 1 || restored.UnreadLeadCount != 1 {
		t.Fatalf("lost question: %+v", restored)
	}
	list, err := c.ListTasks(ctx, "", repo, "")
	testutil.NoError(t, err)
	if len(list.Tasks) != 1 || list.Tasks[0].Phase != "waiting_confirmation" {
		t.Fatalf("list missed pending question: %+v", list)
	}
	event, err := c.Wait(ctx, id, nil, time.Second)
	testutil.NoError(t, err)
	if event.Seq != question.Post.Seq {
		t.Fatalf("wait skipped question: %+v", event)
	}
	mustPostMessage(t, ctx, c, id, reply)
	if len(mustGetTaskSnapshot(t, ctx, c, id).PendingClarifications) != 0 {
		t.Fatal("reply did not resolve question")
	}
}
