package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/store"
	"github.com/stillpluto/swarx/internal/swarm"
	"github.com/stillpluto/swarx/internal/testutil"
	"github.com/stillpluto/swarx/internal/worktree"
)

// Pause after real Git returns, before the coordinator persists the result.
type observedMerge struct {
	swarm.WorktreeManager
	calls    atomic.Int32
	returned chan struct{}
	resume   chan struct{}
}

func (m *observedMerge) configure(cfg *Config) {
	m.WorktreeManager = NewWorktreeManager(worktree.WithStateDir(cfg.StateDir))
	cfg.Worktree = m
}

func (m *observedMerge) Merge(ctx context.Context, root string, opts swarm.WorktreeMergeOptions) (swarm.WorktreeMergeResult, error) {
	m.calls.Add(1)
	result, err := m.WorktreeManager.Merge(ctx, root, opts)
	if m.returned != nil {
		close(m.returned)
		select {
		case <-m.resume:
		case <-ctx.Done():
			return result, ctx.Err()
		}
	}
	return result, err
}

func TestCancelAndMergeOrder(t *testing.T) {
	for _, order := range []string{"cancel-first", "merge-first", "paused-merge"} {
		t.Run(order, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			m := &observedMerge{}
			if order != "cancel-first" {
				m.returned, m.resume = make(chan struct{}), make(chan struct{})
			}
			h := newHarness(t, m.configure)
			h.initGit()
			id := h.createTask(protocol.CreateTaskRequest{Title: "Coordinate merge", WorktreeMode: protocol.WorktreeOn}).ID
			writer, author, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "writer"})
			h.waitAllIdle(id)
			wt := writer.Worker.WorktreePath
			h.writeFile(filepath.Join(wt, "result.txt"), "verified")
			runGitInDir(t, wt, "add", "result.txt")
			runGitInDir(t, wt, "commit", "-m", "verified")
			sha := runGitInDir(t, wt, "rev-parse", "HEAD")
			d, err := author.Submit(ctx, id, protocol.SubmitRequest{AssignmentSeq: writer.AssignmentPost.Seq, Summary: "done"})
			testutil.NoError(t, err)
			_, err = h.lead.Verdict(ctx, id, protocol.VerdictRequest{DeliverySeq: d.Post.Seq, Result: protocol.VerdictPass, Summary: "checked"})
			testutil.NoError(t, err)
			req := protocol.MergeRequest{WorkerID: writer.Worker.ID, ExpectedSHA: sha, TargetBranch: "main", UserAuthorized: true}
			stop := protocol.CancelTaskRequest{Reason: "user cancelled"}
			wantStatus, wantSHA, wantCalls := protocol.TaskCancelled, writer.Worker.BaseSHA, int32(0)
			wantPauses := 0
			if order == "cancel-first" {
				_, err = h.lead.CancelTask(ctx, id, stop)
				testutil.NoError(t, err)
				if _, err := h.lead.Merge(ctx, id, req); !protocol.IsCode(err, protocol.ErrConflict) {
					t.Fatalf("merge after cancellation: %v", err)
				}
			} else {
				other := h.createTask(protocol.CreateTaskRequest{Title: "Unrelated task"})
				wantCalls = 1
				wantStatus, wantSHA = protocol.TaskActive, sha
				if order == "paused-merge" {
					h.writeFile("dirty.txt", "local work")
					wantStatus, wantSHA, wantPauses = protocol.TaskWaitingMerge, writer.Worker.BaseSHA, 1
				}
				done := make(chan error, 1)
				go func() {
					r, err := h.lead.Merge(ctx, id, req)
					if err == nil && (r.Merged != (wantSHA == sha) || r.TaskStatus != wantStatus) {
						err = fmt.Errorf("unexpected merge result: %+v", r)
					}
					done <- err
				}()
				select {
				case <-m.returned:
				case err := <-done:
					t.Fatalf("merge returned before reaching Git: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				_, otherErr := h.lead.CancelTask(ctx, other.ID, stop)
				_, err = h.lead.CancelTask(ctx, id, stop)
				close(m.resume)
				testutil.NoError(t, otherErr, "unrelated cancellation was blocked")
				if !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), "merge") {
					t.Errorf("cancel during merge: %v", err)
				}
				testutil.NoError(t, <-done)
			}
			h.restart(nil)
			s, err := h.lead.GetTask(ctx, id)
			testutil.NoError(t, err)
			head := runGitInDir(t, h.repo, "rev-parse", "main")
			if m.calls.Load() != wantCalls || head != wantSHA || s.Task.Status != wantStatus || len(s.WaitingMerge) != wantPauses {
				t.Fatalf("after restart: calls=%d main=%s status=%s pauses=%d", m.calls.Load(), head, s.Task.Status, len(s.WaitingMerge))
			}
		})
	}
}

