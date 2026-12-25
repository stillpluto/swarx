package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/swarm"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestWorkerWorktreeSelectionUsesLinkedTaskRoot(t *testing.T) {
	ctx := t.Context()
	opened := make(chan swarm.SessionConfig, 8)
	_, cli, repo := startTestDaemon(t, func(cfg *Config) {
		cfg.Runtime = &callbackRuntime{onOpen: func(cfg swarm.SessionConfig) swarm.WorkerSession {
			opened <- cfg
			return &noopSession{id: "session-" + cfg.WorkerName}
		}}
	})
	initGitRepo(t, repo)
	linked := filepath.Join(filepath.Dir(repo), "linked-task")
	if out, err := exec.CommandContext(ctx, "git", "-C", repo, "worktree", "add", "-b", "task-base", linked).CombinedOutput(); err != nil {
		t.Fatalf("create linked task worktree: %v\n%s", err, out)
	}
	linked, err := filepath.EvalSymlinks(linked)
	testutil.NoError(t, err)
	task, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: linked, Title: "Linked task", LeadAgent: protocol.AgentAntigravity,
	})
	testutil.NoError(t, err)

	for _, tc := range []struct {
		name      string
		role      protocol.WorkerRole
		requested protocol.WorktreeMode
		mode      protocol.WorktreeMode
		scope     protocol.WorktreeScope
		reason    protocol.WorktreeReason
	}{
		{"first", protocol.RoleFixer, "", protocol.WorktreeAuto, protocol.WorktreeShared, protocol.WorktreeReasonAutoNoWriters},
		{"review", protocol.RoleVerifier, "", protocol.WorktreeAuto, protocol.WorktreeShared, protocol.WorktreeReasonAutoVerifier},
		{"second", protocol.RoleFixer, "", protocol.WorktreeAuto, protocol.WorktreeIsolated, protocol.WorktreeReasonAutoOtherWriter},
		{"shared", protocol.RoleFixer, protocol.WorktreeOff, protocol.WorktreeOff, protocol.WorktreeShared, protocol.WorktreeReasonModeOff},
		{"independent", protocol.RoleVerifier, protocol.WorktreeOn, protocol.WorktreeOn, protocol.WorktreeIsolated, protocol.WorktreeReasonModeOn},
		{"auto-review", protocol.RoleVerifier, protocol.WorktreeAuto, protocol.WorktreeAuto, protocol.WorktreeShared, protocol.WorktreeReasonAutoVerifier},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := cli.SpawnWorker(ctx, task.Task.ID, protocol.SpawnWorkerRequest{
				Name: tc.name, Role: tc.role, Worktree: tc.requested, ProfileID: "self",
			})
			testutil.NoError(t, err)
			check := func(w protocol.Worker) {
				t.Helper()
				if w.WorktreeRequested != tc.requested || w.WorktreeMode != tc.mode || w.WorktreeScope != tc.scope || w.WorktreeReason != tc.reason {
					t.Fatalf("unexpected selection: %+v", w)
				}
				if w.TaskRootGitKind != protocol.TaskRootGitLinkedWorktree || w.TaskRootBranch != "task-base" {
					t.Fatalf("expected the task checkout's original Git branch: %+v", w)
				}
				if tc.scope == protocol.WorktreeShared {
					if w.WorktreePath != linked || w.BranchName != "" {
						t.Fatalf("shared member should use the linked task checkout: %+v", w)
					}
				} else {
					wantBranch := "swarm/" + task.Task.ID + "/" + tc.name
					if w.WorktreePath == linked || w.BranchName != wantBranch {
						t.Fatalf("isolated member should have a dedicated checkout: %+v", w)
					}
					out, err := exec.CommandContext(ctx, "git", "-C", w.WorktreePath, "branch", "--show-current").Output()
					if err != nil || string(out) != wantBranch+"\n" {
						t.Fatalf("isolated checkout has branch %q, want %q (%v)", out, wantBranch, err)
					}
				}
			}
			check(resp.Worker)

			select {
			case cfg := <-opened:
				if cfg.WorkerID != resp.Worker.ID || cfg.Cwd != resp.Worker.WorktreePath {
					t.Fatalf("runtime did not start in reported directory: worker=%s cwd=%s", cfg.WorkerID, cfg.Cwd)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("runtime session did not open")
			}

			snap, err := cli.GetTask(ctx, task.Task.ID)
			testutil.NoError(t, err)
			for _, worker := range snap.Workers {
				if worker.ID == resp.Worker.ID {
					check(worker)
					return
				}
			}
			t.Fatalf("status omitted worker %s", resp.Worker.ID)
		})
	}

	if out, err := exec.CommandContext(ctx, "git", "-C", linked, "switch", "--detach").CombinedOutput(); err != nil {
		t.Fatalf("detach task worktree: %v\n%s", err, out)
	}
	detached, err := cli.SpawnWorker(ctx, task.Task.ID, protocol.SpawnWorkerRequest{
		Name: "detached", Worktree: protocol.WorktreeOff, ProfileID: "self",
	})
	testutil.NoError(t, err)
	if detached.Worker.TaskRootGitKind != protocol.TaskRootGitLinkedWorktree || detached.Worker.TaskRootBranch != "" {
		t.Fatalf("expected detached HEAD to retain the linked worktree type: %+v", detached.Worker)
	}
	if out, err := exec.CommandContext(ctx, "git", "-C", repo, "worktree", "remove", linked).CombinedOutput(); err != nil {
		t.Fatalf("remove linked task worktree: %v\n%s", err, out)
	}
	if _, err := os.Stat(linked); !os.IsNotExist(err) {
		t.Fatalf("linked worktree should be absent before querying history: %v", err)
	}
	snap, err := cli.GetTask(ctx, task.Task.ID)
	testutil.NoError(t, err)
	if len(snap.Workers) != 7 {
		t.Fatalf("history should include all members: %+v", snap.Workers)
	}
	for _, w := range snap.Workers {
		wantBranch := "task-base"
		if w.ID == detached.Worker.ID {
			wantBranch = ""
		}
		if w.TaskRootGitKind != protocol.TaskRootGitLinkedWorktree || w.TaskRootBranch != wantBranch {
			t.Fatalf("task checkout at spawn must persist after branch change and removal: %+v", w)
		}
	}
}

