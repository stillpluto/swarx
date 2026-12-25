package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func writeFile(t testing.TB, dir, rel, content string) string {
	t.Helper()
	p := filepath.Join(dir, rel)
	testutil.NoError(t, os.WriteFile(p, []byte(content), 0o644), "write "+rel)
	return p
}

func mustGit(t testing.TB, dir string, args ...string) string {
	t.Helper()
	out, err := runGit(context.Background(), dir, args...)
	testutil.NoError(t, err, "git "+strings.Join(args, " "))
	return out
}

func mustPrepare(t *testing.T, mgr *Manager, opts PrepareOptions) Handle {
	t.Helper()
	h, err := mgr.Prepare(context.Background(), opts)
	testutil.NoError(t, err, "Prepare")
	return h
}

func mustCommit(t *testing.T, mgr *Manager, h Handle, msg string) Anchor {
	t.Helper()
	if !h.Shared && msg != "" {
		mustGit(t, h.Path, "add", "-A")
		mustGit(t, h.Path, "-c", "user.name=Test", "-c", "user.email=test@local", "commit", "-m", msg)
	}
	a, err := mgr.Anchor(context.Background(), h)
	testutil.NoError(t, err, "Anchor")
	return a
}

func testBranchExists(t *testing.T, ctx context.Context, repo, branch string) bool {
	t.Helper()
	exists, err := findBranch(ctx, repo, branch)
	testutil.NoError(t, err, "check branch")
	return exists
}

func initTempRepo(t testing.TB) (string, *Manager) {
	t.Helper()
	repoDir, wtBase := t.TempDir(), t.TempDir()
	mustGit(t, repoDir, "init", "-b", "main")
	writeFile(t, repoDir, "README.md", "initial\n")
	writeFile(t, repoDir, "exporter.go", "package csvexport\n// v1\n")
	mustGit(t, repoDir, "add", "-A")
	mustGit(t, repoDir, "-c", "user.name=Test", "-c", "user.email=test@local", "commit", "-m", "initial commit")

	mgr, err := NewManager(repoDir, WithWorktreeRoot(wtBase))
	testutil.NoError(t, err, "NewManager")
	return repoDir, mgr
}

func BenchmarkAnchorUntracked(b *testing.B) {
	for _, n := range []int{1, 25, 100} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			repo, mgr := initTempRepo(b)
			for i := range n {
				writeFile(b, repo, fmt.Sprintf("new-%03d.txt", i), "new file\n")
			}
			h := Handle{Path: repo, Shared: true}
			_, err := mgr.Anchor(b.Context(), h)
			testutil.NoError(b, err)
			for b.Loop() {
				_, err := mgr.Anchor(b.Context(), h)
				testutil.NoError(b, err)
			}
		})
	}
}

func TestAnchorSummarizesSnapshotWithoutPerFileDiffs(t *testing.T) {
	repo, mgr := initTempRepo(t)
	h := Handle{Path: repo, Shared: true}
	writeFile(t, repo, "README.md", "staged\n")
	mustGit(t, repo, "add", "README.md")
	writeFile(t, repo, "README.md", "unstaged\n")
	writeFile(t, repo, "a-new.txt", strings.Repeat("中", 2500))
	writeFile(t, repo, "z\nlast.txt", "last patch\n")
	before := mustGit(t, repo, "ls-files", "--stage", "-z")
	tree, err := SharedTreeID(t.Context(), repo)
	testutil.NoError(t, err)
	trace := filepath.Join(t.TempDir(), "git-trace")
	t.Setenv("GIT_TRACE", trace)
	a, err := mgr.Anchor(t.Context(), h)
	testutil.NoError(t, err)
	log, err := os.ReadFile(trace)
	testutil.NoError(t, err)
	if strings.Contains(string(log), "--no-index") {
		t.Error("anchor invoked per-file git diff")
	}
	if a.HeadSHA != tree || !slices.Equal(a.ChangedFiles, []string{"README.md", "a-new.txt", "z\nlast.txt"}) ||
		!strings.Contains(a.Stat, "last.txt") || !strings.Contains(a.PatchSummary, "+unstaged") ||
		!utf8.ValidString(a.PatchSummary) || !strings.HasSuffix(a.PatchSummary, "... (truncated)") || len(a.PatchSummary) > 4096+len("\n... (truncated)") {
		t.Fatalf("incomplete snapshot: tree=%s files=%q stat=%q summary bytes=%d", a.HeadSHA, a.ChangedFiles, a.Stat, len(a.PatchSummary))
	}
	if after := mustGit(t, repo, "ls-files", "--stage", "-z"); before != after {
		t.Fatal("anchor changed staged entries")
	}
	full, err := mgr.Diff(t.Context(), h)
	testutil.NoError(t, err)
	if !strings.Contains(full.Patch, "+last patch") {
		t.Fatal("explicit diff lost the full patch")
	}
}

func TestShouldIsolateModes(t *testing.T) {
	if ShouldIsolate(protocol.WorktreeOff, 5) {
		t.Fatal("WorktreeOff must not isolate even with active writers")
	}
	if !ShouldIsolate(protocol.WorktreeOn, 0) {
		t.Fatal("WorktreeOn must always isolate")
	}
	if ShouldIsolate(protocol.WorktreeAuto, 0) {
		t.Fatal("WorktreeAuto with 0 existing writers should share workspace")
	}
	if !ShouldIsolate(protocol.WorktreeAuto, 1) {
		t.Fatal("WorktreeAuto with >=1 existing writer must isolate")
	}
	if ShouldIsolate("", 0) || !ShouldIsolate("", 1) {
		t.Fatal("omitted mode must select auto behavior")
	}
}