func TestCombinedReviewRevalidatesOneIsolatedBranch(t *testing.T) {
	for _, kind := range []protocol.VersionKind{protocol.VersionCommit, protocol.VersionTree} {
		t.Run(string(kind), func(t *testing.T) { checkIsolatedReview(t, kind) })
	}
}

func checkIsolatedReview(t *testing.T, kind protocol.VersionKind) {
	ctx := t.Context()
	m := &observedMerge{}
	h := newHarness(t, m.configure)
	h.initGit()
	id := h.createTask(protocol.CreateTaskRequest{Title: "Recheck sequential branch deliveries", WorktreeMode: protocol.WorktreeOn}).ID
	writer, author, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "writer", Brief: "First change"})
	wt := writer.Worker.WorktreePath
	change := func(dir, file, value string) string {
		t.Helper()
		h.writeFile(filepath.Join(dir, file), value)
		if kind == protocol.VersionTree {
			ref, err := worktree.SharedTreeID(ctx, dir)
			testutil.NoError(t, err)
			return ref
		}
		runGitInDir(t, dir, "add", file)
		runGitInDir(t, dir, "commit", "-m", value)
		return runGitInDir(t, dir, "rev-parse", "HEAD")
	}
	submitAndPass := func(cli *client.Client, seq int64, ref string) protocol.SubmitResponse {
		t.Helper()
		s, err := cli.Submit(ctx, id, protocol.SubmitRequest{AssignmentSeq: seq, RefSHA: ref, Summary: "ready"})
		testutil.NoError(t, err)
		_, err = h.lead.Verdict(ctx, id, protocol.VerdictRequest{DeliverySeq: s.Post.Seq, Result: protocol.VerdictPass, Summary: "checked"})
		testutil.NoError(t, err)
		return *s
	}
	h.waitAllIdle(id)
	v1 := change(wt, "first.txt", "first")
	a := submitAndPass(author, writer.AssignmentPost.Seq, v1)
	extra, err := h.lead.PostMessage(ctx, id, protocol.PostMessageRequest{Kind: protocol.PostAssignment, AssignmentType: protocol.AssignmentImplementation,
		Recipients: []string{writer.Worker.ID}, Body: "Second change"})
	testutil.NoError(t, err)
	h.waitIdle(id, writer.Worker.Name, extra.Post.Seq)
	v2 := change(wt, "second.txt", "second")
	b := submitAndPass(author, extra.Post.Seq, v2)
	if v1 == v2 || (kind == protocol.VersionCommit && runGitInDir(t, wt, "rev-parse", "HEAD^") != v1) || a.Delivery.AssignmentSeq == b.Delivery.AssignmentSeq || a.Delivery.VersionKind != kind || b.Delivery.VersionKind != kind {
		t.Fatal("test requires distinct assignments at consecutive revisions in one isolated branch")
	}
	snap, err := h.lead.GetTask(ctx, id)
	testutil.NoError(t, err)
	if snap.Verification != "mixed" {
		t.Fatalf("different verified revisions were reported as %q", snap.Verification)
	}
	oldNumber := fmt.Sprintf("#%d", a.Post.Seq)
	if !strings.Contains(snap.NextAction, oldNumber) && !(strings.Contains(snap.NextAction, "covered_submits") && strings.Contains(snap.NextAction, fmt.Sprint(a.Post.Seq))) {
		t.Errorf("status hides the delivery requiring revalidation: %q", snap.NextAction)
	}
	if _, err := h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("completion ignored an earlier verified commit: %v", err)
	}
	merge := protocol.MergeRequest{WorkerID: writer.Worker.ID, ExpectedSHA: v2, TargetBranch: "main", UserAuthorized: true}
	if kind == protocol.VersionCommit {
		if _, err := h.lead.Merge(ctx, id, merge); !protocol.IsCode(err, protocol.ErrSHADrift) || !strings.Contains(err.Error(), oldNumber) || m.calls.Load() != 0 {
			t.Fatalf("mixed revisions reached merge: calls=%d mainAtV2=%t err=%v", m.calls.Load(), runGitInDir(t, h.repo, "rev-parse", "main") == v2, err)
		}
	}

	// Discarding just the earlier verdict would hide the mixed versions
	// while keeping both changes on the same branch.
	if _, err := h.lead.Verdict(ctx, id, protocol.VerdictRequest{DeliverySeq: a.Post.Seq, Result: protocol.VerdictDiscard, Summary: "keep latest"}); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("partial discard bypassed combined verification: %v", err)
	}
	if _, err := h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("failed discard changed the required verification: %v", err)
	}

	check, verifier, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "check", Role: protocol.RoleVerifier, Worktree: protocol.WorktreeOff})
	other, otherAuthor, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "other"})
	shared, sharedAuthor, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "shared", Worktree: protocol.WorktreeOff})
	h.waitAllIdle(id)
	otherRef := change(other.Worker.WorktreePath, "other.txt", "other")
	c := submitAndPass(otherAuthor, other.AssignmentPost.Seq, otherRef)
	h.writeFile("shared.txt", "shared")
	d := submitAndPass(sharedAuthor, shared.AssignmentPost.Seq, "")
	if check.Worker.WorkspaceScope() != protocol.WorktreeShared || c.Delivery.BranchName == a.Delivery.BranchName || c.Delivery.VersionKind != kind || d.Delivery.VersionKind != protocol.VersionTree {
		t.Fatal("mixed verification fixtures must include another branch and a shared tree")
	}
	request := protocol.PostMessageRequest{Kind: protocol.PostAssignment, AssignmentType: protocol.AssignmentReview,
		Recipients: []string{check.Worker.ID}, Body: "Verify both changes"}
	for _, mixed := range []int64{c.Post.Seq, d.Post.Seq} {
		request.CoveredSubmits = []int64{a.Post.Seq, mixed}
		if _, err := h.lead.PostMessage(ctx, id, request); !protocol.IsCode(err, protocol.ErrConflict) {
			t.Fatalf("mixed verification across deliveries #%d and #%d was accepted: %v", a.Post.Seq, mixed, err)
		}
	}
	request.CoveredSubmits = []int64{a.Post.Seq, b.Post.Seq}
	review, err := h.lead.PostMessage(ctx, id, request)
	testutil.NoError(t, err)
	if review.Post.RefSHA != v2 || review.Post.MetaString("worktree_path") != wt {
		t.Fatalf("review did not anchor the author's worktree at %s: %+v", v2, review.Post)
	}
	h.waitIdle(id, check.Worker.Name, review.Post.Seq)
	verdict := protocol.VerdictRequest{ReviewAssignmentSeq: review.Post.Seq, DeliverySeqs: request.CoveredSubmits, Result: protocol.VerdictPass, Summary: "both changes checked"}
	h.writeFile(filepath.Join(wt, "second.txt"), "dirty")
	if _, err := verifier.Verdict(ctx, id, verdict); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("review accepted changes to the assigned worktree: %v", err)
	}
	h.writeFile(filepath.Join(wt, "second.txt"), "second")
	_, err = verifier.Verdict(ctx, id, verdict)
	testutil.NoError(t, err)
	h.waitAllIdle(id)
	snap, err = h.lead.GetTask(ctx, id)
	testutil.NoError(t, err)
	wantRefs := map[int64]string{a.Post.Seq: v1, b.Post.Seq: v2}
	for _, delivery := range snap.Deliveries {
		if want, ok := wantRefs[delivery.Seq]; ok {
			if delivery.VersionRef != want || delivery.VerifiedRef != v2 || delivery.Status != protocol.DeliveryPass {
				t.Fatalf("revalidation changed the original version or failed to verify the latest revision: %+v", delivery)
			}
			delete(wantRefs, delivery.Seq)
		}
	}
	if len(wantRefs) != 0 || !strings.Contains(snap.NextAction, "complete the task") {
		t.Fatalf("missing revalidated deliveries or completion guidance: missing=%v next_action=%q", wantRefs, snap.NextAction)
	}
	if kind == protocol.VersionCommit {
		recheck, err := h.lead.PostMessage(ctx, id, request)
		testutil.NoError(t, err)
		if _, err := h.lead.Merge(ctx, id, merge); !protocol.IsCode(err, protocol.ErrConflict) || m.calls.Load() != 0 {
			t.Fatalf("merge during recheck: calls=%d err=%v", m.calls.Load(), err)
		}
		verdict.ReviewAssignmentSeq = recheck.Post.Seq
		_, err = verifier.Verdict(ctx, id, verdict)
		testutil.NoError(t, err)
		h.waitAllIdle(id)
	}
	done, err := h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{})
	testutil.NoError(t, err)
	if done.Status != protocol.TaskCompleted {
		t.Fatalf("task not completed: %s", done.Status)
	}
	if kind == protocol.VersionCommit {
		testutil.NoError(t, os.Remove(filepath.Join(h.repo, "shared.txt")))
		result, err := h.lead.Merge(ctx, id, merge)
		testutil.NoError(t, err)
		if !result.Merged || m.calls.Load() != 1 || runGitInDir(t, h.repo, "rev-parse", "main") != v2 {
			t.Fatalf("rechecked commit was not merged: %+v", result)
		}
	}
}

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
	t.Run("retry after pause", func(t *testing.T) { checkMergeRetry(t, false) })
	t.Run("interrupted after fast-forward", func(t *testing.T) { checkMergeRetry(t, true) })
}