func TestNonGitRejectsParallelWritersBeforeRegistration(t *testing.T) {
	ctx := t.Context()
	_, cli, dir := startTestDaemon(t, nil)
	task, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: dir, Title: "Plain directory", LeadAgent: protocol.AgentAntigravity,
	})
	testutil.NoError(t, err)
	if _, err := cli.SpawnWorker(ctx, task.Task.ID, protocol.SpawnWorkerRequest{Name: "named", ProfileID: "self", BranchName: "pluto/feat/plain"}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("named branch fell back to plain directory: %v", err)
	}
	first, err := cli.SpawnWorker(ctx, task.Task.ID, protocol.SpawnWorkerRequest{Name: "first", ProfileID: "self"})
	testutil.NoError(t, err)
	if first.Worker.WorktreeScope != protocol.WorktreeShared {
		t.Fatal("first writer must share")
	}
	for _, mode := range []protocol.WorktreeMode{protocol.WorktreeOn, protocol.WorktreeAuto, protocol.WorktreeOff} {
		if _, err := cli.SpawnWorker(ctx, task.Task.ID, protocol.SpawnWorkerRequest{Name: "other", ProfileID: "self", Worktree: mode}); !protocol.IsCode(err, protocol.ErrInvalidArgument) && !protocol.IsCode(err, protocol.ErrConflict) {
			t.Fatalf("unsafe writer admitted with mode %s: %v", mode, err)
		}
	}
	snap, err := cli.GetTask(ctx, task.Task.ID)
	testutil.NoError(t, err)
	if len(snap.Workers) != 1 || len(snap.Assignments) != 1 {
		t.Fatalf("failed preparations must leave no worker or assignment: %+v", snap)
	}
	_, err = cli.StopWorker(ctx, task.Task.ID, first.Worker.ID, protocol.StopWorkerRequest{})
	testutil.NoError(t, err)
	_, err = cli.SpawnWorker(ctx, task.Task.ID, protocol.SpawnWorkerRequest{Name: "other", ProfileID: "self"})
	testutil.NoError(t, err, "serial work remains available")
}

