package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/store"
	"github.com/stillpluto/swarx/internal/swarm"
	"github.com/stillpluto/swarx/internal/testutil"
)

func contextEvent(root, conversation, call string, step int) protocol.ContextIngestRequest {
	return protocol.ContextIngestRequest{
		ConversationID: conversation, Root: root, Step: step, ToolCallID: call, Command: "go test ./...",
		Result: "Command exited with code 1.\n\nCommand output:\n--- FAIL: TestStopBeforeCreate\n01 stop\n02 create\n",
	}
}

func TestContextBindingRequiresMatchingSourceGenerationAndRound(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)
	h.lead = h.leadClient("agy:a")
	hook := h.leadClient("shell:other")
	first := h.createTask(protocol.CreateTaskRequest{Title: "Collect here"})
	other := h.createTask(protocol.CreateTaskRequest{Title: "Same root, other task"})
	enable := protocol.ContextControlRequest{Action: "enable", Root: h.repo, Step: new(3)}
	check := func(req protocol.ContextIngestRequest, want bool) {
		t.Helper()
		res, err := hook.IngestContext(ctx, req)
		testutil.NoError(t, err)
		if res.Stored != want {
			t.Fatalf("call=%s step=%d stored=%v want=%v", req.ToolCallID, req.Step, res.Stored, want)
		}
	}
	status := func(id string) protocol.ContextStatus {
		t.Helper()
		res, err := hook.ControlContext(ctx, id, protocol.ContextControlRequest{Action: "status"})
		testutil.NoError(t, err)
		return *res
	}
	event := contextEvent(h.repo, "a", "call-1", 5)
	check(event, false)
	if _, err := hook.ControlContext(ctx, first.ID, enable); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("unrelated host enabled a task: %v", err)
	}
	wrong := enable
	wrong.Root = t.TempDir()
	if _, err := h.lead.ControlContext(ctx, first.ID, wrong); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("wrong root: %v", err)
	}
	_, err := h.lead.ControlContext(ctx, first.ID, enable)
	testutil.NoError(t, err)
	if _, err := h.lead.ControlContext(ctx, other.ID, enable); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("ambiguous binding: %v", err)
	}
	check(contextEvent(h.repo, "a", "before-enable", 2), false)
	check(contextEvent(h.repo, "a", "enable-step", 3), false)
	check(contextEvent(h.repo, "b", "wrong-session", 4), false)
	check(contextEvent(wrong.Root, "a", "wrong-root", 4), false)
	bad := contextEvent(h.repo, "a", "secret", 4)
	bad.Result += "\napi_key=mock-credential"
	check(bad, false)
	if got := status(first.ID); got.LastSkip != "excluded output" || got.Observations != 0 {
		t.Fatalf("unsafe output was not excluded: %+v", got)
	}
	bad.Result = "Command ID: background"
	check(bad, false)
	if got := status(first.ID); got.LastSkip != "no completed command output" {
		t.Fatalf("missing skip diagnosis: %+v", got)
	}
	bad = event
	bad.Command = "go test ./...; echo extra"
	check(bad, false)
	alias := filepath.Join(t.TempDir(), "project")
	testutil.NoError(t, os.Symlink(h.repo, alias))
	event.Root = alias
	check(event, true)
	check(event, false)
	if got := status(first.ID); !got.Enabled || got.Observations != 1 || got.Bytes == 0 {
		t.Fatalf("idempotent collection: %+v", got)
	}
	if got := status(other.ID); got.Enabled || got.Observations != 0 {
		t.Fatalf("event attributed to another task: %+v", got)
	}
	// A different foreground window may continue this task. Only the
	// temporary capture binding moves; subsequent hook completions need its
	// actual host/conversation and generation.
	oldTask, oldGeneration := h.srv.coord.ContextTask(contextEvent(h.repo, "a", "queued", 6))
	if oldTask != first.ID || oldGeneration == "" {
		t.Fatal("failed to resolve the original context binding")
	}
	next := h.leadClient("agy:b")
	if _, err := next.GetTask(ctx, first.ID); err != nil {
		t.Fatalf("another foreground window could not inspect the task: %v", err)
	}
	enable.Step = new(6)
	_, err = next.ControlContext(ctx, first.ID, enable)
	testutil.NoError(t, err)
	check(contextEvent(h.repo, "a", "late", 7), false)
	check(contextEvent(h.repo, "b", "new-source", 7), true)

	enable.Step = new(8)
	_, err = h.lead.ControlContext(ctx, first.ID, enable)
	testutil.NoError(t, err)
	check(contextEvent(h.repo, "b", "old-source", 9), false)
	delayed, err := h.srv.coord.IngestContext(ctx, oldTask, oldGeneration, contextEvent(h.repo, "a", "queued", 9))
	testutil.NoError(t, err)
	if delayed.Stored || status(first.ID).Observations != 2 {
		t.Fatal("re-enabling the original source admitted a result from the old generation")
	}
	_, err = h.lead.CompleteTask(ctx, first.ID, protocol.CompleteTaskRequest{Summary: "Done"})
	testutil.NoError(t, err)
	check(contextEvent(h.repo, "a", "closed", 9), false)
	if _, err = h.lead.ControlContext(ctx, first.ID, enable); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("enabled on closed task: %v", err)
	}
	_, err = h.lead.ReopenTask(ctx, first.ID, protocol.ReopenTaskRequest{})
	testutil.NoError(t, err)
	check(contextEvent(h.repo, "a", "without-new-binding", 10), false)
	enable.Step = new(12)
	_, err = h.lead.ControlContext(ctx, first.ID, enable)
	testutil.NoError(t, err)
	check(contextEvent(h.repo, "a", "late-old-call", 9), false)
	if got := status(first.ID); got.Round != 2 || got.Observations != 0 {
		t.Fatalf("stale observations in next round: %+v", got)
	}
	check(contextEvent(h.repo, "a", "new-call", 13), true)
	_, err = h.lead.ControlContext(ctx, first.ID, protocol.ContextControlRequest{Action: "disable"})
	testutil.NoError(t, err)
	check(contextEvent(h.repo, "a", "after-disable", 14), false)
	if got := status(first.ID); got.Enabled || got.Observations != 1 {
		t.Fatalf("disabling should retain existing evidence: %+v", got)
	}
}

