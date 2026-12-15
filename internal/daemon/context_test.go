package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/swarm"
	"github.com/stillpluto/swarx/internal/testutil"
)

func contextEvent(root, conversation, call string, step int) protocol.ContextIngestRequest {
	return protocol.ContextIngestRequest{
		ConversationID: conversation, Root: root, Step: step, ToolCallID: call, Command: "go test ./...",
		Result: "Command exited with code 1.\n\nCommand output:\n--- FAIL: TestStopBeforeCreate\n01 stop\n02 create\n",
	}
}

func TestContextBindingRequiresCurrentForegroundOwnerAndRound(t *testing.T) {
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
	if _, err := hook.ControlContext(ctx, first.ID, enable); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("unrelated caller enabled a task: %v", err)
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
	next := h.leadClient("agy:b")
	_, err = next.Takeover(ctx, first.ID, "agy:a")
	testutil.NoError(t, err)
	check(contextEvent(h.repo, "a", "late", 6), false)
	_, err = h.lead.Takeover(ctx, first.ID, "agy:b")
	testutil.NoError(t, err)
	check(contextEvent(h.repo, "a", "after-return", 7), false)
	if status(first.ID).Enabled {
		t.Fatal("takeover revived the previous owner's binding")
	}
	enable.Step = new(8)
	_, err = h.lead.ControlContext(ctx, first.ID, enable)
	testutil.NoError(t, err)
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
		resp, cli, token := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: name, Brief: "Investigate", Worktree: protocol.WorktreeOff})
		h.waitIdle(task.ID, name, resp.BriefPost.Seq)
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
	stream, _, unsubscribe := h.srv.Coordinator().Events().Subscribe(one.ID, "", 8)
	defer unsubscribe()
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
	wait, err := h.srv.Coordinator().Events().Wait(ctx, one.ID, 0, 10*time.Millisecond)
	testutil.NoError(t, err)
	if wait.Type != protocol.EventHeartbeat {
		t.Fatalf("context operation woke lead: %v", wait.Type)
	}
	select {
	case event := <-stream:
		t.Fatalf("unexpected event: %s", event.Type)
	default:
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

func TestContextRetryCannotResumeEvidenceFromCompletedRound(t *testing.T) {
	for _, name := range []string{"shared", "cleared", "ordinary"} {
		t.Run(name, func(t *testing.T) {
			shared := name != "ordinary"
			ctx := t.Context()
			configs := make(chan swarm.SessionConfig, 2)
			h := newHarness(t, func(c *Config) {
				c.Runtime = &callbackRuntime{onOpen: func(cfg swarm.SessionConfig) swarm.WorkerSession {
					configs <- cfg
					return &noopSession{id: "native-session"}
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
			resp, old, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "tester", Brief: "Inspect", Worktree: protocol.WorktreeOff})
			h.waitIdle(task.ID, "tester", resp.BriefPost.Seq)
			<-configs
			if shared {
				result, err := old.SearchContext(ctx, task.ID, protocol.SearchContextRequest{Query: "TestStopBeforeCreate"})
				testutil.NoError(t, err)
				if len(result.Results) != 1 {
					t.Fatal("worker did not read the evidence before completion")
				}
			}
			_, err := h.lead.CompleteTask(ctx, task.ID, protocol.CompleteTaskRequest{Summary: "Review finished"})
			testutil.NoError(t, err)
			if name == "cleared" {
				_, err = h.lead.ControlContext(ctx, task.ID, protocol.ContextControlRequest{Action: "clear"})
				testutil.NoError(t, err)
			}
			retry, err := h.lead.RetryWorker(ctx, task.ID, resp.Worker.ID, protocol.RetryWorkerRequest{})
			testutil.NoError(t, err)
			if retry.Worker.Round != 2 {
				t.Fatal("retry did not open the next round")
			}
			next := <-configs
			if shared {
				if next.ResumeSessionID != "" || next.MCPServers[0].Env[protocol.EnvContextEnabled] != "" {
					t.Fatal("previous evidence reached a new round via session/load or an enabled tool")
				}
				if _, err := old.SearchContext(ctx, task.ID, protocol.SearchContextRequest{Query: "TestStopBeforeCreate"}); !protocol.IsCode(err, protocol.ErrUnauthorized) {
					t.Fatalf("stale credential accepted after promotion: %v", err)
				}
			} else if next.ResumeSessionID != "native-session" {
				t.Fatal("ordinary retry lost its original session")
			}
		})
	}
}

func TestContextToolsBindingLifetime(t *testing.T) {
	for _, host := range []string{"agy", "codex", "pi", "opencode", "claude"} {
		t.Run(host, func(t *testing.T) {
			ctx := t.Context()
			h := newHarness(t, nil)
			h.lead = h.leadClient(host + ":same")
			task := h.createTask(protocol.CreateTaskRequest{LeadAgent: host, Title: "tools"})
			admin := func(req protocol.ContextControlRequest) *protocol.ContextStatus {
				t.Helper()
				status, err := h.lead.ControlContext(ctx, task.ID, req)
				testutil.NoError(t, err)
				return status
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
			// Resume a request that resolved its target before the clear/re-enable
			// pair and entered the ownership lock afterwards.
			unlock := h.srv.lockLead(id)
			got, err := h.srv.coord.IngestContext(ctx, id, generation, e)
			unlock()
			if err != nil || got.Stored {
				t.Fatal("late result crossed a new binding")
			}
			ingest(e, true)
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
	_, cli, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "reader", Brief: "inspect retained observations", Worktree: protocol.WorktreeOff})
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
