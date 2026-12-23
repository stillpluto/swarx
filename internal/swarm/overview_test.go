package swarm

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestOverviewPageAndReopen(t *testing.T) {
	ctx := t.Context()
	c, repo, _ := newTestCoordinator(t, nil, nil, -1)
	id := mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Pages", LeadAgent: "codex"}).Task.ID
	w := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "reviewer", ProfileID: "self", InitialAssignment: protocol.AssignmentReview})
	for i := range overviewPageSize {
		mustPostMessage(t, ctx, c, id, protocol.PostMessageRequest{AuthorID: w.Worker.ID, Recipients: []string{protocol.MemberLead}, Body: fmt.Sprintf("update %d", i)})
	}
	report := mustSubmit(t, ctx, c, id, protocol.SubmitRequest{WorkerID: w.Worker.ID, Summary: "final"})
	tail, err := c.Overview(ctx, protocol.OverviewRequest{TaskIDs: []string{id}})
	testutil.NoError(t, err)
	if !tail.Tasks[0].Earlier || tail.Tasks[0].More || tail.Next[id] != report.Post.Seq || tail.Tasks[0].Updates[0].Seq != 3 {
		t.Fatalf("tail does not contain the last page: %+v", tail)
	}
	first, err := c.Overview(ctx, protocol.OverviewRequest{SinceSeqs: map[string]int64{id: 0}})
	testutil.NoError(t, err)
	if !first.Tasks[0].More || first.Tasks[0].Updates[0].Seq != 2 || first.Next[id] != report.Post.Seq-1 {
		t.Fatalf("replay skipped earlier posts: %+v", first)
	}
	last, err := c.Overview(ctx, protocol.OverviewRequest{SinceSeqs: first.Next, TimeoutSeconds: 5})
	testutil.NoError(t, err)
	if last.Tasks[0].More || len(last.Tasks[0].Updates) != 1 || last.Tasks[0].Updates[0].Seq != report.Post.Seq {
		t.Fatalf("wrong continuation: %+v", last)
	}
	_, err = c.CompleteTask(ctx, id, protocol.CompleteTaskRequest{})
	testutil.NoError(t, err)
	closed, err := c.Overview(ctx, protocol.OverviewRequest{SinceSeqs: last.Next})
	testutil.NoError(t, err)
	if len(closed.Next) != 0 || closed.Tasks[0].Status != protocol.TaskCompleted || len(closed.Tasks[0].Updates) != 0 {
		t.Fatal("closed work remained in the active set")
	}
	_, err = c.ReopenTask(ctx, id, protocol.ReopenTaskRequest{Reason: "new review"})
	testutil.NoError(t, err)
	reopened, err := c.Overview(ctx, protocol.OverviewRequest{SinceSeqs: map[string]int64{id: 0}})
	testutil.NoError(t, err)
	if reopened.Tasks[0].Round != 2 || len(reopened.Tasks[0].Updates) != 0 || len(reopened.Tasks[0].Workers) != 0 {
		t.Fatal("overview leaked prior-round work")
	}
}

func TestOverviewLongPoll(t *testing.T) {
	c, repo, _ := newTestCoordinator(t, nil, nil, -1)
	ctx := t.Context()
	id := mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Wait", LeadAgent: "codex"}).Task.ID
	w := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "check", ProfileID: "self", InitialAssignment: protocol.AssignmentReview})
	req := protocol.OverviewRequest{SinceSeqs: map[string]int64{id: w.AssignmentPost.Seq}, TimeoutSeconds: 5}
	type result struct {
		out protocol.OverviewResponse
		err error
	}
	start := func(ctx context.Context) <-chan result {
		done := make(chan result, 1)
		go func() {
			r, err := c.Overview(ctx, req)
			done <- result{r, err}
		}()
		waitUntil(t, time.Second, "overview subscription", func() bool {
			c.events.mu.Lock()
			defer c.events.mu.Unlock()
			return len(c.events.subs) == 1
		})
		return done
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	done := start(cancelCtx)
	cancel()
	if r := recvWithin(t, done, time.Second, "cancel"); !errors.Is(r.err, context.Canceled) {
		t.Fatalf("cancel error: %v", r.err)
	}
	// Starting and running are the same state from the lead's perspective.
	testutil.NoError(t, c.setWorkerStatus(ctx, id, w.Worker.ID, protocol.WorkerStarting, ""))
	req.TimeoutSeconds = 1
	done = start(ctx)
	c.events.PublishStream(protocol.StreamWorkerActivity, id, protocol.WorkerActivityEvent{Kind: "message_chunk"})
	testutil.NoError(t, c.setWorkerStatus(ctx, id, w.Worker.ID, protocol.WorkerRunning, ""))
	quiet := recvWithin(t, done, 2*time.Second, "overview timeout")
	testutil.NoError(t, quiet.err)
	if !quiet.out.TimedOut || quiet.out.Tasks[0].Workers[0].Status != protocol.WorkerRunning || len(quiet.out.Tasks[0].Updates) != 0 {
		t.Fatalf("startup noise woke the lead: %+v", quiet.out)
	}

	req.TimeoutSeconds = 5
	done = start(ctx)
	p := mustSubmit(t, ctx, c, id, protocol.SubmitRequest{WorkerID: w.Worker.ID, Summary: "report"})
	r := recvWithin(t, done, time.Second, "overview wake")
	testutil.NoError(t, r.err)
	if r.out.TimedOut || len(r.out.Tasks[0].Updates) != 1 || r.out.Next[id] != p.Post.Seq {
		t.Fatalf("overview missed submission: %+v", r.out)
	}
}
