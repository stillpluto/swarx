package worktree

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/stillpluto/swarx/internal/protocol"
)

// CheckManaged checks whether a recorded isolated worktree can be removed
// while retaining its branch. It does not modify the checkout or Git index.
func (m *Manager) CheckManaged(ctx context.Context, h Handle, round int) error {
	if h.Shared || strings.TrimSpace(h.TaskID) == "" || strings.TrimSpace(h.WorkerName) == "" || round < 1 {
		return protocol.NewError(protocol.ErrConflict, "missing isolated worktree identity")
	}
	// Only explicitly named workers may deviate from the generated name.
	// Both kinds must match the stored branch in HEAD and Git's registration.
	if h.BranchName == "" || h.TaskRootBranch == h.BranchName || h.TaskRootBranch == "" ||
		(!h.NamedBranch && h.BranchName != branchName(h.TaskID, round, h.WorkerName)) {
		return protocol.NewError(protocol.ErrConflict, "missing or mismatched managed branch")
	}
	path, err := m.managedPath(h, round)
	if err != nil {
		return err
	}

	rootInfo, err := revParse(ctx, m.repoRoot, "--path-format=absolute", "--git-dir", "--git-common-dir")
	rootDirs := strings.Split(rootInfo, "\n")
	if err != nil || len(rootDirs) != 2 {
		return protocol.NewError(protocol.ErrConflict, "cannot confirm task root checkout")
	}
	rootKind := protocol.TaskRootGitCheckout
	if rootDirs[0] != rootDirs[1] {
		rootKind = protocol.TaskRootGitLinkedWorktree
	}
	if rootKind != h.TaskRootGitKind {
		return protocol.NewError(protocol.ErrConflict, "task root checkout has changed")
	}
	workerInfo, err := revParse(ctx, path, "--path-format=absolute", "--show-toplevel", "--git-dir", "--git-common-dir", "--symbolic-full-name", "HEAD")
	worker := strings.Split(workerInfo, "\n")
	if err != nil || len(worker) != 4 || worker[0] != path || filepath.Dir(worker[1]) != filepath.Join(rootDirs[1], "worktrees") ||
		worker[2] != rootDirs[1] || worker[3] != "refs/heads/"+h.BranchName {
		return protocol.NewError(protocol.ErrConflict, "managed worktree checkout or branch has changed")
	}
	// Git's administrative directory must link back to this checkout.
	backlink, err := os.ReadFile(filepath.Join(worker[1], "gitdir"))
	if err != nil {
		return protocol.NewError(protocol.ErrConflict, "cannot confirm worktree registration")
	}
	gitFile := strings.TrimSuffix(string(backlink), "\n")
	if !filepath.IsAbs(gitFile) {
		gitFile = filepath.Join(worker[1], gitFile)
	}
	gitFile, err = filepath.EvalSymlinks(gitFile)
	if err != nil || gitFile != filepath.Join(path, ".git") {
		return protocol.NewError(protocol.ErrConflict, "worktree registration has moved")
	}
	tip, err := m.managedRegistration(ctx, path, h.BranchName)
	if err != nil {
		return err
	}

	// Git status normally ignores changed files marked assume-unchanged or
	// skip-worktree. The absence of changes is inconclusive for these entries.
	entries, err := runGit(ctx, path, "ls-files", "-v", "-z")
	if err != nil {
		return protocol.NewError(protocol.ErrConflict, "cannot confirm worktree index")
	}
	for _, entry := range strings.Split(entries, "\x00") {
		if entry != "" && (entry[0] == 'S' || (entry[0] >= 'a' && entry[0] <= 'z')) {
			return protocol.NewError(protocol.ErrConflict, "worktree has index entries excluded from status")
		}
	}
	status, err := runGit(ctx, path, "-c", "core.fsmonitor=false", "status", "--porcelain=v1", "-z", "--untracked-files=normal", "--ignored", "--ignore-submodules=none")
	if err != nil {
		return protocol.NewError(protocol.ErrConflict, "cannot confirm worktree status")
	}
	if status != "" {
		return protocol.NewError(protocol.ErrConflict, "worktree has local changes or untracked files")
	}
	// The stored HeadSHA can be a draft Git tree ID. Check the live commit
	// tip against the recorded task root branch, even if HEAD has switched.
	if exists, err := findBranch(ctx, m.repoRoot, h.TaskRootBranch); err != nil || !exists {
		return protocol.NewError(protocol.ErrConflict, "cannot confirm the task root branch")
	}
	if _, err := runGit(ctx, m.repoRoot, "merge-base", "--is-ancestor", tip, "refs/heads/"+h.TaskRootBranch); err != nil {
		return protocol.NewError(protocol.ErrConflict, "worktree tip is not confirmed merged into the task root branch")
	}
	return nil
}

