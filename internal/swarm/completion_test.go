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

func TestCompleteTaskWaitsForInFlightVerification(t *testing.T) {
	ctx := context.Background()
	promptStarted := make(chan struct{})
	releaseReport := make(chan struct{})
	reportResult := make(chan error, 1)
	var coord *Coordinator
	var submission protocol.SubmitResponse
	runtime := scriptedRuntime(func(_ context.Context, cfg SessionConfig) (WorkerSession, error) {
		session := &scriptedSession{id: "session-" + cfg.WorkerID}
		if cfg.WorkerName == "qa" {
			session.onPrompt = func(ctx context.Context, text string, _ *scriptedSession) (TurnResult, error) {
				if !strings.Contains(text, "send for review after initial turn") {
					return TurnResult{StopReason: "end_turn"}, nil
				}
				close(promptStarted)
				select {
				case <-releaseReport:
				case <-ctx.Done():
					return TurnResult{}, ctx.Err()
				}
				_, err := coord.Verdict(ctx, cfg.TaskID, protocol.VerdictRequest{
					ActorID: cfg.WorkerID, RefSHA: submission.RefSHA,
					DeliverySeq: submission.Post.Seq, Result: protocol.VerdictPass, Summary: "reproduced and checked",
				})
				reportResult <- err
				return TurnResult{StopReason: "end_turn"}, err
			}
		}
		return session, nil
	})
	coord, repoDir, _ := newTestCoordinator(t, runtime, nil, -1)
	created := mustCreateTask(t, ctx, coord, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Preserve final report", Goal: "Close after verification", LeadAgent: protocol.AgentAntigravity,
	})
	taskID := created.Task.ID
	spawn := func(name string, role protocol.WorkerRole) protocol.Worker {
		t.Helper()
		result := mustSpawnWorker(t, ctx, coord, taskID, protocol.SpawnWorkerRequest{Name: name, Role: role, ProfileID: "self", Brief: "initial turn"})
		return result.Worker
	}
	fixer := spawn("fixer", protocol.RoleFixer)
	qa := spawn("qa", protocol.RoleVerifier)
	workersIdle := func() bool {
		fix, _ := coord.Store().GetWorker(ctx, fixer.ID)
		review, _ := coord.Store().GetWorker(ctx, qa.ID)
		return fix.Status == protocol.WorkerIdle && review.Status == protocol.WorkerIdle
	}
	waitUntil(t, 2*time.Second, "initial turns returned to idle", workersIdle)

	submission = mustSubmit(t, ctx, coord, taskID, protocol.SubmitRequest{WorkerID: fixer.ID, Verifiers: []string{qa.ID}, Summary: "send for review after initial turn"})
	select {
	case <-promptStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("QA did not start reviewing the submission")
	}

	_, err := coord.CompleteTask(ctx, taskID, protocol.CompleteTaskRequest{})
	if !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("completion should wait for verifier: %v", err)
	}
	snap := mustGetTaskSnapshot(t, ctx, coord, taskID)
	if len(snap.Deliveries) != 1 || snap.Deliveries[0].VerifierID != qa.ID || snap.Deliveries[0].Seq != submission.Post.Seq || snap.Deliveries[0].Status != protocol.DeliveryPending {
		t.Fatalf("wrong pending delivery: %+v", snap.Deliveries)
	}
	close(releaseReport)
	select {
	case err := <-reportResult:
		testutil.NoError(t, err, "in-flight report could not finish")
	case <-time.After(2 * time.Second):
		t.Fatal("completion interrupted the in-flight verification")
	}
	waitUntil(t, 2*time.Second, "review turn returned to idle", workersIdle)
	completed, err := coord.CompleteTask(ctx, taskID, protocol.CompleteTaskRequest{})
	if err != nil || completed.Status != protocol.TaskCompleted {
		t.Fatalf("complete after report: %+v (%v)", completed, err)
	}
	board, err := coord.ReadBoard(ctx, taskID, "", submission.Post.Seq, 0, nil)
	posts := board.Posts
	if err != nil || len(posts) != 2 || posts[0].Kind != protocol.PostVerdict || posts[1].Kind != protocol.PostTaskCompleted {
		t.Fatalf("expected the persisted verdict to precede completion, got %+v (%v)", posts, err)
	}
	workers, err := coord.Store().ListWorkers(ctx, taskID)
	if err != nil || len(workers) != 2 {
		t.Fatalf("list workers: %+v (%v)", workers, err)
	}
	for _, worker := range workers {
		if worker.Status != protocol.WorkerStopped || worker.LastError != "" {
			t.Fatalf("ordinary task completion was recorded as an error: %+v", worker)
		}
	}
}

