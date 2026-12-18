package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/store"
	"github.com/stillpluto/swarx/internal/testutil"
	"github.com/stillpluto/swarx/internal/worktree"
)

func TestFreshDatabaseLeavesOriginalUntouched(t *testing.T) {
	dir := testSocketDir(t)
	old := filepath.Join(dir, "state.db")
	const original = "legacy state must remain untouched"
	testutil.NoError(t, os.WriteFile(old, []byte(original), 0600))
	h := newHarness(t, func(c *Config) { c.StateDir = dir })
	task := h.createTask(protocol.CreateTaskRequest{Title: "v2 snapshot"})
	h.restart(nil)
	health, err := h.lead.Health(t.Context())
	testutil.NoError(t, err)
	if health.DBPath != filepath.Join(dir, store.DefaultDBName) || health.APIVersion != 2 {
		t.Fatalf("unexpected database or API version: %+v", health)
	}
	_, err = h.lead.GetTask(t.Context(), task.ID)
	testutil.NoError(t, err)
	b, err := os.ReadFile(old)
	testutil.NoError(t, err)
	if string(b) != original {
		t.Fatal("legacy file changed")
	}
}

func TestMergeRequiresExplicitTargetAndLiveVerifiedVersion(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)
	h.initGit()
	task := h.createTask(protocol.CreateTaskRequest{Title: "Integrate", WorktreeMode: protocol.WorktreeOn})
	w, author, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "writer", Brief: "Fix issue"})
	wt := w.Worker.WorktreePath
	h.waitAllIdle(task.ID)
	write := func(value string) { h.writeFile(filepath.Join(wt, "fix.txt"), value) }
	commit := func(message string) string {
		runGitInDir(t, wt, "add", "fix.txt")
		runGitInDir(t, wt, "commit", "-m", message)
		return runGitInDir(t, wt, "rev-parse", "HEAD")
	}
	write("first")
	req := protocol.SubmitRequest{AssignmentSeq: w.AssignmentPost.Seq, Summary: "ready"}
	if _, err := author.Submit(ctx, task.ID, req); err == nil {
		t.Fatal("dirty independent work was submitted")
	}
	if got := runGitInDir(t, wt, "rev-parse", "HEAD"); got != w.Worker.BaseSHA {
		t.Fatal("submission committed without authorization")
	}
	if got := runGitInDir(t, wt, "diff", "--cached", "--name-only"); got != "" {
		t.Fatal("submission staged the work")
	}
	v1 := commit("first")
	first, err := author.Submit(ctx, task.ID, req)
	testutil.NoError(t, err)
	merge := protocol.MergeRequest{WorkerID: w.Worker.ID, TargetBranch: "main", ExpectedSHA: v1, UserAuthorized: true}
	if _, err = h.lead.Merge(ctx, task.ID, merge); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("unverified merge: %v", err)
	}
	accept := func(seq int64, sha string) error {
		_, err := h.lead.Verdict(ctx, task.ID, protocol.VerdictRequest{DeliverySeq: seq, Result: protocol.VerdictPass, RefSHA: sha, Summary: "checked changes"})
		return err
	}
	testutil.NoError(t, accept(first.Post.Seq, v1))
	write("second")
	v2 := commit("second")
	second, err := author.Submit(ctx, task.ID, req)
	testutil.NoError(t, err)
	if v1 == v2 || first.Post.Seq == second.Post.Seq {
		t.Fatal("test must create two distinct revisions")
	}
	if _, err = h.lead.Merge(ctx, task.ID, merge); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("stale approval used: %v", err)
	}
	testutil.NoError(t, accept(second.Post.Seq, v2))
	merge.ExpectedSHA = v2
	for _, modify := range []func(*protocol.MergeRequest){
		func(r *protocol.MergeRequest) { r.UserAuthorized = false },
		func(r *protocol.MergeRequest) { r.ExpectedSHA = "" },
		func(r *protocol.MergeRequest) { r.TargetBranch = "" },
		func(r *protocol.MergeRequest) { r.TargetBranch = "another" },
		func(r *protocol.MergeRequest) { r.WorkerID = "" },
	} {
		invalid := merge
		modify(&invalid)
		if _, err = h.lead.Merge(ctx, task.ID, invalid); err == nil {
			t.Fatalf("incomplete or wrong authorization accepted: %+v", invalid)
		}
	}
	if head := runGitInDir(t, h.repo, "rev-parse", "HEAD"); head != w.Worker.BaseSHA {
		t.Fatal("automatic or misdirected merge")
	}
	write("dirty")
	pause, err := h.lead.Merge(ctx, task.ID, merge)
	testutil.NoError(t, err)
	if pause.Merged || pause.WaitingReason != worktree.ReasonSHADrift {
		t.Fatalf("dirty candidate: %+v", pause)
	}
	write("second")
	h.writeFile("local.txt", "user changes")
	pause, err = h.lead.Merge(ctx, task.ID, merge)
	testutil.NoError(t, err)
	if pause.Merged || pause.WaitingReason != worktree.ReasonDirtyWorktree {
		t.Fatalf("dirty foreground: %+v", pause)
	}
	h.restart(nil)
	snap, err := h.lead.GetTask(ctx, task.ID)
	testutil.NoError(t, err)
	if snap.Task.Status != protocol.TaskWaitingMerge || len(snap.WaitingMerge) != 1 || snap.WaitingMerge[0].Reason != worktree.ReasonDirtyWorktree {
		t.Fatalf("durable pause: %+v", snap)
	}
	if _, err := h.lead.CompleteTask(ctx, task.ID, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("completion swallowed a pending merge: %v", err)
	}
	ev, err := h.lead.Wait(ctx, task.ID, protocol.WaitRequest{TimeoutSeconds: 1})
	testutil.NoError(t, err)
	if ev.Event.Type != protocol.EventMergeConflict || ev.Event.Merge == nil || ev.Event.Merge.Reason != worktree.ReasonDirtyWorktree {
		t.Fatalf("stale pause or missing event %+v", ev)
	}
	testutil.NoError(t, os.Remove(filepath.Join(h.repo, "local.txt")))
	done, err := h.lead.Merge(ctx, task.ID, merge)
	testutil.NoError(t, err)
	if !done.Merged || done.MergedSHA != v2 || runGitInDir(t, h.repo, "rev-parse", "HEAD") != v2 {
		t.Fatalf("expected fast-forward to verified version: %+v", done)
	}
	h.restart(nil)
	snap, err = h.lead.GetTask(ctx, task.ID)
	testutil.NoError(t, err)
	if snap.Task.Status != protocol.TaskActive || len(snap.WaitingMerge) != 0 || snap.UnreadLeadCount != 0 {
		t.Fatal("resolved pause replayed after restart")
	}
}

