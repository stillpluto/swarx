package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestLeadRetiresReplacedIndependentReview(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	id := h.createTask(protocol.CreateTaskRequest{Title: "Replace unavailable reviewers", Isolated: true, WorktreeMode: protocol.WorktreeOff}).ID
	review := func(name string) protocol.SpawnWorkerRequest {
		return protocol.SpawnWorkerRequest{Name: name, InitialAssignment: protocol.AssignmentReview}
	}
	first, _, _ := h.spawnWorker(id, review("first"))
	second, stale, _ := h.spawnWorker(id, review("second"))
	_, author, _ := h.spawnWorker(id, review("replacement"))
	h.waitAllIdle(id)
	_, err := h.lead.StopWorker(ctx, id, first.Worker.ID, protocol.StopWorkerRequest{})
	testutil.NoError(t, err)
	d, err := author.Submit(ctx, id, protocol.SubmitRequest{Summary: "Reviewed the original inputs"})
	testutil.NoError(t, err)
	if _, err := h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("stopping a worker silently retired its assignment: %v", err)
	}
	req := protocol.VerdictRequest{AssignmentSeq: first.AssignmentPost.Seq, Result: protocol.VerdictDiscard,
		ReplacementSeq: d.Post.Seq, Summary: "New report covers the same checks"}
	if _, err := author.Verdict(ctx, id, req); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("worker retired a peer's review: %v", err)
	}
	revised, err := author.Submit(ctx, id, protocol.SubmitRequest{Summary: "With reproducer"})
	testutil.NoError(t, err)
	if _, err := h.lead.Verdict(ctx, id, req); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("accepted superseded replacement: %v", err)
	}
	req.ReplacementSeq = revised.Post.Seq
	v, err := h.lead.Verdict(ctx, id, req)
	testutil.NoError(t, err)
	if v.Post.MetaInt64("replacement_seq") != revised.Post.Seq || v.Post.MetaInt64("assignment_seq") != first.AssignmentPost.Seq {
		t.Fatal("missing replacement link on board")
	}
	req.AssignmentSeq, req.ReplacementSeq = second.AssignmentPost.Seq, 0
	_, err = h.lead.Verdict(ctx, id, req)
	testutil.NoError(t, err)
	if _, err = stale.Submit(ctx, id, protocol.SubmitRequest{AssignmentSeq: req.AssignmentSeq, Summary: "late"}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("accepted late report after discard: %v", err)
	}
	ev, err := h.lead.Wait(ctx, id, protocol.WaitRequest{TimeoutSeconds: 1})
	testutil.NoError(t, err)
	if ev.Event.Seq != revised.Post.Seq {
		t.Fatalf("discarded review reminder hid replacement: %+v", ev.Event)
	}
	_, err = h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{})
	testutil.NoError(t, err)
	s, err := h.lead.GetTask(ctx, id)
	testutil.NoError(t, err)
	if s.Task.Status != protocol.TaskCompleted || s.Assignments[0].Status != protocol.DeliveryDiscard ||
		s.Assignments[1].Status != protocol.DeliveryDiscard || s.Assignments[2].Status != protocol.DeliveryUnverified {
		t.Fatal("retirement changed the replacement verdict or lost assignment history")
	}
}

func TestDiscardAssignmentPreservesMandatoryWork(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	id := h.createTask(protocol.CreateTaskRequest{Title: "Paired work", WorktreeMode: protocol.WorktreeOff}).ID
	v, _, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "check", Role: protocol.RoleVerifier})
	w, _, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "writer", Verifier: v.Worker.Name})
	h.waitAllIdle(id)
	for _, seq := range []int64{v.AssignmentPost.Seq, w.AssignmentPost.Seq} {
		if _, err := h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{Summary: "skip", DiscardAssignments: []int64{seq}}); !protocol.IsCode(err, protocol.ErrConflict) {
			t.Fatalf("completion retired mandatory assignment #%d: %v", seq, err)
		}
		if _, err := h.lead.Verdict(ctx, id, protocol.VerdictRequest{AssignmentSeq: seq, Result: protocol.VerdictDiscard, Summary: "skip"}); !protocol.IsCode(err, protocol.ErrConflict) {
			t.Fatalf("discarded mandatory assignment #%d: %v", seq, err)
		}
	}
}

