package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/swarm"
	"github.com/stillpluto/swarx/internal/worktree"
)

// --- Worktree Manager Adapter ---

type worktreeManagerAdapter struct {
	opts []worktree.Option

	mu       sync.Mutex
	managers map[string]*worktree.Manager
}

// NewWorktreeManager constructs a swarm.WorktreeManager backed by
// internal/worktree. Only ordinary non-Git directories use unversioned
// shared-directory mode.
func NewWorktreeManager(opts ...worktree.Option) swarm.WorktreeManager {
	return &worktreeManagerAdapter{
		opts:     opts,
		managers: make(map[string]*worktree.Manager),
	}
}

func (w *worktreeManagerAdapter) managerFor(repoRoot string) (*worktree.Manager, error) {
	if strings.TrimSpace(repoRoot) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "workspace path is required")
	}
	clean := filepath.Clean(repoRoot)
	w.mu.Lock()
	defer w.mu.Unlock()
	if m, ok := w.managers[clean]; ok {
		return m, nil
	}
	m, err := worktree.NewManager(clean, w.opts...)
	if err != nil {
		return nil, err
	}
	w.managers[clean] = m
	return m, nil
}

// SharedPath resolves the same checkout root Prepare will use. A Git subfolder
// or alias must identify the checkout itself, while linked worktrees remain
// independent directories.
func (w *worktreeManagerAdapter) SharedPath(repoRoot string) (string, bool, error) {
	m, err := w.managerFor(repoRoot)
	if errors.Is(err, worktree.ErrNotGitRepository) {
		path, err := canonicalWorktreePath(repoRoot)
		return path, false, err
	}
	if err != nil {
		return "", false, err
	}
	return m.RepoRoot(), true, nil
}

func canonicalWorktreePath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

func (w *worktreeManagerAdapter) Prepare(ctx context.Context, repoRoot string, opts swarm.WorktreePrepareOptions) (swarm.WorktreeHandle, error) {
	m, err := w.managerFor(repoRoot)
	if err != nil {
		if !errors.Is(err, worktree.ErrNotGitRepository) {
			return swarm.WorktreeHandle{}, err
		}
		mode := opts.Mode
		if mode != "" && !mode.Valid() {
			return swarm.WorktreeHandle{}, protocol.NewError(protocol.ErrInvalidArgument, "invalid worktree mode")
		}
		if worktree.ShouldIsolate(mode, opts.ExistingActiveWriters) {
			return swarm.WorktreeHandle{}, protocol.NewError(protocol.ErrInvalidArgument, "cannot isolate writers in a non-Git workspace")
		}
		path, err := canonicalWorktreePath(repoRoot)
		if err != nil {
			return swarm.WorktreeHandle{}, err
		}
		return swarm.WorktreeHandle{
			TaskID:         opts.TaskID,
			WorkerID:       opts.WorkerID,
			WorkerName:     opts.WorkerName,
			Mode:           protocol.WorktreeOff,
			Shared:         true,
			FallbackReason: protocol.WorktreeReasonGitUnavailable,
			Path:           path,
		}, nil
	}
	h, err := m.Prepare(ctx, opts)
	if err != nil {
		return h, err
	}
	if !h.Shared {
		h.Path, err = canonicalWorktreePath(h.Path)
	}
	return h, err
}

func (w *worktreeManagerAdapter) ManagedWorktree(ctx context.Context, root string, h worktree.Handle, round int, apply, force bool) error {
	m, err := w.managerFor(root)
	if err != nil {
		return err
	}
	if force {
		if apply {
			return m.RemoveManagedForced(ctx, h, round)
		}
		return m.CheckManagedForced(h, round)
	}
	if apply {
		return m.RemoveManaged(ctx, h, round)
	}
	return m.CheckManaged(ctx, h, round)
}

func (w *worktreeManagerAdapter) Anchor(ctx context.Context, repoRoot string, handle swarm.WorktreeHandle) (swarm.WorktreeAnchor, error) {
	m, err := w.managerFor(repoRoot)
	if err != nil {
		if errors.Is(err, worktree.ErrNotGitRepository) && handle.Shared {
			return swarm.WorktreeAnchor{VersionKind: protocol.VersionUnversioned}, nil
		}
		return swarm.WorktreeAnchor{}, err
	}
	return m.Anchor(ctx, handle)
}

func (w *worktreeManagerAdapter) VerifyAnchor(ctx context.Context, repoRoot string, handle swarm.WorktreeHandle, expectedSHA string) error {
	m, err := w.managerFor(repoRoot)
	if err != nil {
		if errors.Is(err, worktree.ErrNotGitRepository) && handle.Shared && expectedSHA == "" {
			return nil
		}
		return err
	}
	return m.VerifyAnchor(ctx, handle, expectedSHA)
}

func (w *worktreeManagerAdapter) Diff(ctx context.Context, repoRoot string, handle swarm.WorktreeHandle) (protocol.BranchDiff, error) {
	m, err := w.managerFor(repoRoot)
	if err != nil {
		if handle.Shared && errors.Is(err, worktree.ErrNotGitRepository) {
			return protocol.BranchDiff{
				WorkerID:   handle.WorkerID,
				WorkerName: handle.WorkerName,
			}, nil
		}
		return protocol.BranchDiff{}, err
	}
	return m.Diff(ctx, handle)
}

func (w *worktreeManagerAdapter) Merge(ctx context.Context, repoRoot string, opts swarm.WorktreeMergeOptions) (swarm.WorktreeMergeResult, error) {
	m, err := w.managerFor(repoRoot)
	if err != nil {
		return swarm.WorktreeMergeResult{}, err
	}
	res, err := m.Merge(ctx, opts)
	// worktree.Manager.Merge returns BOTH a populated res.Conflict AND a
	// typed error for safe-pause states (sha_drift, dirty_worktree,
	// merge_conflict). Preserve res.Conflict so Coordinator
	// transitions cleanly to TaskWaitingMerge instead of aborting with an error.
	if err != nil && res.Conflict == nil {
		return swarm.WorktreeMergeResult{}, err
	}
	return res, nil
}
