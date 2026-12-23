package swarm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/profile"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/store"
	"github.com/stillpluto/swarx/internal/testutil"
	"github.com/stillpluto/swarx/internal/worktree"
)

// --- Controllable Test Runtime & Worktree Stubs ---

type scriptedSession struct {
	id       string
	driver   string
	onPrompt func(ctx context.Context, text string, s *scriptedSession) (TurnResult, error)
}

func (s *scriptedSession) NativeSessionID() string { return s.id }
func (s *scriptedSession) DriverName() string      { return s.driver }
func (s *scriptedSession) Prompt(ctx context.Context, text string) (TurnResult, error) {
	if s.onPrompt != nil {
		return s.onPrompt(ctx, text, s)
	}
	return TurnResult{StopReason: "end_turn", Text: "ok"}, nil
}
func (s *scriptedSession) Cancel(context.Context) error { return nil }
func (s *scriptedSession) Close() error                 { return nil }

type scriptedRuntime func(context.Context, SessionConfig) (WorkerSession, error)

func (open scriptedRuntime) OpenSession(ctx context.Context, cfg SessionConfig) (WorkerSession, error) {
	return open(ctx, cfg)
}

func newPromptRuntime(fn func(ctx context.Context, cfg SessionConfig, text string) (TurnResult, error)) scriptedRuntime {
	return scriptedRuntime(func(_ context.Context, cfg SessionConfig) (WorkerSession, error) {
		return &scriptedSession{
			id:     nonEmpty(cfg.ResumeSessionID, "sess-"+cfg.WorkerName+"-"+cfg.Profile.ID),
			driver: cfg.Profile.Agent,
			onPrompt: func(ctx context.Context, text string, _ *scriptedSession) (TurnResult, error) {
				return fn(ctx, cfg, text)
			},
		}, nil
	})
}

func recvWithin[T any](t *testing.T, ch <-chan T, d time.Duration, desc string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(d):
		t.Fatalf("timed out waiting for: %s", desc)
		var zero T
		return zero
	}
}

type stubWorktree struct {
	mu                     sync.Mutex
	headByWorker           map[string]string
	anchorSeq, verifyCalls int
	mergeErr               string // "", "merge_conflict", "dirty_worktree"
	diffPatch              string
}

func newStubWorktree() *stubWorktree {
	return &stubWorktree{
		headByWorker: make(map[string]string),
		diffPatch:    "diff --git a/exporter.go b/exporter.go\n+fixed\n",
	}
}

func (w *stubWorktree) Prepare(_ context.Context, repoRoot string, opts WorktreePrepareOptions) (WorktreeHandle, error) {
	isolated := worktree.ShouldIsolate(opts.Mode, opts.ExistingActiveWriters)
	if !isolated {
		return WorktreeHandle{
			TaskID:     opts.TaskID,
			WorkerID:   opts.WorkerID,
			WorkerName: opts.WorkerName,
			Mode:       opts.Mode,
			Shared:     true,
			Path:       repoRoot,
			BaseSHA:    "base000",
			HeadSHA:    "base000",
		}, nil
	}
	branch := fmt.Sprintf("swarm/%s/%s", opts.TaskID, opts.WorkerName)
	w.mu.Lock()
	w.headByWorker[opts.WorkerName] = "base000"
	w.mu.Unlock()
	return WorktreeHandle{
		TaskID:     opts.TaskID,
		WorkerID:   opts.WorkerID,
		WorkerName: opts.WorkerName,
		Mode:       protocol.WorktreeOn,
		Shared:     false,
		Path:       filepath.Join(repoRoot, ".wt", opts.WorkerName),
		BranchName: branch,
		BaseSHA:    "base000",
		HeadSHA:    "base000",
	}, nil
}

func (w *stubWorktree) Anchor(_ context.Context, _ string, handle WorktreeHandle) (WorktreeAnchor, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.anchorSeq++
	kind := protocol.VersionCommit
	if handle.Shared {
		kind = protocol.VersionTree
	}
	sha := w.headByWorker[handle.WorkerName]
	if sha == "" || sha == "base000" {
		sha = "rev-1"
		w.headByWorker[handle.WorkerName] = sha
	}
	return WorktreeAnchor{
		BranchName:   handle.BranchName,
		BaseSHA:      handle.BaseSHA,
		HeadSHA:      sha,
		VersionKind:  kind,
		HasChanges:   true,
		ChangedFiles: []string{"exporter.go"},
		Stat:         "1 file changed, 2 insertions(+)",
		PatchSummary: w.diffPatch,
	}, nil
}

func (w *stubWorktree) VerifyAnchor(_ context.Context, _ string, handle WorktreeHandle, expectedSHA string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.verifyCalls++
	cur := w.headByWorker[handle.WorkerName]
	if cur != "" && expectedSHA != "" && cur != expectedSHA {
		return protocol.Errorf(protocol.ErrSHADrift, "branch %s drifted: expected %s, live %s", handle.BranchName, expectedSHA, cur)
	}
	return nil
}

func (w *stubWorktree) Diff(_ context.Context, _ string, handle WorktreeHandle) (protocol.BranchDiff, error) {
	return protocol.BranchDiff{
		WorkerID:     handle.WorkerID,
		WorkerName:   handle.WorkerName,
		BranchName:   handle.BranchName,
		BaseSHA:      handle.BaseSHA,
		HeadSHA:      handle.HeadSHA,
		Stat:         "exporter.go | 2 ++",
		Patch:        w.diffPatch,
		ChangedFiles: []string{"exporter.go"},
	}, nil
}