func TestSharedWorkspacePrepareAndCleanupNoop(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)

	h := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-1", WorkerID: "w-1", WorkerName: "fixer", Mode: protocol.WorktreeAuto})
	if !h.Shared || h.Path != mgr.RepoRoot() || h.BranchName != "" {
		t.Fatalf("unexpected shared handle: %+v", h)
	}
	if h.TaskRootGitKind != protocol.TaskRootGitCheckout || h.TaskRootBranch != "main" {
		t.Fatalf("expected the regular Git checkout on main: %+v", h)
	}

	testutil.NoError(t, mgr.Cleanup(ctx, h, CleanupOptions{ExplicitDiscard: true}), "Cleanup shared")
	if _, err := os.Stat(filepath.Join(repoDir, "README.md")); err != nil {
		t.Fatalf("shared cleanup damaged repo: %v", err)
	}
}

func TestIsolatedBranchAnchorVerifyDiffAndExplicitMerge(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)

	h := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-42", WorkerID: "w-fixer", WorkerName: "csv-fixer", Mode: protocol.WorktreeOn})
	if h.Shared || h.BranchName != "swarm/task-42/csv-fixer" {
		t.Fatalf("unexpected isolated handle: %+v", h)
	}

	// Main repo must stay completely clean (worktree dir does not pollute main).
	if dirty, files, err := isDirty(ctx, repoDir); err != nil || dirty {
		t.Fatalf("main repo became dirty after Prepare: dirty=%v files=%v err=%v", dirty, files, err)
	}

	fixedContent := "package csvexport\n// v2 fixed\n"
	writeFile(t, h.Path, "exporter.go", fixedContent)

	anchor := mustCommit(t, mgr, h, "fix(csv): escape special characters")
	if !anchor.HasChanges || anchor.HeadSHA == "" || anchor.HeadSHA == anchor.BaseSHA {
		t.Fatalf("unexpected anchor: %+v", anchor)
	}
	if !slices.Equal(anchor.ChangedFiles, []string{"exporter.go"}) {
		t.Fatalf("unexpected changed files: %v", anchor.ChangedFiles)
	}
	if !strings.Contains(anchor.PatchSummary, "// v2 fixed") {
		t.Fatalf("expected patch summary to include fix, got: %q", anchor.PatchSummary)
	}

	if mainBefore, _ := os.ReadFile(filepath.Join(repoDir, "exporter.go")); string(mainBefore) != "package csvexport\n// v1\n" {
		t.Fatalf("main workspace changed prematurely: %q", string(mainBefore))
	}

	// Calling Anchor again when clean is idempotent and preserves SHA.
	if anchor2 := mustCommit(t, mgr, h, ""); anchor2.HeadSHA != anchor.HeadSHA {
		t.Fatalf("expected idempotent anchor, got: %+v", anchor2)
	}

	h.HeadSHA = anchor.HeadSHA
	testutil.NoError(t, mgr.VerifyAnchor(ctx, h, anchor.HeadSHA), "VerifyAnchor")

	// Cleanup before merge must be refused unless ExplicitDiscard is set.
	if err := mgr.Cleanup(ctx, h, CleanupOptions{ConfirmedMerged: true}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected ErrConflict refusing cleanup of unmerged commit, got %v", err)
	}

	// Fast-forward merge preserves the branch and worktree.
	mergeRes, err := mgr.Merge(ctx, MergeOptions{Handle: h, TargetBranch: "main", ExpectedSHA: anchor.HeadSHA})
	testutil.NoError(t, err, "Merge")
	if !mergeRes.Merged || !mergeRes.FastForward {
		t.Fatalf("expected fast-forward merged, got: %+v", mergeRes)
	}
	if mainAfter, _ := os.ReadFile(filepath.Join(repoDir, "exporter.go")); string(mainAfter) != fixedContent {
		t.Fatalf("main workspace missing merged content: %q", string(mainAfter))
	}
	if _, err := os.Stat(h.Path); err != nil {
		t.Fatalf("expected worktree preserved after merge, err=%v", err)
	}
	if !testBranchExists(t, ctx, repoDir, h.BranchName) {
		t.Fatalf("expected branch %q preserved after merge", h.BranchName)
	}
	// Cleanup is a separate authorized operation.
	testutil.NoError(t, mgr.Cleanup(ctx, h, CleanupOptions{ConfirmedMerged: true}), "explicit cleanup")
	if _, err := os.Stat(h.Path); !os.IsNotExist(err) || testBranchExists(t, ctx, repoDir, h.BranchName) {
		t.Fatalf("explicit cleanup should remove the confirmed merged branch and worktree, stat=%v", err)
	}
}

func TestMergeSHADriftBlocked(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)

	h := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-drift", WorkerID: "w-1", WorkerName: "fixer", Mode: protocol.WorktreeOn})
	writeFile(t, h.Path, "exporter.go", "package csvexport\n// verified\n")
	verified := mustCommit(t, mgr, h, "verified commit")

	// Case A: uncommitted dirty modification inside worker worktree after verification.
	writeFile(t, h.Path, "exporter.go", "package csvexport\n// sneaky edit\n")
	resDirty, errDirty := mgr.Merge(ctx, MergeOptions{Handle: h, TargetBranch: "main", ExpectedSHA: verified.HeadSHA})
	if !protocol.IsCode(errDirty, protocol.ErrSHADrift) || resDirty.Conflict == nil || resDirty.Conflict.Reason != ReasonSHADrift {
		t.Fatalf("expected sha_drift on dirty worker worktree, got res=%+v err=%v", resDirty, errDirty)
	}

	// Case B: a second commit advances the branch beyond the verified SHA.
	mustCommit(t, mgr, h, "unverified follow-up commit")
	resTip, errTip := mgr.Merge(ctx, MergeOptions{Handle: h, TargetBranch: "main", ExpectedSHA: verified.HeadSHA})
	if !protocol.IsCode(errTip, protocol.ErrSHADrift) || resTip.Conflict == nil || resTip.Conflict.Reason != ReasonSHADrift {
		t.Fatalf("expected sha_drift on moved branch tip, got res=%+v err=%v", resTip, errTip)
	}

	if mainContent, _ := os.ReadFile(filepath.Join(repoDir, "exporter.go")); string(mainContent) != "package csvexport\n// v1\n" {
		t.Fatalf("main repo modified despite SHA drift: %q", string(mainContent))
	}
}