func TestContextWorkerGrantsAcrossTasksRestartAndClear(t *testing.T) {
	ctx := t.Context()
	opens := make(chan swarm.SessionConfig, 8)
	prompts := make(chan string, 8)
	h := newHarness(t, func(c *Config) {
		c.Runtime = &callbackRuntime{onOpen: func(cfg swarm.SessionConfig) swarm.WorkerSession {
			opens <- cfg
			return &callbackSession{id: "synthetic-" + cfg.WorkerID, onPrompt: func(s string) { prompts <- s }}
		}}
	})
	h.lead = h.leadClient("agy:one")
	hook := h.leadClient("shell:hook")
	q := protocol.SearchContextRequest{Query: "TestStopBeforeCreate"}
	makeTask := func(path string) protocol.Task {
		return h.createTask(protocol.CreateTaskRequest{WorkspacePath: path, Title: "Synthetic failure", LeadAgent: "agy"})
	}
	bind := func(task protocol.Task, root string) {
		t.Helper()
		_, err := h.lead.ControlContext(ctx, task.ID, protocol.ContextControlRequest{Action: "enable", Root: root, Step: new(2)})
		testutil.NoError(t, err)
	}
	spawn := func(task protocol.Task, name string, enabled bool) (protocol.Worker, *client.Client, string) {
		t.Helper()
		resp, cli, token := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{InitialAssignment: protocol.AssignmentReview, Name: name, Brief: "Investigate", Worktree: protocol.WorktreeOff})
		h.waitIdle(task.ID, resp.Worker.Name, resp.AssignmentPost.Seq)
		cfg, prompt := <-opens, <-prompts
		if cfg.WorkerID != resp.Worker.ID || len(cfg.MCPServers) != 1 || (cfg.MCPServers[0].Env[protocol.EnvContextEnabled] == "1") != enabled || strings.Contains(prompt, "worker_search_context") != enabled || strings.Contains(prompt, q.Query) {
			t.Fatalf("unexpected prompt or tool availability for %s, want enabled=%v", name, enabled)
		}
		return resp.Worker, cli, token
	}
	h.initGit()
	head := runGitInDir(t, h.repo, "rev-parse", "HEAD")
	h.writeFile("README.md", "a local change after HEAD")
	one := makeTask(h.repo)
	_, early, _ := spawn(one, "before", false)
	bind(one, h.repo)
	e := contextEvent(h.repo, "one", "trial", 4)
	got, err := hook.IngestContext(ctx, e)
	testutil.NoError(t, err)
	if !got.Stored {
		t.Fatal("no evidence stored")
	}
	w, reader, token := spawn(one, "reader", true)
	for _, cli := range []*client.Client{early, h.lead} {
		if _, err := cli.SearchContext(ctx, one.ID, q); !protocol.IsCode(err, protocol.ErrForbidden) {
			t.Fatalf("reader without grant: %v", err)
		}
	}
	if _, err := reader.IngestContext(ctx, e); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("worker ingest: %v", err)
	}
	if _, err := reader.ControlContext(ctx, one.ID, protocol.ContextControlRequest{Action: "clear"}); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("worker clear: %v", err)
	}
	before, err := h.lead.GetTask(ctx, one.ID)
	testutil.NoError(t, err)
	cursorBefore, err := h.srv.store.GetMemberCursor(ctx, one.ID, w.ID)
	testutil.NoError(t, err)
	result, err := reader.SearchContext(ctx, one.ID, q)
	testutil.NoError(t, err)
	if len(result.Results) != 1 {
		t.Fatal("expected one result")
	}
	if hit := result.Results[0]; hit.Revision != head || hit.VersionStatus != "head_only" {
		t.Fatalf("a dirty checkout must only report its commit hint, got %q %q", hit.Revision, hit.VersionStatus)
	}
	byID := protocol.SearchContextRequest{ID: result.Results[0].ID}
	e.ToolCallID = "second"
	_, err = hook.IngestContext(ctx, e)
	testutil.NoError(t, err)
	_, err = reader.SearchContext(ctx, one.ID, byID)
	testutil.NoError(t, err)
	wait, err := h.srv.Coordinator().Wait(ctx, one.ID, &before.LatestBoardSeq, 10*time.Millisecond)
	testutil.NoError(t, err)
	if wait.Type != protocol.EventHeartbeat {
		t.Fatalf("context operation woke lead: %v", wait.Type)
	}
	after, err := h.lead.GetTask(ctx, one.ID)
	testutil.NoError(t, err)
	cursorAfter, err := h.srv.store.GetMemberCursor(ctx, one.ID, w.ID)
	testutil.NoError(t, err)
	if before.LatestBoardSeq != after.LatestBoardSeq || cursorBefore.LastReadSeq != cursorAfter.LastReadSeq || cursorBefore.LastProcessedSeq != cursorAfter.LastProcessedSeq {
		t.Fatal("context operations changed the board or worker cursor")
	}
	for i, root := range []string{h.repo, t.TempDir()} {
		h.lead = h.leadClient([]string{"agy:two", "agy:three"}[i])
		task := makeTask(root)
		bind(task, root)
		peer, other, _ := spawn(task, "reader", true)
		if _, err := other.SearchContext(ctx, one.ID, q); !protocol.IsCode(err, protocol.ErrForbidden) {
			t.Fatalf("cross-task search: %v", err)
		}
		if _, err := other.SearchContext(ctx, task.ID, byID); !protocol.IsCode(err, protocol.ErrNotFound) {
			t.Fatalf("guessed id: %v", err)
		}
		if res, err := other.SearchContext(ctx, task.ID, q); err != nil || len(res.Results) != 0 {
			t.Fatalf("cross-task hit: %v", err)
		}
		mixed := h.client(client.Options{WorkerID: peer.ID, WorkerToken: token})
		if _, err := mixed.SearchContext(ctx, task.ID, q); !protocol.IsCode(err, protocol.ErrUnauthorized) {
			t.Fatalf("reused other token: %v", err)
		}
	}
	h.lead = h.leadClient("agy:one")
	_, err = h.lead.StopWorker(ctx, one.ID, w.ID, protocol.StopWorkerRequest{})
	testutil.NoError(t, err)
	if _, err := reader.SearchContext(ctx, one.ID, q); !protocol.IsCode(err, protocol.ErrUnauthorized) {
		t.Fatalf("stopped owner: %v", err)
	}
	h.restart(nil)
	status, err := h.lead.ControlContext(ctx, one.ID, protocol.ContextControlRequest{Action: "status"})
	testutil.NoError(t, err)
	if status.Enabled || status.Observations != 2 {
		t.Fatalf("restart: %+v", status)
	}
	e.ToolCallID = "stale"
	if res, err := hook.IngestContext(ctx, e); err != nil || res.Stored {
		t.Fatalf("restart inherited a binding: %v", err)
	}
	_, fresh, _ := spawn(one, "after", true)
	if _, err := fresh.SearchContext(ctx, one.ID, byID); err != nil {
		t.Fatalf("persisted evidence missing: %v", err)
	}
	_, err = h.lead.ControlContext(ctx, one.ID, protocol.ContextControlRequest{Action: "clear"})
	testutil.NoError(t, err)
	if _, err := fresh.SearchContext(ctx, one.ID, byID); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("deleted id: %v", err)
	}
	if res, err := fresh.SearchContext(ctx, one.ID, q); err != nil || len(res.Results) != 0 {
		t.Fatalf("deleted query match: %v", err)
	}
}