func checkMergeRetry(t *testing.T, interrupted bool) {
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
	draft, err := author.Submit(ctx, task.ID, req)
	testutil.NoError(t, err)
	if draft.Delivery.VersionKind != protocol.VersionTree || draft.Delivery.WorktreePath != wt {
		t.Fatalf("draft anchored outside isolated checkout: %+v", draft.Delivery)
	}
	_, err = h.lead.Verdict(ctx, task.ID, protocol.VerdictRequest{DeliverySeq: draft.Post.Seq, Result: protocol.VerdictPass, Summary: "checked draft"})
	testutil.NoError(t, err)
	if _, err = h.lead.Merge(ctx, task.ID, protocol.MergeRequest{WorkerID: w.Worker.ID, TargetBranch: "main", ExpectedSHA: draft.RefSHA, UserAuthorized: true}); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("a verified tree cannot be merged: %v", err)
	}
	write("changed")
	if _, err = h.lead.CompleteTask(ctx, task.ID, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("draft changed after verification: %v", err)
	}
	write("first")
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
	if interrupted {
		// Git moved main but the process stopped before clearing the pause.
		runGitInDir(t, h.repo, "merge", "--ff-only", v2)
		h.restart(nil)
	}
	trace := filepath.Join(t.TempDir(), "git-trace")
	t.Setenv("GIT_TRACE", trace)
	done, err := h.lead.Merge(ctx, task.ID, merge)
	testutil.NoError(t, err)
	log, err := os.ReadFile(trace)
	testutil.NoError(t, err)
	if ranMerge := strings.Contains(string(log), "git merge --ff-only"); ranMerge == interrupted {
		t.Fatalf("interrupted=%t, retry invoked git merge=%t", interrupted, ranMerge)
	}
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
	note, err := am.PostMessage(ctx, task.ID, protocol.PostMessageRequest{Recipients: []string{protocol.MemberLead}, Body: "Draft ready for comparison: candidate.txt"})
	testutil.NoError(t, err)
	since := note.Post.Seq - 1
	ev, err := h.lead.Wait(ctx, task.ID, protocol.WaitRequest{SinceSeq: &since, TimeoutSeconds: 1})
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