func TestMergeDirtyMainWorktreePreservesUserEdits(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)

	h := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-dirty", WorkerID: "w-1", WorkerName: "fixer", Mode: protocol.WorktreeOn})
	writeFile(t, h.Path, "exporter.go", "package csvexport\n// worker fix\n")
	anchor := mustCommit(t, mgr, h, "worker fix")

	userEdit := "package csvexport\n// user WIP do not lose!\n"
	userScratch := "my local notes\n"
	writeFile(t, repoDir, "exporter.go", userEdit)
	writeFile(t, repoDir, "notes.txt", userScratch)

	res, err := mgr.Merge(ctx, MergeOptions{Handle: h, TargetBranch: "main", ExpectedSHA: anchor.HeadSHA})
	if !protocol.IsCode(err, protocol.ErrDirtyWorktree) || res.Merged || res.Conflict == nil || res.Conflict.Reason != ReasonDirtyWorktree {
		t.Fatalf("unexpected dirty merge result: res=%+v err=%v", res, err)
	}
	if !slices.Contains(res.ConflictedFiles, "exporter.go") || !slices.Contains(res.ConflictedFiles, "notes.txt") {
		t.Fatalf("expected dirty files reported, got: %v", res.ConflictedFiles)
	}

	if gotUserEdit, _ := os.ReadFile(filepath.Join(repoDir, "exporter.go")); string(gotUserEdit) != userEdit {
		t.Fatalf("user modified file was altered: got %q, want %q", string(gotUserEdit), userEdit)
	}
	if gotNotes, _ := os.ReadFile(filepath.Join(repoDir, "notes.txt")); string(gotNotes) != userScratch {
		t.Fatalf("user untracked file was altered: %q", string(gotNotes))
	}
	if !testBranchExists(t, ctx, repoDir, h.BranchName) {
		t.Fatal("worker branch was unexpectedly removed")
	}
	if _, err := os.Stat(h.Path); err != nil {
		t.Fatalf("worker worktree was unexpectedly removed: %v", err)
	}
}

func TestMergeConflictAbortsCleanlyAndPreservesWorktree(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)

	h := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-conflict", WorkerID: "w-1", WorkerName: "fixer", Mode: protocol.WorktreeOn})
	writeFile(t, h.Path, "exporter.go", "package csvexport\n// worker branch line\n")
	anchor := mustCommit(t, mgr, h, "worker change")

	mainContent := "package csvexport\n// main branch conflicting line\n"
	writeFile(t, repoDir, "exporter.go", mainContent)
	mustGit(t, repoDir, "add", "exporter.go")
	mustGit(t, repoDir, "-c", "user.name=Main", "-c", "user.email=main@local", "commit", "-m", "main conflicting change")
	mainHeadBefore, err := mgr.MainHeadSHA(ctx)
	testutil.NoError(t, err, "MainHeadSHA")

	res, err := mgr.Merge(ctx, MergeOptions{Handle: h, TargetBranch: "main", ExpectedSHA: anchor.HeadSHA})
	if !protocol.IsCode(err, protocol.ErrMergeConflict) || res.Merged || res.Conflict == nil || res.Conflict.Reason != ReasonNonFastForward {
		t.Fatalf("unexpected non-fast-forward result: res=%+v err=%v", res, err)
	}

	if dirty, dirtyFiles, err := isDirty(ctx, repoDir); err != nil || dirty {
		t.Fatalf("main repo left dirty after conflict abort: dirty=%v files=%v err=%v", dirty, dirtyFiles, err)
	}
	if mainHeadAfter, _ := mgr.MainHeadSHA(ctx); mainHeadAfter != mainHeadBefore {
		t.Fatalf("main HEAD moved on aborted merge: %s -> %s", mainHeadBefore, mainHeadAfter)
	}
	if gotMain, _ := os.ReadFile(filepath.Join(repoDir, "exporter.go")); string(gotMain) != mainContent {
		t.Fatalf("main exporter.go corrupted after conflict abort: %q", string(gotMain))
	}

	if err := mgr.Cleanup(ctx, h, CleanupOptions{}); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("expected ErrForbidden when neither ConfirmedMerged nor ExplicitDiscard is set, got %v", err)
	}
	testutil.NoError(t, mgr.Cleanup(ctx, h, CleanupOptions{ExplicitDiscard: true}), "Cleanup ExplicitDiscard")
	if testBranchExists(t, ctx, repoDir, h.BranchName) {
		t.Fatal("branch still exists after ExplicitDiscard")
	}
	if _, err := os.Stat(h.Path); !os.IsNotExist(err) {
		t.Fatalf("worktree path still exists after ExplicitDiscard: %v", err)
	}
}