func TestResumeAndNewAssignmentCannotShareAutoWriterSlot(t *testing.T) {
	h := newHarness(t, nil)
	h.initGit()
	ctx := t.Context()
	task := h.createTask(protocol.CreateTaskRequest{Title: "Retry auto", WorktreeMode: protocol.WorktreeAuto})
	a, _, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "a"})
	h.waitAllIdle(task.ID)
	_, err := h.lead.StopWorker(ctx, task.ID, a.Worker.ID, protocol.StopWorkerRequest{})
	testutil.NoError(t, err)
	b, _, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "b"})
	h.waitAllIdle(task.ID)
	if a.Worker.WorkspaceScope() != protocol.WorktreeShared || b.Worker.WorkspaceScope() != protocol.WorktreeShared {
		t.Fatalf("test requires both initially shared")
	}
	restarted, err := h.lead.RetryWorker(ctx, task.ID, a.Worker.ID, protocol.RetryWorkerRequest{})
	if !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("second auto writer resumed: %+v (%v)", restarted, err)
	}
	reader, _, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "reader", InitialAssignment: protocol.AssignmentReview})
	h.waitAllIdle(task.ID)
	assign := protocol.PostMessageRequest{Kind: protocol.PostAssignment, AssignmentType: protocol.AssignmentImplementation, Recipients: []string{reader.Worker.ID}, Body: "implement"}
	if _, err = h.lead.PostMessage(ctx, task.ID, assign); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("read-only member bypassed shared writer reservation: %v", err)
	}
	_, err = h.lead.StopWorker(ctx, task.ID, b.Worker.ID, protocol.StopWorkerRequest{})
	testutil.NoError(t, err)
	_, err = h.lead.PostMessage(ctx, task.ID, assign)
	testutil.NoError(t, err, "shared slot should now be free")
}