func TestLeadDiscardsUnsubmittedSharedImplementationAndReleasesCheckout(t *testing.T) {
	h := newHarness(t, nil)
	h.initGit()
	ctx := t.Context()

	id := h.createTask(protocol.CreateTaskRequest{Title: "Shared work", WorktreeMode: protocol.WorktreeOff}).ID
	first, _, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "budget"})
	second, builder, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "builder"})
	h.waitAllIdle(id)

	// Another task cannot share the root while budget holds an unsubmitted shared implementation.
	other := h.createTask(protocol.CreateTaskRequest{Title: "Follow-up task", WorktreeMode: protocol.WorktreeOff}).ID
	if _, err := h.lead.SpawnWorker(ctx, other, protocol.SpawnWorkerRequest{Name: "next", ProfileID: "self", Worktree: protocol.WorktreeOff}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected shared checkout conflict: %v", err)
	}

	h.writeFile("result.txt", "implemented by builder")
	d, err := builder.Submit(ctx, id, protocol.SubmitRequest{AssignmentSeq: second.AssignmentPost.Seq, Summary: "Completed change"})
	testutil.NoError(t, err)

	// Discard budget's unsubmitted unpaired implementation with builder's replacement delivery.
	v, err := h.lead.Verdict(ctx, id, protocol.VerdictRequest{
		AssignmentSeq:  first.AssignmentPost.Seq,
		ReplacementSeq: d.Post.Seq,
		Result:         protocol.VerdictDiscard,
		Summary:        "Superseded by builder's delivery",
	})
	testutil.NoError(t, err)
	if v.Post.MetaInt64("replacement_seq") != d.Post.Seq {
		t.Fatalf("missing replacement link: %+v", v.Post.Metadata)
	}

	// Completing the task succeeds now that the remaining implementation is delivered.
	_, err = h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{Summary: "Done"})
	testutil.NoError(t, err)

	// Follow-up task can now claim the shared checkout cleanly.
	_, err = h.lead.SpawnWorker(ctx, other, protocol.SpawnWorkerRequest{Name: "next", ProfileID: "self", Worktree: protocol.WorktreeOff})
	testutil.NoError(t, err)
}

func TestSharedSubmissionWarnsOnCleanAssignedCheckout(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)
	h.initGit()
	id := h.createTask(protocol.CreateTaskRequest{Title: "Capture the assigned checkout", WorktreeMode: protocol.WorktreeOff}).ID
	_, worker, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "writer"})
	h.waitAllIdle(id)
	other := filepath.Join(filepath.Dir(h.repo), "other")
	runGitInDir(t, h.repo, "worktree", "add", "--detach", other, "HEAD")
	h.writeFile(filepath.Join(other, "result.txt"), "only in another tree")
	d, err := worker.Submit(ctx, id, protocol.SubmitRequest{Summary: "Added result.txt"})
	testutil.NoError(t, err)
	if d.RefSHA != runGitInDir(t, h.repo, "rev-parse", "HEAD^{tree}") || d.Delivery.WorkspaceWarning == "" {
		t.Fatalf("clean checkout not identified: %+v", d.Delivery)
	}
	ev, err := h.lead.Wait(ctx, id, protocol.WaitRequest{TimeoutSeconds: 1})
	testutil.NoError(t, err)
	if ev.Event.Seq != d.Post.Seq || !strings.Contains(ev.Event.Compact().Summary, "matches HEAD") {
		t.Fatal("compact lead notice lost the checkout warning")
	}
	h.writeFile("result.txt", "now in the assigned checkout")
	s, err := h.lead.GetTask(ctx, id)
	testutil.NoError(t, err)
	if s.Deliveries[0].WorkspaceWarning != d.Delivery.WorkspaceWarning {
		t.Fatal("live checkout changed the historical warning")
	}
	fixed, err := worker.Submit(ctx, id, protocol.SubmitRequest{Summary: "Added result.txt here"})
	testutil.NoError(t, err)
	if fixed.RefSHA == d.RefSHA || fixed.Delivery.WorkspaceWarning != "" || runGitInDir(t, h.repo, "diff", "--cached", "--name-only") != "" {
		t.Fatal("new tree was not captured cleanly")
	}
}