func TestParallelWorkersSecondBranchPreservedWhenNonFastForward(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)

	h1 := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-par", WorkerID: "w-1", WorkerName: "csv", Mode: protocol.WorktreeOn})
	h2 := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-par", WorkerID: "w-2", WorkerName: "json", Mode: protocol.WorktreeAuto, ExistingActiveWriters: 1})
	if h2.Shared {
		t.Fatal("expected second concurrent writer in auto mode to be isolated")
	}

	writeFile(t, h1.Path, "csv.go", "package csvexport\n// csv\n")
	writeFile(t, h2.Path, "json.go", "package csvexport\n// json\n")
	a1 := mustCommit(t, mgr, h1, "add csv.go")
	a2 := mustCommit(t, mgr, h2, "add json.go")

	// First branch fast-forwards cleanly.
	if res, err := mgr.Merge(ctx, MergeOptions{Handle: h1, TargetBranch: "main", ExpectedSHA: a1.HeadSHA}); err != nil || !res.Merged || !res.FastForward {
		t.Fatalf("merge csv failed: res=%+v err=%v", res, err)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "csv.go")); err != nil {
		t.Fatalf("missing csv.go after first ff merge: %v", err)
	}

	// Second branch diverged from the new HEAD and must pause without rewriting history or deleting the branch.
	res2, err2 := mgr.Merge(ctx, MergeOptions{Handle: h2, TargetBranch: "main", ExpectedSHA: a2.HeadSHA})
	if !protocol.IsCode(err2, protocol.ErrMergeConflict) || res2.Merged || res2.Conflict == nil || res2.Conflict.Reason != ReasonNonFastForward {
		t.Fatalf("expected non_fast_forward for second parallel branch, got res=%+v err=%v", res2, err2)
	}
	if !testBranchExists(t, ctx, repoDir, h2.BranchName) {
		t.Fatal("second parallel branch was unexpectedly deleted")
	}
	if _, err := os.Stat(h2.Path); err != nil {
		t.Fatalf("second parallel worktree was unexpectedly removed: %v", err)
	}
}

func TestCleanupRejectsStaleMergedHeadSHAWhenBranchHasNewerUnmergedCommit(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)

	h := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-stale", WorkerID: "w-1", WorkerName: "fixer", Mode: protocol.WorktreeOn})
	writeFile(t, h.Path, "exporter.go", "package csvexport\n// commit 1\n")
	a1 := mustCommit(t, mgr, h, "commit 1")
	h.HeadSHA = a1.HeadSHA
	if res, err := mgr.Merge(ctx, MergeOptions{Handle: h, TargetBranch: "main", ExpectedSHA: a1.HeadSHA}); err != nil || !res.Merged {
		t.Fatalf("merge c1 failed: res=%+v err=%v", res, err)
	}

	// Case A: uncommitted dirty edit in worktree after c1 merged.
	writeFile(t, h.Path, "exporter.go", "package csvexport\n// dirty WIP\n")
	if err := mgr.Cleanup(ctx, h, CleanupOptions{ConfirmedMerged: true}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected ErrConflict refusing cleanup with dirty worker worktree, got %v", err)
	}

	// Case B: newer unmerged commit c2 while h.HeadSHA still holds stale merged a1.HeadSHA.
	mustCommit(t, mgr, h, "commit 2 unmerged")
	if err := mgr.Cleanup(ctx, h, CleanupOptions{ConfirmedMerged: true}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected ErrConflict refusing cleanup when branch tip has newer unmerged commit, got %v", err)
	}
	if !testBranchExists(t, ctx, repoDir, h.BranchName) {
		t.Fatal("branch with unmerged commit was deleted!")
	}
	if _, err := os.Stat(h.Path); err != nil {
		t.Fatalf("worktree with unmerged commit was deleted: %v", err)
	}
}

func TestMergeRequiresExplicitTargetAndVerifiedSHA(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)

	h := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-empty-sha", WorkerID: "w-1", WorkerName: "fixer", Mode: protocol.WorktreeOn})
	writeFile(t, h.Path, "exporter.go", "package csvexport\n// committed\n")
	verified := mustCommit(t, mgr, h, "commit 1")
	if res, err := mgr.Merge(ctx, MergeOptions{Handle: h, TargetBranch: "other", ExpectedSHA: verified.HeadSHA}); !protocol.IsCode(err, protocol.ErrConflict) || res.Merged {
		t.Fatalf("merge accepted a different target branch: %+v %v", res, err)
	}

	writeFile(t, h.Path, "exporter.go", "package csvexport\n// uncommitted dirty\n")
	h.HeadSHA = ""

	for _, opts := range []MergeOptions{
		{Handle: h},
		{Handle: h, TargetBranch: "main"},
		{Handle: h, ExpectedSHA: h.BaseSHA},
	} {
		res, err := mgr.Merge(ctx, opts)
		if !protocol.IsCode(err, protocol.ErrInvalidArgument) || res.Merged {
			t.Fatalf("expected ErrInvalidArgument when merge identity is incomplete, got res=%+v err=%v", res, err)
		}
	}
	if mainContent, _ := os.ReadFile(filepath.Join(repoDir, "exporter.go")); string(mainContent) != "package csvexport\n// v1\n" {
		t.Fatalf("main repo changed unexpectedly: %q", string(mainContent))
	}
}

func assertSHADrift(t *testing.T, err error, expectedAnchor string) {
	t.Helper()
	if !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("expected ErrSHADrift, got %v", err)
	}
	var pe *protocol.Error
	if !errors.As(err, &pe) || pe.Details == nil {
		t.Fatalf("expected structured protocol.Error with details, got %T: %v", err, err)
	}
	if gotExpected, _ := pe.Details["expected_sha"].(string); gotExpected != expectedAnchor {
		t.Fatalf("expected_sha detail = %q, want %q", gotExpected, expectedAnchor)
	}
	if gotActual, _ := pe.Details["actual_sha"].(string); gotActual == "" || gotActual == expectedAnchor {
		t.Fatalf("actual_sha detail = %q, want non-empty value distinct from %q", gotActual, expectedAnchor)
	}
}