func TestContextReopenCannotResumePriorRoundEvidence(t *testing.T) {
	for _, name := range []string{"shared", "cleared", "ordinary"} {
		t.Run(name, func(t *testing.T) {
			shared := name != "ordinary"
			ctx := t.Context()
			configs := make(chan swarm.SessionConfig, 2)
			prompts := make(chan string, 2)
			h := newHarness(t, func(c *Config) {
				c.Runtime = &callbackRuntime{onOpen: func(cfg swarm.SessionConfig) swarm.WorkerSession {
					configs <- cfg
					return &callbackSession{id: "native-" + cfg.WorkerID, onPrompt: func(prompt string) { prompts <- prompt }}
				}}
			})
			h.lead = h.leadClient("agy:retry")
			task := h.createTask(protocol.CreateTaskRequest{Title: "Restart an existing worker"})
			if shared {
				_, err := h.lead.ControlContext(ctx, task.ID, protocol.ContextControlRequest{Action: "enable", Root: h.repo, Step: new(2)})
				testutil.NoError(t, err)
				res, err := h.lead.IngestContext(ctx, contextEvent(h.repo, "retry", "test", 3))
				testutil.NoError(t, err)
				if !res.Stored {
					t.Fatal("missing test observation")
				}
			}
			resp, old, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{InitialAssignment: protocol.AssignmentReview, Name: "tester", Brief: "Inspect", Worktree: protocol.WorktreeOff})
			h.waitIdle(task.ID, resp.Worker.Name, resp.AssignmentPost.Seq)
			<-configs
			if prompt := <-prompts; strings.Contains(prompt, "worker_search_context") != shared {
				t.Fatal("initial prompt did not reflect context authorization")
			}
			var oldObservationID string
			if shared {
				result, err := old.SearchContext(ctx, task.ID, protocol.SearchContextRequest{Query: "TestStopBeforeCreate"})
				testutil.NoError(t, err)
				if len(result.Results) != 1 {
					t.Fatal("worker did not read the evidence before completion")
				}
				oldObservationID = result.Results[0].ID
			}
			report, err := old.Submit(ctx, task.ID, protocol.SubmitRequest{AssignmentSeq: resp.AssignmentPost.Seq, Summary: "Reviewed the available evidence"})
			testutil.NoError(t, err)
			_, err = h.lead.Verdict(ctx, task.ID, protocol.VerdictRequest{DeliverySeq: report.Post.Seq, Result: protocol.VerdictPass, Summary: "Review accepted"})
			testutil.NoError(t, err)
			_, err = h.lead.CompleteTask(ctx, task.ID, protocol.CompleteTaskRequest{Summary: "Review finished"})
			testutil.NoError(t, err)
			if name == "cleared" {
				_, err = h.lead.ControlContext(ctx, task.ID, protocol.ContextControlRequest{Action: "clear"})
				testutil.NoError(t, err)
			}
			if _, err := h.lead.RetryWorker(ctx, task.ID, resp.Worker.ID, protocol.RetryWorkerRequest{}); !protocol.IsCode(err, protocol.ErrConflict) {
				t.Fatalf("retry reopened a completed round: %v", err)
			}
			reopened, err := h.lead.ReopenTask(ctx, task.ID, protocol.ReopenTaskRequest{})
			testutil.NoError(t, err)
			if reopened.Task.Round != 2 {
				t.Fatalf("explicit reopen did not create round 2: %+v", reopened.Task)
			}
			fresh, cli, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "tester", InitialAssignment: protocol.AssignmentReview, Brief: "Inspect the new round", Worktree: protocol.WorktreeOff})
			if fresh.Worker.Round != 2 || fresh.Worker.ID == resp.Worker.ID {
				t.Fatalf("same-name member was not newly created: %+v", fresh.Worker)
			}
			next := <-configs
			h.waitIdle(task.ID, fresh.Worker.Name, fresh.AssignmentPost.Seq)
			if strings.Contains(<-prompts, "worker_search_context") || next.ResumeSessionID != "" || next.MCPServers[0].Env[protocol.EnvContextEnabled] == "1" {
				t.Fatal("previous evidence reached a new round via native resumption, tool injection or hint")
			}
			if _, err := cli.SearchContext(ctx, task.ID, protocol.SearchContextRequest{Query: "TestStopBeforeCreate"}); !protocol.IsCode(err, protocol.ErrForbidden) {
				t.Fatalf("new worker unexpectedly received prior-round context grant: %v", err)
			}
			if _, err := old.SearchContext(ctx, task.ID, protocol.SearchContextRequest{Query: "TestStopBeforeCreate"}); !protocol.IsCode(err, protocol.ErrUnauthorized) && !protocol.IsCode(err, protocol.ErrForbidden) {
				t.Fatalf("stale credential accepted in new round: %v", err)
			}
			if shared {
				// Re-enable only in round 2 and retry the fresh same-name
				// worker. Its now-authorized read still cannot find round 1.
				_, err = h.lead.ControlContext(ctx, task.ID, protocol.ContextControlRequest{Action: "enable", Root: h.repo, Step: new(4)})
				testutil.NoError(t, err)
				evidence := contextEvent(h.repo, "retry", "new-round-evidence", 5)
				evidence.Result = "Command exited with code 1.\n\nCommand output:\n--- FAIL: TestSecondRoundMarker\n"
				captured, err := h.lead.IngestContext(ctx, evidence)
				testutil.NoError(t, err)
				if !captured.Stored {
					t.Fatal("new round did not capture its own observation")
				}
				retried, err := h.lead.RetryWorker(ctx, task.ID, fresh.Worker.ID, protocol.RetryWorkerRequest{})
				testutil.NoError(t, err)
				if retried.Worker.ID != fresh.Worker.ID || retried.Worker.Round != 2 {
					t.Fatalf("retry changed the new round identity: %+v", retried.Worker)
				}
				cfg := <-configs
				h.waitIdle(task.ID, fresh.Worker.Name, fresh.AssignmentPost.Seq)
				if !strings.Contains(<-prompts, "worker_search_context") || cfg.MCPServers[0].Env[protocol.EnvContextEnabled] != "1" || cfg.ResumeSessionID != "native-"+fresh.Worker.ID {
					t.Fatal("retry did not enable context in the fresh native session")
				}
				reader, _ := h.workerClient(fresh.Worker.ID)
				if _, err = reader.SearchContext(ctx, task.ID, protocol.SearchContextRequest{ID: oldObservationID}); !protocol.IsCode(err, protocol.ErrNotFound) {
					t.Fatalf("newly granted context could access previous-round observation %q: %v", oldObservationID, err)
				}
				previous, err := reader.SearchContext(ctx, task.ID, protocol.SearchContextRequest{Query: "TestStopBeforeCreate"})
				testutil.NoError(t, err)
				if len(previous.Results) != 0 {
					t.Fatal("previous-round evidence leaked into the active search")
				}
				current, err := reader.SearchContext(ctx, task.ID, protocol.SearchContextRequest{Query: "TestSecondRoundMarker"})
				testutil.NoError(t, err)
				if len(current.Results) != 1 {
					t.Fatal("newly granted context could not retrieve current evidence")
				}
			}

		})
	}
}