func TestCombinedReviewCannotBeReplacedByIndividualVerdicts(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)
	h.initGit()
	id := h.createTask(protocol.CreateTaskRequest{Title: "Combined checks", WorktreeMode: protocol.WorktreeOff}).ID
	check, verifier, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "check", Role: protocol.RoleVerifier})
	writer, author, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "writer", Verifier: check.Worker.Name})
	h.waitAllIdle(id)
	h.writeFile("features.txt", "both changes")
	a, err := author.Submit(ctx, id, protocol.SubmitRequest{AssignmentSeq: writer.AssignmentPost.Seq, Summary: "first"})
	testutil.NoError(t, err)
	extra, err := h.lead.PostMessage(ctx, id, protocol.PostMessageRequest{Kind: protocol.PostAssignment,
		AssignmentType: protocol.AssignmentImplementation, Recipients: []string{writer.Worker.ID}, Body: "second"})
	testutil.NoError(t, err)
	h.waitIdle(id, writer.Worker.Name, extra.Post.Seq)
	b, err := author.Submit(ctx, id, protocol.SubmitRequest{AssignmentSeq: extra.Post.Seq, Summary: "second"})
	testutil.NoError(t, err)
	if a.RefSHA == "" || a.RefSHA != b.RefSHA || a.Post.Seq == b.Post.Seq || b.Delivery.VerifierID != check.Worker.ID {
		t.Fatal("expected two paired submissions on one tree")
	}
	seqs := []int64{a.Post.Seq, b.Post.Seq}
	review, err := h.lead.PostMessage(ctx, id, protocol.PostMessageRequest{Kind: protocol.PostAssignment, AssignmentType: protocol.AssignmentReview,
		Recipients: []string{check.Worker.ID}, Body: "Test both together", CoveredSubmits: seqs})
	testutil.NoError(t, err)
	h.waitAllIdle(id)
	number := fmt.Sprintf("#%d", review.Post.Seq)
	if _, err := h.lead.Verdict(ctx, id, protocol.VerdictRequest{DeliverySeq: a.Post.Seq,
		Result: protocol.VerdictDiscard, Summary: "skip one"}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Errorf("partial discard broke up review %s: %v", number, err)
	}
	for _, seq := range seqs {
		_, err = verifier.Verdict(ctx, id, protocol.VerdictRequest{DeliverySeq: seq, Result: protocol.VerdictPass, Summary: "single"})
		if !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), number) {
			t.Errorf("single verdict on #%d should point to review %s, got %v", seq, number, err)
		}
	}
	snap, err := h.lead.GetTask(ctx, id)
	testutil.NoError(t, err)
	if snap.ReadyToComplete || snap.Verification != "pending" || !strings.Contains(snap.NextAction, number) {
		t.Errorf("missing review %s: ready=%t verification=%s next=%q", number, snap.ReadyToComplete, snap.Verification, snap.NextAction)
	}
	if _, err = h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), number) {
		t.Fatalf("completion without review %s: %v", number, err)
	}
	_, err = verifier.Verdict(ctx, id, protocol.VerdictRequest{ReviewAssignmentSeq: review.Post.Seq,
		DeliverySeqs: seqs, Result: protocol.VerdictPass, Summary: "integration passed"})
	testutil.NoError(t, err)
	h.waitAllIdle(id)
	_, err = h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{})
	testutil.NoError(t, err)
}