func TestSharedWorkspaceAnchorAndDriftDetection(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)
	stateDir := t.TempDir()

	writeFile(t, repoDir, ".gitignore", "*.ignored\n")
	mustGit(t, repoDir, "add", ".gitignore")
	mustGit(t, repoDir, "-c", "user.name=Test", "-c", "user.email=test@local", "commit", "-m", "add gitignore")

	h := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-shared-anchor", WorkerID: "w-1", WorkerName: "fixer", Mode: protocol.WorktreeAuto})
	if !h.Shared {
		t.Fatal("expected shared workspace handle")
	}

	// 1. Clean shared workspace returns HEAD^{tree} object ID.
	headTree := strings.TrimSpace(mustGit(t, repoDir, "rev-parse", "HEAD^{tree}"))
	cleanAnchor := mustCommit(t, mgr, h, "")
	if cleanAnchor.HasChanges || cleanAnchor.VersionKind != protocol.VersionTree || cleanAnchor.HeadSHA != headTree {
		t.Fatalf("expected clean tree anchor %q, got %+v", headTree, cleanAnchor)
	}
	testutil.NoError(t, mgr.VerifyAnchor(ctx, h, cleanAnchor.HeadSHA), "VerifyAnchor clean")

	// 2. Partial staging + untracked file + ignored file: tree reflects working directory,
	// ignores *.ignored, and preserves the user's real Git index byte-for-byte.
	writeFile(t, repoDir, "exporter.go", "package csvexport\n// staged v2\n")
	mustGit(t, repoDir, "add", "exporter.go")
	writeFile(t, repoDir, "exporter.go", "package csvexport\n// unstaged v3\n")
	indexPath := filepath.Join(repoDir, ".git", "index")
	indexBefore, err := os.ReadFile(indexPath)
	testutil.NoError(t, err, "read real index before")

	dirtyAnchor := mustCommit(t, mgr, h, "")
	treePattern := regexp.MustCompile(`^[0-9a-f]{40,64}$`)
	if !dirtyAnchor.HasChanges || dirtyAnchor.VersionKind != protocol.VersionTree || !treePattern.MatchString(dirtyAnchor.HeadSHA) || dirtyAnchor.HeadSHA == headTree {
		t.Fatalf("unexpected dirty tree anchor: %+v", dirtyAnchor)
	}
	indexAfter, err := os.ReadFile(indexPath)
	testutil.NoError(t, err, "read real index after")
	if string(indexBefore) != string(indexAfter) {
		t.Fatal("SharedTreeID modified the user's real Git index")
	}
	testutil.NoError(t, mgr.VerifyAnchor(ctx, h, dirtyAnchor.HeadSHA), "VerifyAnchor dirty")
	if got := mustGit(t, repoDir, "show", dirtyAnchor.HeadSHA+":exporter.go"); got != "package csvexport\n// unstaged v3\n" {
		t.Fatalf("tree captured staged content instead of actual file bytes: %q", got)
	}

	// Ignored files and out-of-repo verification output must not invalidate the shared tree.
	writeFile(t, repoDir, "cache.ignored", "build cache v1\n")
	output, err := VerificationOutput(stateDir, repoDir, "")
	testutil.NoError(t, err)
	defer CleanupVerificationOutput(stateDir, repoDir, output)
	for _, name := range []string{"browser-check.mjs", "screen.png"} {
		testutil.NoError(t, os.WriteFile(filepath.Join(output, name), []byte("evidence"), 0o600))
	}
	testutil.NoError(t, mgr.VerifyAnchor(ctx, h, dirtyAnchor.HeadSHA), "ignored file or verification output invalidated tree")
	writeFile(t, repoDir, "cache.ignored", "build cache v2\n")
	testutil.NoError(t, mgr.VerifyAnchor(ctx, h, dirtyAnchor.HeadSHA), "modifying ignored file invalidated tree")

	// 3. Modifying unstaged content after anchor returns ErrSHADrift; re-anchor passes.
	writeFile(t, repoDir, "exporter.go", "package csvexport\n// v4 sneaky\n")
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, dirtyAnchor.HeadSHA), dirtyAnchor.HeadSHA)
	reanchored := mustCommit(t, mgr, h, "")
	testutil.NoError(t, mgr.VerifyAnchor(ctx, h, reanchored.HeadSHA), "VerifyAnchor re-anchored")
	if got := mustGit(t, repoDir, "show", reanchored.HeadSHA+":exporter.go"); got != "package csvexport\n// v4 sneaky\n" {
		t.Fatalf("re-anchored tree does not contain actual working file: %q", got)
	}

	// 4. Adding and modifying an untracked file triggers ErrSHADrift.
	writeFile(t, repoDir, "extra notes.txt", "draft 1\n")
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, reanchored.HeadSHA), reanchored.HeadSHA)
	withUntracked := mustCommit(t, mgr, h, "")
	testutil.NoError(t, mgr.VerifyAnchor(ctx, h, withUntracked.HeadSHA), "VerifyAnchor untracked")

	writeFile(t, repoDir, "extra notes.txt", "draft 2\n")
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, withUntracked.HeadSHA), withUntracked.HeadSHA)
	withModifiedUntracked := mustCommit(t, mgr, h, "")
	testutil.NoError(t, mgr.VerifyAnchor(ctx, h, withModifiedUntracked.HeadSHA), "VerifyAnchor modified untracked")

	// 5. Untracked dangling symlink and retargeting trigger ErrSHADrift.
	symlinkPath := filepath.Join(repoDir, "dangling-link")
	testutil.NoError(t, os.Symlink("missing-target-1", symlinkPath), "create dangling symlink")
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, withModifiedUntracked.HeadSHA), withModifiedUntracked.HeadSHA)

	withSymlink := mustCommit(t, mgr, h, "")
	if !treePattern.MatchString(withSymlink.HeadSHA) {
		t.Fatalf("symlink tree anchor = %q, want git tree OID", withSymlink.HeadSHA)
	}
	testutil.NoError(t, mgr.VerifyAnchor(ctx, h, withSymlink.HeadSHA), "VerifyAnchor dangling symlink")

	testutil.NoError(t, os.Remove(symlinkPath), "remove symlink")
	testutil.NoError(t, os.Symlink("missing-target-2", symlinkPath), "recreate symlink")
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, withSymlink.HeadSHA), withSymlink.HeadSHA)

	// 6. Linked worktree also computes SharedTreeID using its own git-path index.
	linkedDir := filepath.Join(t.TempDir(), "linked-wt")
	mustGit(t, repoDir, "worktree", "add", "-b", "linked-branch", linkedDir, "HEAD")
	linkedMgr, err := NewManager(linkedDir, WithWorktreeRoot(filepath.Join(t.TempDir(), "wt-linked")))
	testutil.NoError(t, err, "NewManager linked worktree")
	lh := mustPrepare(t, linkedMgr, PrepareOptions{TaskID: "task-linked", WorkerID: "w-1", WorkerName: "fixer", Mode: protocol.WorktreeOff})
	writeFile(t, linkedDir, "linked.txt", "from linked worktree\n")
	la := mustCommit(t, linkedMgr, lh, "")
	if la.VersionKind != protocol.VersionTree || !treePattern.MatchString(la.HeadSHA) {
		t.Fatalf("unexpected linked worktree tree anchor: %+v", la)
	}
	testutil.NoError(t, linkedMgr.VerifyAnchor(ctx, lh, la.HeadSHA), "VerifyAnchor linked worktree")
}