func (w *stubWorktree) Merge(_ context.Context, _ string, opts WorktreeMergeOptions) (WorktreeMergeResult, error) {
	w.mu.Lock()
	errReason := w.mergeErr
	w.mu.Unlock()
	if errReason != "" {
		return WorktreeMergeResult{
			Merged:          false,
			BranchName:      opts.Handle.BranchName,
			ConflictedFiles: []string{"exporter.go"},
			Conflict: &protocol.MergeConflictInfo{
				WorkerID:        opts.Handle.WorkerID,
				WorkerName:      opts.Handle.WorkerName,
				BranchName:      opts.Handle.BranchName,
				BaseSHA:         opts.Handle.BaseSHA,
				HeadSHA:         opts.Handle.HeadSHA,
				Reason:          errReason,
				ConflictedFiles: []string{"exporter.go"},
				Message:         "merge paused due to " + errReason,
			},
			Message: "merge paused due to " + errReason,
		}, nil
	}
	return WorktreeMergeResult{
		Merged:     true,
		BranchName: opts.Handle.BranchName,
		MergedSHA:  opts.ExpectedSHA,
		Message:    "merged cleanly",
	}, nil
}

func fakeLookPath(bins map[string]string) profile.LookPathFunc {
	return func(file string) (string, error) {
		if p, ok := bins[file]; ok {
			return p, nil
		}
		return "", errors.New("not found: " + file)
	}
}

func newTestCoordinator(t *testing.T, rt Runtime, wt WorktreeManager, monitorInterval time.Duration) (*Coordinator, string, string) {
	t.Helper()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, store.DefaultDBName)
	repoDir := filepath.Join(tmp, "repo")
	testutil.NoError(t, os.Mkdir(repoDir, 0o755))
	homeDir := filepath.Join(tmp, "home")
	globalProfiles := filepath.Join(tmp, "config", "profiles.yaml")

	coord := openStoredTestCoordinator(t, context.Background(), dbPath, Config{
		Runtime:             rt,
		Worktree:            wt,
		GlobalProfilesPath:  globalProfiles,
		StateDir:            tmp,
		DisableGlobalConfig: false,
		HomeDir:             homeDir,
		LookPath: fakeLookPath(map[string]string{
			"agy":       "/opt/homebrew/bin/agy",
			"codex":     "/opt/homebrew/bin/codex",
			"codex-acp": "/opt/homebrew/bin/codex-acp",
			"pi":        "/opt/homebrew/bin/pi",
			"claude":    "/opt/homebrew/bin/claude",
		}),
		MonitorInterval:     monitorInterval,
		MonitorPollInterval: 15 * time.Millisecond,
		DefaultWaitTimeout:  2 * time.Second,
	})
	return coord, repoDir, homeDir
}

func openStoredTestCoordinator(t *testing.T, ctx context.Context, dbPath string, cfg Config) *Coordinator {
	t.Helper()
	st, err := store.Open(ctx, dbPath)
	testutil.NoError(t, err, "store.Open")
	t.Cleanup(func() { _ = st.Close() })
	cfg.Store = st
	coord, err := New(cfg)
	testutil.NoError(t, err, "swarm.New")
	t.Cleanup(func() { _ = coord.Close() })
	return coord
}

func mustCreateTask(t *testing.T, ctx context.Context, coord *Coordinator, req protocol.CreateTaskRequest) protocol.CreateTaskResponse {
	t.Helper()
	result, err := coord.CreateTask(ctx, req)
	testutil.NoError(t, err, "CreateTask")
	return result
}

func mustSpawnWorker(t *testing.T, ctx context.Context, coord *Coordinator, taskID string, req protocol.SpawnWorkerRequest) protocol.SpawnWorkerResponse {
	t.Helper()
	result, err := coord.SpawnWorker(ctx, taskID, req)
	testutil.NoError(t, err, "SpawnWorker")
	return result
}

func mustSubmit(t *testing.T, ctx context.Context, coord *Coordinator, taskID string, req protocol.SubmitRequest) protocol.SubmitResponse {
	t.Helper()
	result, err := coord.Submit(ctx, taskID, req)
	testutil.NoError(t, err, "Submit")
	return result
}

func mustPostMessage(t *testing.T, ctx context.Context, coord *Coordinator, taskID string, req protocol.PostMessageRequest) protocol.PostMessageResponse {
	t.Helper()
	result, err := coord.PostMessage(ctx, taskID, req)
	testutil.NoError(t, err, "PostMessage")
	return result
}

func mustGetTaskSnapshot(t *testing.T, ctx context.Context, coord *Coordinator, taskID string) protocol.TaskSnapshot {
	t.Helper()
	snapshot, err := coord.GetTaskSnapshot(ctx, taskID)
	testutil.NoError(t, err, "GetTaskSnapshot", taskID)
	return snapshot
}