func TestLegacyTaskEachAssignmentBlocksUntilExplicitVerdict(t *testing.T) {
	ctx := t.Context()
	c, repo, _ := newTestCoordinator(t, nil, nil, -1)
	// A task persisted before lead completion was introduced.
	ws, err := c.Store().EnsureWorkspace(ctx, repo)
	testutil.NoError(t, err)
	legacy, err := c.Store().CreateTask(ctx, protocol.Task{WorkspaceID: ws.ID, Title: "review", LeadAgent: "agy"})
	testutil.NoError(t, err)
	id := legacy.ID
	worker := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "reviewer", ProfileID: "self", InitialAssignment: protocol.AssignmentReview})
	first := mustSubmit(t, ctx, c, id, protocol.SubmitRequest{WorkerID: worker.Worker.ID, Summary: "first"})
	second := postHandoffAssignment(t, c, worker.Worker, protocol.AssignmentReview, "check another module")
	if _, err := c.Submit(ctx, id, protocol.SubmitRequest{WorkerID: worker.Worker.ID, Summary: "ambiguous"}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("ambiguous delivery: %v", err)
	}
	next := mustSubmit(t, ctx, c, id, protocol.SubmitRequest{WorkerID: worker.Worker.ID, AssignmentSeq: second.Seq, Summary: "second"})
	_, err = c.Verdict(ctx, id, protocol.VerdictRequest{DeliverySeq: next.Post.Seq, Result: protocol.VerdictPass, Summary: "reviewed second"})
	testutil.NoError(t, err)
	if _, err := c.CompleteTask(ctx, id, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), fmt.Sprintf("#%d", first.Post.Seq)) {
		t.Fatalf("missing unresolved first report: %v", err)
	}
	_, err = c.Verdict(ctx, id, protocol.VerdictRequest{DeliverySeq: first.Post.Seq, Result: protocol.VerdictDiscard, Summary: "no longer needed"})
	testutil.NoError(t, err)
	_, err = c.CompleteTask(ctx, id, protocol.CompleteTaskRequest{})
	testutil.NoError(t, err)
}