func TestSharedWorkspaceAnchorHashCollisionResistance(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)
	h := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-collision", WorkerID: "w-1", WorkerName: "fixer", Mode: protocol.WorktreeAuto})

	// Regression 1: regular file `foo` ("bar") vs symlink `foo -> "bar"` must not collide.
	fooPath := writeFile(t, repoDir, "foo", "bar")
	fileAnchor := mustCommit(t, mgr, h, "")
	testutil.NoError(t, os.Remove(fooPath), "remove foo file")
	testutil.NoError(t, os.Symlink("bar", fooPath), "create foo symlink")
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, fileAnchor.HeadSHA), fileAnchor.HeadSHA)

	if symlinkAnchor := mustCommit(t, mgr, h, ""); symlinkAnchor.HeadSHA == fileAnchor.HeadSHA {
		t.Fatalf("file and symlink produced identical anchor %q", symlinkAnchor.HeadSHA)
	}
	testutil.NoError(t, os.Remove(fooPath), "remove foo symlink")

	// Regression 2: cross-file boundary collision (`a`="foo", `b`="bar" vs `a`="foob\x00bar").
	writeFile(t, repoDir, "a", "foo")
	bPath := writeFile(t, repoDir, "b", "bar")
	twoFileAnchor := mustCommit(t, mgr, h, "")

	testutil.NoError(t, os.Remove(bPath), "remove b")
	writeFile(t, repoDir, "a", "foob\x00bar")
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, twoFileAnchor.HeadSHA), twoFileAnchor.HeadSHA)

	if oneFileAnchor := mustCommit(t, mgr, h, ""); oneFileAnchor.HeadSHA == twoFileAnchor.HeadSHA {
		t.Fatalf("cross-file boundary collision produced identical anchor %q", oneFileAnchor.HeadSHA)
	}
}

func TestWithStateDirIsolatesWorktreeRoot(t *testing.T) {
	repoDir, _ := initTempRepo(t)
	customState := filepath.Join(t.TempDir(), "isolated-state")
	mgr, err := NewManager(repoDir, WithStateDir(customState))
	testutil.NoError(t, err, "NewManager with WithStateDir")
	wantPrefix := filepath.Join(customState, "worktrees") + string(filepath.Separator)
	if !strings.HasPrefix(mgr.worktreeRoot, wantPrefix) {
		t.Fatalf("expected worktreeRoot under %q, got %q", wantPrefix, mgr.worktreeRoot)
	}
}

func TestPrepareRoundIsolationAndPrune(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)
	mainHead, err := mgr.MainHeadSHA(ctx)
	testutil.NoError(t, err, "MainHeadSHA")

	// Round 1 creates an unmerged commit on swarm/task-reopen/fixer.
	h1 := mustPrepare(t, mgr, PrepareOptions{
		TaskID: "task-reopen", Round: 1, WorkerID: "w-r1", WorkerName: "fixer", Mode: protocol.WorktreeOn,
	})
	if h1.BranchName != "swarm/task-reopen/fixer" {
		t.Fatalf("unexpected round 1 branch %q", h1.BranchName)
	}
	writeFile(t, h1.Path, "round1.txt", "only-in-round-1\n")
	c1 := mustCommit(t, mgr, h1, "round 1 change")

	// Round 2 reuses the same worker name on the same task and must get a fresh
	// branch and directory rooted at current main HEAD without touching Round 1.
	h2 := mustPrepare(t, mgr, PrepareOptions{
		TaskID: "task-reopen", Round: 2, WorkerID: "w-r2", WorkerName: "fixer", Mode: protocol.WorktreeOn,
	})
	if h2.BranchName != "swarm-r2/task-reopen/fixer" {
		t.Fatalf("unexpected round 2 branch %q", h2.BranchName)
	}
	if h2.Path == h1.Path {
		t.Fatalf("round 2 collided with round 1 path %q", h1.Path)
	}
	if h2.BaseSHA != mainHead || h2.HeadSHA != mainHead {
		t.Fatalf("expected round 2 to start from main HEAD %s, got base=%s head=%s", mainHead, h2.BaseSHA, h2.HeadSHA)
	}
	if _, err := os.Stat(filepath.Join(h2.Path, "round1.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("round 2 worktree unexpectedly contains round 1 file (err=%v)", err)
	}
	// Round 1 worktree and commit remain intact.
	r1Data, err := os.ReadFile(filepath.Join(h1.Path, "round1.txt"))
	testutil.NoError(t, err, "read round 1 file")
	if string(r1Data) != "only-in-round-1\n" {
		t.Fatalf("round 1 worktree content changed: %q", string(r1Data))
	}
	testutil.NoError(t, mgr.VerifyAnchor(ctx, h1, c1.HeadSHA), "round 1 anchor must stay intact")

	// Removing the round 2 checkout directory without manual `git worktree prune`
	// should still allow re-attaching the existing round 2 branch cleanly.
	testutil.NoError(t, os.RemoveAll(h2.Path), "remove round 2 checkout dir")
	reattached := mustPrepare(t, mgr, PrepareOptions{
		TaskID: "task-reopen", Round: 2, WorkerID: "w-r2", WorkerName: "fixer", Mode: protocol.WorktreeOn,
	})
	if reattached.BranchName != h2.BranchName || reattached.Path != h2.Path {
		t.Fatalf("reattach mismatch: got (%q, %q), want (%q, %q)", reattached.BranchName, reattached.Path, h2.BranchName, h2.Path)
	}
	if _, err := os.Stat(reattached.Path); err != nil {
		t.Fatalf("reattached worktree missing: %v", err)
	}
	_ = repoDir
}