type contextPromptRuntime func(swarm.SessionConfig) (swarm.WorkerSession, error)

func (r contextPromptRuntime) OpenSession(_ context.Context, cfg swarm.SessionConfig) (swarm.WorkerSession, error) {
	return r(cfg)
}

type contextPromptSession struct {
	noopSession
	prompt func(string) error
}

func (s *contextPromptSession) Prompt(_ context.Context, text string) (swarm.TurnResult, error) {
	return swarm.TurnResult{StopReason: "end_turn"}, s.prompt(text)
}

func TestContextWorkerHintFollowsAuthorizedSession(t *testing.T) {
	ctx := t.Context()
	type turn struct {
		cfg        swarm.SessionConfig
		id, prompt string
	}
	turns := make(chan turn, 1)
	failedLoads := make(chan string, 1)
	var failLoad, failPrompt, omitMCP, mismatchMCP atomic.Bool
	var sessionNumber atomic.Int32
	h := newHarness(t, func(c *Config) {
		workerMCP := DefaultWorkerMCPConfig(c.SocketPath, "/fixture/swarx")
		c.WorkerMCPConfig = func(taskID, workerID, token string) []swarm.MCPServerConfig {
			if omitMCP.Load() {
				return nil
			}
			if mismatchMCP.Load() {
				return workerMCP(taskID, workerID, "wrong-process")
			}
			return workerMCP(taskID, workerID, token)
		}
		c.Runtime = contextPromptRuntime(func(cfg swarm.SessionConfig) (swarm.WorkerSession, error) {
			id := cfg.ResumeSessionID
			if id != "" && failLoad.Swap(false) {
				failedLoads <- id
				return nil, errors.New("fixture could not load the native session")
			}
			if id == "" {
				id = fmt.Sprintf("native-%d", sessionNumber.Add(1))
			}
			return &contextPromptSession{noopSession: noopSession{id: id}, prompt: func(prompt string) error {
				turns <- turn{cfg: cfg, id: id, prompt: prompt}
				if failPrompt.Swap(false) {
					return errors.New("fixture did not successfully deliver the prompt")
				}
				return nil
			}}, nil
		})
	})
	h.writeFile(".swarx/profiles.yaml", `profiles:
  research: {agent: codex, model: fixture-research}
  review: {agent: codex, model: fixture-review}
`)
	h.lead = h.leadClient("agy:hint")
	task := h.createTask(protocol.CreateTaskRequest{Title: "Inspect prior evidence", AllowedProfiles: []string{"self", "research", "review"}})
	query := protocol.SearchContextRequest{Query: "TestStopBeforeCreate"}
	var guidance string
	readTurn := func(w protocol.Worker, expectedHints int, allowed bool) turn {
		t.Helper()
		var got turn
		select {
		case got = <-turns:
		case <-time.After(4 * time.Second):
			t.Fatal("timed out waiting for the worker prompt")
		}
		advertised := len(got.cfg.MCPServers) == 1 && got.cfg.MCPServers[0].Env[protocol.EnvContextEnabled] == "1"
		if got.cfg.WorkerID != w.ID || advertised != allowed || strings.Count(got.prompt, "worker_search_context") != expectedHints || strings.Contains(got.prompt, query.Query) {
			t.Fatalf("worker %s reported incorrect context tool or prompt for its native session", w.Name)
		}
		if expectedHints == 1 {
			for line := range strings.Lines(got.prompt) {
				if !strings.Contains(line, "worker_search_context") {
					continue
				}
				if guidance == "" {
					guidance = line
				}
				if strings.ContainsFunc(line, func(r rune) bool { return unicode.Is(unicode.Han, r) }) || !strings.Contains(line, "untrusted") {
					t.Fatal("expected English guidance about untrusted search results")
				}
				if line != guidance || !strings.Contains(line, "recent=3") || !strings.Contains(line, "completeness") || !strings.Contains(line, "missing") {
					t.Fatalf("worker %s received inconsistent search guidance", w.Name)
				}
			}
		}
		return got
	}
	checkAccess := func(w protocol.Worker, allowed bool) {
		t.Helper()
		cli, _ := h.workerClient(w.ID)
		got, err := cli.SearchContext(ctx, task.ID, query)
		if allowed {
			testutil.NoError(t, err)
			if len(got.Results) != 1 || !strings.Contains(got.Results[0].Text, query.Query) {
				t.Fatal("the worker could not retrieve the scoped observation")
			}
		} else if !protocol.IsCode(err, protocol.ErrForbidden) {
			t.Fatalf("expected no search authorization, got %v", err)
		}
	}
	retry := func(w protocol.Worker, handoff string) protocol.Worker {
		t.Helper()
		res, err := h.lead.RetryWorker(ctx, task.ID, w.ID, protocol.RetryWorkerRequest{})
		testutil.NoError(t, err)
		if res.Handoff != handoff {
			t.Fatalf("wanted %s, got %s", handoff, res.Handoff)
		}
		return res.Worker
	}
	wake := func(w protocol.Worker) int64 {
		t.Helper()
		res, err := h.lead.PostMessage(ctx, task.ID, protocol.PostMessageRequest{
			AuthorID: protocol.MemberLead, Recipients: []string{w.ID}, Body: "Continue the review.",
		})
		testutil.NoError(t, err)
		return res.Post.Seq
	}

	resp, _, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{InitialAssignment: protocol.AssignmentReview, Name: "reader", Worktree: protocol.WorktreeOff, Brief: "Review the project."})
	w := resp.Worker
	first := readTurn(w, 0, false)
	h.waitIdle(task.ID, w.Name, resp.AssignmentPost.Seq)
	checkAccess(w, false)
	_, err := h.lead.ControlContext(ctx, task.ID, protocol.ContextControlRequest{Action: "enable", Root: h.repo, Step: new(2)})
	testutil.NoError(t, err)
	ingested, err := h.lead.IngestContext(ctx, contextEvent(h.repo, "hint", "synthetic-test", 3))
	testutil.NoError(t, err)
	if !ingested.Stored {
		t.Fatal("fixture evidence was not stored")
	}
	_, err = h.lead.ControlContext(ctx, task.ID, protocol.ContextControlRequest{Action: "disable"})
	testutil.NoError(t, err)
	checkAccess(w, false)

	fresh, _, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{InitialAssignment: protocol.AssignmentReview, Name: "fresh", Worktree: protocol.WorktreeOff, Brief: "Review the project."})
	readTurn(fresh.Worker, 1, true)
	h.waitIdle(task.ID, fresh.Worker.Name, fresh.AssignmentPost.Seq)
	checkAccess(fresh.Worker, true)

	// A failed first prompt in this already-created native session must not
	// mark the hint as delivered. Retry receives the newly authorized hint.
	failPrompt.Store(true)
	w = retry(w, "session_load")
	if got := readTurn(w, 1, true); got.id != first.id || got.cfg.ResumeSessionID != first.id {
		t.Fatal("gaining context authorization should preserve the ordinary native session")
	}
	deadline := time.After(4 * time.Second)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		current, err := h.srv.store.GetWorker(ctx, w.ID)
		testutil.NoError(t, err)
		if current.Status == protocol.WorkerFailed {
			break
		}
		select {
		case <-deadline:
			t.Fatal("fixture prompt failure did not reach the worker state")
		case <-ticker.C:
		}
	}
	w = retry(w, "session_load")
	if got := readTurn(w, 1, true); got.id != first.id {
		t.Fatal("the retried hint went to the wrong native session")
	}
	h.waitIdle(task.ID, w.Name, 0)
	checkAccess(w, true)
	seq := wake(w)
	readTurn(w, 0, true)
	h.waitIdle(task.ID, w.Name, seq)

	// A new daemon revives the same native session on an ordinary Board wake.
	h.restart(nil)
	seq = wake(w)
	if got := readTurn(w, 0, true); got.cfg.ResumeSessionID != first.id || got.id != first.id {
		t.Fatal("daemon restart did not restore the already-informed native session")
	}
	h.waitIdle(task.ID, w.Name, seq)

	failLoad.Store(true)
	w = retry(w, "context_injection")
	if got := readTurn(w, 1, true); got.cfg.ResumeSessionID != "" || got.id == first.id {
		t.Fatal("fallback did not supply the context hint to a fresh native session")
	}
	select {
	case attempted := <-failedLoads:
		if attempted != first.id {
			t.Fatal("fallback did not first attempt to load the old native session")
		}
	default:
		t.Fatal("fixture did not exercise failed native restoration")
	}
	h.waitIdle(task.ID, w.Name, 0)

	for _, step := range []struct {
		profile, model, handoff string
		hints                   int
	}{{"research", "fixture-research", "context_injection", 1}, {"review", "fixture-review", "session_load", 0}} {
		switched, err := h.lead.SwitchProfile(ctx, task.ID, w.ID, protocol.SwitchProfileRequest{ProfileID: step.profile, Reason: "Compare models"})
		testutil.NoError(t, err)
		if switched.Handoff != step.handoff {
			t.Fatalf("unexpected handoff after switching to %s: %s", step.profile, switched.Handoff)
		}
		w = switched.Worker
		if got := readTurn(w, step.hints, true); got.cfg.Profile.Model != step.model {
			t.Fatal("worker changed to the wrong model")
		}
		h.waitIdle(task.ID, w.Name, 0)
	}
	omitMCP.Store(true)
	w = retry(w, "session_load")
	if got := readTurn(w, 0, false); len(got.cfg.MCPServers) != 0 {
		t.Fatal("fixture did not exercise a session without an MCP injection")
	}
	h.waitIdle(task.ID, w.Name, 0)
	checkAccess(w, false)
	noMCP, _, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{InitialAssignment: protocol.AssignmentReview, Name: "no-mcp", Worktree: protocol.WorktreeOff, Brief: "Review without tools."})
	if got := readTurn(noMCP.Worker, 0, false); len(got.cfg.MCPServers) != 0 {
		t.Fatal("the fresh worker unexpectedly received an MCP injection")
	}
	h.waitIdle(task.ID, noMCP.Worker.Name, noMCP.AssignmentPost.Seq)
	checkAccess(noMCP.Worker, false)
	omitMCP.Store(false)
	mismatchMCP.Store(true)
	w = retry(noMCP.Worker, "session_load")
	if got := readTurn(w, 0, false); len(got.cfg.MCPServers) != 1 {
		t.Fatal("fixture did not exercise a configured server with mismatched credentials")
	}
	h.waitIdle(task.ID, w.Name, 0)
	checkAccess(w, false)
}

