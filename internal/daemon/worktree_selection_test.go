package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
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
