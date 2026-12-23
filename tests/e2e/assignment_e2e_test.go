package e2e_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
	"github.com/stillpluto/swarx/tests/fakeacp"
)

func TestE2ELeadProfileSetup(t *testing.T) {
	rig := newE2ERig(t, e2eRigOptions{})
	lead := rig.newLeadMCP()
	defer lead.close()
	args := map[string]any{"id": "review", "agent": "codex", "model": "gpt-5.4-codex"}
	lead.expectToolError("swarm_set_profile", args, "scope")
	args["scope"] = "repo"
	saved := callMCP[protocol.ProfileView](lead, "swarm_set_profile", args)
	if saved.ID != "review" || saved.Source != "repo" {
		t.Fatalf("wrong saved preset: %+v", saved)
	}
	args["thinking"] = "medium"
	lead.callTool("swarm_set_profile", args, nil)
	list := callMCP[protocol.ListProfilesResponse](lead, "swarm_list_profiles", map[string]any{"agent": "codex"})
	if len(list.Catalogs) != 0 || len(list.Profiles) != 1 || list.Profiles[0].Thinking != "medium" {
		t.Fatalf("expected only updated preset, got %+v", list)
	}
	taskID := rig.createTask(lead, "Review", "Use the saved preset", nil)
	reader := lead.spawn(taskID, e2eAssignment{name: "reader", profile: saved.ID, role: protocol.RoleGeneral, initial: protocol.AssignmentReview, brief: "Read only"})
	rig.waitForIdle(t.Context(), taskID, "named preset", reader.Worker.ID)
	if reader.Worker.ProfileID != saved.ID || reader.Worker.Driver != saved.Agent {
		t.Fatalf("wrong worker selection: %+v", reader.Worker)
	}
}

