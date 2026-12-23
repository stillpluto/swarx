package swarm

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestOverlappingWaitsClaimSeparateNotifications(t *testing.T) {
	ctx := t.Context()
	c, repo, _ := newTestCoordinator(t, nil, newStubWorktree(), -1)
	create := func(title string) string {
		return mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{WorkspacePath: repo, Title: title, LeadAgent: "codex"}).Task.ID
	}
	a, b := create("quiet"), create("active")
	w := mustSpawnWorker(t, ctx, c, b, protocol.SpawnWorkerRequest{Name: "writer", ProfileID: "self"})
	post := func(body string) int64 {
		return mustPostMessage(t, ctx, c, b, protocol.PostMessageRequest{
			AuthorID: w.Worker.ID, Recipients: []string{protocol.MemberLead}, Body: body,
		}).Post.Seq
	}
	type result struct {
		events []protocol.WaitEvent
		err    error
	}
	done := make(chan result, 2)
	wait := func(ctx context.Context) {
		events, err := c.WaitMany(ctx, []string{a, b}, 2*time.Second)
		done <- result{events, err}
	}
	subscribers := func(n int) {
		waitUntil(t, time.Second, "wait subscriptions", func() bool {
			c.events.mu.Lock()
			defer c.events.mu.Unlock()
			return len(c.events.subs) == n
		})
	}
	go wait(ctx)
	go wait(ctx)
	subscribers(2)
	want := map[int64]bool{post("first"): true, post("second"): true}
	for range 2 {
		r := <-done
		testutil.NoError(t, r.err)
		if len(r.events) != 1 || r.events[0].TaskID != b || !want[r.events[0].Seq] {
			t.Fatalf("expected exactly one unclaimed event, got %+v", r.events)
		}
		delete(want, r.events[0].Seq)
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go wait(cancelCtx)
	subscribers(1)
	cancel()
	if r := <-done; !errors.Is(r.err, context.Canceled) {
		t.Fatalf("canceled wait: %+v", r)
	}
	subscribers(0)

	seq := post("still queued")
	if _, err := c.WaitMany(ctx, []string{b, "missing"}, time.Second); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("unknown task: %v", err)
	}
	ev, err := c.Wait(ctx, b, nil, time.Second)
	if err != nil || ev.Seq != seq || ev.Type != protocol.EventBoardMessage {
		t.Fatalf("failed batch consumed a valid event: %+v %v", ev, err)
	}
}