func TestCombinedReviewBindsTreeAndExactDeliveries(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)
	h.initGit()
	task := h.createTask(protocol.CreateTaskRequest{Title: "Verify two shared deliveries", WorktreeMode: protocol.WorktreeOff})
	id := task.ID
	writer, author, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "writer", Brief: "First feature"})
	check, verifier, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "check", Role: protocol.RoleVerifier, Brief: "Test both features"})
	h.waitAllIdle(id)
	h.writeFile("first.txt", "first")
	submit := func(seq int64) *protocol.SubmitResponse {
		t.Helper()
		s, err := author.Submit(ctx, id, protocol.SubmitRequest{AssignmentSeq: seq, Summary: "ready"})
		testutil.NoError(t, err)
		return s
	}
	a := submit(writer.AssignmentPost.Seq)
	extra, err := h.lead.PostMessage(ctx, id, protocol.PostMessageRequest{Kind: protocol.PostAssignment, AssignmentType: protocol.AssignmentImplementation,
		Body: "Second feature", Recipients: []string{writer.Worker.ID}})
	testutil.NoError(t, err)
	if _, err := author.Submit(ctx, id, protocol.SubmitRequest{Summary: "ambiguous"}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("ambiguous delivery accepted: %v", err)
	}
	h.writeFile("second.txt", "second")
	b := submit(extra.Post.Seq)
	if a.RefSHA == b.RefSHA || a.RefSHA == "" || a.Delivery.AssignmentSeq == b.Delivery.AssignmentSeq {
		t.Fatal("expected distinct trees and assignments")
	}
	if _, err := h.lead.Verdict(ctx, id, protocol.VerdictRequest{DeliverySeq: a.Post.Seq, Result: protocol.VerdictPass, Summary: "stale"}); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("single check ignored tree drift: %v", err)
	}
	dispatch := func(seqs []int64) protocol.BoardPost {
		t.Helper()
		p, err := h.lead.PostMessage(ctx, id, protocol.PostMessageRequest{Kind: protocol.PostAssignment, AssignmentType: protocol.AssignmentReview,
			Recipients: []string{check.Worker.ID}, Body: "Run integration", CoveredSubmits: seqs})
		testutil.NoError(t, err)
		return p.Post
	}
	seqs := []int64{a.Post.Seq, b.Post.Seq}
	p := dispatch(seqs)
	if p.RefSHA != b.RefSHA {
		t.Fatalf("dispatch tree=%s, want %s", p.RefSHA, b.RefSHA)
	}
	verdict := protocol.VerdictRequest{ReviewAssignmentSeq: p.Seq, DeliverySeqs: seqs, Result: protocol.VerdictPass, Summary: "integration passed"}
	h.writeFile("first.txt", "v2")
	if _, err := verifier.Verdict(ctx, id, verdict); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("accepted drift during test: %v", err)
	}
	replacement := dispatch(seqs)
	if replacement.RefSHA == p.RefSHA || replacement.Seq == p.Seq {
		t.Fatal("expected a new verification tree and assignment")
	}
	if _, err := verifier.Verdict(ctx, id, verdict); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("old reply certified redispatch: %v", err)
	}
	verdict.ReviewAssignmentSeq = 0
	if _, err := verifier.Verdict(ctx, id, verdict); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("missing review identity: %v", err)
	}
	verdict.ReviewAssignmentSeq = replacement.Seq
	a2 := submit(a.Delivery.AssignmentSeq)
	if _, err := verifier.Verdict(ctx, id, verdict); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("accepted old group: %v", err)
	}
	verdict.DeliverySeqs = []int64{a2.Post.Seq, b.Post.Seq}
	if _, err := verifier.Verdict(ctx, id, verdict); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("accepted undispatched group: %v", err)
	}
	current := dispatch(verdict.DeliverySeqs)
	verdict.ReviewAssignmentSeq = current.Seq
	h.waitIdle(id, check.Worker.Name, current.Seq)
	h.restart(nil)
	if _, err = verifier.Verdict(ctx, id, verdict); !protocol.IsCode(err, protocol.ErrUnauthorized) {
		t.Fatalf("old session after restart: %v", err)
	}
	_, err = h.lead.RetryWorker(ctx, id, check.Worker.ID, protocol.RetryWorkerRequest{})
	testutil.NoError(t, err)
	verifier, _ = h.workerClient(check.Worker.ID)
	final, err := verifier.Verdict(ctx, id, verdict)
	testutil.NoError(t, err)
	if len(final.Deliveries) != 2 {
		t.Fatalf("missing combined verdict: %+v", final)
	}
	for _, d := range final.Deliveries {
		if d.VerifiedRef != current.RefSHA || d.Status != protocol.DeliveryPass {
			t.Fatalf("wrong checked version: %+v", d)
		}
	}
	h.waitAllIdle(id)
	snap, err := h.lead.GetTask(ctx, id)
	testutil.NoError(t, err)
	dir := ""
	for _, w := range snap.Workers {
		if w.ID == check.Worker.ID {
			dir = w.VerificationOutputDir
		}
	}
	if dir == "" || strings.HasPrefix(dir, h.repo+string(os.PathSeparator)) {
		t.Fatalf("verification output in workspace: %q", dir)
	}
	h.writeFile(filepath.Join(dir, "checks.log"), "ok")
	h.writeFile("first.txt", "after review")
	if _, err = h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("completion ignored edit: %v", err)
	}
	h.writeFile("first.txt", "v2")
	_, err = h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{})
	testutil.NoError(t, err)
	if _, err = os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("verification temp dir left after completion: %v", err)
	}
}