func waitWorkersStatus(t *testing.T, ctx context.Context, coord *Coordinator, status protocol.WorkerStatus, ids ...string) {
	t.Helper()
	waitUntil(t, 2*time.Second, fmt.Sprintf("workers %v reach %s", ids, status), func() bool {
		for _, id := range ids {
			worker, err := coord.Store().GetWorker(ctx, id)
			if err != nil || worker.Status != status {
				return false
			}
		}
		return true
	})
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

// --- Behavioral Tests ---

func TestSummaryHonorsUTF8ByteBudget(t *testing.T) {
	for size, want := range map[int]string{0: "", 2: "", 3: "中", 6: "中...", 7: "中...", 9: "中文..."} {
		if got := truncateOneLine("中文通知", size); got != want {
			t.Errorf("budget %d: got %q, want %q", size, got, want)
		}
	}
}

func TestWorkspaceTaskAndAllowlistedProfiles(t *testing.T) {
	ctx := context.Background()
	coord, repoDir, _ := newTestCoordinator(t, nil, nil, -1)

	// Without config, the only named profile is self. All five drivers can be discovered.
	profs, err := coord.ListProfiles(ctx, protocol.ListProfilesRequest{
		WorkspacePath: repoDir,
		LeadAgent:     protocol.AgentAntigravity,
		IncludeDetect: true,
	})
	testutil.NoError(t, err, "ListProfiles")
	if len(profs.Profiles) != 1 || profs.Profiles[0].ID != "self" {
		t.Fatalf("expected only self profile, got %+v", profs.Profiles)
	}

	if len(profs.Candidates) != 5 {
		t.Fatalf("missing drivers: %+v", profs.Candidates)
	}
	for _, d := range profs.Candidates {
		if !d.Authorized {
			t.Fatalf("unexpected restriction on %s", d.Agent)
		}
	}
	// Explicitly configure codex profile leaving model/thinking empty.
	if _, err := coord.SetProfile(ctx, protocol.SetProfileRequest{
		Scope:   "global",
		ID:      "codex",
		Agent:   "codex",
		BestFor: "Independent verification",
	}); err != nil {
		t.Fatalf("SetProfile codex: %v", err)
	}

	valResp, err := coord.ValidateProfiles(ctx, protocol.ValidateProfilesRequest{
		WorkspacePath: repoDir,
		LeadAgent:     protocol.AgentAntigravity,
	})
	if err != nil || !valResp.Valid {
		t.Fatalf("ValidateProfiles: valid=%v issues=%+v err=%v", valResp.Valid, valResp.Issues, err)
	}

	taskResp := mustCreateTask(t, ctx, coord, protocol.CreateTaskRequest{
		WorkspacePath:   repoDir,
		Title:           "Fix CSV export",
		Goal:            "Fix empty order blank line and RFC 4180 escaping",
		AllowedProfiles: []string{"self"}, // narrow task to only self
		LeadAgent:       protocol.AgentAntigravity,
	})
	taskID := taskResp.Task.ID

	// Spawning `codex` fails with ErrProfileNotAllowed because task narrowed allowlist to [self].
	if _, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name:      "v1",
		Role:      protocol.RoleVerifier,
		ProfileID: "codex",
		Brief:     "verify",
	}); !protocol.IsCode(err, protocol.ErrProfileNotAllowed) {
		t.Fatalf("expected ErrProfileNotAllowed for narrowed codex, got %v", err)
	}
	// Spawning unconfigured `pi` fails with ErrProfileNotFound.
	if _, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name:      "p1",
		Role:      protocol.RoleGeneral,
		ProfileID: "pi",
		Brief:     "nope",
	}); !protocol.IsCode(err, protocol.ErrProfileNotFound) {
		t.Fatalf("expected ErrProfileNotFound for unconfigured pi, got %v", err)
	}

	// Spawning allowed `self` succeeds.
	spawnResp, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name:      "fixer",
		Role:      protocol.RoleFixer,
		ProfileID: "self",
		Brief:     "fix exporter.go",
	})
	if err != nil || spawnResp.Worker.ProfileID != "self" {
		t.Fatalf("SpawnWorker self: %+v (%v)", spawnResp, err)
	}

	snap, err := coord.GetTaskSnapshot(ctx, taskID)
	if err != nil || len(snap.Workers) != 1 || snap.LatestBoardSeq != 1 {
		t.Fatalf("GetTaskSnapshot mismatch: %+v (%v)", snap, err)
	}

	if _, err := coord.CompleteTask(ctx, taskID, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("unsubmitted assignment: %v", err)
	}
	sub := mustSubmit(t, ctx, coord, taskID, protocol.SubmitRequest{WorkerID: spawnResp.Worker.ID, Summary: "csv checks passed"})
	_, err = coord.Verdict(ctx, taskID, protocol.VerdictRequest{DeliverySeq: sub.Post.Seq, Result: protocol.VerdictPass, Summary: "reviewed"})
	testutil.NoError(t, err)
	completed, err := coord.CompleteTask(ctx, taskID, protocol.CompleteTaskRequest{Summary: "all green"})
	if err != nil || completed.Status != protocol.TaskCompleted {
		t.Fatalf("CompleteTask: %+v (%v)", completed, err)
	}
}

