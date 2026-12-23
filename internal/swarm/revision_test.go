package swarm

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestSubmitDoesNotOverwriteEarlierAssignmentByMistake(t *testing.T) {
	ctx := t.Context()
	c, repo, _ := newTestCoordinator(t, nil, nil, -1)
	id := mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Two checks", LeadAgent: "codex"}).Task.ID
	spawn := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "qa", ProfileID: "self", InitialAssignment: protocol.AssignmentReview})
	request := protocol.SubmitRequest{WorkerID: spawn.Worker.ID, AssignmentSeq: spawn.AssignmentPost.Seq, Summary: "first check"}
	first := mustSubmit(t, ctx, c, id, request)
	second := postHandoffAssignment(t, c, spawn.Worker, protocol.AssignmentReview, "second check")
	request.Summary = "new result"
	if _, err := c.Submit(ctx, id, request); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), fmt.Sprintf("assignment_seq=%d", second.Seq)) {
		t.Fatalf("missing correction for misdirected report: %v", err)
	}
	s := mustGetTaskSnapshot(t, ctx, c, id)
	if len(s.Deliveries) != 1 || s.Deliveries[0].Status != protocol.DeliveryPending || s.LatestBoardSeq != second.Seq {
		t.Fatal("rejected submission superseded the old report or added a post")
	}
	request.PreviousDeliverySeq = first.Post.Seq
	mustSubmit(t, ctx, c, id, request)
	if _, err := c.Submit(ctx, id, request); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("replaced a newer report with a stale confirmation: %v", err)
	}
	mustSubmit(t, ctx, c, id, protocol.SubmitRequest{WorkerID: spawn.Worker.ID, AssignmentSeq: second.Seq, Summary: "second check"})
}