func TestDaemonWorkerUserMessagesRouteThroughLead(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	task := h.createTask(protocol.CreateTaskRequest{Title: "Decisions"})
	w, worker, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "writer", Brief: "Check input options"})
	peer, _, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "reader", InitialAssignment: protocol.AssignmentReview, Brief: "Review options"})
	h.waitAllIdle(task.ID)
	before, err := h.lead.GetTask(ctx, task.ID)
	testutil.NoError(t, err)
	_, err = worker.PostMessage(ctx, task.ID, protocol.PostMessageRequest{AuthorID: protocol.MemberLead, Body: "choose", Recipients: []string{peer.Worker.ID, " @user "}})
	if !protocol.IsCode(err, protocol.ErrForbidden) || !strings.Contains(err.Error(), "worker_ask_lead") {
		t.Fatalf("route to user: %v", err)
	}
	p, err := worker.PostMessage(ctx, task.ID, protocol.PostMessageRequest{AuthorID: protocol.MemberLead, Body: "check", Recipients: []string{peer.Worker.ID}})
	testutil.NoError(t, err)
	if p.Post.AuthorID != w.Worker.Name || !slices.Equal(p.Post.Recipients, []string{peer.Worker.Name}) || p.Post.Seq != before.LatestBoardSeq+1 {
		t.Fatalf("unexpected sender, recipient or extra post: %+v", p)
	}
	if _, err = worker.Verdict(ctx, task.ID, protocol.VerdictRequest{DeliverySeq: 1, Result: protocol.VerdictDiscard, Summary: "skip"}); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("worker discarded delivery: %v", err)
	}
}

func TestForegroundCanContinueAcrossSessionsAndRestart(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	other := h.client(client.Options{})
	task := h.createTask(protocol.CreateTaskRequest{Title: "Two foreground clients"})
	w, err := other.SpawnWorker(ctx, task.ID, protocol.SpawnWorkerRequest{Name: "review", ProfileID: "self", InitialAssignment: protocol.AssignmentReview, Brief: "independent report"})
	testutil.NoError(t, err)
	worker, _ := h.workerClient(w.Worker.ID)
	h.waitAllIdle(task.ID)
	report, err := worker.Submit(ctx, task.ID, protocol.SubmitRequest{Summary: "report"})
	testutil.NoError(t, err)
	h.restart(nil)
	snap, err := other.GetTask(ctx, task.ID)
	testutil.NoError(t, err)
	if len(snap.Deliveries) != 1 || snap.Deliveries[0].Status != protocol.DeliveryPending || snap.UnreadLeadCount != 1 {
		t.Fatalf("lost pending work %+v", snap)
	}
	event, err := h.lead.Wait(ctx, task.ID, protocol.WaitRequest{TimeoutSeconds: 1})
	testutil.NoError(t, err)
	if event.Event.Seq != report.Post.Seq || event.Event.Type != protocol.EventReadyForLead {
		t.Fatalf("lost replay: %+v", event)
	}
	_, err = other.Verdict(ctx, task.ID, protocol.VerdictRequest{DeliverySeq: report.Post.Seq, Result: protocol.VerdictPass, Summary: "verified"})
	testutil.NoError(t, err)
	_, err = h.lead.CompleteTask(ctx, task.ID, protocol.CompleteTaskRequest{})
	testutil.NoError(t, err)
}

