package swarm

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func newHandoffTask(t *testing.T) (*Coordinator, protocol.Task, <-chan string) {
	t.Helper()
	prompts := make(chan string, 1)
	runtime := scriptedRuntime(func(_ context.Context, cfg SessionConfig) (WorkerSession, error) {
		if cfg.ResumeSessionID != "" {
			return nil, protocol.NewError(protocol.ErrConflict, "session/load unavailable")
		}
		return &scriptedSession{id: "test-native-session", driver: cfg.Profile.Agent, onPrompt: func(_ context.Context, prompt string, _ *scriptedSession) (TurnResult, error) {
			if strings.HasPrefix(prompt, "Context handoff") {
				prompts <- prompt
			}
			return TurnResult{StopReason: "end_turn"}, nil
		}}, nil
	})
	coord, workspace, _ := newTestCoordinator(t, runtime, newStubWorktree(), -1)
	created := mustCreateTask(t, context.Background(), coord, protocol.CreateTaskRequest{
		WorkspacePath: workspace, Title: "Handoff", Goal: "Continue current work", LeadAgent: protocol.AgentAntigravity,
		WorktreeMode: protocol.WorktreeOff,
	})
	return coord, created.Task, prompts
}

func spawnHandoffWorker(t *testing.T, coord *Coordinator, taskID, brief string) (protocol.Worker, string) {
	t.Helper()
	resp := mustSpawnWorker(t, context.Background(), coord, taskID, protocol.SpawnWorkerRequest{Name: "fixer", ProfileID: "self", Brief: brief})
	w := resp.Worker
	waitWorkersStatus(t, context.Background(), coord, protocol.WorkerIdle, w.ID)
	return w, w.WorktreePath
}

func postHandoffAssignment(t *testing.T, coord *Coordinator, worker protocol.Worker, kind protocol.AssignmentType, body string) protocol.BoardPost {
	t.Helper()
	res := mustPostMessage(t, context.Background(), coord, worker.TaskID, protocol.PostMessageRequest{
		Kind: protocol.PostAssignment, Recipients: []string{worker.ID}, AssignmentType: kind, Body: body,
	})
	return res.Post
}

func addHandoffTraffic(t *testing.T, coord *Coordinator, taskID string) {
	t.Helper()
	for range 55 {
		if _, err := coord.PostMessage(context.Background(), taskID, protocol.PostMessageRequest{Kind: protocol.PostProgress, Body: "Unrelated traffic"}); err != nil {
			t.Fatal(err)
		}
	}
}

func waitHandoffProcessed(t *testing.T, coord *Coordinator, worker protocol.Worker, seq int64) {
	t.Helper()
	waitUntil(t, 2*time.Second, "worker processed addressed board post", func() bool {
		cur, err := coord.Store().GetMemberCursor(context.Background(), worker.TaskID, worker.ID)
		return err == nil && cur.LastProcessedSeq >= seq
	})
}

func receiveHandoffPrompt(t *testing.T, prompts <-chan string) string {
	t.Helper()
	select {
	case prompt := <-prompts:
		return prompt
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not receive handoff prompt")
		return ""
	}
}

func requireHandoffText(t *testing.T, prompt string, expected ...string) {
	t.Helper()
	for _, text := range expected {
		if !strings.Contains(prompt, text) {
			t.Fatalf("handoff missing %q:\n%s", text, prompt)
		}
	}
}

func TestInitialWorkerPromptGoalDeduplication(t *testing.T) {
	task := protocol.Task{Title: "CSV export", Goal: "Fix CSV quoting", Round: 1}
	worker := protocol.Worker{Name: "reviewer", Role: protocol.RoleGeneral, WorktreePath: "/repo"}
	for _, tc := range []struct {
		name, brief string
	}{
		{"same", task.Goal},
		{"contains goal", task.Goal + " and check empty records"},
		{"narrow scope", "CSV quoting"},
		{"different", "Check empty records"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assignment := protocol.BoardPost{Seq: 1, Body: tc.brief, Metadata: map[string]any{"assignment_type": "review"}}
			prompt := buildInitialWorkerPrompt(task, worker, assignment, nil)
			t.Logf("initial prompt length: %d characters", utf8.RuneCountInString(prompt))
			requireHandoffText(t, prompt, task.Goal, "Assignment #1 (review):\n"+tc.brief)
			if strings.Count(prompt, task.Goal) != 1 {
				t.Fatalf("goal repeated in initial prompt:\n%s", prompt)
			}
		})
	}
}