func TestRevisionReopensVerifiedAssignment(t *testing.T) {
	ctx := t.Context()
	wt := newStubWorktree()
	c, repo, _ := newTestCoordinator(t, nil, wt, -1)
	id := mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Revise changes", LeadAgent: "codex", WorktreeMode: protocol.WorktreeOn}).Task.ID
	w := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "writer", ProfileID: "self", Brief: "Original requirements"})
	assignment := w.AssignmentPost.Seq
	submit := func(summary string, revision int64) protocol.SubmitResponse {
		return mustSubmit(t, ctx, c, id, protocol.SubmitRequest{WorkerID: w.Worker.ID, AssignmentSeq: assignment, RevisionSeq: revision, Summary: summary})
	}
	pass := func(seq int64) error {
		_, err := c.Verdict(ctx, id, protocol.VerdictRequest{DeliverySeq: seq, Result: protocol.VerdictPass, Summary: "Verified"})
		return err
	}
	first := submit("Original changes", 0)
	testutil.NoError(t, pass(first.Post.Seq))
	merge := protocol.MergeRequest{WorkerID: w.Worker.ID, ExpectedSHA: first.RefSHA, TargetBranch: "main", UserAuthorized: true}
	wt.mergeErr = "non_fast_forward"
	paused, err := c.MergeWorker(ctx, id, merge)
	testutil.NoError(t, err)
	if paused.TaskStatus != protocol.TaskWaitingMerge {
		t.Fatalf("expected paused merge, got %+v", paused)
	}

	revision := mustPostMessage(t, ctx, c, id, protocol.PostMessageRequest{Kind: protocol.PostRevision, AssignmentSeq: assignment, Body: "Handle empty input too"})
	if !slices.Equal(revision.Post.Recipients, []string{w.Worker.Name}) || revision.Post.MetaInt64("assignment_seq") != assignment {
		t.Fatalf("revision lost original assignment: %+v", revision.Post)
	}
	snap := mustGetTaskSnapshot(t, ctx, c, id)
	if len(snap.Assignments) != 1 || snap.Assignments[0].Seq != assignment || snap.Assignments[0].Body != w.AssignmentPost.Body ||
		snap.Assignments[0].LatestSubmit != 0 || snap.Assignments[0].Status != protocol.DeliveryPending {
		t.Fatalf("revision did not reopen the original assignment: %+v", snap.Assignments)
	}
	if len(snap.Deliveries) != 1 || snap.Deliveries[0].Status != protocol.DeliverySuperseded || snap.Deliveries[0].VerdictSeq == 0 ||
		snap.Workers[0].VerifiedSHA != "" || len(snap.WaitingMerge) != 0 {
		t.Fatalf("obsolete delivery or merge evidence remains active: %+v", snap)
	}
	if snap.Task.Status == protocol.TaskWaitingMerge || !strings.Contains(snap.NextAction, fmt.Sprintf("assignment #%d", assignment)) {
		t.Fatalf("revision did not restore work to the original assignment: %+v", snap)
	}
	if err := pass(first.Post.Seq); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("old verdict accepted: %v", err)
	}
	if _, err := c.MergeWorker(ctx, id, merge); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("old merge accepted: %v", err)
	}
	if _, err := c.CompleteTask(ctx, id, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("revised assignment completed prematurely: %v", err)
	}
	wt.headByWorker[w.Worker.Name] = "revised-version"
	next := submit("Handled empty input", revision.Post.Seq)
	if next.RefSHA == first.RefSHA || next.Post.Seq == first.Post.Seq || next.Delivery.AssignmentSeq != assignment {
		t.Fatalf("replacement did not keep assignment and change delivery: %+v", next)
	}
	testutil.NoError(t, pass(next.Post.Seq))
	wt.mergeErr = ""
	merge.ExpectedSHA = next.RefSHA
	merged, err := c.MergeWorker(ctx, id, merge)
	testutil.NoError(t, err)
	if !merged.Merged || merged.MergedSHA != next.RefSHA {
		t.Fatalf("freshly verified version did not merge: %+v", merged)
	}
	_, err = c.CompleteTask(ctx, id, protocol.CompleteTaskRequest{})
	testutil.NoError(t, err)
	board, err := c.ReadBoard(ctx, id, protocol.MemberLead, 0, 0, []int64{assignment, first.Post.Seq, revision.Post.Seq, next.Post.Seq})
	testutil.NoError(t, err)
	if len(board.Posts) != 4 || board.Posts[0].Body != w.AssignmentPost.Body || board.Posts[2].Body != revision.Post.Body {
		t.Fatalf("lost revision history: %+v", board.Posts)
	}
}

