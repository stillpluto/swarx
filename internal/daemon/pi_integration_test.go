package daemon

import (
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/acp"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
	"github.com/stillpluto/swarx/tests/fakepi"
)

type piTurnObserved struct {
	Model                                         string
	Thinking                                      string
	ResumeID                                      string
	GuardChecked                                  bool
	GuardAllowed, GuardRejected, UnknownCancelled bool
}

func TestPiNativeDriverSelfCatalogGuardAndSwitch(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	var opens atomic.Int32
	turnsCh := make(chan piTurnObserved, 8)

	piDrv := acp.NewPiDriver(acp.WithPiTransportFactory(func(ctx context.Context, spec acp.SessionSpec) (acp.Transport, error) {
		sessID := "pi-sess-" + string(rune('0'+opens.Add(1)))
		return (fakepi.Config{
			InitialState: fakepi.State{
				Model:    fakepi.Model{Provider: "ollama", ID: "default-a", Name: "ollama/default-a", Reasoning: true},
				Thinking: "medium", SessionID: sessID,
				SessionFile: filepath.Join(spec.Env["SWARX_PI_SESSION_DIR"], sessID+".jsonl"),
			},
			Models: []fakepi.Model{
				{Provider: "ollama", ID: "default-a", Name: "Default A", Reasoning: true},
				{Provider: "relay", ID: "example-fast", Name: "Example Fast", Reasoning: true},
			},
			IgnoreCommands: []string{"abort"},
			OnPrompt: func(turn fakepi.Turn) {
				obs := piTurnObserved{
					Model: turn.Model.Provider + "/" + turn.Model.ID, Thinking: turn.Thinking,
					ResumeID: spec.ResumeSessionID,
				}
				if turn.Nonce != "" && turn.Model.Provider == "relay" {
					obs.GuardChecked = true
					turn.BridgePermission("perm-safe", "tc-safe", "bash", spec.Cwd, map[string]any{"command": "git status"})
					obs.GuardAllowed, _ = turn.ReceiveUI()["confirmed"].(bool)
					turn.BridgePermission("perm-destructive", "tc-destructive", "bash", spec.Cwd, map[string]any{"command": "git push --force"})
					rejected, present := turn.ReceiveUI()["confirmed"].(bool)
					obs.GuardRejected = present && !rejected
					turn.Send(map[string]any{"type": "extension_ui_request", "id": "unknown", "method": "confirm", "title": "Unknown prompt", "message": "Continue?"})
					obs.UnknownCancelled, _ = turn.ReceiveUI()["cancelled"].(bool)
				}
				turnsCh <- obs
				turn.Complete("done")
			},
		}).Open(ctx, spec)
	}))

	reg := acp.NewRegistry()
	testutil.NoError(t, reg.Register(piDrv))

	_, cli, repo := startTestDaemon(t, func(cfg *Config) {
		cfg.Runtime = nil
		cfg.ACPPool = acp.NewClientPool(reg)
		cfg.LookPath = fakeLookPath(map[string]string{"pi": "/Users/example/.local/bin/pi"})
	})

	listReq := protocol.ListProfilesRequest{WorkspacePath: repo, LeadAgent: "pi", IncludeDetect: true}
	passive, err := cli.ListProfiles(ctx, listReq)
	testutil.NoError(t, err, "passive ListProfiles")
	if opens.Load() != 0 {
		t.Fatalf("passive Pi discovery started %d drivers", opens.Load())
	}
	if len(passive.Profiles) != 1 || passive.Profiles[0].ID != "self" || passive.Profiles[0].Agent != "pi" {
		t.Fatalf("expected synthesized Pi self: %+v", passive.Profiles)
	}
	listReq.IncludeModels = true
	list, err := cli.ListProfiles(ctx, listReq)
	testutil.NoError(t, err, "explicit model scan")
	var piCat *protocol.ModelCatalog
	for i := range list.Catalogs {
		if list.Catalogs[i].Agent == protocol.AgentPi {
			piCat = &list.Catalogs[i]
		}
	}
	if opens.Load() != 1 || piCat == nil || len(piCat.Models) != 2 || piCat.DefaultModel != "ollama/default-a" {
		t.Fatalf("unexpected direct Pi catalog: %+v (opens=%d)", list.Catalogs, opens.Load())
	}
	task, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repo, Title: "Pi driver integration", LeadAgent: "pi", WorktreeMode: protocol.WorktreeOff,
	})
	testutil.NoError(t, err, "CreateTask")
	if _, err := cli.SpawnWorker(ctx, task.Task.ID, protocol.SpawnWorkerRequest{
		Name: "native-self", ProfileID: "self", InitialAssignment: protocol.AssignmentReview, Brief: "inspect", Worktree: protocol.WorktreeOff,
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case own := <-turnsCh:
		if own.Model != "ollama/default-a" || own.Thinking != "medium" {
			t.Fatalf("self lost inherited defaults: %+v", own)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	// 3. Per-model thinking validation rejects unsupported xhigh for relay/example-fast.
	if _, err := cli.SpawnWorker(ctx, task.Task.ID, protocol.SpawnWorkerRequest{
		Name:     "bad-think",
		Agent:    "pi",
		Model:    "relay/example-fast",
		Thinking: "xhigh",
		Brief:    "invalid thinking",
	}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("expected invalid_argument for unsupported thinking xhigh, got %v", err)
	}

	// Spawn the direct model and check both sides of the synchronous worker guard.
	spawned, err := cli.SpawnWorker(ctx, task.Task.ID, protocol.SpawnWorkerRequest{
		Name:     "pi-bee",
		Agent:    "pi",
		Model:    "relay/example-fast",
		Thinking: "high",
		Brief:    "do work",
		Worktree: protocol.WorktreeOff,
	})
	testutil.NoError(t, err, "SpawnWorker pi-bee")
	var obs1 piTurnObserved
	select {
	case obs1 = <-turnsCh:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if obs1.Model != "relay/example-fast" || obs1.Thinking != "high" {
		t.Fatalf("expected relay/example-fast high, got %+v", obs1)
	}
	if !obs1.GuardChecked || !obs1.GuardAllowed || !obs1.GuardRejected || !obs1.UnknownCancelled {
		t.Fatalf("unexpected guard decisions: %+v", obs1)
	}

	// 5. Switch from explicit relay/example-fast to self (omitted model/thinking):
	// must NOT resume stale session carrying relay/example-fast (C05).
	switched, err := cli.SwitchProfile(ctx, task.Task.ID, spawned.Worker.ID, protocol.SwitchProfileRequest{
		ProfileID: "self",
		Reason:    "revert to pi default",
	})
	testutil.NoError(t, err, "SwitchWorkerProfile self")
	if switched.Handoff != "context_injection" {
		t.Fatalf("expected fresh context_injection handoff when reverting to default, got %q", switched.Handoff)
	}
	var obs2 piTurnObserved
	select {
	case obs2 = <-turnsCh:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if obs2.ResumeID != "" || obs2.Model != "ollama/default-a" || obs2.Thinking != "medium" {
		t.Fatalf("expected reverted self to run fresh with driver defaults, got %+v", obs2)
	}
}

func TestPiSteeringThroughPool(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	prompts := make(chan fakepi.Turn, 2)
	updates := make(chan string, 2)
	reg := acp.NewRegistry()
	testutil.NoError(t, reg.Register(acp.NewPiDriver(acp.WithPiTransportFactory(func(ctx context.Context, spec acp.SessionSpec) (acp.Transport, error) {
		return (fakepi.Config{
			InitialState: fakepi.State{Model: fakepi.Model{Provider: "ollama", ID: "test", Name: "test"}, Thinking: "medium", SessionID: "steering", SessionFile: filepath.Join(spec.Env["SWARX_PI_SESSION_DIR"], "steering.jsonl")},
			OnPrompt:     func(turn fakepi.Turn) { prompts <- turn },
			OnSteer: func(turn fakepi.Turn, text string) {
				turn.Send(map[string]any{"type": "message_end", "message": map[string]any{"role": "user", "content": []map[string]string{{"type": "text", "text": text}}}})
				updates <- text
			},
		}).Open(ctx, spec)
	}))))
	_, cli, repo := startTestDaemon(t, func(cfg *Config) {
		cfg.Runtime = nil
		cfg.ACPPool = acp.NewClientPool(reg)
		cfg.LookPath = fakeLookPath(map[string]string{"pi": "/fake/pi"})
	})
	task, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Review", LeadAgent: "pi", WorktreeMode: protocol.WorktreeOff})
	testutil.NoError(t, err)
	id := task.Task.ID
	w, err := cli.SpawnWorker(ctx, id, protocol.SpawnWorkerRequest{Name: "reader", ProfileID: "self", InitialAssignment: protocol.AssignmentReview, Brief: "review inputs"})
	testutil.NoError(t, err)
	var original fakepi.Turn
	select {
	case original = <-prompts:
	case <-ctx.Done():
		t.Fatal("missing initial turn")
	}
	var seq int64
	for _, body := range []string{"include empty", "include missing"} {
		revision, err := cli.PostMessage(ctx, id, protocol.PostMessageRequest{AssignmentSeq: w.AssignmentPost.Seq, Kind: protocol.PostRevision, Body: body})
		testutil.NoError(t, err)
		seq = revision.Post.Seq
		select {
		case update := <-updates:
			if !strings.Contains(update, body) {
				t.Fatalf("wrong steering message: %q", update)
			}
		case <-prompts:
			t.Fatal("steering started another prompt")
		case <-ctx.Done():
			t.Fatal("missing native steering")
		}
	}
	original.Complete("done")
	for {
		snap, err := cli.GetTask(ctx, id)
		testutil.NoError(t, err)
		if snap.Workers[0].Status == protocol.WorkerIdle && snap.WorkerStates[0].Cursor.LastProcessedSeq == seq {
			break
		}
		if snap.Workers[0].Status == protocol.WorkerFailed {
			t.Fatal(snap.Workers[0].LastError)
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case <-prompts:
		t.Fatal("replayed acknowledged revisions in an extra turn")
	default:
	}
}