func TestWorkerRestartRevokesOldAccessAndRetainsVerificationEvidence(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	id := h.createTask(protocol.CreateTaskRequest{Title: "Verification retry"}).ID
	check, old, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "check", Role: protocol.RoleVerifier})
	h.waitAllIdle(id)
	w, err := h.srv.store.GetWorker(ctx, check.Worker.ID)
	testutil.NoError(t, err)
	if w.VerificationOutputDir == "" {
		t.Fatal("no verification output")
	}
	logFile := filepath.Join(w.VerificationOutputDir, "partial.log")
	testutil.NoError(t, os.WriteFile(logFile, []byte("step 1"), 0600))
	_, err = h.lead.StopWorker(ctx, id, w.ID, protocol.StopWorkerRequest{})
	testutil.NoError(t, err)
	rejectOld := func() {
		t.Helper()
		if _, err := old.PostMessage(ctx, id, protocol.PostMessageRequest{Body: "stale message"}); !protocol.IsCode(err, protocol.ErrUnauthorized) {
			t.Errorf("stopped instance can still post: %v", err)
		}
	}
	rejectOld()
	_, err = h.lead.RetryWorker(ctx, id, w.ID, protocol.RetryWorkerRequest{})
	testutil.NoError(t, err)
	h.waitAllIdle(id)
	rejectOld()
	fresh, _ := h.workerClient(w.ID)
	d, err := fresh.Submit(ctx, id, protocol.SubmitRequest{Summary: "reviewed"})
	testutil.NoError(t, err)
	restarted, err := h.srv.store.GetWorker(ctx, w.ID)
	testutil.NoError(t, err)
	if restarted.VerificationOutputDir != w.VerificationOutputDir {
		t.Error("retry orphaned the previous verification directory")
	}
	got, err := os.ReadFile(logFile)
	if err != nil || string(got) != "step 1" {
		t.Errorf("prior evidence missing after retry: %v", err)
	}
	_, err = h.lead.Verdict(ctx, id, protocol.VerdictRequest{DeliverySeq: d.Post.Seq, Result: protocol.VerdictPass, Summary: "confirmed"})
	testutil.NoError(t, err)
	_, err = h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{})
	testutil.NoError(t, err)
	if _, err := os.Stat(w.VerificationOutputDir); !os.IsNotExist(err) {
		t.Errorf("orphaned verification directory after completion: %v", err)
	}
}

func TestStoppedWorkerQuestionStillRequiresReplyBeforeCompletion(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)
	id := h.createTask(protocol.CreateTaskRequest{Title: "Unanswered question"}).ID
	member, cli, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "reader", InitialAssignment: protocol.AssignmentReview})
	h.waitAllIdle(id)
	report, err := cli.Submit(ctx, id, protocol.SubmitRequest{Summary: "report"})
	testutil.NoError(t, err)
	_, err = h.lead.Verdict(ctx, id, protocol.VerdictRequest{DeliverySeq: report.Post.Seq, Result: protocol.VerdictPass, Summary: "read"})
	testutil.NoError(t, err)
	q, err := cli.AskLead(ctx, id, protocol.AskLeadRequest{Question: "Do you need more detail?"})
	testutil.NoError(t, err)
	_, err = h.lead.StopWorker(ctx, id, member.Worker.ID, protocol.StopWorkerRequest{})
	testutil.NoError(t, err)
	if _, err := h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("stopping a worker erased the need to answer its question: %v", err)
	}
	_, err = h.lead.PostMessage(ctx, id, protocol.PostMessageRequest{Kind: protocol.PostReply, ReplyToSeq: q.Post.Seq, Body: "No, thanks."})
	testutil.NoError(t, err)
	h.waitIdle(id, member.Worker.Name, q.Post.Seq+1)
	_, err = h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{})
	testutil.NoError(t, err)
}