func TestRevisionRejectsCombinedReviewAndInvalidatesPendingCheck(t *testing.T) {
	ctx := t.Context()
	wt := newStubWorktree()
	c, repo, _ := newTestCoordinator(t, nil, wt, -1)
	id := mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Paired review", LeadAgent: "codex", WorktreeMode: protocol.WorktreeOn, Isolated: true}).Task.ID
	qa := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "qa", ProfileID: "self", Role: protocol.RoleVerifier}).Worker
	w := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "writer", ProfileID: "self", Verifier: qa.Name})
	first := mustSubmit(t, ctx, c, id, protocol.SubmitRequest{WorkerID: w.Worker.ID, Summary: "Part one"})
	_, err := c.Verdict(ctx, id, protocol.VerdictRequest{ActorID: qa.ID, DeliverySeq: first.Post.Seq, Result: protocol.VerdictPass, Summary: "Checked part one"})
	testutil.NoError(t, err)
	nextAssignment := postHandoffAssignment(t, c, w.Worker, protocol.AssignmentImplementation, "Part two")
	wt.headByWorker[w.Worker.Name] = "version-two"
	second := mustSubmit(t, ctx, c, id, protocol.SubmitRequest{WorkerID: w.Worker.ID, AssignmentSeq: nextAssignment.Seq, Summary: "Part two"})
	seqs := []int64{first.Post.Seq, second.Post.Seq}
	review := mustPostMessage(t, ctx, c, id, protocol.PostMessageRequest{Kind: protocol.PostAssignment, AssignmentType: protocol.AssignmentReview,
		Recipients: []string{qa.Name}, CoveredSubmits: seqs, Body: "Check together"})
	revision := protocol.PostMessageRequest{Kind: protocol.PostRevision, AssignmentSeq: review.Post.Seq, Body: "Please revise"}
	if _, err := c.PostMessage(ctx, id, revision); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("combined review was reopened: %v", err)
	}
	revision.AssignmentSeq = w.AssignmentPost.Seq
	mustPostMessage(t, ctx, c, id, revision)
	if _, err := c.Verdict(ctx, id, protocol.VerdictRequest{ActorID: qa.ID, ReviewAssignmentSeq: review.Post.Seq, DeliverySeqs: seqs, Result: protocol.VerdictPass, Summary: "Stale check"}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("stale combined review accepted: %v", err)
	}
	_, err = c.Verdict(ctx, id, protocol.VerdictRequest{ActorID: qa.ID, DeliverySeq: second.Post.Seq, Result: protocol.VerdictPass, Summary: "Checked part two"})
	testutil.NoError(t, err)
	// Passing a different assignment on the same checkout must not restore a
	// mergeable SHA while part one is waiting for its replacement delivery.
	if _, err := c.MergeWorker(ctx, id, protocol.MergeRequest{WorkerID: w.Worker.ID, ExpectedSHA: second.RefSHA, TargetBranch: "main", UserAuthorized: true}); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("unrelated verdict restored merge permission: %v", err)
	}
}