func (m *Manager) managedPath(h Handle, round int) (string, error) {
	rootInfo, err := os.Lstat(m.worktreeRoot)
	if err != nil || !rootInfo.IsDir() {
		return "", protocol.NewError(protocol.ErrConflict, "managed worktree root is unavailable")
	}
	root, err := canonicalPath(m.worktreeRoot)
	if err != nil {
		return "", protocol.NewError(protocol.ErrConflict, "cannot resolve managed worktree root")
	}
	expected := worktreePath(root, h.TaskID, round, h.WorkerName)
	rawExpected, err := filepath.Abs(worktreePath(m.worktreeRoot, h.TaskID, round, h.WorkerName))
	if err != nil {
		return "", protocol.NewError(protocol.ErrConflict, "cannot resolve managed worktree path")
	}
	path, err := filepath.Abs(h.Path)
	if err != nil || (path != rawExpected && path != expected) {
		return "", protocol.NewError(protocol.ErrConflict, "managed worktree path mismatch")
	}
	// Allow aliases of the configured state directory itself, such as macOS
	// /tmp, but reject symlink replacements inside the managed directory.
	resolved, err := filepath.EvalSymlinks(expected)
	if err != nil || resolved != expected || resolved == m.repoRoot {
		return "", protocol.NewError(protocol.ErrConflict, "managed worktree is missing or has moved")
	}
	return resolved, nil
}

func (m *Manager) managedRegistration(ctx context.Context, path, branch string) (string, error) {
	out, err := runGit(ctx, m.repoRoot, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return "", protocol.NewError(protocol.ErrConflict, "cannot read Git worktree registrations")
	}
	tip := ""
	for i, record := range strings.Split(out, "\x00\x00") {
		fields := strings.Split(record, "\x00")
		registered, ok := strings.CutPrefix(fields[0], "worktree ")
		if !ok {
			continue
		}
		// Different worker names account for most entries in a large repo.
		if filepath.Base(registered) != filepath.Base(path) {
			continue
		}
		if registered != path {
			resolved, err := filepath.EvalSymlinks(registered)
			if err != nil || resolved != path {
				continue
			}
		}
		if i == 0 {
			return "", protocol.NewError(protocol.ErrConflict, "cannot remove the main Git checkout")
		}
		registeredBranch, registeredHead := "", ""
		for _, field := range fields[1:] {
			key, value, _ := strings.Cut(field, " ")
			switch key {
			case "branch":
				registeredBranch = value
			case "HEAD":
				registeredHead = value
			case "locked", "prunable", "bare", "detached":
				return "", protocol.NewError(protocol.ErrConflict, "worktree registration is locked or invalid")
			}
		}
		if registeredBranch != "refs/heads/"+branch || registeredHead == "" || tip != "" {
			return "", protocol.NewError(protocol.ErrConflict, "worktree registration does not match the branch")
		}
		tip = registeredHead
	}
	if tip == "" {
		return "", protocol.NewError(protocol.ErrConflict, "cannot confirm a unique Git worktree registration")
	}
	return tip, nil
}

// RemoveManaged repeats the safety checks and lets Git remove a clean
// worktree. Branches and other worktree registrations are preserved.
func (m *Manager) RemoveManaged(ctx context.Context, h Handle, round int) error {
	if err := m.CheckManaged(ctx, h, round); err != nil {
		return err
	}
	path, err := filepath.Abs(h.Path)
	if err != nil {
		return protocol.NewError(protocol.ErrConflict, "cannot resolve managed worktree path")
	}
	if _, err := runGit(ctx, m.repoRoot, "worktree", "remove", "--", path); err != nil {
		return protocol.NewError(protocol.ErrConflict, "Git refused to remove the managed worktree")
	}
	pruneEmptyWorktreeParents(path, m.worktreeRoot)
	return nil
}

// CheckManagedForced verifies only checkout ownership inside the managed
// worktree root so an explicitly authorized --force cleanup can remove a
// closed task's unmerged, switched, or dirty draft checkout while preserving
// its Git branch.
func (m *Manager) CheckManagedForced(h Handle, round int) error {
	if h.Shared || strings.TrimSpace(h.TaskID) == "" || strings.TrimSpace(h.WorkerName) == "" || round < 1 {
		return protocol.NewError(protocol.ErrConflict, "missing isolated worktree identity")
	}
	_, err := m.managedPath(h, round)
	return err
}

// RemoveManagedForced removes a closed task's managed checkout directory even
// when it has uncommitted edits, switched branches, or unmerged commits.
// Branches are never deleted.
func (m *Manager) RemoveManagedForced(ctx context.Context, h Handle, round int) error {
	resolved, err := m.managedPath(h, round)
	if err != nil {
		return err
	}
	if _, err := runGit(ctx, m.repoRoot, "worktree", "remove", "--force", "--", resolved); err != nil {
		// Fall back to removing the verified managed directory when Git no
		// longer tracks the worktree registration (e.g. stale admin link).
		if rmErr := os.RemoveAll(resolved); rmErr != nil {
			return protocol.WrapError(protocol.ErrConflict, "remove managed worktree", rmErr)
		}
		_, _ = runGit(ctx, m.repoRoot, "worktree", "prune")
	}
	pruneEmptyWorktreeParents(resolved, m.worktreeRoot)
	return nil
}
