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
	// A broadcast remains queued until a targeted update or the next prompt.
	note := lead.postToBoard(id, "Ordinary progress note", protocol.MemberAll)
	if note.Post.Kind != protocol.PostProgress {
		t.Fatalf("expected a progress message, got %s", note.Post.Kind)
	}
	select {
	case <-firstCancelled:
		t.Fatal("broadcast progress interrupted the running worker")
	case turn := <-turns:
		t.Fatalf("broadcast progress started a new turn: %q", turn.tc.PromptText)
	case req := <-steerings:
		t.Fatalf("broadcast progress sent a steering request: %+v", req)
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

func TestE2EDirectedProgressSteersWithoutRevising(t *testing.T) {
	for _, outcome := range []string{"unsupported", "methodNotFound", "injected", "promptRequired", "startedNewTurn", "rpcError", "rpcQuota"} {
		t.Run(outcome, func(t *testing.T) {
			testDirectedProgressSteersWithoutRevising(t, outcome)
		})
	}
}

func testDirectedProgressSteersWithoutRevising(t *testing.T, outcome string) {
	type activeTurn struct {
		tc  *fakeacp.TurnContext
		mcp *mcpSession
	}
	turns := make(chan activeTurn, 3)
	steerings := make(chan sdk.PromptRequest, 3)
	cancelled := make(chan struct{}, 1)
	finishOriginal := make(chan struct{})
	finishFollowup := make(chan struct{})
	allowSteering := make(chan struct{})
	testDone := make(chan struct{})
	opts := e2eRigOptions{Handlers: map[string]e2eWorkerHandler{
		"reader": func(ctx context.Context, tc *fakeacp.TurnContext, wmcp *mcpSession) (sdk.PromptResponse, error) {
			turns <- activeTurn{tc, wmcp}
			finish := finishFollowup
			if tc.Turn == 1 {
				finish = finishOriginal
			}
			select {
			case <-finish:
			case <-ctx.Done():
				cancelled <- struct{}{}
				return sdk.PromptResponse{StopReason: sdk.StopReasonCancelled}, nil
			case <-testDone:
			}
			return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
		},
	}}
	if outcome != "unsupported" {
		opts.OnSteer = func(ctx context.Context, req sdk.PromptRequest) (string, error) {
			steerings <- req
			switch outcome {
			case "injected":
				select {
				case <-allowSteering:
				case <-ctx.Done():
					return "", ctx.Err()
				case <-testDone:
				}
			case "methodNotFound":
				return "", sdk.NewMethodNotFound("_session/steering")
			case "rpcError":
				return "", sdk.NewInternalError(nil)
			case "rpcQuota":
				return "", &sdk.RequestError{Code: 429, Message: "rate limit"}
			}
			return outcome, nil
		}
	}
	rig := newE2ERig(t, opts)
	defer close(testDone)
	lead := rig.newLeadMCP()
	defer lead.close()
	id := rig.createTask(lead, "Progress", "Review a report", map[string]any{"worktree_mode": protocol.WorktreeOff})
	spawn := lead.spawn(id, e2eAssignment{name: "reader", role: protocol.RoleGeneral, initial: protocol.AssignmentReview, brief: "Review normal input"})
	waitForTurn := func(desc string) activeTurn {
		t.Helper()
		select {
		case turn := <-turns:
			return turn
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", desc)
			return activeTurn{}
		}
	}
	first := waitForTurn("original prompt")
	report := callMCP[protocol.SubmitResponse](first.mcp, "worker_submit", map[string]any{
		"assignment_seq": spawn.AssignmentPost.Seq, "summary": "Normal input accepted",
	})
	const direct = "Ordinary directed update"
	const broadcast = "Earlier broadcast update"
	const trailing = "Trailing broadcast update"
	const later = "Additional directed update"
	lead.postToBoard(id, broadcast, protocol.MemberAll)
	assertNoTurnChange := func() {
		t.Helper()
		select {
		case <-cancelled:
			t.Fatal("progress cancelled a running prompt")
		case turn := <-turns:
			t.Fatalf("progress started a new prompt: %q", turn.tc.PromptText)
		case req := <-steerings:
			t.Fatalf("unexpected steering request: %+v", req)
		case <-time.After(300 * time.Millisecond):
		}
	}
	assertNoTurnChange()
	note := lead.postToBoard(id, direct, spawn.Worker.ID).Post
	if note.Kind != protocol.PostProgress {
		t.Fatalf("expected a progress message, got %+v", note)
	}
	checkText := func(text string) {
		t.Helper()
		if strings.Count(text, direct) != 1 || strings.Count(text, broadcast) != 1 || strings.Index(text, broadcast) > strings.Index(text, direct) || strings.Contains(text, "revision_seq=") {
			t.Fatalf("progress should deliver the ordered queue without a revision: %q", text)
		}
	}
	if outcome != "unsupported" {
		select {
		case req := <-steerings:
			if req.SessionId != first.tc.SessionID || len(req.Prompt) != 1 || req.Prompt[0].Text == nil {
				t.Fatalf("unexpected native steering request: %+v", req)
			}
			checkText(req.Prompt[0].Text.Text)
		case <-time.After(5 * time.Second):
			t.Fatal("directed progress did not request native steering")
		}
	}

	var laterSeq int64
	if outcome == "injected" {
		// The first native update is still in flight. Coalesced wakes must
		// deliver the second update once, leaving trailing broadcasts queued.
		laterSeq = lead.postToBoard(id, later, spawn.Worker.Name).Post.Seq
		lead.postToBoard(id, trailing, protocol.MemberAll)
	}
	close(allowSteering)
	if outcome == "injected" {
		select {
		case req := <-steerings:
			if req.SessionId != first.tc.SessionID || len(req.Prompt) != 1 || req.Prompt[0].Text == nil {
				t.Fatalf("unexpected coalesced steering request: %+v", req)
			}
			text := req.Prompt[0].Text.Text
			if strings.Count(text, later) != 1 || strings.Contains(text, direct) || strings.Contains(text, broadcast) || strings.Contains(text, trailing) {
				t.Fatalf("coalesced steering should only send the new directed update: %q", text)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("coalesced progress was lost")
		}
	}
	assertNoTurnChange()
	before := rig.snapshot(id)
	if before.WorkerStates[0].Cursor.LastProcessedSeq >= note.Seq || workerStatusByID(before.Workers, spawn.Worker.ID) != protocol.WorkerRunning {
		t.Fatalf("progress advanced the processed cursor or stopped the original prompt: %+v", before.WorkerStates[0])
	}
	if len(before.Deliveries) != 1 || before.Deliveries[0].Seq != report.Delivery.Seq || before.Deliveries[0].Status != report.Delivery.Status {
		t.Fatalf("progress invalidated the existing delivery: %+v", before.Deliveries)
	}
	close(finishOriginal)
	uncertain := outcome == "startedNewTurn" || outcome == "rpcError" || outcome == "rpcQuota"
	if uncertain {
		waitUntilE2E(t, 5*time.Second, "uncertain progress delivery", func() bool {
			return workerStatusByID(rig.snapshot(id).Workers, spawn.Worker.ID) == protocol.WorkerFailed
		})
		lead.postToBoard(id, "Another directed update after failure", spawn.Worker.Name)
		assertNoTurnChange()
	} else {
		second := waitForTurn("queued progress after normal completion")
		if second.tc.SessionID != first.tc.SessionID || second.tc.Turn != 2 {
			t.Fatalf("queued progress did not continue the same session: %+v", second.tc)
		}
		if outcome == "injected" {
			text := second.tc.PromptText
			if !strings.Contains(text, trailing) || strings.Contains(text, direct) || strings.Contains(text, broadcast) || strings.Contains(text, later) {
				t.Fatalf("only the trailing broadcast should remain queued: %q", text)
			}
			if cursor := rig.snapshot(id).WorkerStates[0].Cursor; cursor.LastProcessedSeq != laterSeq {
				t.Fatalf("processed cursor should end at last acknowledged update: %+v", cursor)
			}
		} else {
			checkText(second.tc.PromptText)
		}
		close(finishFollowup)
		rig.waitForIdle(t.Context(), id, "progress processed", spawn.Worker.ID)
	}
	after := rig.snapshot(id)
	if (after.WorkerStates[0].Cursor.LastProcessedSeq >= note.Seq) == uncertain || len(after.Deliveries) != 1 || after.Deliveries[0].Seq != report.Delivery.Seq || after.Deliveries[0].Status != report.Delivery.Status {
		t.Fatalf("unexpected progress cursor or report state: %+v, %+v", after.WorkerStates[0], after.Deliveries)
	}
	if len(steerings)+len(turns)+len(cancelled) != 0 {
		t.Fatal("progress cancelled the prompt or was delivered again")
	}
	if !uncertain {
		if done := lead.completeTask(id, "Original report complete"); done.Status != protocol.TaskCompleted {
			t.Fatalf("ordinary progress caused a requirement to resubmit: %+v", done)
		}
	}
}