func TestReopenIsolatesSameNameAcrossRestart(t *testing.T) {
	ctx := t.Context()
	c, repo, _ := newTestCoordinator(t, nil, nil, -1)
	req := protocol.CreateTaskRequest{WorkspacePath: repo, Title: "review", LeadAgent: "agy", Isolated: true}
	id := mustCreateTask(t, ctx, c, req).Task.ID
	worker := protocol.SpawnWorkerRequest{Name: "reviewer", ProfileID: "self", InitialAssignment: protocol.AssignmentReview, Brief: "round one"}
	old := mustSpawnWorker(t, ctx, c, id, worker)
	token, ok := c.WorkerToken(old.Worker.ID)
	if !ok || !c.ValidateWorkerToken(old.Worker.ID, token) {
		t.Fatal("worker grant missing before close")
	}
	first := mustSubmit(t, ctx, c, id, protocol.SubmitRequest{WorkerID: old.Worker.ID, Summary: "private report"})
	_, err := c.Verdict(ctx, id, protocol.VerdictRequest{DeliverySeq: first.Post.Seq, Result: protocol.VerdictPass, Summary: "checked"})
	testutil.NoError(t, err)
	_, err = c.CompleteTask(ctx, id, protocol.CompleteTaskRequest{})
	testutil.NoError(t, err)
	req.ReuseTaskID = id
	if _, err := c.CreateTask(ctx, req); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("implicit reopen: %v", err)
	}
	req.Reopen = true
	round := mustCreateTask(t, ctx, c, req).Task
	if round.ID != id || round.Round != 2 || !round.Isolated {
		t.Fatalf("bad round: %+v", round)
	}
	worker.Brief = "round two"
	fresh := mustSpawnWorker(t, ctx, c, id, worker)
	if fresh.Worker.ID == old.Worker.ID || c.ValidateWorkerToken(fresh.Worker.ID, token) {
		t.Fatal("old grant transferred to a new worker")
	}
	if _, err := c.RetryWorker(ctx, id, old.Worker.ID, protocol.RetryWorkerRequest{}); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("stale retry: %v", err)
	}
	db := c.Store().Path()
	freshToken, ok := c.WorkerToken(fresh.Worker.ID)
	if !ok || !c.ValidateWorkerToken(fresh.Worker.ID, freshToken) {
		t.Fatal("expected a valid grant before daemon restart")
	}
	testutil.NoError(t, c.Close())
	c = openStoredTestCoordinator(t, ctx, db, Config{MonitorInterval: -1})
	if c.ValidateWorkerToken(fresh.Worker.ID, freshToken) {
		t.Fatal("restart retained stale credentials")
	}
	snap := mustGetTaskSnapshot(t, ctx, c, id)
	if len(snap.Workers) != 1 || snap.Workers[0].ID != fresh.Worker.ID || snap.Workers[0].Status != protocol.WorkerStopped || len(snap.Deliveries) != 0 || len(snap.Assignments) != 1 || snap.Assignments[0].Body != "round two" {
		t.Fatalf("wrong round snapshot: %+v", snap)
	}
	for _, seqs := range [][]int64{nil, {first.Post.Seq, fresh.AssignmentPost.Seq}} {
		board, err := c.ReadBoard(ctx, id, fresh.Worker.ID, 0, 0, seqs)
		testutil.NoError(t, err)
		for _, p := range board.Posts {
			if p.Round != 2 {
				t.Fatalf("leaked historic post: %+v", p)
			}
		}
		if len(board.Posts) == 0 || board.Posts[len(board.Posts)-1].Body != "round two" {
			t.Fatal("lost new assignment")
		}
	}
	history, err := c.ReadBoard(ctx, id, protocol.MemberLead, 0, 0, []int64{first.Post.Seq})
	testutil.NoError(t, err)
	if len(history.Posts) != 1 || history.Posts[0].Body != "private report" {
		t.Fatal("missing explicit lead history")
	}
}

func TestIsolatedBranchRecheckOnlyExposesAssignedDiffWhilePending(t *testing.T) {
	ctx := t.Context()
	wt := newStubWorktree()
	c, repo, _ := newTestCoordinator(t, nil, wt, -1)
	id := mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Private candidates", LeadAgent: "codex", Isolated: true, WorktreeMode: protocol.WorktreeOn}).Task.ID
	check := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "check", ProfileID: "self", Role: protocol.RoleVerifier}).Worker
	peer := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "peer", ProfileID: "self", Role: protocol.RoleVerifier}).Worker
	writer := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "writer", ProfileID: "self", Verifier: check.Name}).Worker
	var seqs []int64
	for _, rev := range []string{"first", "second"} {
		if len(seqs) > 0 {
			postHandoffAssignment(t, c, writer, protocol.AssignmentImplementation, "second change")
		}
		wt.headByWorker[writer.Name] = rev
		d := mustSubmit(t, ctx, c, id, protocol.SubmitRequest{WorkerID: writer.ID, Summary: rev})
		_, err := c.Verdict(ctx, id, protocol.VerdictRequest{ActorID: check.ID, DeliverySeq: d.Post.Seq, Result: protocol.VerdictPass, Summary: "checked"})
		testutil.NoError(t, err)
		seqs = append(seqs, d.Post.Seq)
	}
	req := protocol.PostMessageRequest{Kind: protocol.PostAssignment, AssignmentType: protocol.AssignmentReview, Body: "Recheck both", CoveredSubmits: seqs, Recipients: []string{peer.Name}}
	if _, err := c.PostMessage(ctx, id, req); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("unpaired review: %v", err)
	}
	req.Recipients = []string{check.Name}
	wt.headByWorker[writer.Name] = "unsubmitted"
	if _, err := c.PostMessage(ctx, id, req); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("review on an unsubmitted commit: %v", err)
	}
	wt.headByWorker[writer.Name] = "second"
	review := mustPostMessage(t, ctx, c, id, req)
	// A mixed branch with a pending recheck must not block another candidate.
	other := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "other", ProfileID: "self", Verifier: peer.Name}).Worker
	otherDelivery := mustSubmit(t, ctx, c, id, protocol.SubmitRequest{WorkerID: other.ID, Summary: "independent candidate"})
	_, err := c.Verdict(ctx, id, protocol.VerdictRequest{ActorID: peer.ID, DeliverySeq: otherDelivery.Post.Seq, Result: protocol.VerdictPass, Summary: "checked"})
	testutil.NoError(t, err)
	merged, err := c.MergeWorker(ctx, id, protocol.MergeRequest{WorkerID: other.ID, ExpectedSHA: otherDelivery.RefSHA, TargetBranch: "main", UserAuthorized: true})
	if err != nil || !merged.Merged {
		t.Fatalf("unrelated review blocked a verified branch: %+v %v", merged, err)
	}
	if _, err := c.DiffForMember(ctx, id, peer.ID, writer.ID, ""); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("unassigned verifier got the candidate diff: %v", err)
	}
	_, err = c.DiffForMember(ctx, id, check.ID, writer.ID, "")
	testutil.NoError(t, err, "assigned verifier needs the candidate diff")
	_, err = c.Verdict(ctx, id, protocol.VerdictRequest{ActorID: check.ID, ReviewAssignmentSeq: review.Post.Seq, DeliverySeqs: seqs, Result: protocol.VerdictPass, Summary: "checked both"})
	testutil.NoError(t, err)
	if _, err := c.DiffForMember(ctx, id, check.ID, writer.ID, ""); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("completed review retained access to candidate: %v", err)
	}
}