func TestCleanupPrunesOnlyEmptyWorktreeParents(t *testing.T) {
	ctx := context.Background()
	_, mgr := initTempRepo(t)

	h1 := mustPrepare(t, mgr, PrepareOptions{
		TaskID: "task-prune", Round: 2, WorkerID: "w-1", WorkerName: "alpha", Mode: protocol.WorktreeOn,
	})
	h2 := mustPrepare(t, mgr, PrepareOptions{
		TaskID: "task-prune", Round: 2, WorkerID: "w-2", WorkerName: "beta", Mode: protocol.WorktreeOn,
	})
	taskDir := filepath.Dir(h1.Path)
	roundDir := filepath.Dir(taskDir)

	// Cleaning up one sibling must preserve non-empty parent dirs.
	testutil.NoError(t, mgr.Cleanup(ctx, h1, CleanupOptions{ExplicitDiscard: true}), "cleanup alpha")
	if _, err := os.Stat(taskDir); err != nil {
		t.Fatalf("expected non-empty task dir to remain: %v", err)
	}

	// Cleaning up the last sibling prunes empty task and round dirs, keeping worktreeRoot.
	testutil.NoError(t, mgr.Cleanup(ctx, h2, CleanupOptions{ExplicitDiscard: true}), "cleanup beta")
	if _, err := os.Stat(taskDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected empty task dir to be pruned, stat err=%v", err)
	}
	if _, err := os.Stat(roundDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected empty round dir to be pruned, stat err=%v", err)
	}
	if _, err := os.Stat(mgr.worktreeRoot); err != nil {
		t.Fatalf("expected worktreeRoot to remain intact: %v", err)
	}
}

func TestTruncateSummaryPreservesUTF8(t *testing.T) {
	input := "你好世界测试截断"
	for _, limit := range []int{1, 2, 3, 4, 5, 7, 10} {
		got := truncateSummary(input, limit)
		if !utf8.ValidString(got) {
			t.Fatalf("truncateSummary(%q, %d) produced invalid UTF-8: %x", input, limit, got)
		}
		if !strings.HasSuffix(got, "\n... (truncated)") {
			t.Fatalf("expected truncation suffix, got %q", got)
		}
	}
	if got := truncateSummary(input, len(input)); got != input {
		t.Fatalf("expected exact-length string to remain intact, got %q", got)
	}
}

func TestPrepareRoundNameDoesNotCollideWithRound2Prefix(t *testing.T) {
	_, mgr := initTempRepo(t)
	h1 := mustPrepare(t, mgr, PrepareOptions{
		TaskID: "task", Round: 1, WorkerID: "one", WorkerName: "r2", Mode: protocol.WorktreeOn,
	})
	h2 := mustPrepare(t, mgr, PrepareOptions{
		TaskID: "task", Round: 2, WorkerID: "two", WorkerName: "fixer", Mode: protocol.WorktreeOn,
	})
	if h1.BranchName != "swarm/task/r2" || h2.BranchName != "swarm-r2/task/fixer" {
		t.Fatalf("unexpected branches: r1=%q r2=%q", h1.BranchName, h2.BranchName)
	}
	if h1.Path == h2.Path || strings.HasPrefix(h2.Path, h1.Path+string(filepath.Separator)) {
		t.Fatalf("round 2 path %q nested inside or collided with round 1 path %q", h2.Path, h1.Path)
	}
}

func TestAnchorDoesNotStageOrCommitDirtyIsolatedWorktree(t *testing.T) {
	ctx := context.Background()
	_, mgr := initTempRepo(t)
	h := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-readonly-anchor", WorkerName: "writer", Mode: protocol.WorktreeOn})
	if _, err := mgr.Anchor(ctx, h); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("clean baseline must not be delivered, got %v", err)
	}
	writeFile(t, h.Path, "exporter.go", "package csvexport\n// staged\n")
	mustGit(t, h.Path, "add", "exporter.go")
	writeFile(t, h.Path, "exporter.go", "package csvexport\n// unstaged\n")
	writeFile(t, h.Path, "new.go", "package csvexport\n// untracked\n")
	indexPath := strings.TrimSpace(mustGit(t, h.Path, "rev-parse", "--git-path", "index"))
	if !filepath.IsAbs(indexPath) {
		indexPath = filepath.Join(h.Path, indexPath)
	}
	indexBefore, err := os.ReadFile(indexPath)
	testutil.NoError(t, err)
	draft, err := mgr.Anchor(ctx, h)
	testutil.NoError(t, err)
	if draft.VersionKind != protocol.VersionTree || mustGit(t, h.Path, "show", draft.HeadSHA+":exporter.go") != "package csvexport\n// unstaged\n" ||
		mustGit(t, h.Path, "show", draft.HeadSHA+":new.go") != "package csvexport\n// untracked\n" {
		t.Fatalf("draft did not capture working files: %+v", draft)
	}
	h.VersionKind = draft.VersionKind
	testutil.NoError(t, mgr.VerifyAnchor(ctx, h, draft.HeadSHA))
	if _, err := mgr.Merge(ctx, MergeOptions{Handle: h, ExpectedSHA: draft.HeadSHA, TargetBranch: "main"}); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("tree snapshot was eligible for merge: %v", err)
	}
	diff, err := mgr.Diff(ctx, h)
	testutil.NoError(t, err)
	if !slices.Contains(diff.ChangedFiles, "new.go") || !strings.Contains(diff.Patch, "// unstaged") || !strings.Contains(diff.Patch, "// untracked") {
		t.Fatalf("dirty candidate diff excludes local changes: %+v", diff)
	}
	indexAfter, err := os.ReadFile(indexPath)
	testutil.NoError(t, err)
	if string(indexAfter) != string(indexBefore) || strings.TrimSpace(mustGit(t, h.Path, "rev-parse", "HEAD")) != h.BaseSHA {
		t.Fatal("anchor or diff mutated the real Git index or committed pending edits")
	}
	writeFile(t, h.Path, "new.go", "package csvexport\n// changed again\n")
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, draft.HeadSHA), draft.HeadSHA)
	if a := mustCommit(t, mgr, h, "explicit worker commit"); a.HeadSHA == h.BaseSHA || a.VersionKind != protocol.VersionCommit {
		t.Fatalf("expected manually committed delivery, got %+v", a)
	}
}