func TestHandoffGoalDeduplication(t *testing.T) {
	for _, tc := range []struct {
		name, brief string
	}{
		{"goal included", "Continue current work; check empty records"},
		{"goal in truncated tail", "Check empty records " + strings.Repeat("中", 1500) + " Continue current work"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, task, prompts := newHandoffTask(t)
			worker, _ := spawnHandoffWorker(t, c, task.ID, tc.brief)
			result, err := c.RetryWorker(t.Context(), task.ID, worker.ID, protocol.RetryWorkerRequest{})
			if err != nil || result.Handoff != "context_injection" {
				t.Fatalf("fallback: %+v %v", result, err)
			}
			prompt := receiveHandoffPrompt(t, prompts)
			t.Logf("handoff prompt length: %d characters", utf8.RuneCountInString(prompt))
			requireHandoffText(t, prompt, task.Goal, "[assignment]", "empty records")
			if strings.Count(prompt, task.Goal) != 1 {
				t.Fatalf("goal repeated in handoff prompt:\n%s", prompt)
			}
		})
	}
}

func TestVerifierPromptDistinguishesReportsFromVerdicts(t *testing.T) {
	task := protocol.Task{Title: "CSV export", Goal: "Fix CSV quoting", Round: 1}
	worker := protocol.Worker{Name: "check", Role: protocol.RoleVerifier, WorktreePath: "/repo"}
	assignment := protocol.BoardPost{Seq: 1, Body: task.Goal, Metadata: map[string]any{"assignment_type": "review"}}
	prompt := buildInitialWorkerPrompt(task, worker, assignment, nil)
	requireHandoffText(t, prompt, "Independent review/investigation (read-only)", "worker_submit(assignment_seq)",
		"Paired check:", "worker_verdict(delivery_seq", "Combined check:", "review_assignment_seq", "delivery_seqs from covered_submits")
}

func TestSessionLoadFallbackCarriesOnlyAssignedCurrentWork(t *testing.T) {
	ctx := t.Context()
	c, task, prompts := newHandoffTask(t)
	old, _ := spawnHandoffWorker(t, c, task.ID, "prior round brief")
	previous := mustSubmit(t, ctx, c, task.ID, protocol.SubmitRequest{WorkerID: old.ID, Summary: "prior round delivery"})
	_, err := c.Verdict(ctx, task.ID, protocol.VerdictRequest{DeliverySeq: previous.Post.Seq, Result: protocol.VerdictPass, Summary: "prior round accepted"})
	testutil.NoError(t, err)
	_, err = c.CompleteTask(ctx, task.ID, protocol.CompleteTaskRequest{Summary: "prior round completed"})
	testutil.NoError(t, err)
	isolated := true
	_, err = c.ReopenTask(ctx, task.ID, protocol.ReopenTaskRequest{Isolated: &isolated})
	testutil.NoError(t, err)
	current, workspace := spawnHandoffWorker(t, c, task.ID, "new brief")
	if old.ID == current.ID {
		t.Fatal("reused worker ID")
	}
	other := mustSpawnWorker(t, ctx, c, task.ID, protocol.SpawnWorkerRequest{Name: "peer", InitialAssignment: protocol.AssignmentReview, ProfileID: "self", Brief: "secret brief"})
	mustSubmit(t, ctx, c, task.ID, protocol.SubmitRequest{WorkerID: other.Worker.ID, Summary: "secret findings"})
	assignment := postHandoffAssignment(t, c, current, protocol.AssignmentImplementation, "new specification "+strings.Repeat("中", 1500)+" hidden tail")
	waitHandoffProcessed(t, c, current, assignment.Seq)
	sub := mustSubmit(t, ctx, c, task.ID, protocol.SubmitRequest{AssignmentSeq: assignment.Seq, WorkerID: current.ID, Summary: "candidate one"})
	verdict, err := c.Verdict(ctx, task.ID, protocol.VerdictRequest{DeliverySeq: sub.Post.Seq, Result: protocol.VerdictFail, Summary: "restore quote escaping"})
	testutil.NoError(t, err)
	waitHandoffProcessed(t, c, current, verdict.Post.Seq)
	addHandoffTraffic(t, c, task.ID)
	result, err := c.RetryWorker(ctx, task.ID, current.ID, protocol.RetryWorkerRequest{Prompt: "check edge cases"})
	if err != nil || result.Handoff != "context_injection" {
		t.Fatalf("fallback: %+v %v", result, err)
	}
	prompt := receiveHandoffPrompt(t, prompts)
	requireHandoffText(t, prompt, workspace, task.Goal, "new brief", "new specification", "... (truncated)", fmt.Sprintf("#%d [submit]", sub.Post.Seq), sub.Post.Body, sub.RefSHA, verdict.Post.Body, "check edge cases", "worker_submit", "assignment_seq")
	if !utf8.ValidString(prompt) {
		t.Fatal("truncated across a UTF-8 boundary")
	}
	for _, excluded := range []string{"prior round brief", "prior round delivery", "prior round accepted", "secret findings", "secret brief", "hidden tail", "Unrelated traffic"} {
		if strings.Contains(prompt, excluded) {
			t.Fatalf("handoff exposed %q", excluded)
		}
	}
}