func TestNamedBranchSelection(t *testing.T) {
	h := newHarness(t, nil)
	h.initGit()
	ctx := t.Context()
	task := h.createTask(protocol.CreateTaskRequest{Title: "Project branch"})
	runGitInDir(t, h.repo, "branch", "existing")
	for _, tc := range []struct {
		branch string
		mode   protocol.WorktreeMode
		code   protocol.ErrorCode
	}{
		{"existing", "", protocol.ErrConflict},
		{"bad..name", "", protocol.ErrInvalidArgument},
		{"refs/heads/full", "", protocol.ErrInvalidArgument},
		{"--help", "", protocol.ErrInvalidArgument},
		{"pluto/feat/export", protocol.WorktreeOff, protocol.ErrInvalidArgument},
	} {
		_, err := h.lead.SpawnWorker(ctx, task.ID, protocol.SpawnWorkerRequest{
			Name: "author", ProfileID: "self", BranchName: tc.branch, Worktree: tc.mode,
		})
		if !protocol.IsCode(err, tc.code) {
			t.Fatalf("branch %q in mode %q: %v", tc.branch, tc.mode, err)
		}
	}
	w, _, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "author", BranchName: "pluto/feat/export"})
	h.waitAllIdle(task.ID)
	if w.Worker.WorkspaceScope() != protocol.WorktreeIsolated || w.Worker.WorktreePath == h.repo ||
		runGitInDir(t, w.Worker.WorktreePath, "branch", "--show-current") != "pluto/feat/export" ||
		runGitInDir(t, h.repo, "branch", "--show-current") != "main" {
		t.Fatalf("named worker must start isolated without changing the root: %+v", w.Worker)
	}
	_, err := h.lead.SpawnWorker(ctx, task.ID, protocol.SpawnWorkerRequest{Name: "other", ProfileID: "self", BranchName: w.Worker.BranchName})
	if !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), w.Worker.WorktreePath) {
		t.Fatalf("worker branch conflict should report checkout path %q: %v", w.Worker.WorktreePath, err)
	}
	snap, err := h.lead.GetTask(ctx, task.ID)
	testutil.NoError(t, err)
	if len(snap.Workers) != 1 || len(snap.Assignments) != 1 || snap.Workers[0].BranchName != "pluto/feat/export" {
		t.Fatalf("incorrect registrations: %+v", snap)
	}
}

