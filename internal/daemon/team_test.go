package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/mcp"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/swarm"
	"github.com/stillpluto/swarx/internal/team"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestTeamReviewFromLeadMCP(t *testing.T) {
	t.Setenv("SWARX_TASK_ID", "")
	ctx := t.Context()
	h := newHarness(t, nil)
	lead := h.leadClient("team-test")
	srv, err := mcp.NewServer(lead, mcp.Config{Mode: mcp.ModeLead, DefaultWorkspacePath: h.repo, DefaultLeadAgent: "codex"})
	testutil.NoError(t, err)
	args := map[string]any{"goal": "Review the CSV reader", "dry_run": true}
	var plan team.Plan
	callWorkerMCP(t, srv, "swarm_team", args, &plan)
	tasks, err := lead.ListTasks(ctx, client.ListTasksFilter{})
	testutil.NoError(t, err)
	if len(tasks.Tasks) != 0 || plan.Task != nil || len(plan.Members) != 2 {
		t.Fatalf("preview should describe two roles without creating a task: %+v %+v", plan, tasks)
	}
	delete(args, "dry_run")
	callWorkerMCP(t, srv, "swarm_team", args, &plan)
	id := plan.Task.ID
	snap, err := lead.GetTask(ctx, id)
	testutil.NoError(t, err)
	if !snap.Task.Isolated || len(snap.Assignments) != 2 || !slices.Equal(snap.Task.AllowedProfiles, []string{"self"}) {
		t.Fatalf("expected two private review assignments and a scoped task: %+v", snap)
	}
	first, _ := h.workerClient(plan.Members[0].WorkerID)
	second, _ := h.workerClient(plan.Members[1].WorkerID)
	verdict, err := first.Submit(ctx, id, protocol.SubmitRequest{AssignmentSeq: plan.Members[0].AssignmentSeq, Summary: "Checked the parser with a quoted field"})
	testutil.NoError(t, err)
	seqs := client.ListBoardOptions{Seqs: []int64{verdict.Post.Seq}}
	peer, err := second.ListBoard(ctx, id, seqs)
	testutil.NoError(t, err)
	report, err := lead.ListBoard(ctx, id, seqs)
	testutil.NoError(t, err)
	if len(peer.Posts) != 0 || len(report.Posts) != 1 || report.Posts[0].RefSHA != "" || report.Posts[0].Kind != protocol.PostSubmit || verdict.Delivery.VersionKind != protocol.VersionReport {
		t.Fatalf("expected a numbered report visible only to lead and author: peer=%+v lead=%+v", peer, report)
	}
}

type failFirstReview struct {
	name    string
	failed  atomic.Bool
	retried chan string
}

func (r *failFirstReview) OpenSession(ctx context.Context, cfg swarm.SessionConfig) (swarm.WorkerSession, error) {
	if cfg.WorkerName != r.name {
		return (noopRuntime{}).OpenSession(ctx, cfg)
	}
	if r.failed.CompareAndSwap(false, true) {
		return nil, errors.New("driver unavailable")
	}
	return &callbackSession{id: "retry", onPrompt: func(text string) { r.retried <- text }}, nil
}

func TestTeamRetryReceivesOriginalAssignment(t *testing.T) {
	rt := &failFirstReview{name: "trace", retried: make(chan string, 2)}
	h := newHarness(t, func(c *Config) { c.Runtime = rt })
	lead := h.leadClient("team-test")
	ctx := t.Context()
	plan, err := team.Prepare(ctx, lead, team.Request{WorkspacePath: h.repo, LeadAgent: "codex", Goal: "Review CSV quoting"})
	testutil.NoError(t, err)
	testutil.NoError(t, plan.Launch(ctx, lead))
	id := plan.Task.ID
	h.waitAllIdle(id)
	first := plan.Members[0]
	failed, err := h.srv.store.GetWorker(ctx, first.WorkerID)
	testutil.NoError(t, err)
	if failed.Status != protocol.WorkerFailed {
		t.Fatalf("expected failed first session: %s", failed.Status)
	}
	_, err = lead.RetryWorker(ctx, id, first.WorkerID, protocol.RetryWorkerRequest{})
	testutil.NoError(t, err)
	h.waitIdle(id, first.Name, first.AssignmentSeq)
	select {
	case text := <-rt.retried:
		if !strings.Contains(text, first.Duty) || !strings.Contains(text, fmt.Sprintf("#%d [assignment]", first.AssignmentSeq)) {
			t.Fatalf("missing formal review on retry: %s", text)
		}
	default:
		t.Fatal("retry never received the assignment")
	}
	s, err := lead.GetTask(ctx, id)
	testutil.NoError(t, err)
	if len(s.Assignments) != 2 {
		t.Fatalf("unexpected outstanding assignments: %+v", s.Assignments)
	}
}