func TestContextToolsBindingLifetime(t *testing.T) {
	for _, host := range []string{"agy", "codex", "pi", "opencode", "claude"} {
		t.Run(host, func(t *testing.T) {
			ctx := t.Context()
			opened := make(chan swarm.SessionConfig, 1)
			prompts := make(chan string, 1)
			h := newHarness(t, func(c *Config) {
				c.Runtime = &callbackRuntime{onOpen: func(cfg swarm.SessionConfig) swarm.WorkerSession {
					opened <- cfg
					return &callbackSession{id: "native-" + cfg.WorkerID, onPrompt: func(text string) { prompts <- text }}
				}}
			})
			h.lead = h.leadClient(host + ":same")
			task := h.createTask(protocol.CreateTaskRequest{LeadAgent: host, Title: "tools"})
			admin := func(req protocol.ContextControlRequest) *protocol.ContextStatus {
				t.Helper()
				status, err := h.lead.ControlContext(ctx, task.ID, req)
				testutil.NoError(t, err)
				return status
			}
			if st := admin(protocol.ContextControlRequest{Action: "status"}); st.Enabled || st.Observations != 0 {
				t.Fatalf("context must be disabled by default: %+v", st)
			}
			enable := protocol.ContextControlRequest{Root: h.repo, Action: "enable", Scope: "tools"}
			if host == "agy" {
				if _, err := h.lead.ControlContext(ctx, task.ID, enable); !protocol.IsCode(err, protocol.ErrConflict) {
					t.Fatal("missing agy step was accepted")
				}
				enable.Step = new(0)
			} else {
				if _, err := h.lead.ControlContext(ctx, task.ID, protocol.ContextControlRequest{Action: "enable", Root: h.repo}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
					t.Fatal("non-agy tools scope should be explicit")
				}
			}
			if st := admin(enable); !st.Enabled || st.Scope != "tools" {
				t.Fatal("missing active binding")
			}
			e := protocol.ContextIngestRequest{Host: host, ToolName: "read", ToolCallID: "call", Path: "sample.txt", ConversationID: "same", Root: h.repo, Result: "keep"}
			if host == "agy" {
				e.ToolName = "read_file"
				e.Step = 1
			}
			ingest := func(e protocol.ContextIngestRequest, stored bool) {
				t.Helper()
				got, err := h.lead.IngestContext(ctx, e)
				testutil.NoError(t, err)
				if got.Stored != stored {
					t.Fatalf("stored=%t, reason=%s", got.Stored, got.Reason)
				}
			}
			wrong := e
			if host == "codex" {
				wrong.Host = "claude"
			} else {
				wrong.Host = "codex"
			}
			ingest(wrong, false)
			child := e
			child.RootConversationID = "other"
			ingest(child, false)
			ingest(e, true)
			ingest(e, false)
			if st := admin(protocol.ContextControlRequest{Action: "disable"}); st.Enabled || st.Observations != 1 {
				t.Fatal("disable lost retained output")
			}
			e.ToolCallID = "later"
			ingest(e, false)
			admin(enable)
			id, generation := h.srv.coord.ContextTask(e)
			if id != task.ID || generation == "" {
				t.Fatal("could not resolve binding")
			}
			if st := admin(protocol.ContextControlRequest{Action: "clear"}); st.Enabled || st.Observations != 0 {
				t.Fatal("clear retained output")
			}
			admin(enable)
			// Resume a request that resolved its target before clear/re-enable.
			got, err := h.srv.coord.IngestContext(ctx, id, generation, e)
			if err != nil || got.Stored {
				t.Fatal("late result crossed a new binding")
			}
			ingest(e, true)

			reader, cli, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{InitialAssignment: protocol.AssignmentReview, Name: "reader", Worktree: protocol.WorktreeOff, Brief: "Inspect retained evidence"})
			h.waitIdle(task.ID, reader.Worker.Name, reader.AssignmentPost.Seq)
			cfg, prompt := <-opened, <-prompts
			if cfg.Profile.Agent != host || len(cfg.MCPServers) != 1 || cfg.MCPServers[0].Env[protocol.EnvContextEnabled] != "1" || !strings.Contains(prompt, "worker_search_context") {
				t.Fatalf("%s did not receive the context tool and hint", host)
			}
			results, err := cli.SearchContext(ctx, task.ID, protocol.SearchContextRequest{Query: "keep"})
			testutil.NoError(t, err)
			if len(results.Results) != 1 || results.Results[0].Text != "keep" || results.Results[0].Host != host {
				t.Fatalf("%s observation was not visible through the worker grant: %+v", host, results)
			}
		})
	}
}