func TestQuotaExhaustedSwitchProfileSameDriverAndCrossDriver(t *testing.T) {
	ctx := context.Background()
	var failFirst atomic.Bool
	failFirst.Store(true)
	handoffPrompts := make(chan string, 4)

	rt := newPromptRuntime(func(_ context.Context, _ SessionConfig, text string) (TurnResult, error) {
		if failFirst.CompareAndSwap(true, false) {
			return TurnResult{}, protocol.NewError(protocol.ErrQuotaExhausted, "quota depleted")
		}
		handoffPrompts <- text
		return TurnResult{StopReason: "end_turn"}, nil
	})
	wt := newStubWorktree()
	coord, repoDir, _ := newTestCoordinator(t, rt, wt, -1)

	_, err := coord.SetProfile(ctx, protocol.SetProfileRequest{ID: "agy-alt", Agent: "agy", Model: "alt"})
	testutil.NoError(t, err)
	_, err = coord.SetProfile(ctx, protocol.SetProfileRequest{ID: "codex", Agent: "codex", BestFor: "fallback"})
	testutil.NoError(t, err)

	taskResp := mustCreateTask(t, ctx, coord, protocol.CreateTaskRequest{
		WorkspacePath: repoDir,
		Title:         "Switch profile",
		Goal:          "Fix CSV quoting",
		Conventions:   []string{"RFC 4180"},
		LeadAgent:     protocol.AgentAntigravity,
		WorktreeMode:  protocol.WorktreeOn,
	})
	taskID := taskResp.Task.ID

	w := mustSpawnWorker(t, ctx, coord, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "Fix quoting in exporter.go",
	})

	// Wait for worker to hit quota_exhausted.
	waitWorkersStatus(t, ctx, coord, protocol.WorkerQuotaExhausted, w.Worker.ID)

	// 1) Same-driver switch (`self` agy -> `agy-alt` agy) prefers session_load!
	sw1, err := coord.SwitchWorkerProfile(ctx, taskID, w.Worker.ID, protocol.SwitchProfileRequest{
		ProfileID: "agy-alt",
		Reason:    "quota_exhausted",
	})
	if err != nil || sw1.Handoff != "session_load" || !sw1.Resumed {
		t.Fatalf("expected same-driver session_load handoff, got %+v (%v)", sw1, err)
	}
	recvWithin(t, handoffPrompts, 2*time.Second, "same-driver recovery")
	waitWorkersStatus(t, ctx, coord, protocol.WorkerIdle, w.Worker.ID)

	// 2) Cross-driver switch (`agy-alt` -> `codex`) uses context_injection with goal, conventions, board history, and version instructions.
	sw2, err := coord.SwitchWorkerProfile(ctx, taskID, w.Worker.ID, protocol.SwitchProfileRequest{
		ProfileID: "codex",
		Reason:    "driver_switch",
	})
	if err != nil || sw2.Handoff != "context_injection" || sw2.Worker.Driver != "codex" {
		t.Fatalf("expected cross-driver context_injection handoff, got %+v (%v)", sw2, err)
	}
	select {
	case prompt := <-handoffPrompts:
		for _, want := range []string{"Fix CSV quoting", "RFC 4180", "Fix quoting in exporter.go", "worker_submit", "Commit only if explicitly authorized"} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("cross-driver handoff prompt missing %q:\n%s", want, prompt)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("codex worker did not receive handoff prompt")
	}
}

func TestMonitorStallAndCursorAntiDuplication(t *testing.T) {
	ctx := context.Background()
	var turns atomic.Int32

	rt := scriptedRuntime(func(ctx context.Context, cfg SessionConfig) (WorkerSession, error) {
		return &scriptedSession{
			id:     "sess-mon",
			driver: cfg.Profile.Agent,
			onPrompt: func(ctx context.Context, text string, s *scriptedSession) (TurnResult, error) {
				turns.Add(1)
				return TurnResult{StopReason: "end_turn"}, nil
			},
		}, nil
	})
	coord, repoDir, _ := newTestCoordinator(t, rt, nil, 70*time.Millisecond)

	taskResp := mustCreateTask(t, ctx, coord, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Monitor test", Goal: "Detect silent stalls", LeadAgent: protocol.AgentAntigravity,
	})
	taskID := taskResp.Task.ID
	w := mustSpawnWorker(t, ctx, coord, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "Initial brief",
	})

	waitUntil(t, 2*time.Second, "fixer processed brief", func() bool {
		cur, _ := coord.Store().GetMemberCursor(ctx, taskID, w.Worker.ID)
		return turns.Load() == 1 && cur.LastProcessedSeq == 1
	})

	// Post an unrelated message addressed to someone else, AND an @all post authored by fixer's worker ID -> fixer MUST NOT be woken!
	mustPostMessage(t, ctx, coord, taskID, protocol.PostMessageRequest{
		AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{protocol.MemberUser}, Body: "note for other",
	})
	mustPostMessage(t, ctx, coord, taskID, protocol.PostMessageRequest{
		AuthorID: w.Worker.ID, Kind: protocol.PostProgress, Recipients: []string{protocol.MemberAll}, Body: "self broadcast @all",
	})
	time.Sleep(40 * time.Millisecond)
	if turns.Load() != 1 {
		t.Fatalf("expected fixer not woken for already-processed/unrelated/self-@all posts, got turns=%d", turns.Load())
	}

	// Wait for @monitor to post monitor_ping once task is silent past 70ms!
	waitUntil(t, 2*time.Second, "@monitor posts monitor_ping", func() bool {
		board, err := coord.ReadBoard(ctx, taskID, "", 0, 0, nil)
		if err != nil {
			return false
		}
		for _, p := range board.Posts {
			if p.Kind == protocol.PostMonitorPing && p.AuthorID == protocol.MemberMonitor {
				return true
			}
		}
		return false
	})
}