func TestFixTeamRejectsOccupiedCheckoutBeforeCreatingTask(t *testing.T) {
	h := newHarness(t, nil)
	h.initGit()
	ctx := t.Context()
	launch := func(fix bool) (*team.Plan, error) {
		t.Helper()
		plan, err := team.Prepare(ctx, h.lead, team.Request{WorkspacePath: h.repo, LeadAgent: "codex", Goal: "Check CSV quoting", Fix: fix})
		testutil.NoError(t, err)
		return plan, plan.Launch(ctx, h.lead)
	}
	first, err := launch(true)
	testutil.NoError(t, err)
	h.waitAllIdle(first.Task.ID)
	if _, err := launch(true); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), first.Task.ID) {
		t.Fatalf("expected a conflict identifying the existing team, got %v", err)
	}
	list, err := h.lead.ListTasks(ctx, client.ListTasksFilter{WorkspacePath: h.repo})
	testutil.NoError(t, err)
	if len(list.Tasks) != 1 {
		t.Fatal("the rejected team left a partial task")
	}
	_, err = launch(false)
	testutil.NoError(t, err, "independent read-only reviews may share the checkout")
}

func TestTeamVerifierRetryReceivesQueuedSubmission(t *testing.T) {
	rt := &failFirstReview{name: "check", retried: make(chan string, 2)}
	h := newHarness(t, func(c *Config) { c.Runtime = rt })
	ctx := t.Context()
	lead := h.leadClient("team-test")
	plan, err := team.Prepare(ctx, lead, team.Request{WorkspacePath: h.repo, LeadAgent: "codex", Goal: "Fix CSV quoting", Fix: true})
	testutil.NoError(t, err)
	testutil.NoError(t, plan.Launch(ctx, lead))
	id := plan.Task.ID
	h.waitAllIdle(id)
	check, builder := plan.Members[0], plan.Members[1]
	writer, _ := h.workerClient(builder.WorkerID)
	sub, err := writer.Submit(ctx, id, protocol.SubmitRequest{AssignmentSeq: builder.AssignmentSeq, Summary: "CSV quoting sample"})
	testutil.NoError(t, err)
	if !slices.Equal(sub.Post.Recipients, []string{check.Name}) {
		t.Fatalf("unexpected route: %v", sub.Post.Recipients)
	}
	_, err = lead.RetryWorker(ctx, id, check.WorkerID, protocol.RetryWorkerRequest{})
	testutil.NoError(t, err)
	h.waitIdle(id, check.Name, sub.Post.Seq)
	select {
	case prompt := <-rt.retried:
		if !strings.Contains(prompt, sub.Post.Body) {
			t.Fatalf("missing submission on retry: %s", prompt)
		}
	default:
		t.Fatal("no verifier prompt")
	}
	verifier, _ := h.workerClient(check.WorkerID)
	_, err = verifier.Verdict(ctx, id, protocol.VerdictRequest{RefSHA: sub.RefSHA, DeliverySeq: sub.Post.Seq, Result: protocol.VerdictPass, Summary: "Checked the sample"})
	testutil.NoError(t, err)
}

