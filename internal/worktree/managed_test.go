package worktree

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestManagedRemovalPreservesBranchAndRegistrations(t *testing.T) {
	ctx := context.Background()
	repo, mgr := initTempRepo(t)
	h := mustPrepare(t, mgr, PrepareOptions{TaskID: "cleanup", Round: 2, WorkerName: "writer", Mode: protocol.WorktreeOn})
	writeFile(t, h.Path, ".gitignore", "*.cache\n")
	writeFile(t, h.Path, "result.txt", "merged result\n")
	commit := mustCommit(t, mgr, h, "worker result")
	mustGit(t, repo, "merge", "--ff-only", h.BranchName)
	// A draft delivery may have persisted a tree ID instead of a commit.
	h.HeadSHA = strings.TrimSpace(mustGit(t, h.Path, "rev-parse", "HEAD^{tree}"))
	if h.HeadSHA == commit.HeadSHA {
		t.Fatal("expected distinct tree and commit IDs")
	}

	other := mustPrepare(t, mgr, PrepareOptions{TaskID: "other", Round: 1, WorkerName: "writer", Mode: protocol.WorktreeOn})
	// The stale registration must remain even if it is already prunable.
	testutil.NoError(t, os.RemoveAll(other.Path))
	index := strings.TrimSpace(mustGit(t, h.Path, "rev-parse", "--path-format=absolute", "--git-path", "index"))
	before, err := os.ReadFile(index)
	testutil.NoError(t, err)
	infoBefore, err := os.Stat(index)
	testutil.NoError(t, err)
	now := time.Now().Add(time.Hour)
	testutil.NoError(t, os.Chtimes(filepath.Join(h.Path, "result.txt"), now, now))
	for i := 0; i < 2; i++ {
		testutil.NoError(t, mgr.CheckManaged(ctx, h, 2))
	}
	after, err := os.ReadFile(index)
	testutil.NoError(t, err)
	infoAfter, err := os.Stat(index)
	testutil.NoError(t, err)
	if string(before) != string(after) || !infoBefore.ModTime().Equal(infoAfter.ModTime()) {
		t.Fatal("preview modified the real index")
	}

	// Execution must check again after a previously successful preview.
	ignored := writeFile(t, h.Path, "local.cache", "keep this file\n")
	if err := mgr.RemoveManaged(ctx, h, 2); err == nil {
		t.Fatal("removed a worktree containing an ignored file")
	}
	data, err := os.ReadFile(ignored)
	testutil.NoError(t, err)
	if string(data) != "keep this file\n" {
		t.Fatal("ignored file was changed")
	}
	testutil.NoError(t, os.Remove(ignored))
	testutil.NoError(t, mgr.RemoveManaged(ctx, h, 2))
	if _, err := os.Stat(h.Path); !os.IsNotExist(err) {
		t.Fatalf("managed worktree still exists: %v", err)
	}
	if got := strings.TrimSpace(mustGit(t, repo, "rev-parse", h.BranchName)); got != commit.HeadSHA {
		t.Fatalf("managed branch changed: %s", got)
	}
	listed := mustGit(t, repo, "worktree", "list", "--porcelain")
	if strings.Contains(listed, "branch refs/heads/"+h.BranchName+"\n") || !strings.Contains(listed, "branch refs/heads/"+other.BranchName+"\n") {
		t.Fatal("unexpected worktree registrations")
	}
}

