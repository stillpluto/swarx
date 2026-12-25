package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestArchiveRestoresSameDeliveryAndCheckout(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)
	h.initGit()
	id := h.createTask(protocol.CreateTaskRequest{Title: "Review", WorktreeMode: protocol.WorktreeOn}).ID
	w, worker, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "qa", InitialAssignment: protocol.AssignmentReview})
	h.waitAllIdle(id)
	if _, err := worker.ArchiveTask(ctx, id); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("worker archive: %v", err)
	}
	submit, err := worker.Submit(ctx, id, protocol.SubmitRequest{AssignmentSeq: w.AssignmentPost.Seq, Summary: "checked"})
	testutil.NoError(t, err)
	_, err = h.lead.StopWorker(ctx, id, w.Worker.ID, protocol.StopWorkerRequest{})
	testutil.NoError(t, err)
	list, err := h.lead.ListTasks(ctx, client.ListTasksFilter{WorkspacePath: h.repo})
	testutil.NoError(t, err)
	if len(list.Tasks) != 1 || list.Tasks[0].Phase != "ready_to_complete" {
		t.Fatalf("stopped after delivery: %+v", list)
	}
	draft := filepath.Join(w.Worker.WorktreePath, "notes")
	h.writeFile(draft, "preserve")
	snap, err := h.lead.ArchiveTask(ctx, id)
	testutil.NoError(t, err)
	if snap.Task.Phase != "archived" || snap.ReadyToComplete {
		t.Fatalf("bad archive: %+v", snap)
	}
	if _, err = h.lead.RetryWorker(ctx, id, w.Worker.ID, protocol.RetryWorkerRequest{}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("archived retry: %v", err)
	}
	if _, err = h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("archived completion: %v", err)
	}
	h.restart(nil)
	trees, err := h.lead.Worktrees(ctx, protocol.WorktreesRequest{TaskID: id, Apply: true, Force: true})
	testutil.NoError(t, err)
	if len(trees.Items) != 1 || trees.Items[0].Removed || trees.Items[0].Removable || trees.Items[0].Phase != "archived" {
		t.Fatalf("lost protection: %+v", trees)
	}
	snap, err = h.lead.RestoreTask(ctx, id)
	testutil.NoError(t, err)
	if snap.Task.Round != 1 || !snap.ReadyToComplete || snap.Task.Phase != "ready_to_complete" || snap.Workers[0].ID != w.Worker.ID || snap.Workers[0].Status != protocol.WorkerStopped || snap.Deliveries[0].Seq != submit.Post.Seq || snap.Deliveries[0].Status != protocol.DeliveryPending {
		t.Fatalf("restore changed evidence: %+v", snap)
	}
	if data, err := os.ReadFile(draft); err != nil || string(data) != "preserve" {
		t.Fatal("lost local draft")
	}
	_, err = h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{})
	testutil.NoError(t, err)
	if _, err = h.lead.RestoreTask(ctx, id); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("restored completed round: %v", err)
	}
}

func TestArchiveReleasesWritersAndRestoreRechecksSubmittedWork(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)
	h.initGit()
	newTask := func(title string) string {
		return h.createTask(protocol.CreateTaskRequest{Title: title, WorktreeMode: protocol.WorktreeOff}).ID
	}
	first := newTask("Unfinished")
	w, _, _ := h.spawnWorker(first, protocol.SpawnWorkerRequest{Name: "writer"})
	h.waitAllIdle(first)
	_, err := h.lead.ArchiveTask(ctx, first)
	testutil.NoError(t, err)
	second := newTask("Submitted")
	next, author, _ := h.spawnWorker(second, protocol.SpawnWorkerRequest{Name: "writer"})
	h.waitAllIdle(second)
	h.writeFile("result.txt", "Do not overwrite")
	d, err := author.Submit(ctx, second, protocol.SubmitRequest{AssignmentSeq: next.AssignmentPost.Seq, Summary: "result"})
	testutil.NoError(t, err)
	_, err = h.lead.ArchiveTask(ctx, second)
	testutil.NoError(t, err)
	overview, err := h.lead.Overview(ctx, protocol.OverviewRequest{WorkspacePath: h.repo})
	testutil.NoError(t, err)
	if len(overview.Tasks) != 0 || len(overview.Reservations) != 0 {
		t.Fatalf("archived task still occupies directory: %+v", overview)
	}
	_, err = h.lead.RestoreTask(ctx, first)
	testutil.NoError(t, err)
	_, err = h.lead.RetryWorker(ctx, first, w.Worker.ID, protocol.RetryWorkerRequest{})
	testutil.NoError(t, err)
	h.waitAllIdle(first)
	if _, err = h.lead.RestoreTask(ctx, second); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("restored submission took over another writer: %v", err)
	}
	snap, err := h.lead.GetTask(ctx, second)
	testutil.NoError(t, err)
	if snap.Task.Status != protocol.TaskArchived || snap.Deliveries[0].Seq != d.Post.Seq || snap.Deliveries[0].Status != protocol.DeliveryPending {
		t.Fatal("conflict changed the archive or pending delivery")
	}
	_, err = h.lead.ArchiveTask(ctx, first)
	testutil.NoError(t, err)
	_, err = h.lead.RestoreTask(ctx, second)
	testutil.NoError(t, err)
	overview, err = h.lead.Overview(ctx, protocol.OverviewRequest{WorkspacePath: h.repo})
	testutil.NoError(t, err)
	if len(overview.Reservations) != 1 || overview.Reservations[0].LatestSubmit != d.Post.Seq || overview.Reservations[0].TaskID != second {
		t.Fatalf("missing restored checkout protection: %+v", overview)
	}
}
