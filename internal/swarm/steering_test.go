package swarm

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
)

// A revision is durable immediately, even when it can't be delivered yet.
func TestSteeringWaitsForParallelToolsAndCoalescesRevisions(t *testing.T) {
	ctx := t.Context()
	active := make(chan SessionConfig, 1)
	resumed := make(chan string, 1)
	first := true
	rt := newPromptRuntime(func(ctx context.Context, cfg SessionConfig, text string) (TurnResult, error) {
		if first {
			first = false
			for _, id := range []string{"edit", "test"} {
				cfg.OnActivity(protocol.WorkerActivityEvent{Kind: "tool_call", Data: map[string]any{"tool_call_id": id, "status": "in_progress"}})
			}
			active <- cfg
			<-ctx.Done()
			return TurnResult{}, ctx.Err()
		}
		resumed <- text
		return TurnResult{}, nil
	})
	c, repo, _ := newTestCoordinator(t, rt, nil, -1)
	id := mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Review", LeadAgent: "codex"}).Task.ID
	w := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "reviewer", ProfileID: "self", InitialAssignment: protocol.AssignmentReview})
	cfg := recvWithin(t, active, time.Second, "two tools started")
	revise := func(body string) int64 {
		return mustPostMessage(t, ctx, c, id, protocol.PostMessageRequest{Kind: protocol.PostRevision, AssignmentSeq: w.AssignmentPost.Seq, Body: body}).Post.Seq
	}
	r1 := revise("first correction")
	r2 := revise("second correction")
	c.mu.Lock()
	r := c.runners[w.Worker.ID]
	c.mu.Unlock()
	waitUntil(t, time.Second, "steering deferred during tools", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.revisionWaiting
	})
	finish := func(id, status string) {
		cfg.OnActivity(protocol.WorkerActivityEvent{Kind: "tool_call_update", Data: map[string]any{"tool_call_id": id, "status": status}})
	}
	finish("edit", "completed")
	for _, seq := range []int64{0, r1} {
		if _, err := c.Submit(ctx, id, protocol.SubmitRequest{WorkerID: w.Worker.ID, Summary: "outdated", RevisionSeq: seq}); !protocol.IsCode(err, protocol.ErrConflict) {
			t.Fatalf("old submission accepted during running tools: %v", err)
		}
	}
	if s := mustGetTaskSnapshot(t, ctx, c, id); len(s.Deliveries) != 0 || s.LatestBoardSeq != r2 || s.WorkerStates[0].Cursor.LastProcessedSeq != 0 {
		t.Fatalf("unexpected delivery or cursor advance: %+v", s)
	}
	finish("test", "failed")
	got := recvWithin(t, resumed, time.Second, "resume at tool boundary")
	if strings.Count(got, "first correction") != 1 || strings.Count(got, "second correction") != 1 || strings.Index(got, "first correction") > strings.Index(got, "second correction") {
		t.Fatalf("updates lost or out of order: %q", got)
	}
	if strings.Count(got, "revision_seq=") != 1 || !strings.Contains(got, fmt.Sprintf("revision_seq=%d", r2)) {
		t.Fatalf("expected a single submission for the latest revision: %q", got)
	}
	waitHandoffProcessed(t, c, w.Worker, r2)
}

func TestOnlyTargetedLeadPostsTriggerSteering(t *testing.T) {
	for _, tc := range []struct {
		name string
		post protocol.BoardPost
		want bool
	}{
		{"lead progress", protocol.BoardPost{AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{"reader"}}, true},
		{"lead revision", protocol.BoardPost{AuthorID: protocol.MemberLead, Kind: protocol.PostRevision, Recipients: []string{"reader"}}, true},
		{"lead group of named workers", protocol.BoardPost{AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{"peer", "reader"}}, true},
		{"lead broadcast", protocol.BoardPost{AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{protocol.MemberAll, "reader"}}, false},
		{"lead board-only", protocol.BoardPost{AuthorID: protocol.MemberLead, Kind: protocol.PostProgress}, false},
		{"lead to peer", protocol.BoardPost{AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{"peer"}}, false},
		{"peer progress", protocol.BoardPost{AuthorID: "peer", Kind: protocol.PostProgress, Recipients: []string{"reader"}}, false},
		{"next assignment", protocol.BoardPost{AuthorID: protocol.MemberLead, Kind: protocol.PostAssignment, Recipients: []string{"reader"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := steersWorker(tc.post, "reader"); got != tc.want {
				t.Fatalf("steering for %+v = %v, want %v", tc.post, got, tc.want)
			}
		})
	}
}