func TestManagedRemovalLinkedRootAndPathAlias(t *testing.T) {
	ctx := context.Background()
	repo, _ := initTempRepo(t)
	linked := filepath.Join(t.TempDir(), "linked")
	mustGit(t, repo, "worktree", "add", "-b", "feature", linked, "main")
	alias := filepath.Join(t.TempDir(), "alias")
	testutil.NoError(t, os.Symlink(t.TempDir(), alias))
	mgr, err := NewManager(linked, WithWorktreeRoot(filepath.Join(alias, "worktrees")))
	testutil.NoError(t, err)
	h := mustPrepare(t, mgr, PrepareOptions{TaskID: "cleanup", Round: 1, WorkerName: "writer", Mode: protocol.WorktreeOn})
	writeFile(t, h.Path, "result.txt", "feature result\n")
	mustCommit(t, mgr, h, "worker result")
	mustGit(t, linked, "merge", "--ff-only", h.BranchName)
	testutil.NoError(t, mgr.CheckManaged(ctx, h, 1))
	canonical, err := filepath.EvalSymlinks(h.Path)
	testutil.NoError(t, err)
	if canonical == h.Path {
		t.Fatal("fixture must have distinct original and canonical paths")
	}
	h.Path = canonical
	testutil.NoError(t, mgr.CheckManaged(ctx, h, 1))
	testutil.NoError(t, mgr.RemoveManaged(ctx, h, 1))
	if _, err := os.Stat(h.Path); !os.IsNotExist(err) {
		t.Fatalf("managed checkout was not removed: %v", err)
	}
	if !testBranchExists(t, ctx, repo, h.BranchName) {
		t.Fatal("managed branch was removed")
	}
}

func TestManagedRemovalRejectsUnsafeWorktrees(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		change func(t *testing.T, repo string, h *Handle)
	}{
		{"shared", func(t *testing.T, repo string, h *Handle) { h.Shared = true }},
		{"main checkout", func(t *testing.T, repo string, h *Handle) { h.Path = repo }},
		{"wrong branch record", func(t *testing.T, repo string, h *Handle) { h.BranchName = "main" }},
		{"missing root branch", func(t *testing.T, repo string, h *Handle) { h.TaskRootBranch = "" }},
		{"detached", func(t *testing.T, repo string, h *Handle) { mustGit(t, h.Path, "checkout", "--detach") }},
		{"locked", func(t *testing.T, repo string, h *Handle) {
			mustGit(t, repo, "worktree", "lock", "--reason", "keep it", h.Path)
		}},
		{"untracked", func(t *testing.T, repo string, h *Handle) { writeFile(t, h.Path, "draft.txt", "draft\n") }},
		{"modified", func(t *testing.T, repo string, h *Handle) { writeFile(t, h.Path, "README.md", "draft\n") }},
		{"assume unchanged", func(t *testing.T, repo string, h *Handle) {
			mustGit(t, h.Path, "update-index", "--assume-unchanged", "README.md")
			writeFile(t, h.Path, "README.md", "draft\n")
		}},
		{"unmerged tip", func(t *testing.T, repo string, h *Handle) {
			writeFile(t, h.Path, "result.txt", "draft\n")
			mustGit(t, h.Path, "add", "-A")
			mustGit(t, h.Path, "-c", "user.name=Test", "-c", "user.email=test@local", "commit", "-m", "unmerged result")
			// Even if the root's currently checked-out branch contains the tip,
			// the recorded root branch still has not merged it.
			mustGit(t, repo, "checkout", "-b", "elsewhere", h.BranchName)
		}},
		{"symlink replacement", func(t *testing.T, repo string, h *Handle) {
			moved := filepath.Join(t.TempDir(), "moved")
			mustGit(t, repo, "worktree", "move", h.Path, moved)
			testutil.NoError(t, os.Symlink(moved, h.Path))
		}},
		{"foreign checkout", func(t *testing.T, repo string, h *Handle) {
			moved := filepath.Join(t.TempDir(), "moved")
			mustGit(t, repo, "worktree", "move", h.Path, moved)
			mustGit(t, repo, "clone", "--branch", h.BranchName, repo, h.Path)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, mgr := initTempRepo(t)
			h := mustPrepare(t, mgr, PrepareOptions{TaskID: "cleanup", Round: 1, WorkerName: "writer", Mode: protocol.WorktreeOn})
			path, branch := h.Path, h.BranchName
			tc.change(t, repo, &h)
			if err := mgr.CheckManaged(ctx, h, 1); err == nil {
				t.Fatal("unsafe worktree passed preview")
			}
			if err := mgr.RemoveManaged(ctx, h, 1); err == nil {
				t.Fatal("removed unsafe worktree")
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("worktree was removed: %v", err)
			}
			if !testBranchExists(t, ctx, repo, branch) {
				t.Fatal("worker branch was removed")
			}
		})
	}
}