func TestCrossTaskGitWriterSelection(t *testing.T) {
	h := newHarness(t, nil)
	h.initGit()
	ctx := t.Context()
	firstTask := h.createTask(protocol.CreateTaskRequest{Title: "First task"})
	first, _, _ := h.spawnWorker(firstTask.ID, protocol.SpawnWorkerRequest{Name: "writer"})
	h.waitAllIdle(firstTask.ID)
	if first.Worker.WorkspaceScope() != protocol.WorktreeShared {
		t.Fatal("expected the first writer to share its task checkout")
	}

	alias := filepath.Join(filepath.Dir(h.repo), "alias")
	testutil.NoError(t, os.Mkdir(filepath.Join(h.repo, "subdir"), 0755))
	testutil.NoError(t, os.Symlink(h.repo, alias))
	secondTask := h.createTask(protocol.CreateTaskRequest{Title: "Second task", WorkspacePath: filepath.Join(alias, "subdir")})
	checkOwner := func(path, owner string) {
		t.Helper()
		o, err := h.lead.Overview(ctx, protocol.OverviewRequest{WorkspacePath: path})
		testutil.NoError(t, err)
		if owner == "" {
			if len(o.Reservations) != 0 {
				t.Fatalf("stale reservation at %s: %+v", path, o.Reservations)
			}
		} else if len(o.Reservations) != 1 || o.Reservations[0].TaskID != owner {
			t.Fatalf("wrong reservation at %s: %+v, want %s", path, o.Reservations, owner)
		}
		if path == filepath.Join(alias, "subdir") && (len(o.Tasks) != 1 || o.Tasks[0].TaskID != secondTask.ID) {
			t.Fatalf("task discovery changed with checkout resolution: %+v", o.Tasks)
		}
	}
	paths := []string{h.repo, filepath.Join(h.repo, "subdir"), filepath.Join(alias, "subdir")}
	for _, path := range paths {
		checkOwner(path, firstTask.ID)
	}
	reader, _, _ := h.spawnWorker(secondTask.ID, protocol.SpawnWorkerRequest{Name: "reader", InitialAssignment: protocol.AssignmentReview})
	h.waitAllIdle(secondTask.ID)
	if reader.Worker.WorktreePath != first.Worker.WorktreePath || reader.Worker.WorkspaceScope() != protocol.WorktreeShared {
		t.Fatalf("review should share the actual checkout: %+v", reader.Worker)
	}
	_, err := h.lead.SpawnWorker(ctx, secondTask.ID, protocol.SpawnWorkerRequest{Name: "writer", ProfileID: "self", Worktree: protocol.WorktreeOff})
	if !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), firstTask.ID) ||
		!strings.Contains(err.Error(), "assignment #1, no delivery") || !strings.Contains(err.Error(), "worktree=on") {
		t.Fatalf("explicit off should report the task occupying the actual checkout: %v", err)
	}
	assign := protocol.PostMessageRequest{Kind: protocol.PostAssignment, AssignmentType: protocol.AssignmentImplementation, Recipients: []string{reader.Worker.ID}, Body: "implement"}
	if _, err := h.lead.PostMessage(ctx, secondTask.ID, assign); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), firstTask.ID) {
		t.Fatalf("reviewer must not become a shared writer: %v", err)
	}
	snap, err := h.lead.GetTask(ctx, secondTask.ID)
	testutil.NoError(t, err)
	if len(snap.Workers) != 1 || len(snap.Assignments) != 1 {
		t.Fatalf("rejected writers left durable records: %+v", snap)
	}
	second, _, _ := h.spawnWorker(secondTask.ID, protocol.SpawnWorkerRequest{Name: "writer"})
	if second.Worker.WorkspaceScope() != protocol.WorktreeIsolated || second.Worker.WorktreePath == first.Worker.WorktreePath || second.Worker.WorktreeReason != protocol.WorktreeReasonAutoOtherWriter {
		t.Fatalf("other task's writer should make auto isolate: %+v", second.Worker)
	}
	linked := filepath.Join(filepath.Dir(h.repo), "linked")
	runGitInDir(t, h.repo, "worktree", "add", "-b", "linked-task", linked)
	thirdTask := h.createTask(protocol.CreateTaskRequest{Title: "Linked checkout", WorkspacePath: linked})
	third, _, _ := h.spawnWorker(thirdTask.ID, protocol.SpawnWorkerRequest{Name: "writer"})
	if third.Worker.WorkspaceScope() != protocol.WorktreeShared || third.Worker.WorktreePath == first.Worker.WorktreePath {
		t.Fatalf("linked checkouts should be independent: %+v", third.Worker)
	}
	testutil.NoError(t, os.Mkdir(filepath.Join(linked, "subdir"), 0755))
	checkOwner(filepath.Join(linked, "subdir"), thirdTask.ID)
	// An isolated worker's actual checkout can itself be used as a task root.
	fourthTask := h.createTask(protocol.CreateTaskRequest{Title: "Same isolated checkout", WorkspacePath: second.Worker.WorktreePath})
	if _, err := h.lead.SpawnWorker(ctx, fourthTask.ID, protocol.SpawnWorkerRequest{Name: "writer", ProfileID: "self", Worktree: protocol.WorktreeOff}); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), secondTask.ID) {
		t.Fatalf("actual checkout occupation was missed: %v", err)
	}
	_, err = h.lead.ArchiveTask(ctx, firstTask.ID)
	testutil.NoError(t, err)
	for _, path := range paths {
		checkOwner(path, "")
	}
	_, err = h.lead.RestoreTask(ctx, firstTask.ID)
	testutil.NoError(t, err)
	// Restore does not restart a stopped writer without a delivery.
	checkOwner(paths[2], "")
	_, err = h.lead.RetryWorker(ctx, firstTask.ID, first.Worker.ID, protocol.RetryWorkerRequest{})
	testutil.NoError(t, err)
	checkOwner(paths[2], firstTask.ID)
	_, err = h.lead.CancelTask(ctx, firstTask.ID, protocol.CancelTaskRequest{Reason: "release the shared checkout"})
	testutil.NoError(t, err)
	_, err = h.lead.PostMessage(ctx, secondTask.ID, assign)
	testutil.NoError(t, err, "cancelling the other task releases the shared checkout")
}