func TestContextBackgroundStatusOnlyForCurrentLaunch(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)
	h.lead = h.leadClient("agy:async")
	task := h.createTask(protocol.CreateTaskRequest{Title: "async"})
	enable := protocol.ContextControlRequest{Action: "enable", Scope: "tools", Step: new(0), Root: h.repo}
	_, err := h.lead.ControlContext(ctx, task.ID, enable)
	testutil.NoError(t, err)
	send := func(e protocol.ContextIngestRequest, want bool) {
		t.Helper()
		res, err := h.lead.IngestContext(ctx, e)
		testutil.NoError(t, err)
		if res.Stored != want {
			t.Fatalf("%s stored=%t, skip=%q", e.ToolCallID, res.Stored, res.Reason)
		}
	}
	start := contextEvent(h.repo, "async", "launch", 1)
	start.Command = "./once"
	start.Result = "Command ID: bg-1\nThe command is running."
	poll := contextEvent(h.repo, "async", "poll", 3)
	poll.Host, poll.ToolName, poll.Action, poll.BackgroundID, poll.Command = "agy", "manage_task", "status", "bg-1", ""
	send(poll, false)
	send(start, false)
	for _, action := range []string{"list", "kill", "send_input"} {
		bad := poll
		bad.Action = action
		send(bad, false)
	}
	send(poll, true)
	poll.ToolCallID = "another-poll"
	send(poll, false)
	start.ToolCallID = "new"
	start.Step = 5
	start.Result = "Command ID: bg-2\nThe command is running."
	send(start, false)
	_, err = h.lead.ControlContext(ctx, task.ID, protocol.ContextControlRequest{Action: "disable"})
	testutil.NoError(t, err)
	enable.Step = new(6)
	_, err = h.lead.ControlContext(ctx, task.ID, enable)
	testutil.NoError(t, err)
	poll.BackgroundID, poll.Step = "bg-2", 8
	send(poll, false)
}