func TestE2EAssignmentRouting(t *testing.T) {
	type delivery struct{ name, prompt string }
	deliveries := make(chan delivery, 20)
	capture := func(name string) e2eWorkerHandler {
		return func(_ context.Context, tc *fakeacp.TurnContext, _ *mcpSession) (sdk.PromptResponse, error) {
			deliveries <- delivery{name, tc.PromptText}
			return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
		}
	}
	rig := newE2ERig(t, e2eRigOptions{Handlers: map[string]e2eWorkerHandler{
		"alice": capture("alice"), "bob": capture("bob"),
	}})
	lead := rig.newLeadMCP()
	defer lead.close()
	id := rig.createTask(lead, "Route assignments", "Check named recipient routing", map[string]any{"worktree_mode": protocol.WorktreeOff})
	alice := lead.spawn(id, e2eAssignment{name: "alice", role: protocol.RoleGeneral, initial: protocol.AssignmentReview, brief: "Original Alice review"})
	bob := lead.spawn(id, e2eAssignment{name: "bob", role: protocol.RoleGeneral, initial: protocol.AssignmentReview, brief: "Original Bob review"})
	rig.waitForIdle(t.Context(), id, "initial turns", alice.Worker.ID, bob.Worker.ID)
	aliceMCP := rig.workerMCP(alice.Worker)
	defer aliceMCP.close()
	for _, check := range []struct {
		got, want []string
	}{
		{lead.listTools(), []string{"swarm_team", "swarm_list_profiles", "swarm_set_profile", "swarm_create", "swarm_spawn", "swarm_status", "swarm_board", "swarm_post", "swarm_wait", "swarm_manage"}},
		{aliceMCP.listTools(), []string{"worker_post", "worker_submit", "worker_verdict", "worker_ask_lead", "worker_read_board", "worker_diff"}},
	} {
		slices.Sort(check.got)
		slices.Sort(check.want)
		if !slices.Equal(check.got, check.want) {
			t.Fatalf("unexpected default MCP tools: got %v, want %v", check.got, check.want)
		}
	}
	if alice.AssignmentPost == nil || bob.AssignmentPost == nil || alice.AssignmentPost.Seq == bob.AssignmentPost.Seq {
		t.Fatalf("spawn did not persist distinct numbered assignments: %+v %+v", alice, bob)
	}
	question := callMCP[protocol.PostMessageResponse](aliceMCP, "worker_ask_lead", map[string]any{
		"question": "Which sample should the review use?",
	})
	snapshot := rig.snapshot(id)
	if len(snapshot.PendingClarifications) != 1 || snapshot.PendingClarifications[0].Seq != question.Post.Seq {
		t.Fatalf("clarification did not appear in the authoritative task snapshot: %+v", snapshot.PendingClarifications)
	}
	const answer = "Use the contract sample from the user"
	callMCP[protocol.PostMessageResponse](lead, "swarm_post", map[string]any{
		"task_id": id, "kind": "reply", "reply_to_seq": question.Post.Seq, "body": answer,
	})
	waitUntilE2E(t, 5*time.Second, "reply resumes the waiting reviewer", func() bool {
		select {
		case got := <-deliveries:
			return got.name == "alice" && strings.Contains(got.prompt, answer)
		default:
			return false
		}
	})
	rig.waitForIdle(t.Context(), id, "reviewer resumed", alice.Worker.ID)
	if pending := rig.snapshot(id).PendingClarifications; len(pending) != 0 {
		t.Fatalf("answered clarification still pending: %+v", pending)
	}
	report := aliceMCP.submit("Original review complete", alice.AssignmentPost.Seq)
	lead.manageVerdict(id, report, "accept")
	note := lead.postToBoard(id, "For the board @alice and @bob")
	if note.Post.Kind != protocol.PostProgress || len(note.Post.Recipients) != 0 {
		t.Fatalf("ordinary note should be a non-addressed update: %+v", note.Post)
	}

	token, ok := rig.srv.Coordinator().WorkerToken(alice.Worker.ID)
	if !ok {
		t.Fatal("missing worker credential")
	}
	authenticatedWorker := client.New(client.Options{SocketPath: rig.sockPath, DisableAutoStart: true, WorkerID: alice.Worker.ID, WorkerToken: token})
	defer authenticatedWorker.Close()
	request := protocol.PostMessageRequest{
		AuthorID: protocol.MemberLead, Kind: protocol.PostAssignment,
		AssignmentType: protocol.AssignmentReview, Body: "Review follow-up",
		Recipients: []string{bob.Worker.Name},
	}
	if _, err := authenticatedWorker.PostMessage(t.Context(), id, request); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("worker masqueraded as lead to issue work: %v", err)
	}

	const followup = "Please review the remaining edge case"
	posted := callMCP[protocol.PostMessageResponse](lead, "swarm_post", map[string]any{
		"task_id": id, "kind": "assignment", "assignment_type": "review", "body": followup, "to": []string{alice.Worker.ID},
	}).Post
	if posted.Kind != protocol.PostAssignment || posted.Seq <= alice.AssignmentPost.Seq {
		t.Fatalf("follow-up did not create a distinct assignment: %+v", posted)
	}
	waitUntilE2E(t, 5*time.Second, "explicit assignment wakes only Alice", func() bool {
		select {
		case got := <-deliveries:
			if !strings.Contains(got.prompt, followup) {
				return false
			}
			if got.name != "alice" {
				t.Fatalf("assignment routed to wrong member: %+v", got)
			}
			return strings.Contains(got.prompt, fmt.Sprintf("#%d", posted.Seq))
		default:
			return false
		}
	})
	got, err := rig.cli.ListBoard(t.Context(), id, client.ListBoardOptions{Seqs: []int64{posted.Seq}})
	testutil.NoError(t, err)
	if len(got.Posts) != 1 || got.Posts[0].Seq != posted.Seq || got.Posts[0].Body != followup {
		t.Fatalf("explicitly addressed assignment missing by sequence: %+v", got)
	}
}