func TestSnapshotAndWaitLeaveVersionChecksToMutations(t *testing.T) {
	ctx := t.Context()
	wt := newStubWorktree()
	c, repo, _ := newTestCoordinator(t, nil, wt, -1)
	id := mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "verify", LeadAgent: "codex", WorktreeMode: protocol.WorktreeOn}).Task.ID
	worker := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "writer", ProfileID: "self"})
	sub := mustSubmit(t, ctx, c, id, protocol.SubmitRequest{WorkerID: worker.Worker.ID, Summary: "first candidate"})
	seq := sub.Post.Seq
	for range 2 {
		board, err := c.ReadBoard(ctx, id, "", 0, 0, []int64{seq})
		if err != nil || len(board.Posts) != 1 || board.Posts[0].Body != "first candidate" {
			t.Fatalf("board: %+v %v", board, err)
		}
		s := mustGetTaskSnapshot(t, ctx, c, id)
		if s.UnreadLeadCount != 1 || s.Task.LeadWaitSeq != 0 || s.WorkerStates[0].UnverifiedSubmitSeq != seq || s.WorkerStates[0].WaitingOn != "" || s.Verification != "unverified" {
			t.Fatalf("passive read changed state: %+v", s)
		}
	}
	for _, since := range []*int64{&worker.AssignmentPost.Seq, nil} {
		ev, err := c.Wait(ctx, id, since, time.Second)
		if err != nil || ev.Type != protocol.EventReadyForLead || ev.Seq != seq {
			t.Fatalf("delivery not received: %+v %v", ev, err)
		}
	}
	if wt.anchorSeq != 1 || wt.verifyCalls != 0 {
		t.Fatal("passive read invoked Git")
	}
	if s := mustGetTaskSnapshot(t, ctx, c, id); s.UnreadLeadCount != 0 || s.Task.LeadWaitSeq != seq || s.Deliveries[0].Status != protocol.DeliveryPending {
		t.Fatalf("wait must only advance its cursor: %+v", s)
	}
	req := protocol.MergeRequest{WorkerID: worker.Worker.ID, UserAuthorized: true, TargetBranch: "main", ExpectedSHA: sub.RefSHA}
	if _, err := c.MergeWorker(ctx, id, req); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("unverified merge: %v", err)
	}
	_, err := c.Verdict(ctx, id, protocol.VerdictRequest{DeliverySeq: seq, Result: protocol.VerdictPass, Summary: "verified"})
	testutil.NoError(t, err)
	req.UserAuthorized = false
	if _, err := c.MergeWorker(ctx, id, req); !protocol.IsCode(err, protocol.ErrMergeNotAuthorized) {
		t.Fatalf("unauthorized merge: %v", err)
	}
	req.UserAuthorized = true
	wt.mergeErr = "non_fast_forward"
	merged, err := c.MergeWorker(ctx, id, req)
	if err != nil || merged.Merged || merged.TaskStatus != protocol.TaskWaitingMerge {
		t.Fatalf("failed to preserve branch: %+v %v", merged, err)
	}
	db := c.Store().Path()
	testutil.NoError(t, c.Close())
	c = openStoredTestCoordinator(t, ctx, db, Config{MonitorInterval: -1, Worktree: wt, LookPath: fakeLookPath(map[string]string{"codex": "/fake/codex", "codex-acp": "/fake/codex-acp"}), DisableGlobalConfig: true})
	snap := mustGetTaskSnapshot(t, ctx, c, id)
	if len(snap.WaitingMerge) != 1 || snap.WaitingMerge[0].HeadSHA != sub.RefSHA || snap.Task.LeadWaitSeq != seq || !strings.Contains(snap.NextAction, wt.mergeErr) {
		t.Fatalf("missing durable pending merge: %+v", snap)
	}
	event, err := c.Wait(ctx, id, nil, time.Second)
	if err != nil || event.Type != protocol.EventMergeConflict || event.Merge == nil || event.Merge.Reason != wt.mergeErr {
		t.Fatalf("missing merge pause: %+v %v", event, err)
	}
	event, err = c.Wait(ctx, id, nil, 20*time.Millisecond)
	if err != nil || event.Type != protocol.EventHeartbeat {
		t.Fatalf("duplicate event: %+v %v", event, err)
	}
	wt.headByWorker[worker.Worker.Name] = "another-version"
	if _, err := c.CompleteTask(ctx, id, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("completion ignored drift: %v", err)
	}
	_, err = c.RetryWorker(ctx, id, worker.Worker.ID, protocol.RetryWorkerRequest{})
	testutil.NoError(t, err)
	next := mustSubmit(t, ctx, c, id, protocol.SubmitRequest{WorkerID: worker.Worker.ID, AssignmentSeq: worker.AssignmentPost.Seq, Summary: "next candidate"})
	if next.RefSHA == sub.RefSHA || next.Worker.VerifiedSHA != "" || len(mustGetTaskSnapshot(t, ctx, c, id).WaitingMerge) != 0 {
		t.Fatal("replacement inherited verification or merge pause")
	}
	if _, err := c.MergeWorker(ctx, id, req); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("merged stale version: %v", err)
	}
}