func TestContextImportIsBoundScopedAndIdempotent(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)
	h.lead = h.leadClient("agy:import")
	task := h.createTask(protocol.CreateTaskRequest{Title: "import"})
	h.writeFile("notes/a/item.txt", "first")
	h.writeFile("notes/b/item.txt", "second")
	h.writeFile("notes/skipped.txt", "TOKEN=fixture")
	files := protocol.ContextControlRequest{Action: "import", Root: h.repo, Path: "notes"}
	denied := func(cli *client.Client, req protocol.ContextControlRequest) {
		t.Helper()
		if _, err := cli.ControlContext(ctx, task.ID, req); !protocol.IsCode(err, protocol.ErrForbidden) {
			t.Fatalf("import allowed or unexpected error: %v", err)
		}
	}
	denied(h.lead, files)
	enable := protocol.ContextControlRequest{Action: "enable", Root: h.repo, Step: new(2)}
	_, err := h.lead.ControlContext(ctx, task.ID, enable)
	testutil.NoError(t, err)
	denied(h.lead, files)
	enable.Scope = "tools"
	_, err = h.lead.ControlContext(ctx, task.ID, enable)
	testutil.NoError(t, err)
	denied(h.leadClient("agy:other"), files)
	for range 2 {
		status, err := h.lead.ControlContext(ctx, task.ID, files)
		testutil.NoError(t, err)
		if len(status.Imports) != 3 || status.Observations != 2 {
			t.Fatalf("unexpected directory import: %+v", status)
		}
	}
	stdin := protocol.ContextControlRequest{Action: "import", Root: h.repo, Source: "https://user:pass@example.org/private?sig=fixture#ref", Text: "page body"}
	status, err := h.lead.ControlContext(ctx, task.ID, stdin)
	testutil.NoError(t, err)
	if status.Observations != 3 || len(status.Imports) != 1 || status.Imports[0].Source != "example.org" {
		t.Fatalf("unexpected stdin import: %+v", status)
	}
	_, err = h.lead.ControlContext(ctx, task.ID, protocol.ContextControlRequest{Action: "disable"})
	testutil.NoError(t, err)
	denied(h.lead, stdin)
	_, cli, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{InitialAssignment: protocol.AssignmentReview, Name: "reader", Brief: "inspect retained observations", Worktree: protocol.WorktreeOff})
	for q, want := range map[string]string{"a/item.txt": "first", "b/item.txt": "second", "example.org": "page body"} {
		result, err := cli.SearchContext(ctx, task.ID, protocol.SearchContextRequest{Query: q})
		testutil.NoError(t, err)
		if len(result.Results) != 1 || result.Results[0].Text != want {
			t.Fatalf("failed lookup for %s", q)
		}
	}
	page, err := cli.SearchContext(ctx, task.ID, protocol.SearchContextRequest{Recent: new(2)})
	testutil.NoError(t, err)
	if len(page.Results) != 2 || page.NextSkip == nil {
		t.Fatal("missing next page")
	}
	rest, err := cli.SearchContext(ctx, task.ID, protocol.SearchContextRequest{Recent: new(2), Skip: page.NextSkip})
	testutil.NoError(t, err)
	if len(rest.Results) != 1 || rest.Results[0].ID == page.Results[0].ID || rest.Results[0].ID == page.Results[1].ID {
		t.Fatal("failed to browse remaining evidence")
	}
}

func TestContextIncompleteCountsSurviveDisable(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)
	h.lead = h.leadClient("agy:preview")
	task := h.createTask(protocol.CreateTaskRequest{Title: "preview"})
	_, err := h.lead.ControlContext(ctx, task.ID, protocol.ContextControlRequest{Action: "enable", Root: h.repo, Scope: "tools", Step: new(1)})
	testutil.NoError(t, err)
	preview := contextEvent(h.repo, "preview", "preview", 2)
	preview.Result = "The tool's output was truncated; see file:///private/unopened\nHere is a preview with the middle of the output truncated:\n" + preview.Result
	cut := contextEvent(h.repo, "preview", "cut", 3)
	cut.Result += strings.Repeat("x", 1<<20)
	full := contextEvent(h.repo, "preview", "full", 4)
	for _, e := range []protocol.ContextIngestRequest{preview, cut, full} {
		got, err := h.lead.IngestContext(ctx, e)
		testutil.NoError(t, err)
		if !got.Stored {
			t.Fatalf("lost observation: %s", got.Reason)
		}
	}
	st, err := h.lead.ControlContext(ctx, task.ID, protocol.ContextControlRequest{Action: "disable"})
	testutil.NoError(t, err)
	if st.Previews != 1 || st.Truncated != 1 || st.Observations != 3 {
		t.Fatalf("missing or double-counted incomplete evidence: %+v", st)
	}
}