func TestCreateTaskReuseUpgradesEmptySessionInPlace(t *testing.T) {
	ctx := context.Background()
	wt := newStubWorktree()
	coord, repoDir, _ := newTestCoordinator(t, nil, wt, -1)

	// 1. Simulate opening a clean interactive Codex terminal session (Goal == "", 0 workers).
	placeholder := mustCreateTask(t, ctx, coord, protocol.CreateTaskRequest{
		WorkspacePath: repoDir,
		Title:         "Codex · repo",
		Goal:          "",
		LeadAgent:     protocol.AgentCodex,
	})
	if _, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: t.TempDir(), Title: "different workspace", ReuseTaskID: placeholder.Task.ID}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("reuse changed workspace: %v", err)
	}
	upgraded := mustCreateTask(t, ctx, coord, protocol.CreateTaskRequest{
		WorkspacePath: repoDir,
		Title:         "三人试麦协作",
		Goal:          "组织三人试麦对话并记录结果",
		ReuseTaskID:   placeholder.Task.ID,
	})
	if upgraded.Task.ID != placeholder.Task.ID {
		t.Fatalf("expected reused task ID %q, got %q", placeholder.Task.ID, upgraded.Task.ID)
	}
	if upgraded.Task.Title != "三人试麦协作" || upgraded.Task.Goal != "组织三人试麦对话并记录结果" {
		t.Fatalf("unexpected upgraded title/goal: %+v", upgraded.Task)
	}
	if upgraded.Task.LeadAgent != protocol.AgentCodex {
		t.Fatal("lost original foreground client")
	}
	all, err := coord.ListTasks(ctx, "", "", "")
	if err != nil || len(all.Tasks) != 1 {
		t.Fatalf("expected exactly 1 task after in-place reuse, got %d (%v)", len(all.Tasks), err)
	}

	// 3. Once a worker has been spawned, calling CreateTask with the same ReuseTaskID
	// must NOT overwrite the active multi-worker task; the caller must explicitly start a separate conversation.
	if _, err := coord.SpawnWorker(ctx, upgraded.Task.ID, protocol.SpawnWorkerRequest{
		Name: "shop", Role: protocol.RoleGeneral, ProfileID: "self", Brief: "say hi", Worktree: protocol.WorktreeOff,
	}); err != nil {
		t.Fatalf("spawn worker: %v", err)
	}
	for _, tc := range []struct {
		id   string
		code protocol.ErrorCode
	}{{upgraded.Task.ID, protocol.ErrConflict}, {"missing", protocol.ErrNotFound}} {
		_, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: repoDir, Title: "New task", ReuseTaskID: tc.id})
		if !protocol.IsCode(err, tc.code) {
			t.Fatalf("reuse %s: %v", tc.id, err)
		}
	}
	if _, err := coord.CancelTask(ctx, upgraded.Task.ID, protocol.CancelTaskRequest{Reason: "end the trial conversation"}); err != nil {
		t.Fatal(err)
	}
	if _, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: repoDir, Title: "New task", ReuseTaskID: upgraded.Task.ID}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("reuse terminal task: %v", err)
	}
	all, err = coord.ListTasks(ctx, "", "", "")
	if err != nil || len(all.Tasks) != 1 || all.Tasks[0].Title != upgraded.Task.Title || !all.Tasks[0].Status.Terminal() {
		t.Fatalf("reuse changed tasks: %+v, %v", all.Tasks, err)
	}
}

func TestCoordinatorRenameAndRecentActivitiesCap(t *testing.T) {
	ctx := context.Background()
	wt := newStubWorktree()
	coord, repoDir, _ := newTestCoordinator(t, nil, wt, -1)

	created := mustCreateTask(t, ctx, coord, protocol.CreateTaskRequest{
		WorkspacePath: repoDir,
		Title:         "初始名称",
		Goal:          "验证重命名与活动缓存上限",
		LeadAgent:     protocol.AgentAntigravity,
	})
	taskID := created.Task.ID

	renamed, err := coord.RenameTask(ctx, taskID, "已重命名任务")
	if err != nil || renamed.Title != "已重命名任务" {
		t.Fatalf("RenameTask = %+v, %v", renamed, err)
	}

	// Record 120 events and confirm snapshot preserves only the newest per-worker cap in chronological order.
	base := time.Now().UTC()
	for i := 0; i < 120; i++ {
		coord.recordWorkerActivity(taskID, protocol.WorkerActivityEvent{
			TaskID:     taskID,
			WorkerID:   "w1",
			WorkerName: "fixer",
			Kind:       "tool_call",
			ToolName:   "edit_file",
			Text:       fmt.Sprintf("act-%03d", i),
			Timestamp:  base.Add(time.Duration(i) * time.Second),
		})
	}
	snap := mustGetTaskSnapshot(t, ctx, coord, taskID)
	if len(snap.RecentActivities) != maxWorkerRecentActivities {
		t.Fatalf("expected %d recent activities, got %d", maxWorkerRecentActivities, len(snap.RecentActivities))
	}
	if snap.RecentActivities[0].Text != "act-090" || snap.RecentActivities[len(snap.RecentActivities)-1].Text != "act-119" {
		t.Fatalf("unexpected activity window: first=%q last=%q", snap.RecentActivities[0].Text, snap.RecentActivities[len(snap.RecentActivities)-1].Text)
	}
}