func TestDiscardDraftPreservesUncommittedCandidate(t *testing.T) {
	h := newHarness(t, nil)
	h.initGit()
	ctx := t.Context()
	task := h.createTask(protocol.CreateTaskRequest{Title: "Race", WorktreeMode: protocol.WorktreeOn, Isolated: true})
	a, am, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "a"})
	b, bm, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "b"})
	h.waitAllIdle(task.ID)
	testutil.NoError(t, os.WriteFile(filepath.Join(a.Worker.WorktreePath, "candidate.txt"), []byte("draft"), 0600))
	if _, err := am.Submit(ctx, task.ID, protocol.SubmitRequest{AssignmentSeq: a.AssignmentPost.Seq, Summary: "draft"}); err == nil {
		t.Fatal("dirty isolated candidate was unexpectedly submittable")
	}
	note, err := am.PostMessage(ctx, task.ID, protocol.PostMessageRequest{Recipients: []string{protocol.MemberLead}, Body: "Draft ready for comparison: candidate.txt"})
	testutil.NoError(t, err)
	ev, err := h.lead.Wait(ctx, task.ID, protocol.WaitRequest{TimeoutSeconds: 1})
	testutil.NoError(t, err)
	if ev.Event.Seq != note.Post.Seq || ev.Event.Type != protocol.EventBoardMessage {
		t.Fatalf("draft was not reported as progress: %+v", ev)
	}
	target := client.DiffOptions{WorkerID: a.Worker.ID}
	diff, err := h.lead.Diff(ctx, task.ID, target)
	testutil.NoError(t, err)
	if len(diff.Diffs) != 1 || !strings.Contains(diff.Diffs[0].Patch, "+draft") {
		t.Fatalf("lead cannot inspect untracked candidate: %+v", diff)
	}
	if _, err := bm.Diff(ctx, task.ID, target); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("peer could inspect a competing draft: %v", err)
	}
	testutil.NoError(t, os.WriteFile(filepath.Join(b.Worker.WorktreePath, "candidate.txt"), []byte("winner"), 0600))
	runGitInDir(t, b.Worker.WorktreePath, "add", "candidate.txt")
	runGitInDir(t, b.Worker.WorktreePath, "commit", "-m", "winner")
	d, err := bm.Submit(ctx, task.ID, protocol.SubmitRequest{AssignmentSeq: b.AssignmentPost.Seq, Summary: "winner"})
	testutil.NoError(t, err)
	_, err = h.lead.Verdict(ctx, task.ID, protocol.VerdictRequest{DeliverySeq: d.Post.Seq, Result: protocol.VerdictPass, Summary: "approved"})
	testutil.NoError(t, err)
	_, err = h.lead.StopWorker(ctx, task.ID, a.Worker.ID, protocol.StopWorkerRequest{})
	testutil.NoError(t, err)
	options := protocol.VerdictRequest{AssignmentSeq: b.AssignmentPost.Seq, Result: protocol.VerdictDiscard, Summary: "discard draft"}
	if _, err = h.lead.Verdict(ctx, task.ID, options); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("discarded submitted work by assignment: %v", err)
	}
	options.AssignmentSeq = a.AssignmentPost.Seq
	if _, err = bm.Verdict(ctx, task.ID, options); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("peer discarded draft: %v", err)
	}
	_, err = h.lead.Verdict(ctx, task.ID, options)
	testutil.NoError(t, err)
	_, err = h.lead.CompleteTask(ctx, task.ID, protocol.CompleteTaskRequest{})
	testutil.NoError(t, err)
	content, err := os.ReadFile(filepath.Join(a.Worker.WorktreePath, "candidate.txt"))
	testutil.NoError(t, err)
	if string(content) != "draft" || runGitInDir(t, a.Worker.WorktreePath, "rev-parse", "HEAD") != a.Worker.BaseSHA {
		t.Fatal("draft changed or committed by discard")
	}
}

func TestMixedDiscardRevokesCodeMerge(t *testing.T) {
	h := newHarness(t, nil)
	h.initGit()
	ctx := t.Context()
	task := h.createTask(protocol.CreateTaskRequest{Title: "Mixed group discard", WorktreeMode: protocol.WorktreeOn})
	a, am, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "a", InitialAssignment: protocol.AssignmentReview})
	h.waitAllIdle(task.ID)
	report, err := am.Submit(ctx, task.ID, protocol.SubmitRequest{AssignmentSeq: a.AssignmentPost.Seq, Summary: "preliminary review"})
	testutil.NoError(t, err)
	_, err = h.lead.Verdict(ctx, task.ID, protocol.VerdictRequest{DeliverySeq: report.Post.Seq, Result: protocol.VerdictPass, Summary: "accepted report"})
	testutil.NoError(t, err)
	p, err := h.lead.PostMessage(ctx, task.ID, protocol.PostMessageRequest{Kind: protocol.PostAssignment, AssignmentType: protocol.AssignmentImplementation, Recipients: []string{a.Worker.ID}, Body: "implement"})
	testutil.NoError(t, err)
	h.waitIdle(task.ID, a.Worker.Name, p.Post.Seq)
	testutil.NoError(t, os.WriteFile(filepath.Join(a.Worker.WorktreePath, "candidate.txt"), []byte("discarded"), 0600))
	runGitInDir(t, a.Worker.WorktreePath, "add", "candidate.txt")
	runGitInDir(t, a.Worker.WorktreePath, "commit", "-m", "candidate")
	d, err := am.Submit(ctx, task.ID, protocol.SubmitRequest{AssignmentSeq: p.Post.Seq, Summary: "implementation"})
	testutil.NoError(t, err)
	_, err = h.lead.Verdict(ctx, task.ID, protocol.VerdictRequest{DeliverySeq: d.Post.Seq, Result: protocol.VerdictPass, Summary: "approved"})
	testutil.NoError(t, err)
	_, err = h.lead.Verdict(ctx, task.ID, protocol.VerdictRequest{DeliverySeqs: []int64{report.Post.Seq, d.Post.Seq}, Result: protocol.VerdictDiscard, Summary: "discard"})
	testutil.NoError(t, err)
	res, err := h.lead.Merge(ctx, task.ID, protocol.MergeRequest{UserAuthorized: true, ExpectedSHA: d.RefSHA, TargetBranch: "main", WorkerID: a.Worker.ID})
	if !protocol.IsCode(err, protocol.ErrSHADrift) || runGitInDir(t, h.repo, "rev-parse", "HEAD") != a.Worker.BaseSHA {
		t.Fatalf("discarded implementation could merge: %+v %v", res, err)
	}
}