func TestLeadCompletionDoesNotVerifyOrAuthorizeMerge(t *testing.T) {
	h := newHarness(t, nil)
	h.initGit()
	ctx := t.Context()
	id := h.createTask(protocol.CreateTaskRequest{Title: "Collect patch and report", WorktreeMode: protocol.WorktreeOn}).ID
	writer, author, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "writer"})
	_, reader, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "reader", InitialAssignment: protocol.AssignmentReview})
	h.waitAllIdle(id)
	dir := writer.Worker.WorktreePath
	h.writeFile(filepath.Join(dir, "patch.txt"), "change")
	runGitInDir(t, dir, "add", "patch.txt")
	runGitInDir(t, dir, "commit", "-m", "draft")
	d, err := author.Submit(ctx, id, protocol.SubmitRequest{Summary: "implementation"})
	testutil.NoError(t, err)
	r, err := reader.Submit(ctx, id, protocol.SubmitRequest{Summary: "report"})
	testutil.NoError(t, err)
	_, err = h.lead.Verdict(ctx, id, protocol.VerdictRequest{DeliverySeq: r.Post.Seq, Result: protocol.VerdictPass, Summary: "read report"})
	testutil.NoError(t, err)
	done, err := h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{})
	testutil.NoError(t, err)
	if done.Status != protocol.TaskCompleted {
		t.Fatalf("expected completion without a code verdict: %s", done.Status)
	}
	h.restart(nil)
	snap, err := h.lead.GetTask(ctx, id)
	testutil.NoError(t, err)
	if snap.Verification != "mixed" || len(snap.Deliveries) != 2 || snap.Deliveries[0].Status != protocol.DeliveryUnverified ||
		snap.Deliveries[0].VerifiedRef != "" || snap.Deliveries[1].Status != protocol.DeliveryPass {
		t.Fatalf("incorrect verdicts after restart: %+v", snap.Deliveries)
	}
	_, err = h.lead.Merge(ctx, id, protocol.MergeRequest{WorkerID: writer.Worker.ID, UserAuthorized: true, TargetBranch: "main", ExpectedSHA: d.RefSHA})
	if !protocol.IsCode(err, protocol.ErrSHADrift) || runGitInDir(t, h.repo, "rev-parse", "HEAD") != writer.Worker.BaseSHA {
		t.Fatalf("unverified code became mergeable: %v", err)
	}
}