func TestRevisionWakesOnlyOriginalWorkerAndRejectsInvalidRequests(t *testing.T) {
	ctx := t.Context()
	type promptEvent struct{ worker, text string }
	prompts := make(chan promptEvent, 8)
	runtime := newPromptRuntime(func(_ context.Context, cfg SessionConfig, text string) (TurnResult, error) {
		prompts <- promptEvent{cfg.WorkerName, text}
		return TurnResult{StopReason: "end_turn"}, nil
	})
	c, repo, _ := newTestCoordinator(t, runtime, nil, -1)
	id := mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Private instructions", LeadAgent: "codex", Isolated: true}).Task.ID
	spawn := func(name string) protocol.SpawnWorkerResponse {
		worker := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: name, ProfileID: "self", InitialAssignment: protocol.AssignmentReview})
		recvWithin(t, prompts, time.Second, "initial brief")
		waitWorkersStatus(t, ctx, c, protocol.WorkerIdle, worker.Worker.ID)
		return worker
	}
	target, peer := spawn("target"), spawn("peer")
	request := protocol.PostMessageRequest{Kind: protocol.PostRevision, AssignmentSeq: target.AssignmentPost.Seq, Body: "Private follow-up"}
	for _, tc := range []struct {
		name string
		edit func(*protocol.PostMessageRequest)
		code protocol.ErrorCode
	}{
		{"nonlead", func(r *protocol.PostMessageRequest) { r.AuthorID = peer.Worker.ID }, protocol.ErrForbidden},
		{"missing number", func(r *protocol.PostMessageRequest) { r.AssignmentSeq = 0 }, protocol.ErrInvalidArgument},
		{"progress with number", func(r *protocol.PostMessageRequest) { r.Kind = protocol.PostProgress }, protocol.ErrInvalidArgument},
		{"alternate recipient", func(r *protocol.PostMessageRequest) { r.Recipients = []string{peer.Worker.Name} }, protocol.ErrInvalidArgument},
		{"alternate type", func(r *protocol.PostMessageRequest) { r.AssignmentType = protocol.AssignmentImplementation }, protocol.ErrInvalidArgument},
		{"missing body", func(r *protocol.PostMessageRequest) { r.Body = " " }, protocol.ErrInvalidArgument},
		{"not an assignment", func(r *protocol.PostMessageRequest) { r.AssignmentSeq += 1000 }, protocol.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := request
			tc.edit(&req)
			if _, err := c.PostMessage(ctx, id, req); !protocol.IsCode(err, tc.code) {
				t.Fatalf("invalid revision accepted: %v", err)
			}
		})
	}
	revision := mustPostMessage(t, ctx, c, id, request)
	event := recvWithin(t, prompts, time.Second, "revision notification")
	if event.worker != target.Worker.Name || !strings.Contains(event.text, request.Body) ||
		!strings.Contains(event.text, fmt.Sprintf("updates assignment #%d", request.AssignmentSeq)) {
		t.Fatalf("wrong worker or assignment notified: %+v", event)
	}
	waitHandoffProcessed(t, c, target.Worker, revision.Post.Seq)
	privateView, err := c.ReadBoard(ctx, id, peer.Worker.ID, 0, 0, []int64{revision.Post.Seq})
	testutil.NoError(t, err)
	if len(privateView.Posts) != 0 {
		t.Fatalf("revision visible to isolated peer: %+v", privateView.Posts)
	}
	select {
	case event := <-prompts:
		t.Fatalf("unexpected additional notification: %+v", event)
	default:
	}
	targetReport := mustSubmit(t, ctx, c, id, protocol.SubmitRequest{WorkerID: target.Worker.ID, AssignmentSeq: request.AssignmentSeq, RevisionSeq: revision.Post.Seq, Summary: "Amended report"})
	request.Body = "Include evidence from a second example"
	secondRevision := mustPostMessage(t, ctx, c, id, request)
	event = recvWithin(t, prompts, time.Second, "second revision notification")
	if event.worker != target.Worker.Name || !strings.Contains(event.text, request.Body) {
		t.Fatalf("second revision was not delivered: %+v", event)
	}
	waitHandoffProcessed(t, c, target.Worker, secondRevision.Post.Seq)
	if _, err := c.Verdict(ctx, id, protocol.VerdictRequest{DeliverySeq: targetReport.Post.Seq, Result: protocol.VerdictPass, Summary: "Stale acceptance"}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("outdated pending report was accepted: %v", err)
	}
	if _, err := c.Submit(ctx, id, protocol.SubmitRequest{WorkerID: target.Worker.ID, AssignmentSeq: request.AssignmentSeq, RevisionSeq: revision.Post.Seq, Summary: "obsolete"}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("accepted stale revision: %v", err)
	}
	targetReport = mustSubmit(t, ctx, c, id, protocol.SubmitRequest{WorkerID: target.Worker.ID, AssignmentSeq: request.AssignmentSeq, RevisionSeq: secondRevision.Post.Seq, Summary: "Added second example"})
	_, err = c.Verdict(ctx, id, protocol.VerdictRequest{DeliverySeq: targetReport.Post.Seq, Result: protocol.VerdictDiscard, Summary: "Rejected candidate"})
	testutil.NoError(t, err)
	if _, err := c.PostMessage(ctx, id, request); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("discarded assignment was reopened: %v", err)
	}
	peerReport := mustSubmit(t, ctx, c, id, protocol.SubmitRequest{WorkerID: peer.Worker.ID, Summary: "Independent report"})
	_, err = c.Verdict(ctx, id, protocol.VerdictRequest{DeliverySeq: peerReport.Post.Seq, Result: protocol.VerdictPass, Summary: "Accepted"})
	testutil.NoError(t, err)
	waitWorkersStatus(t, ctx, c, protocol.WorkerIdle, target.Worker.ID, peer.Worker.ID)
	_, err = c.CompleteTask(ctx, id, protocol.CompleteTaskRequest{})
	testutil.NoError(t, err)
	if _, err := c.PostMessage(ctx, id, request); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("closed task was revised: %v", err)
	}
	_, err = c.ReopenTask(ctx, id, protocol.ReopenTaskRequest{})
	testutil.NoError(t, err)
	spawn("target")
	if _, err := c.PostMessage(ctx, id, request); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("historic assignment was revised in a new round: %v", err)
	}
}