func TestStatusUsesActualDeliveryReviewer(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	id := h.createTask(protocol.CreateTaskRequest{Title: "Delegated verification"}).ID
	_, writer, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "writer"})
	v, _, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "checker", Role: protocol.RoleVerifier})
	h.waitAllIdle(id)
	_, err := h.lead.StopWorker(ctx, id, v.Worker.ID, protocol.StopWorkerRequest{})
	testutil.NoError(t, err)
	d, err := writer.Submit(ctx, id, protocol.SubmitRequest{Verifiers: []string{"checker"}, Summary: "ready"})
	testutil.NoError(t, err)
	s, err := h.lead.GetTask(ctx, id)
	testutil.NoError(t, err)
	if s.Verification != "pending" || !strings.Contains(s.NextAction, fmt.Sprintf("Retry @checker to check delivery #%d", d.Post.Seq)) {
		t.Fatalf("snapshot does not identify the stopped recipient and its queued submission: %s", s.NextAction)
	}
	if _, err := h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), "Retry @checker") {
		t.Fatalf("assigned review was treated as optional: %v", err)
	}
}

func TestCancellationPreservesUnreviewedWorkWithoutCompletion(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	id := h.createTask(protocol.CreateTaskRequest{Title: "Unfinished review"}).ID
	_, worker, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "reader", InitialAssignment: protocol.AssignmentReview})
	h.waitAllIdle(id)
	report, err := worker.Submit(ctx, id, protocol.SubmitRequest{Summary: "requires review"})
	testutil.NoError(t, err)
	cancel := protocol.CancelTaskRequest{Reason: "Scope withdrawn"}
	if _, err := worker.CancelTask(ctx, id, cancel); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("worker cancellation: %v", err)
	}
	if _, err := h.lead.CancelTask(ctx, id, protocol.CancelTaskRequest{Reason: "  "}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("cancelled without reason: %v", err)
	}
	_, err = h.lead.PostMessage(ctx, id, protocol.PostMessageRequest{Kind: protocol.PostAssignment, AssignmentType: protocol.AssignmentReview, Recipients: []string{"reader"}, Body: "Additional review"})
	testutil.NoError(t, err)
	h.waitAllIdle(id)
	if _, err := h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{Summary: "done"}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("missing submission marked complete: %v", err)
	}
	task, err := h.lead.CancelTask(ctx, id, cancel)
	testutil.NoError(t, err)
	if task.Status != protocol.TaskCancelled {
		t.Fatalf("wrong cancellation status: %s", task.Status)
	}
	h.restart(nil)
	if _, err := h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("cancellation converted to completion: %v", err)
	}
	if _, err := h.lead.ReopenTask(ctx, id, protocol.ReopenTaskRequest{}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("cancelled work reopened: %v", err)
	}
	snap, err := h.lead.GetTask(ctx, id)
	testutil.NoError(t, err)
	if snap.Task.Status != protocol.TaskCancelled || len(snap.Workers) != 1 || snap.Workers[0].Status != protocol.WorkerStopped ||
		len(snap.Deliveries) != 1 || snap.Deliveries[0].Status != protocol.DeliveryPending {
		t.Fatalf("cancellation changed review state: %+v", snap)
	}
	board, err := h.lead.ListBoard(ctx, id, client.ListBoardOptions{SinceSeq: report.Post.Seq})
	testutil.NoError(t, err)
	if len(board.Posts) != 3 || board.Posts[0].Kind != protocol.PostAssignment || board.Posts[1].Kind != protocol.PostMonitorPing ||
		board.Posts[1].MetaString("reason") != string(protocol.EventIdleWithoutDelivery) || board.Posts[1].MetaInt64("assignment_seq") != board.Posts[0].Seq ||
		board.Posts[2].Kind != protocol.PostTaskCancelled || board.Posts[2].Body != cancel.Reason {
		t.Fatalf("expected the outstanding assignment followed by cancellation, got %+v", board.Posts)
	}
}