func TestStoppedAndQuotaExhaustedReviveOnDirectMentionOnly(t *testing.T) {
	ctx := context.Background()
	var failQuota atomic.Bool
	failQuota.Store(true)
	var stoppedTurns atomic.Int32
	var quotaTurns atomic.Int32

	rt := newPromptRuntime(func(_ context.Context, cfg SessionConfig, _ string) (TurnResult, error) {
		if cfg.WorkerName == "w-quota" {
			quotaTurns.Add(1)
			if failQuota.CompareAndSwap(true, false) {
				return TurnResult{}, protocol.NewError(protocol.ErrQuotaExhausted, "quota depleted")
			}
			return TurnResult{StopReason: "end_turn"}, nil
		}
		stoppedTurns.Add(1)
		return TurnResult{StopReason: "end_turn"}, nil
	})
	coord, repoDir, _ := newTestCoordinator(t, rt, newStubWorktree(), -1)

	taskResp := mustCreateTask(t, ctx, coord, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, WorktreeMode: protocol.WorktreeOff, Title: "Revival rules", Goal: "Direct mention revives stopped/quota only", LeadAgent: protocol.AgentAntigravity,
	})
	taskID := taskResp.Task.ID

	wStopped := mustSpawnWorker(t, ctx, coord, taskID, protocol.SpawnWorkerRequest{
		Name: "w-stopped", Role: protocol.RoleFixer, ProfileID: "self", Brief: "work 1",
	})
	wQuota := mustSpawnWorker(t, ctx, coord, taskID, protocol.SpawnWorkerRequest{
		Name: "w-quota", Role: protocol.RoleFixer, ProfileID: "self", Brief: "work 2",
	})

	waitUntil(t, 2*time.Second, "initial worker states settled", func() bool {
		g1, _ := coord.Store().GetWorker(ctx, wStopped.Worker.ID)
		g2, _ := coord.Store().GetWorker(ctx, wQuota.Worker.ID)
		return g1.Status == protocol.WorkerIdle && g2.Status == protocol.WorkerQuotaExhausted
	})

	if _, err := coord.StopWorker(ctx, taskID, wStopped.Worker.ID, protocol.StopWorkerRequest{Reason: "manual pause"}); err != nil {
		t.Fatalf("StopWorker: %v", err)
	}

	// @all broadcast MUST NOT revive stopped or quota_exhausted workers!
	mustPostMessage(t, ctx, coord, taskID, protocol.PostMessageRequest{
		AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{protocol.MemberAll}, Body: "broadcast @all",
	})
	time.Sleep(100 * time.Millisecond)
	if stoppedTurns.Load() != 1 || quotaTurns.Load() != 1 {
		t.Fatalf("@all must not revive stopped/quota workers: stoppedTurns=%d quotaTurns=%d", stoppedTurns.Load(), quotaTurns.Load())
	}

	// Direct @w-stopped revives w-stopped!
	mustPostMessage(t, ctx, coord, taskID, protocol.PostMessageRequest{
		AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{"w-stopped"}, Body: "@w-stopped please resume",
	})
	waitUntil(t, 2*time.Second, "w-stopped revived", func() bool {
		return stoppedTurns.Load() == 2
	})

	// Direct @w-quota revives w-quota!
	mustPostMessage(t, ctx, coord, taskID, protocol.PostMessageRequest{
		AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{"w-quota"}, Body: "@w-quota quota refreshed, continue",
	})
	waitUntil(t, 2*time.Second, "w-quota revived", func() bool {
		return quotaTurns.Load() == 2
	})

	// Terminal task: direct @w-stopped MUST NOT revive!
	if _, err := coord.CancelTask(ctx, taskID, protocol.CancelTaskRequest{Reason: "stop the work"}); err != nil {
		t.Fatalf("CancelTask: %v", err)
	}
	if _, err := coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{Recipients: []string{"w-stopped"}, Body: "post after cancellation"}); err == nil {
		t.Fatal("closed task accepted a new post")
	}
	time.Sleep(100 * time.Millisecond)
	if stoppedTurns.Load() != 2 {
		t.Fatalf("terminal task must not revive stopped worker, got turns=%d", stoppedTurns.Load())
	}
}