func TestDiscardCannotReplaceAcceptance(t *testing.T) {
	ctx := t.Context()
	c, repo, _ := newTestCoordinator(t, nil, newStubWorktree(), -1)
	id := mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Check candidates", LeadAgent: "codex"}).Task.ID
	worker := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "candidate", ProfileID: "self", InitialAssignment: protocol.AssignmentReview})
	decide := func(seq int64, verdict protocol.VerdictResult) {
		t.Helper()
		report := mustSubmit(t, ctx, c, id, protocol.SubmitRequest{WorkerID: worker.Worker.ID, AssignmentSeq: seq, Summary: "candidate"})
		_, err := c.Verdict(ctx, id, protocol.VerdictRequest{DeliverySeq: report.Post.Seq, Result: verdict, Summary: "candidate decision"})
		testutil.NoError(t, err)
	}
	blocked := func(kind string) {
		t.Helper()
		s := mustGetTaskSnapshot(t, ctx, c, id)
		if !strings.Contains(s.NextAction, kind) {
			t.Fatalf("expected a missing %s, got %s", kind, s.NextAction)
		}
		if _, err := c.CompleteTask(ctx, id, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), s.NextAction) {
			t.Fatalf("completion after discarding %s: %v", kind, err)
		}
	}
	decide(worker.AssignmentPost.Seq, protocol.VerdictDiscard)
	blocked("delivery")
	review := postHandoffAssignment(t, c, worker.Worker, protocol.AssignmentReview, "review the options")
	decide(review.Seq, protocol.VerdictPass)
	code := postHandoffAssignment(t, c, worker.Worker, protocol.AssignmentImplementation, "implement")
	decide(code.Seq, protocol.VerdictDiscard)
	blocked("implementation")
}