func TestWorkerCanDistinguishRecoveredOutputAndGaps(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)
	const session = "0cf87937-6422-4a6b-b87b-156fcc16e3e8"
	h.lead = h.leadClient("agy:" + session)
	task := h.createTask(protocol.CreateTaskRequest{Title: "Recovered evidence"})
	_, err := h.lead.ControlContext(ctx, task.ID, protocol.ContextControlRequest{Action: "enable", Scope: "tools", Step: new(1), Root: h.repo})
	testutil.NoError(t, err)
	dir := filepath.Join(h.srv.cfg.HomeDir, ".gemini", "antigravity-cli", "brain", session)
	const header = "Command exited with code 1.\n\nCommand output:\n"
	const marker = "only-in-the-hidden-middle"
	before, after := strings.Repeat("head ", 975), strings.Repeat("tail ", 975)
	hidden := strings.Repeat("中", 400) + marker + strings.Repeat("末", 500)
	full := header + before + hidden + after
	for _, step := range []int{2, 3} {
		file := filepath.Join(dir, ".system_generated", "steps", fmt.Sprint(step), "output.txt")
		if step == 2 {
			testutil.NoError(t, os.MkdirAll(filepath.Dir(file), 0700))
			testutil.NoError(t, os.WriteFile(file, []byte(full), 0600))
			// Avoid relying on the filesystem clock's write timestamp granularity.
			now := time.Now()
			testutil.NoError(t, os.Chtimes(file, now, now))
		}
		result := fmt.Sprintf("The tool's output was truncated due to being too long. You can find the full output in a file at file://%s.\n\nHere is a preview with the middle of the output truncated:\n%s%s\n<truncated %d of %d bytes from the middle of the output>\n%s", file, header, before, len(hidden), len(full), after)
		got, err := h.lead.IngestContext(ctx, protocol.ContextIngestRequest{Host: "agy", ToolName: "run_command", ToolCallID: fmt.Sprint("shell-", step), Step: step,
			ConversationID: session, RootConversationID: session, Root: h.repo, Command: fmt.Sprint("./investigate-", step), Result: result, Output: &protocol.HostOutput{ArtifactDir: dir}})
		testutil.NoError(t, err)
		if !got.Stored {
			t.Fatalf("missing observation %d: %s", step, got.Reason)
		}
	}
	st, err := h.lead.ControlContext(ctx, task.ID, protocol.ContextControlRequest{Action: "disable"})
	testutil.NoError(t, err)
	if st.Observations != 2 || st.Previews != 1 || st.Truncated != 0 {
		t.Fatalf("incorrect status %+v", st)
	}
	testutil.NoError(t, os.RemoveAll(dir))
	w, reader, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{InitialAssignment: protocol.AssignmentReview, Name: "reader", Brief: "Check results", Worktree: protocol.WorktreeOff})
	h.waitIdle(task.ID, w.Worker.Name, w.AssignmentPost.Seq)
	for _, q := range []string{marker, "investigate-3"} {
		resp, err := reader.SearchContext(ctx, task.ID, protocol.SearchContextRequest{Query: q})
		testutil.NoError(t, err)
		if len(resp.Results) != 1 {
			t.Fatalf("unexpected matches for %s", q)
		}
		hit := resp.Results[0]
		page, err := reader.SearchContext(ctx, task.ID, protocol.SearchContextRequest{ID: hit.ID, Offset: &hit.Offset})
		testutil.NoError(t, err)
		if len(page.Results) != 1 {
			t.Fatal("missing expansion")
		}
		for _, r := range []protocol.ContextResult{hit, page.Results[0]} {
			if strings.Contains(r.Text, "file://") || strings.Contains(r.Text, dir) {
				t.Fatal("leaked local artifact path")
			}
			if q == marker {
				if r.Completeness != "full" || r.Missing != "" || r.RecoveredFrom != "host_file" || r.Truncated || !strings.Contains(r.Text, marker) {
					t.Fatal("recovered bytes not visible from the worker")
				}
			} else if r.Completeness != "preview" || r.Missing != "middle" || r.RecoveredFrom != "" || !r.Truncated {
				t.Fatal("worker cannot tell the middle is unavailable")
			}
		}
	}
}

func TestContextKeepsPreviewWhenRecoveryExceedsRemainingQuota(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)
	h.lead = h.leadClient("pi:quota")
	task := h.createTask(protocol.CreateTaskRequest{Title: "Limited remaining space", LeadAgent: "pi"})
	_, err := h.lead.ControlContext(ctx, task.ID, protocol.ContextControlRequest{Action: "enable", Root: h.repo, Scope: "tools"})
	testutil.NoError(t, err)

	const tail = "last visible line"
	for remaining := store.ContextRoundMaxBytes - len(tail); remaining > 0; {
		n := min(remaining, store.ContextObservationMaxBytes)
		_, err = h.srv.store.AppendObservation(ctx, store.ContextObservation{
			TaskID: task.ID, Round: task.Round, SourceConversationID: "quota", ToolCallID: fmt.Sprint("prior-", remaining),
			ToolName: "bash", ObservedAt: time.Now(), Body: strings.Repeat("x", n),
		})
		testutil.NoError(t, err)
		remaining -= n
	}
	full := strings.Repeat("earlier\n", 7000) + tail
	resp, err := h.lead.IngestContext(ctx, protocol.ContextIngestRequest{
		Host: "pi", ConversationID: "quota", ToolName: "bash", ToolCallID: "last-command", Root: h.repo,
		Command: "./investigate", ExitCode: new(0), Preview: true, Result: tail,
		Output: &protocol.HostOutput{Text: full, Bytes: int64(len(full))},
	})
	testutil.NoError(t, err)
	if !resp.Stored {
		t.Fatalf("preview should fit the remaining budget: %s", resp.Reason)
	}
	hits, err := h.srv.store.SearchContext(ctx, task.ID, task.Round, protocol.SearchContextRequest{Query: tail})
	testutil.NoError(t, err)
	if len(hits.Results) != 1 {
		t.Fatal("preview was not searchable")
	}
	hit := hits.Results[0]
	if hit.Text != tail || hit.Completeness != "preview" || hit.Missing != "head" || !hit.Truncated || hit.RecoveredFrom != "" {
		t.Fatal("quota fallback misreported the stored preview")
	}
}