func TestCrossTaskPlainWriterLifecycle(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	firstTask := h.createTask(protocol.CreateTaskRequest{Title: "First task"})
	first, _, _ := h.spawnWorker(firstTask.ID, protocol.SpawnWorkerRequest{Name: "writer", Worktree: protocol.WorktreeOff})
	h.waitAllIdle(firstTask.ID)
	alias := filepath.Join(filepath.Dir(h.repo), "alias")
	testutil.NoError(t, os.Symlink(h.repo, alias))
	secondTask := h.createTask(protocol.CreateTaskRequest{Title: "Second task", WorkspacePath: alias})
	reader, _, _ := h.spawnWorker(secondTask.ID, protocol.SpawnWorkerRequest{Name: "reader", InitialAssignment: protocol.AssignmentReview})
	h.waitAllIdle(secondTask.ID)
	for _, mode := range []protocol.WorktreeMode{protocol.WorktreeAuto, protocol.WorktreeOff} {
		if _, err := h.lead.SpawnWorker(ctx, secondTask.ID, protocol.SpawnWorkerRequest{Name: "writer", ProfileID: "self", Worktree: mode}); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), firstTask.ID) {
			t.Fatalf("ordinary directories must serialize writers (%s): %v", mode, err)
		}
	}
	_, err := h.lead.StopWorker(ctx, firstTask.ID, first.Worker.ID, protocol.StopWorkerRequest{})
	testutil.NoError(t, err)
	assign := protocol.PostMessageRequest{Kind: protocol.PostAssignment, AssignmentType: protocol.AssignmentImplementation, Recipients: []string{reader.Worker.ID}, Body: "implement"}
	p, err := h.lead.PostMessage(ctx, secondTask.ID, assign)
	testutil.NoError(t, err)
	h.waitIdle(secondTask.ID, reader.Worker.Name, p.Post.Seq)
	if _, err := h.lead.RetryWorker(ctx, firstTask.ID, first.Worker.ID, protocol.RetryWorkerRequest{}); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), secondTask.ID) {
		t.Fatalf("retry bypassed the other task's reservation: %v", err)
	}
	if _, err := h.lead.SwitchProfile(ctx, firstTask.ID, first.Worker.ID, protocol.SwitchProfileRequest{ProfileID: "self"}); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), secondTask.ID) {
		t.Fatalf("switch bypassed the other task's reservation: %v", err)
	}
	_, err = h.lead.CancelTask(ctx, secondTask.ID, protocol.CancelTaskRequest{Reason: "release the writer slot"})
	testutil.NoError(t, err)
	_, err = h.lead.RetryWorker(ctx, firstTask.ID, first.Worker.ID, protocol.RetryWorkerRequest{})
	testutil.NoError(t, err, "retry should acquire the released writer slot")
}

