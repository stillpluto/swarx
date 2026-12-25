package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestManagedWorktreesAcrossRounds(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)
	h.initGit()
	task := h.createTask(protocol.CreateTaskRequest{Title: "Review", WorktreeMode: protocol.WorktreeOn})
	spawn := func(branch string) (protocol.Worker, int64) {
		w, _, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "reader", BranchName: branch, InitialAssignment: protocol.AssignmentReview})
		h.waitAllIdle(task.ID)
		return w.Worker, w.AssignmentPost.Seq
	}
	first, seq := spawn("pluto/test/first")
	run := func(req protocol.WorktreesRequest) *protocol.WorktreesResponse {
		t.Helper()
		resp, err := h.lead.Worktrees(ctx, req)
		testutil.NoError(t, err)
		return resp
	}
	worker, _ := h.workerClient(first.ID)
	apply := protocol.WorktreesRequest{TaskID: task.ID, Apply: true}
	if _, err := worker.Worktrees(ctx, apply); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("worker cleanup: %v", err)
	}
	if _, err := h.lead.Worktrees(ctx, protocol.WorktreesRequest{Apply: true}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("unscoped cleanup: %v", err)
	}
	checkProtected := func(reason string) {
		t.Helper()
		rows := run(protocol.WorktreesRequest{TaskID: task.ID, WorkerID: first.ID, Apply: true}).Items
		if len(rows) != 1 || rows[0].Removable || rows[0].Removed || !strings.Contains(rows[0].Reason, reason) {
			t.Fatalf("expected protection %q: %+v", reason, rows)
		}
		if _, err := os.Stat(first.WorktreePath); err != nil {
			t.Fatal(err)
		}
	}
	checkProtected("active")
	_, err := worker.Submit(ctx, task.ID, protocol.SubmitRequest{AssignmentSeq: seq, Summary: "checked"})
	testutil.NoError(t, err)
	_, err = h.lead.CompleteTask(ctx, task.ID, protocol.CompleteTaskRequest{})
	testutil.NoError(t, err)
	_, err = h.lead.ReopenTask(ctx, task.ID, protocol.ReopenTaskRequest{})
	testutil.NoError(t, err)
	second, _ := spawn("")
	rows := run(protocol.WorktreesRequest{TaskID: task.ID}).Items
	if len(rows) != 2 || rows[0].Removable || !rows[1].Removable || rows[1].WorkerID != first.ID || rows[1].Phase != "completed" {
		t.Fatalf("reopening should retain the current checkout but allow safe cleanup of the completed round: %+v", rows)
	}
	if run(protocol.WorktreesRequest{TaskID: task.ID, WorkerID: first.ID, Force: true}).Items[0].Removable {
		t.Fatal("force bypassed open task protection")
	}
	_, err = h.lead.CancelTask(ctx, task.ID, protocol.CancelTaskRequest{Reason: "test done"})
	testutil.NoError(t, err)
	other := h.createTask(protocol.CreateTaskRequest{WorkspacePath: first.WorktreePath, Title: "Uses earlier checkout"})
	checkProtected("active")
	_, err = h.lead.CancelTask(ctx, other.ID, protocol.CancelTaskRequest{Reason: "release"})
	testutil.NoError(t, err)
	link := filepath.Join(h.srv.cfg.HomeDir, ".local/share/swarx/skills/swarx")
	testutil.NoError(t, os.MkdirAll(filepath.Dir(link), 0700))
	testutil.NoError(t, os.Symlink(first.WorktreePath, link))
	checkProtected("skill")
	testutil.NoError(t, os.Remove(link))
	orphan := filepath.Join(h.srv.cfg.StateDir, "worktrees", "legacy", "old", "worker")
	testutil.NoError(t, os.MkdirAll(orphan, 0700))
	testutil.NoError(t, os.WriteFile(filepath.Join(orphan, ".git"), []byte("gitdir: /missing"), 0600))
	preview := run(protocol.WorktreesRequest{})
	if len(preview.Items) != 2 || preview.OrphanCount != 1 || preview.OrphanBytes == 0 {
		t.Fatalf("inventory: %+v", preview)
	}
	for _, item := range preview.Items {
		if item.TaskID != task.ID || item.TaskTitle != "Review" || !item.Removable || item.Removed || item.Bytes == 0 || item.Branch == "" {
			t.Fatalf("unexpected preview: %+v", item)
		}
		if _, err := os.Stat(item.Path); err != nil {
			t.Fatal(err)
		}
	}
	if first.WorktreePath == second.WorktreePath || preview.Items[0].Round != 2 || preview.Items[1].Round != 1 {
		t.Fatal("round history not preserved")
	}
	// Make the second checkout dirty after the preview. Only the clean one may go.
	h.writeFile(filepath.Join(second.WorktreePath, "local.txt"), "keep")
	results := run(apply).Items
	if len(results) != 2 || results[0].Removed || results[0].Reason == "" || !results[1].Removed {
		t.Fatalf("unexpected cleanup: %+v", results)
	}
	if _, err := os.Stat(first.WorktreePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("clean checkout not removed: %v", err)
	}
	if got := runGitInDir(t, h.repo, "rev-parse", "refs/heads/"+first.BranchName); got != first.BaseSHA {
		t.Fatal("worker branch was changed")
	}
	if b, err := os.ReadFile(filepath.Join(second.WorktreePath, "local.txt")); err != nil || string(b) != "keep" {
		t.Fatal("local edits lost")
	}
	if next := run(protocol.WorktreesRequest{}); len(next.Items) != 1 || next.Items[0].WorkerID != second.ID || next.OrphanCount != 1 {
		t.Fatalf("post-cleanup inventory: %+v", next)
	}

	// Explicit --force removes a closed task's dirty worktree while retaining its branch.
	forced := run(protocol.WorktreesRequest{TaskID: task.ID, Apply: true, Force: true})
	if len(forced.Items) != 1 || !forced.Items[0].Removed || forced.Items[0].WorkerID != second.ID {
		t.Fatalf("forced cleanup did not remove dirty closed worktree: %+v", forced)
	}
	if _, err := os.Stat(second.WorktreePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dirty worktree still exists after --force: %v", err)
	}
	if got := runGitInDir(t, h.repo, "rev-parse", "refs/heads/"+second.BranchName); got != second.BaseSHA {
		t.Fatal("forced cleanup modified or removed worker branch")
	}

	// Explicit --orphans removes unprotected legacy directories while keeping active/skill-linked orphans safe.
	protectedOrphan := filepath.Join(h.srv.cfg.StateDir, "worktrees", "legacy-keep", "old", "worker")
	testutil.NoError(t, os.MkdirAll(protectedOrphan, 0700))
	testutil.NoError(t, os.WriteFile(filepath.Join(protectedOrphan, ".git"), []byte("gitdir: /missing"), 0600))
	testutil.NoError(t, os.MkdirAll(filepath.Dir(link), 0700))
	testutil.NoError(t, os.Symlink(protectedOrphan, link))
	t.Cleanup(func() { _ = os.Remove(link) })

	orphanRes := run(protocol.WorktreesRequest{Orphans: true, Apply: true})
	if orphanRes.OrphansRemoved != 1 || orphanRes.OrphansRemovedBytes == 0 || orphanRes.OrphanCount != 1 {
		t.Fatalf("orphan cleanup summary unexpected: %+v", orphanRes)
	}
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unprotected orphan directory not removed: %v", err)
	}
	if _, err := os.Stat(protectedOrphan); err != nil {
		t.Fatalf("skill-linked orphan directory should remain protected: %v", err)
	}
}