func TestPrepareUsesPinnedBaseline(t *testing.T) {
	ctx := context.Background()
	repo, mgr := initTempRepo(t)
	first := mustPrepare(t, mgr, PrepareOptions{TaskID: "race", WorkerName: "a", Mode: protocol.WorktreeOn})
	writeFile(t, repo, "new-main.txt", "later")
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "-c", "user.name=Test", "-c", "user.email=test@local", "commit", "-m", "new main")
	second := mustPrepare(t, mgr, PrepareOptions{TaskID: "race", WorkerName: "b", Mode: protocol.WorktreeOn, BaseSHA: first.BaseSHA})
	if second.BaseSHA != first.BaseSHA || second.HeadSHA != first.BaseSHA {
		t.Fatalf("candidate did not use pinned baseline: %+v", second)
	}
	if _, err := os.Stat(filepath.Join(second.Path, "new-main.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("later main file leaked into second candidate: %v", err)
	}
	if _, err := mgr.Prepare(ctx, PrepareOptions{TaskID: "race", WorkerName: "invalid", Mode: protocol.WorktreeOn, BaseSHA: "HEAD"}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("mutable base ref was accepted: %v", err)
	}
}

func TestSharedTreeRejectsUnmergedIndex(t *testing.T) {
	ctx := context.Background()
	repo, mgr := initTempRepo(t)
	h := mustPrepare(t, mgr, PrepareOptions{TaskID: "conflicting-index", WorkerName: "writer", Mode: protocol.WorktreeOn})
	writeFile(t, h.Path, "exporter.go", "package csvexport\n// one\n")
	worker := mustCommit(t, mgr, h, "worker")
	writeFile(t, repo, "exporter.go", "package csvexport\n// two\n")
	mustGit(t, repo, "add", "exporter.go")
	mustGit(t, repo, "-c", "user.name=Test", "-c", "user.email=test@local", "commit", "-m", "main")
	_, mergeErr := runGit(ctx, repo, "-c", "user.name=Test", "-c", "user.email=test@local", "merge", worker.HeadSHA)
	if !gitExited(mergeErr, 1) || strings.TrimSpace(mustGit(t, repo, "ls-files", "--unmerged", "--", "exporter.go")) == "" {
		t.Fatalf("fixture must leave exporter.go unmerged, got %v", mergeErr)
	}
	before, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
	testutil.NoError(t, err)
	if _, err := SharedTreeID(ctx, repo); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("unmerged working tree must reject anchor, got %v", err)
	}
	after, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
	testutil.NoError(t, err)
	if string(before) != string(after) {
		t.Fatal("failed anchor mutated the unresolved index")
	}
}

func TestNewManagerDistinguishesNonGitFromMissingPath(t *testing.T) {
	root := t.TempDir()
	if _, err := NewManager(root); !errors.Is(err, ErrNotGitRepository) {
		t.Fatalf("expected non-Git sentinel, got %v", err)
	}
	if _, err := NewManager(filepath.Join(root, "missing")); err == nil || errors.Is(err, ErrNotGitRepository) {
		t.Fatalf("missing workspace was treated as an ordinary non-Git directory, got %v", err)
	}
}

func TestIsolatedNamesNeverShareNormalizedPaths(t *testing.T) {
	_, mgr := initTempRepo(t)
	first := mustPrepare(t, mgr, PrepareOptions{TaskID: "race", WorkerName: "候选甲", Mode: protocol.WorktreeOn})
	writeFile(t, first.Path, "draft.txt", "first draft")
	second := mustPrepare(t, mgr, PrepareOptions{TaskID: "race", WorkerName: "候选乙", Mode: protocol.WorktreeOn, BaseSHA: first.BaseSHA})
	if first.Path == second.Path || first.BranchName == second.BranchName {
		t.Fatalf("distinct candidates share %q on %q", first.Path, first.BranchName)
	}
	if _, err := os.Stat(filepath.Join(second.Path, "draft.txt")); !os.IsNotExist(err) {
		t.Fatalf("another candidate's private draft is visible: %v", err)
	}
}

func TestVerificationOutputAvoidsStateInsideCheckout(t *testing.T) {
	repo := t.TempDir()
	state := filepath.Join(repo, "state")
	testutil.NoError(t, os.Mkdir(state, 0o700))
	dir, err := VerificationOutput(state, repo, "")
	testutil.NoError(t, err)
	defer CleanupVerificationOutput(state, repo, dir)
	if rel, err := filepath.Rel(repo, dir); err != nil || filepath.IsLocal(rel) {
		t.Fatalf("scratch placed inside repo: %s (%v)", dir, err)
	}
	if _, err := os.Stat(filepath.Join(state, "verify")); !os.IsNotExist(err) {
		t.Fatalf("created verification files inside the checkout: %v", err)
	}
}