func TestRoleGroupExcludesFailedAndQuotaAndRespectsLiteralMemberName(t *testing.T) {
	ctx := context.Background()
	var quotaTurns atomic.Int32
	var failQuota atomic.Bool
	failQuota.Store(true)

	rt := scriptedRuntime(func(ctx context.Context, cfg SessionConfig) (WorkerSession, error) {
		return &scriptedSession{
			id:     "sess-" + cfg.WorkerName,
			driver: cfg.Profile.Agent,
			onPrompt: func(ctx context.Context, text string, s *scriptedSession) (TurnResult, error) {
				switch cfg.WorkerName {
				case "fixer-quota":
					quotaTurns.Add(1)
					if failQuota.CompareAndSwap(true, false) {
						return TurnResult{}, protocol.NewError(protocol.ErrQuotaExhausted, "quota hit")
					}
				case "v-quota":
					return TurnResult{}, protocol.NewError(protocol.ErrQuotaExhausted, "quota hit")
				case "fixer-failed", "v-failed":
					return TurnResult{}, errors.New("crashed")
				}
				return TurnResult{StopReason: "end_turn"}, nil
			},
		}, nil
	})
	wt := newStubWorktree()
	coord, repoDir, _ := newTestCoordinator(t, rt, wt, -1)

	taskResp := mustCreateTask(t, ctx, coord, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Group routing filter", Goal: "Filter failed/quota & honor literal names", LeadAgent: protocol.AgentAntigravity,
	})
	taskID := taskResp.Task.ID

	fActive := mustSpawnWorker(t, ctx, coord, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer-active", Role: protocol.RoleFixer, ProfileID: "self", Brief: "active",
	})
	fQuota := mustSpawnWorker(t, ctx, coord, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer-quota", Role: protocol.RoleFixer, ProfileID: "self", Brief: "quota",
	})
	fFailed := mustSpawnWorker(t, ctx, coord, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer-failed", Role: protocol.RoleFixer, ProfileID: "self", Brief: "failed",
	})
	vGood := mustSpawnWorker(t, ctx, coord, taskID, protocol.SpawnWorkerRequest{
		Name: "v-good", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "good verifier",
	})
	vFailed := mustSpawnWorker(t, ctx, coord, taskID, protocol.SpawnWorkerRequest{
		Name: "v-failed", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "failed verifier",
	})
	vQuota := mustSpawnWorker(t, ctx, coord, taskID, protocol.SpawnWorkerRequest{
		Name: "v-quota", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "quota verifier",
	})

	waitUntil(t, 2*time.Second, "all workers settle into initial statuses", func() bool {
		check := func(id string, want protocol.WorkerStatus) bool {
			gw, err := coord.Store().GetWorker(ctx, id)
			return err == nil && gw.Status == want
		}
		return check(fActive.Worker.ID, protocol.WorkerIdle) &&
			check(fQuota.Worker.ID, protocol.WorkerQuotaExhausted) &&
			check(fFailed.Worker.ID, protocol.WorkerFailed) &&
			check(vGood.Worker.ID, protocol.WorkerIdle) &&
			check(vFailed.Worker.ID, protocol.WorkerFailed) &&
			check(vQuota.Worker.ID, protocol.WorkerQuotaExhausted)
	})

	// 1) @fixers authored by fixer-active excludes author itself, fixer-failed, AND fixer-quota (must NOT revive fixer-quota!).
	postFixers := mustPostMessage(t, ctx, coord, taskID, protocol.PostMessageRequest{
		AuthorID: fActive.Worker.Name, Kind: protocol.PostProgress, Recipients: []string{"fixers"}, Body: "ping @fixers",
	})
	if len(postFixers.Post.Recipients) != 0 {
		t.Fatalf("expected @fixers by sole active fixer to exclude self/failed/quota, got %+v", postFixers.Post.Recipients)
	}
	time.Sleep(80 * time.Millisecond)
	if quotaTurns.Load() != 1 {
		t.Fatalf("@fixers must not revive quota_exhausted worker, got turns=%d", quotaTurns.Load())
	}

	group := mustPostMessage(t, ctx, coord, taskID, protocol.PostMessageRequest{Recipients: []string{"verifiers"}, Body: "check"})
	if strings.Join(group.Post.Recipients, ",") != vGood.Worker.Name {
		t.Fatalf("unexpected active verifiers: %v", group.Post.Recipients)
	}
	// Reserved plural role-group aliases ("verifiers", "fixers", "generals") are rejected,
	// while singular "verifier" remains allowed and does not shadow @verifiers.
	for _, reserved := range []string{"verifiers", "fixers", "generals", "lead", "all", "user", "monitor"} {
		if _, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
			Name: reserved, Role: protocol.RoleGeneral, ProfileID: "self", Brief: "reserved",
		}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
			t.Fatalf("expected ErrInvalidArgument for reserved name %q, got %v", reserved, err)
		}
	}
	if _, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "singular name allowed",
	}); err != nil {
		t.Fatalf("expected singular 'verifier' to be allowed, got %v", err)
	}
	literalPost := mustPostMessage(t, ctx, coord, taskID, protocol.PostMessageRequest{
		AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{"verifier"}, Body: "hello @verifier",
	})
	if len(literalPost.Post.Recipients) != 1 || literalPost.Post.Recipients[0] != "verifier" {
		t.Fatalf("expected @verifier routed strictly to singular 'verifier', got %+v", literalPost.Post.Recipients)
	}
}

func TestConcurrentAutoReservesOneSharedWriter(t *testing.T) {
	ctx := t.Context()
	c, repo, _ := newTestCoordinator(t, nil, newStubWorktree(), -1)
	id := mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{Title: "spread work", WorkspacePath: repo, LeadAgent: "pi"}).Task.ID
	for _, review := range []protocol.SpawnWorkerRequest{
		{Name: "check", Role: protocol.RoleVerifier, ProfileID: "self"},
		{Name: "reader", Role: protocol.RoleGeneral, InitialAssignment: protocol.AssignmentReview, ProfileID: "self"},
	} {
		w := mustSpawnWorker(t, ctx, c, id, review).Worker
		if w.WorktreePath != repo || w.WorkspaceScope() != protocol.WorktreeShared {
			t.Fatalf("reviewer not shared: %+v", w)
		}
	}
	const writers = 6
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			<-start
			if _, err := c.SpawnWorker(ctx, id, protocol.SpawnWorkerRequest{Name: fmt.Sprintf("writer-%d", i), ProfileID: "self", Role: protocol.RoleFixer}); err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	wg.Wait()
	snap := mustGetTaskSnapshot(t, ctx, c, id)
	shared, isolated := 0, 0
	for _, w := range snap.Workers {
		if w.Role != protocol.RoleFixer {
			continue
		}
		switch {
		case w.WorktreePath == repo && w.BranchName == "":
			shared++
		case w.WorktreePath != repo && w.BranchName != "":
			isolated++
		default:
			t.Fatalf("inconsistent workspace: %+v", w)
		}
	}
	if shared != 1 || isolated != writers-1 || len(snap.Assignments) != writers+2 {
		t.Fatalf("shared=%d isolated=%d assignments=%d", shared, isolated, len(snap.Assignments))
	}
}