func TestCrossTaskStoppedWriterRetainsSubmittedCheckout(t *testing.T) {
	h := newHarness(t, nil)
	h.initGit()
	ctx := t.Context()
	firstTask := h.createTask(protocol.CreateTaskRequest{Title: "Awaiting acceptance"})
	first, author, _ := h.spawnWorker(firstTask.ID, protocol.SpawnWorkerRequest{Name: "writer"})
	h.waitAllIdle(firstTask.ID)
	h.writeFile("result.txt", "completed work")
	d, err := author.Submit(ctx, firstTask.ID, protocol.SubmitRequest{AssignmentSeq: first.AssignmentPost.Seq, Summary: "ready"})
	testutil.NoError(t, err)
	_, err = h.lead.StopWorker(ctx, firstTask.ID, first.Worker.ID, protocol.StopWorkerRequest{})
	testutil.NoError(t, err)
	secondTask := h.createTask(protocol.CreateTaskRequest{Title: "New work"})
	req := protocol.SpawnWorkerRequest{Name: "writer", ProfileID: "self", Worktree: protocol.WorktreeOff}
	checkReserved := func() {
		t.Helper()
		overview, err := h.lead.Overview(ctx, protocol.OverviewRequest{WorkspacePath: first.Worker.WorktreePath})
		testutil.NoError(t, err)
		if len(overview.Reservations) != 1 || overview.Reservations[0].TaskID != firstTask.ID ||
			overview.Reservations[0].LatestSubmit != d.Post.Seq || overview.Reservations[0].AssignmentSeq != first.AssignmentPost.Seq {
			t.Fatalf("missing retained delivery: %+v", overview.Reservations)
		}
		if _, err := h.lead.SpawnWorker(ctx, secondTask.ID, req); !protocol.IsCode(err, protocol.ErrConflict) ||
			!strings.Contains(err.Error(), firstTask.ID) || !strings.Contains(err.Error(), fmt.Sprintf("delivery #%d", d.Post.Seq)) {
			t.Fatalf("stopped author has an outstanding delivery: %v", err)
		}
	}
	checkReserved()
	_, err = h.lead.Verdict(ctx, firstTask.ID, protocol.VerdictRequest{DeliverySeq: d.Post.Seq, Result: protocol.VerdictPass, Summary: "accepted"})
	testutil.NoError(t, err)
	checkReserved()
	_, err = h.lead.CompleteTask(ctx, firstTask.ID, protocol.CompleteTaskRequest{})
	testutil.NoError(t, err)
	overview, err := h.lead.Overview(ctx, protocol.OverviewRequest{WorkspacePath: first.Worker.WorktreePath})
	testutil.NoError(t, err)
	if len(overview.Reservations) != 0 {
		t.Fatalf("closed task retained the checkout: %+v", overview.Reservations)
	}
	_, err = h.lead.SpawnWorker(ctx, secondTask.ID, req)
	testutil.NoError(t, err, "completion should release the checkout")
}

func TestCrossTaskConcurrentWriterAssignments(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	tasks := []string{
		h.createTask(protocol.CreateTaskRequest{Title: "First reviewer"}).ID,
		h.createTask(protocol.CreateTaskRequest{Title: "Second reviewer"}).ID,
	}
	for _, id := range tasks {
		h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "reader", InitialAssignment: protocol.AssignmentReview})
		h.waitAllIdle(id)
	}
	start := make(chan struct{})
	errs := make(chan error, len(tasks))
	for _, id := range tasks {
		go func() {
			<-start
			_, err := h.lead.PostMessage(ctx, id, protocol.PostMessageRequest{Kind: protocol.PostAssignment, AssignmentType: protocol.AssignmentImplementation,
				Recipients: []string{"reader"}, Body: "implement"})
			errs <- err
		}()
	}
	close(start)
	accepted := 0
	for range tasks {
		if err := <-errs; err == nil {
			accepted++
		} else if !protocol.IsCode(err, protocol.ErrConflict) {
			t.Fatalf("unexpected assignment error: %v", err)
		}
	}
	if accepted != 1 {
		t.Fatalf("exactly one task should acquire the writer slot, got %d", accepted)
	}
	assignments := 0
	for _, id := range tasks {
		snap, err := h.lead.GetTask(ctx, id)
		testutil.NoError(t, err)
		assignments += len(snap.Assignments)
	}
	if assignments != 3 {
		t.Fatalf("only one implementation assignment should have been recorded, got %d total", assignments)
	}
}
