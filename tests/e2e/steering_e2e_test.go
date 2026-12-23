package e2e_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/tests/fakeacp"
)

func TestE2ERevisionSteersRunningWorker(t *testing.T) {
	for _, outcome := range []string{"unsupported", "methodNotFound", "injected", "promptRequired", "startedNewTurn", "rpcError"} {
		t.Run(outcome, func(t *testing.T) {
			testRevisionSteersRunningWorker(t, outcome)
		})
	}
}

func testRevisionSteersRunningWorker(t *testing.T, outcome string) {
	type activeTurn struct {
		tc  *fakeacp.TurnContext
		mcp *mcpSession
	}
	turns := make(chan activeTurn, 4)
	steerings := make(chan sdk.PromptRequest, 4)
	firstCancelled := make(chan struct{})
	endOriginal := make(chan struct{})
	finishRevision := make(chan struct{})
	testDone := make(chan struct{})
	const original = "Review the normal input"
	const revised = "Review empty input instead and report its behavior"

	opts := e2eRigOptions{Handlers: map[string]e2eWorkerHandler{
		"reader": func(ctx context.Context, tc *fakeacp.TurnContext, wmcp *mcpSession) (sdk.PromptResponse, error) {
			select {
			case turns <- activeTurn{tc: tc, mcp: wmcp}:
			case <-testDone:
				return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
			}
			finish := finishRevision
			if tc.Turn == 1 && outcome != "injected" {
				finish = endOriginal
			}
			select {
			case <-finish:
			case <-ctx.Done():
				if tc.Turn == 1 {
					close(firstCancelled)
				}
				return sdk.PromptResponse{StopReason: sdk.StopReasonCancelled}, nil
			case <-testDone:
			}
			return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
		},
	}}
	if outcome != "unsupported" {
		opts.OnSteer = func(ctx context.Context, req sdk.PromptRequest) (string, error) {
			select {
			case steerings <- req:
			case <-ctx.Done():
				return "", ctx.Err()
			}
			switch outcome {
			case "methodNotFound":
				return "", sdk.NewMethodNotFound("_session/steering")
			case "rpcError":
				return "", sdk.NewInternalError(nil)
			}
			return outcome, nil
		}
	}
	rig := newE2ERig(t, opts)
	defer close(testDone)
	lead := rig.newLeadMCP()
	defer lead.close()
	id := rig.createTask(lead, "Steer a review", "Check the requested input behavior", map[string]any{"worktree_mode": protocol.WorktreeOff})
	spawn := lead.spawn(id, e2eAssignment{name: "reader", role: protocol.RoleGeneral, initial: protocol.AssignmentReview, brief: original})
	if spawn.AssignmentPost == nil {
		t.Fatal("missing original assignment")
	}
	assignment := spawn.AssignmentPost.Seq
	waitForTurn := func(desc string) activeTurn {
		t.Helper()
		select {
		case turn := <-turns:
			return turn
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for %s", desc)
			return activeTurn{}
		}
	}
	first := waitForTurn("original prompt")
	if first.tc.Turn != 1 || !strings.Contains(first.tc.PromptText, original) || !strings.Contains(first.tc.PromptText, fmt.Sprintf("Assignment #%d", assignment)) {
		t.Fatalf("unexpected first prompt: %q (turn %d)", first.tc.PromptText, first.tc.Turn)
	}
	// A directed progress message wakes an idle worker, but cannot interrupt this turn.
	note := lead.postToBoard(id, "Ordinary progress note", spawn.Worker.Name)
	if note.Post.Kind != protocol.PostProgress {
		t.Fatalf("expected a progress message, got %s", note.Post.Kind)
	}
	select {
	case <-firstCancelled:
		t.Fatal("ordinary progress interrupted the running worker")
	case turn := <-turns:
		t.Fatalf("ordinary progress started a new turn: %q", turn.tc.PromptText)
	case req := <-steerings:
		t.Fatalf("ordinary progress sent a steering request: %+v", req)
	case <-time.After(300 * time.Millisecond):
	}
	if status := workerStatusByID(rig.snapshot(id).Workers, spawn.Worker.ID); status != protocol.WorkerRunning {
		t.Fatalf("worker status after an ordinary progress note: %s", status)
	}

	revision := callMCP[protocol.PostMessageResponse](lead, "swarm_post", map[string]any{
		"task_id": id, "kind": "revision", "assignment_seq": assignment, "body": revised,
	}).Post
	if revision.Kind != protocol.PostRevision || revision.Seq <= note.Post.Seq || revision.MetaInt64("assignment_seq") != assignment {
		t.Fatalf("revision did not update the original assignment: %+v", revision)
	}
	currentTurn := first
	var revisionPrompt string
	if outcome != "unsupported" {
		select {
		case req := <-steerings:
			if req.SessionId != first.tc.SessionID || len(req.Prompt) != 1 || req.Prompt[0].Text == nil {
				t.Fatalf("unexpected native steering request: %+v", req)
			}
			var meta struct {
				IdleBehavior string `json:"idleBehavior"`
			}
			if err := req.Meta.Get("steering", &meta); err != nil || meta.IdleBehavior != "promptRequired" {
				t.Fatalf("expected promptRequired idle behavior, got %+v (%v)", meta, err)
			}
			revisionPrompt = req.Prompt[0].Text.Text
		case <-time.After(5 * time.Second):
			t.Fatal("revision did not send a native steering request")
		}
	}
	switch outcome {
	case "startedNewTurn", "rpcError":
		// The agent may already have accepted the input. Never resend it.
		waitUntilE2E(t, 5*time.Second, "uncertain steering delivery", func() bool {
			return workerStatusByID(rig.snapshot(id).Workers, spawn.Worker.ID) == protocol.WorkerFailed
		})
		if rig.snapshot(id).WorkerStates[0].Cursor.LastProcessedSeq >= revision.Seq || len(turns)+len(steerings) != 0 {
			t.Fatal("unconfirmed revision was marked processed or sent again")
		}
		return
	case "promptRequired":
		close(endOriginal)
	case "methodNotFound", "unsupported":
		select {
		case <-firstCancelled:
		case <-time.After(5 * time.Second):
			t.Fatal("fallback did not cancel the running ACP prompt")
		}
	}
	if outcome != "injected" {
		second := waitForTurn("revised prompt")
		if second.tc.Server != first.tc.Server || second.tc.SessionID != first.tc.SessionID || second.tc.Turn != 2 {
			t.Fatalf("revision did not resume the original ACP session: first %s turn %d, second %s turn %d", first.tc.SessionID, first.tc.Turn, second.tc.SessionID, second.tc.Turn)
		}
		currentTurn = second
		revisionPrompt = second.tc.PromptText
	}
	for _, want := range []string{revised, "Ordinary progress note", fmt.Sprintf("assignment_seq=%d", assignment), fmt.Sprintf("revision_seq=%d", revision.Seq)} {
		if !strings.Contains(revisionPrompt, want) {
			t.Fatalf("revised prompt missing %q: %q", want, revisionPrompt)
		}
	}
	currentTurn.mcp.expectToolError("worker_submit", map[string]any{
		"assignment_seq": assignment, "summary": "Stale report on the normal input",
	}, "revision")
	currentTurn.mcp.expectToolError("worker_submit", map[string]any{
		"assignment_seq": assignment, "revision_seq": note.Post.Seq, "summary": "Report under the wrong revision",
	}, "revision")
	if snapshot := rig.snapshot(id); len(snapshot.Deliveries) != 0 {
		t.Fatalf("stale submissions produced deliveries: %+v", snapshot.Deliveries)
	}
	current := callMCP[protocol.SubmitResponse](currentTurn.mcp, "worker_submit", map[string]any{
		"assignment_seq": assignment, "revision_seq": revision.Seq, "summary": "Empty input is accepted",
	})
	if current.Delivery.AssignmentSeq != assignment || current.Post.Seq <= revision.Seq {
		t.Fatalf("revised report did not complete the original assignment: %+v", current)
	}
	board := callMCP[protocol.ListBoardResponse](lead, "swarm_board", map[string]any{
		"task_id": id, "seqs": []int64{current.Post.Seq},
	})
	if len(board.Posts) != 1 || board.Posts[0].MetaInt64("revision_seq") != revision.Seq {
		t.Fatalf("submitted evidence did not retain its revision number: %+v", board.Posts)
	}
	close(finishRevision)
	rig.waitForIdle(t.Context(), id, "revised worker finished", spawn.Worker.ID)
	if outcome == "injected" || outcome == "promptRequired" {
		select {
		case <-firstCancelled:
			t.Fatal("native steering cancelled the original prompt")
		default:
		}
	}
	if len(turns)+len(steerings) != 0 {
		t.Fatal("duplicate revision delivery")
	}
	if done := lead.completeTask(id, "Reviewed empty input"); done.Status != protocol.TaskCompleted {
		t.Fatalf("task did not complete with the revised report: %+v", done)
	}
}