func TestE2EBlindReviewReopenAndReadOnlyNotificationCursor(t *testing.T) {
	rig := newE2ERig(t, e2eRigOptions{})
	lead := rig.newLeadMCP()
	defer lead.close()
	id := rig.createTask(lead, "Blind reviews", "Independently investigate the issue", map[string]any{"isolated": true, "worktree_mode": protocol.WorktreeOff})
	a := lead.spawn(id, e2eAssignment{name: "a", role: protocol.RoleGeneral, initial: protocol.AssignmentReview, brief: "Review independently"})
	b := lead.spawn(id, e2eAssignment{name: "b", role: protocol.RoleGeneral, initial: protocol.AssignmentReview, brief: "Review independently"})
	rig.waitForIdle(t.Context(), id, "both blind reviewers ready", a.Worker.ID, b.Worker.ID)
	aMCP, bMCP := rig.workerMCP(a.Worker), rig.workerMCP(b.Worker)
	defer aMCP.close()
	defer bMCP.close()
	const secretA = "private draft from reviewer A"
	const secretB = "private draft from reviewer B"
	reportA := aMCP.submit(secretA, a.AssignmentPost.Seq)
	reportB := bMCP.submit(secretB, b.AssignmentPost.Seq)
	if reportA.Delivery.VersionKind != protocol.VersionReport || reportB.Delivery.VersionKind != protocol.VersionReport {
		t.Fatalf("independent observations should be report deliveries: %+v %+v", reportA.Delivery, reportB.Delivery)
	}

	for _, check := range []struct {
		who     *mcpSession
		other   protocol.SubmitResponse
		content string
	}{{aMCP, reportB, secretB}, {bMCP, reportA, secretA}} {
		if posts := check.who.readWorkerBoard(check.other.Post.Seq); len(posts) != 0 {
			t.Fatalf("isolated member can read another report by sequence: %+v", posts)
		}
		if posts := check.who.readWorkerBoard(); slices.ContainsFunc(posts, func(p protocol.BoardPost) bool {
			return strings.Contains(p.Body, check.content)
		}) {
			t.Fatal("isolated member can read another report through a board page")
		}
	}
	aMCP.expectToolError("worker_post", map[string]any{"body": secretA, "to": []string{b.Worker.Name}})

	// Reading a specific report through the lead's normal MCP board endpoint
	// and then checking status must leave the server-side wait cursor untouched.
	before := rig.snapshot(id)
	board := callMCP[protocol.ListBoardResponse](lead, "swarm_board", map[string]any{
		"task_id": id, "seqs": []int64{reportA.Post.Seq, reportB.Post.Seq},
	})
	if len(board.Posts) != 2 {
		t.Fatalf("lead could not read both reports: %+v", board)
	}
	callMCP[protocol.TaskSnapshot](lead, "swarm_status", map[string]any{"task_id": id})
	after := rig.snapshot(id)
	if after.Task.LeadWaitSeq != before.Task.LeadWaitSeq || after.UnreadLeadCount != before.UnreadLeadCount {
		t.Fatalf("lead board/status consumed notification: %d -> %d", before.Task.LeadWaitSeq, after.Task.LeadWaitSeq)
	}
	seenA := false
	for i := 0; i < 12; i++ {
		waited := callMCP[protocol.WaitResponse](lead, "swarm_wait", map[string]any{"task_id": id, "timeout_seconds": 1})
		event := waited.Event
		if event.Seq == reportA.Post.Seq || (event.Post != nil && event.Post.Seq == reportA.Post.Seq) {
			seenA = true
			break
		}
		if event.Type == protocol.EventHeartbeat {
			break
		}
	}
	if !seenA {
		t.Fatal("previously read report was not returned by the normal wait path")
	}

	lead.manageVerdict(id, reportA, "accept")
	lead.manageVerdict(id, reportB, "accept")
	if completed := lead.completeTask(id, "Round one independent results retained"); completed.Status != protocol.TaskCompleted {
		t.Fatalf("round one failed to close: %+v", completed)
	}
	reopened := callMCP[protocol.CreateTaskResponse](lead, "swarm_create", map[string]any{
		"reuse_task_id": id, "reopen": true, "workspace_path": rig.repoDir,
		"title": "Discuss disagreement", "goal": "Discuss only the forwarded issue", "lead_agent": "agy",
		"worktree_mode": protocol.WorktreeOff,
	})
	if reopened.Task.ID != id || reopened.Task.Round != 2 || reopened.Task.Isolated {
		t.Fatalf("explicit reopening did not start a fresh shared round: %+v", reopened)
	}
	newA := lead.spawn(id, e2eAssignment{name: "a", role: protocol.RoleGeneral, initial: protocol.AssignmentReview, brief: "Discuss forwarded issue"})
	newB := lead.spawn(id, e2eAssignment{name: "b", role: protocol.RoleGeneral, initial: protocol.AssignmentReview, brief: "Discuss forwarded issue"})
	if newA.Worker.ID == a.Worker.ID || newB.Worker.ID == b.Worker.ID {
		t.Fatal("same-name workers reused old round identity")
	}
	rig.waitForIdle(t.Context(), id, "round two workers ready", newA.Worker.ID, newB.Worker.ID)
	member := rig.workerMCP(newA.Worker)
	defer member.close()
	if posts := member.readWorkerBoard(reportA.Post.Seq, reportB.Post.Seq); len(posts) != 0 {
		t.Fatalf("round two same-name worker read blind drafts: %+v", posts)
	}
	forwarded := lead.postToBoard(id, "Forwarded disagreement: compare the ordering only", newA.Worker.Name, newB.Worker.Name)
	if posts := member.readWorkerBoard(forwarded.Post.Seq); len(posts) != 1 || posts[0].Body != forwarded.Post.Body {
		t.Fatalf("round two did not receive explicitly forwarded discussion: %+v", posts)
	}
}