func TestPairedReworkEscalatesOnceAndResetsOnPass(t *testing.T) {
	ctx := t.Context()
	wt := newStubWorktree()
	c, repo, _ := newTestCoordinator(t, nil, wt, -1)
	id := mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{Title: "repair", WorkspacePath: repo, LeadAgent: "agy"}).Task.ID
	verifier := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "check", Role: protocol.RoleVerifier, ProfileID: "self"}).Worker
	writer := mustSpawnWorker(t, ctx, c, id, protocol.SpawnWorkerRequest{Name: "writer", Role: protocol.RoleFixer, ProfileID: "self", Verifier: verifier.Name}).Worker
	var previous protocol.SubmitResponse
	for n := 1; n <= 4; n++ {
		wt.headByWorker[writer.Name] = fmt.Sprintf("tree-%d", n)
		sub := mustSubmit(t, ctx, c, id, protocol.SubmitRequest{WorkerID: writer.ID, Summary: "ready"})
		if sub.Delivery.VersionKind != protocol.VersionTree || sub.Delivery.VerifierID != verifier.ID || strings.Join(sub.Post.Recipients, ",") != "check" {
			t.Fatalf("bad pairing: %+v", sub)
		}
		if n > 1 {
			if sub.RefSHA == previous.RefSHA || sub.Post.Seq <= previous.Post.Seq || sub.Delivery.AssignmentSeq != previous.Delivery.AssignmentSeq {
				t.Fatal("resubmission lost assignment or revision identity")
			}
			if _, err := c.Verdict(ctx, id, protocol.VerdictRequest{DeliverySeq: previous.Post.Seq, ActorID: verifier.ID, Result: protocol.VerdictPass, Summary: "stale"}); !protocol.IsCode(err, protocol.ErrConflict) {
				t.Fatalf("old verdict: %v", err)
			}
		}
		req := protocol.VerdictRequest{DeliverySeq: sub.Post.Seq, ActorID: verifier.ID, RefSHA: sub.RefSHA, Result: protocol.VerdictFail, Summary: "wrong escaping", FailedTests: []string{"TestQuote"}}
		if n == 1 {
			for _, actor := range []string{writer.ID, protocol.MemberLead} {
				invalid := req
				invalid.ActorID = actor
				if _, err := c.Verdict(ctx, id, invalid); !protocol.IsCode(err, protocol.ErrForbidden) {
					t.Fatalf("wrong verifier: %v", err)
				}
			}
			invalid := req
			invalid.Result = protocol.VerdictDiscard
			if _, err := c.Verdict(ctx, id, invalid); !protocol.IsCode(err, protocol.ErrForbidden) {
				t.Fatalf("worker discard: %v", err)
			}
		}
		if n == 4 {
			req.Result = protocol.VerdictPass
			req.Summary = "correct"
			req.FailedTests = nil
		}
		result, err := c.Verdict(ctx, id, req)
		testutil.NoError(t, err)
		if n == 1 {
			if _, err := c.CompleteTask(ctx, id, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrConflict) || mustGetTaskSnapshot(t, ctx, c, id).Verification != "failed" {
				t.Fatalf("rejected work must be corrected before completion: %v", err)
			}
		}
		if _, err := c.Verdict(ctx, id, req); !protocol.IsCode(err, protocol.ErrConflict) {
			t.Fatalf("duplicate verdict: %v", err)
		}
		current, err := c.Store().GetWorker(ctx, writer.ID)
		testutil.NoError(t, err)
		wantCount := n
		if req.Result == protocol.VerdictPass {
			wantCount = 0
		}
		if current.ReworkCount != wantCount || result.ReworkNum != current.ReworkCount || result.Escalated != (n == 3) {
			t.Fatalf("attempt %d: %+v count=%d", n, result, current.ReworkCount)
		}
		switch n {
		case 1, 2:
			if strings.Join(result.Post.Recipients, ",") != writer.Name {
				t.Fatal("failure not routed to author")
			}
		case 3:
			if result.TaskStatus != protocol.TaskWaitingConfirmation || strings.Join(result.Post.Recipients, ",") != "lead" {
				t.Fatal("escalation did not stop automatic rework")
			}
			event, err := c.Wait(ctx, id, nil, time.Second)
			if err != nil || event.Type != protocol.EventReworkEscalated || event.Seq != result.Post.Seq || event.Rework == nil || event.Rework.ReworkCount != 3 {
				t.Fatalf("missing escalation: %+v %v", event, err)
			}
		case 4:
			if result.TaskStatus != protocol.TaskActive {
				t.Fatalf("pass left task blocked: %+v", result)
			}
		}
		previous = sub
	}
	_, err := c.CompleteTask(ctx, id, protocol.CompleteTaskRequest{})
	testutil.NoError(t, err)
}
