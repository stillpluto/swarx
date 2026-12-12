package daemon

import (
	"context"
	"errors"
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
	var opened []string
	srv, err := mcp.NewServer(lead, mcp.Config{Mode: mcp.ModeLead, DefaultWorkspacePath: h.repo, DefaultLeadAgent: "codex",
		OpenView: func(_ context.Context, id, mode string) *protocol.TaskView {
			opened = append(opened, id)
			return &protocol.TaskView{Target: mode}
		},
	})
	testutil.NoError(t, err)
	args := map[string]any{"goal": "Review the CSV reader", "dry_run": true, "view": "panel"}
	var plan team.Plan
	callWorkerMCP(t, srv, "swarm_team", args, &plan)
	tasks, err := lead.ListTasks(ctx, client.ListTasksFilter{})
	testutil.NoError(t, err)
	if len(opened) != 0 || len(tasks.Tasks) != 0 || plan.Task != nil || len(plan.Members) != 2 {
		t.Fatalf("preview should describe two roles without creating a task: %+v %+v", plan, tasks)
	}
	delete(args, "dry_run")
	callWorkerMCP(t, srv, "swarm_team", args, &plan)
	id := plan.Task.ID
	if !slices.Equal(opened, []string{id}) || plan.View == nil || plan.View.Target != "panel" {
		t.Fatalf("expected only the launched task to open in panel: %v %+v", opened, plan.View)
	}
	snap, err := lead.GetTask(ctx, id)
	testutil.NoError(t, err)
	if !snap.Isolated || len(snap.PendingAssignments) != 2 || !slices.Equal(snap.Task.AllowedProfiles, []string{"self"}) {
		t.Fatalf("expected two private review assignments and a scoped task: %+v", snap)
	}
	first, _ := h.workerClient(plan.Members[0].WorkerID)
	second, _ := h.workerClient(plan.Members[1].WorkerID)
	verdict, err := first.PostMessage(ctx, id, protocol.PostMessageRequest{AssignmentSeq: plan.Members[0].AssignmentSeq, Result: protocol.VerifyPass, Body: "Checked the parser with a quoted field"})
	testutil.NoError(t, err)
	seqs := client.ListBoardOptions{Seqs: []int64{verdict.Post.Seq}}
	peer, err := second.ListBoard(ctx, id, seqs)
	testutil.NoError(t, err)
	report, err := lead.ListBoard(ctx, id, seqs)
	testutil.NoError(t, err)
	if len(peer.Posts) != 0 || len(report.Posts) != 1 || report.Posts[0].RefSHA == "" || report.Posts[0].Kind != protocol.PostReviewPass {
		t.Fatalf("expected a versioned verdict visible only to lead and author: peer=%+v lead=%+v", peer, report)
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
		if !strings.Contains(text, first.Duty) || !strings.Contains(text, "assignment_seq=") {
			t.Fatalf("missing formal review on retry: %s", text)
		}
	default:
		t.Fatal("retry never received the assignment")
	}
	s, err := lead.GetTask(ctx, id)
	testutil.NoError(t, err)
	if len(s.PendingAssignments) != 2 {
		t.Fatalf("unexpected outstanding assignments: %+v", s.PendingAssignments)
	}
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
	sub, err := writer.SubmitVerify(ctx, id, protocol.SubmitVerifyRequest{AssignmentSeq: builder.AssignmentSeq, Summary: "CSV quoting sample"})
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
	_, err = verifier.ReportVerify(ctx, id, protocol.ReportVerifyRequest{TargetID: builder.WorkerID, RefSHA: sub.RefSHA, SubmitPostSeq: sub.Post.Seq, Result: protocol.VerifyPass, Summary: "Checked the sample"})
	testutil.NoError(t, err)
}