func TestE2ELeadCompletionAfterRevision(t *testing.T) {
	rig := newE2ERig(t, e2eRigOptions{})
	lead := rig.newLeadMCP()
	defer lead.close()
	id := rig.createTask(lead, "Review", "Check edge cases", nil)
	spawn := lead.spawn(id, e2eAssignment{name: "reader", role: protocol.RoleGeneral, initial: protocol.AssignmentReview, brief: "Review input"})
	rig.waitForIdle(t.Context(), id, "initial review", spawn.Worker.ID)
	reader := rig.workerMCP(spawn.Worker)
	defer reader.close()
	assignment := spawn.AssignmentPost.Seq
	first := reader.submit("first report", assignment)
	lead.expectToolError("swarm_manage", map[string]any{"task_id": id, "action": "complete", "interrupt": true})
	revision := callMCP[protocol.PostMessageResponse](lead, "swarm_post", map[string]any{
		"task_id": id, "kind": "revision", "assignment_seq": assignment, "body": "Check empty input too",
	})
	rig.waitForIdle(t.Context(), id, "revision", spawn.Worker.ID)
	lead.expectToolError("swarm_manage", map[string]any{"task_id": id, "action": "complete"})
	report := strings.Repeat("边界检查通过。", 500)
	last := callMCP[protocol.SubmitResponse](reader, "worker_submit", map[string]any{"summary": report, "revision_seq": revision.Post.Seq})
	if last.Delivery.AssignmentSeq != assignment || last.Post.Seq <= first.Post.Seq || last.Post.Body != "" || last.Delivery.Summary != "" {
		t.Fatalf("revision was not submitted against the original assignment: %+v", last.Delivery)
	}
	got := callMCP[protocol.WaitResponse](lead, "swarm_wait", map[string]any{"task_id": id, "timeout_seconds": 1}).Event
	if got.Seq != last.Post.Seq || got.AssignmentSeq != assignment || got.Post != nil || got.Ready != nil || len(got.Summary) > 240 || !strings.Contains(got.Summary, "边界检查通过") {
		t.Fatalf("expected a single compact, current result: %+v", got)
	}
	replay := callMCP[protocol.WaitResponse](lead, "swarm_wait", map[string]any{"task_id": id, "since_seq": 0, "timeout_seconds": 1, "detail": true}).Event
	if replay.Post == nil || replay.Post.Body != report {
		t.Fatal("full evidence was not retrievable")
	}
	current := callMCP[protocol.TaskSnapshot](lead, "swarm_status", map[string]any{"task_id": id})
	if !current.Task.LeadCompletion || len(current.Assignments) != 1 || len(current.Deliveries) != 1 || current.Verification != "unverified" || !strings.Contains(current.NextAction, "complete") {
		t.Fatalf("unexpected completion guidance: %+v", current)
	}
	if done := lead.completeTask(id, "Read the report"); done.Status != protocol.TaskCompleted {
		t.Fatalf("unpaired delivery required a verdict: %v", done.Status)
	}
	full := callMCP[protocol.TaskSnapshot](lead, "swarm_status", map[string]any{"task_id": id, "detail": true})
	if full.Verification != "unverified" || len(full.Deliveries) != 2 || full.Deliveries[0].Status != protocol.DeliverySuperseded ||
		full.Deliveries[1].Status != protocol.DeliveryUnverified || full.Deliveries[1].VerdictSeq != 0 || full.Deliveries[1].Summary != report {
		t.Fatalf("closure lost evidence or invented a verdict: %+v", full.Deliveries)
	}
}