func TestWaitExplicitZeroReplaysWithoutConsuming(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	task := h.createTask(protocol.CreateTaskRequest{Title: "wait replay"})
	member, cli, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "worker", InitialAssignment: protocol.AssignmentReview})
	first, err := h.lead.Wait(ctx, task.ID, protocol.WaitRequest{TimeoutSeconds: 1})
	testutil.NoError(t, err)
	if first.Event.Type != protocol.EventIdleWithoutDelivery || first.Event.AssignmentSeq != member.AssignmentPost.Seq {
		t.Fatalf("expected initial reminder, got %+v", first.Event)
	}
	p, err := cli.PostMessage(ctx, task.ID, protocol.PostMessageRequest{Recipients: []string{protocol.MemberLead}, Body: "first notification"})
	testutil.NoError(t, err)
	wait, err := h.lead.Wait(ctx, task.ID, protocol.WaitRequest{TimeoutSeconds: 1})
	testutil.NoError(t, err)
	if wait.Event.Seq != p.Post.Seq {
		t.Fatalf("expected first event, got %+v", wait.Event)
	}
	srv, err := mcp.NewServer(h.lead, mcp.Config{Mode: mcp.ModeLead})
	testutil.NoError(t, err)
	var replay protocol.WaitResponse
	callWorkerMCP(t, srv, "swarm_wait", map[string]any{"task_id": task.ID, "since_seq": 0, "timeout_seconds": 1}, &replay)
	if replay.Event.Type != protocol.EventIdleWithoutDelivery || replay.Event.Seq != first.Event.Seq {
		t.Fatalf("explicit zero did not replay event: %+v", replay.Event)
	}
}

type reviewHandoffRuntime struct {
	opens  atomic.Int32
	prompt chan string
}

func (r *reviewHandoffRuntime) OpenSession(ctx context.Context, cfg swarm.SessionConfig) (swarm.WorkerSession, error) {
	if r.opens.Add(1) == 1 {
		return (&noopRuntime{}).OpenSession(ctx, cfg)
	}
	if cfg.ResumeSessionID != "" {
		return nil, errors.New("session reload unavailable")
	}
	return &callbackSession{id: "handoff", onPrompt: func(p string) { r.prompt <- p }}, nil
}

func TestFreshHandoffIncludesAcceptedReport(t *testing.T) {
	rt := &reviewHandoffRuntime{prompt: make(chan string, 2)}
	h := newHarness(t, func(c *Config) { c.Runtime = rt })
	ctx := t.Context()
	task := h.createTask(protocol.CreateTaskRequest{Title: "handoff", Isolated: true})
	worker, cli, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "reviewer", InitialAssignment: protocol.AssignmentReview})
	h.waitAllIdle(task.ID)
	sub, err := cli.Submit(ctx, task.ID, protocol.SubmitRequest{AssignmentSeq: worker.AssignmentPost.Seq, Summary: "completed report"})
	testutil.NoError(t, err)
	v, err := h.lead.Verdict(ctx, task.ID, protocol.VerdictRequest{Result: protocol.VerdictPass, DeliverySeq: sub.Post.Seq, Summary: "accepted report"})
	testutil.NoError(t, err)
	posts, err := cli.ListBoard(ctx, task.ID, client.ListBoardOptions{Seqs: []int64{v.Post.Seq}})
	testutil.NoError(t, err)
	if len(posts.Posts) != 1 {
		t.Fatalf("own verdict unavailable even on board: %+v", posts)
	}
	progress, err := h.lead.PostMessage(ctx, task.ID, protocol.PostMessageRequest{Recipients: []string{worker.Worker.Name}, Body: "read this new message"})
	testutil.NoError(t, err)
	h.waitIdle(task.ID, worker.Worker.Name, progress.Post.Seq)
	_, err = h.lead.RetryWorker(ctx, task.ID, worker.Worker.ID, protocol.RetryWorkerRequest{})
	testutil.NoError(t, err)
	select {
	case prompt := <-rt.prompt:
		if !strings.Contains(prompt, "accepted report") {
			t.Fatalf("handoff misses own visible verdict: %s", prompt)
		}
	case <-ctx.Done():
		t.Fatal("no prompt")
	}
}