func TestCompleteWithMissingAssignmentsReleasesSharedDirectoryAtomically(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)
	h.initGit()
	id := h.createTask(protocol.CreateTaskRequest{Title: "Partial delivery", WorktreeMode: protocol.WorktreeOff}).ID
	budget, _, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "budget"})
	extra, _, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "extra", InitialAssignment: protocol.AssignmentReview})
	builder, writer, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "builder"})
	h.waitAllIdle(id)
	h.writeFile("result.txt", "delivered")
	d, err := writer.Submit(ctx, id, protocol.SubmitRequest{AssignmentSeq: builder.AssignmentPost.Seq, Summary: "replacement covers the goal"})
	testutil.NoError(t, err)
	for _, w := range []protocol.Worker{budget.Worker, extra.Worker, builder.Worker} {
		_, err = h.lead.StopWorker(ctx, id, w.ID, protocol.StopWorkerRequest{})
		testutil.NoError(t, err)
	}
	first, second := budget.AssignmentPost.Seq, extra.AssignmentPost.Seq
	snap, err := h.lead.GetTask(ctx, id)
	testutil.NoError(t, err)
	if snap.ReadyToComplete || !strings.Contains(snap.NextAction, fmt.Sprintf("--discard-assignments %d,%d", first, second)) {
		t.Fatalf("no recovery guidance: %s", snap.NextAction)
	}
	for _, seqs := range [][]int64{nil, {first}, {first, builder.AssignmentPost.Seq}, {first, first}} {
		_, err = h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{DiscardAssignments: seqs, Summary: "other checks cover these"})
		if !protocol.IsCode(err, protocol.ErrConflict) {
			t.Fatalf("accepted incomplete or invalid request %v: %v", seqs, err)
		}
	}
	req := protocol.CompleteTaskRequest{DiscardAssignments: []int64{first, second}}
	if _, err = h.lead.CompleteTask(ctx, id, req); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("silent withdrawal: %v", err)
	}
	after, err := h.lead.GetTask(ctx, id)
	testutil.NoError(t, err)
	if after.LatestBoardSeq != snap.LatestBoardSeq || after.Assignments[0].Status != protocol.DeliveryPending {
		t.Fatal("rejected completion partially withdrew work")
	}
	other := h.createTask(protocol.CreateTaskRequest{Title: "Next shared change"})
	req.Summary = "Builder's delivery covers both withdrawn assignments."
	_, err = h.lead.CompleteTask(ctx, id, req)
	testutil.NoError(t, err)
	after, err = h.lead.GetTask(ctx, id)
	testutil.NoError(t, err)
	if after.Task.Status != protocol.TaskCompleted || after.Assignments[0].Status != protocol.DeliveryDiscard || after.Assignments[1].Status != protocol.DeliveryDiscard || after.Deliveries[0].Seq != d.Post.Seq || after.Deliveries[0].Status != protocol.DeliveryUnverified {
		t.Fatal("completion lost the delivery or invented a verdict")
	}
	board, err := h.lead.ListBoard(ctx, id, client.ListBoardOptions{SinceSeq: snap.LatestBoardSeq})
	testutil.NoError(t, err)
	if len(board.Posts) != 3 || board.Posts[0].MetaInt64("assignment_seq") != first || board.Posts[1].MetaInt64("assignment_seq") != second || board.Posts[2].Kind != protocol.PostTaskCompleted {
		t.Fatalf("withdrawal history: %+v", board)
	}
	next, _, _ := h.spawnWorker(other.ID, protocol.SpawnWorkerRequest{Name: "next"})
	if next.Worker.WorkspaceScope() != protocol.WorktreeShared || next.Worker.WorktreePath != builder.Worker.WorktreePath {
		t.Fatal("follow-up created a new checkout")
	}
}
