package swarm

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/store"
)

// Only the Git adapter can verify that a checkout belongs to this daemon.
type managedWorktrees interface {
	ManagedWorktree(context.Context, string, WorktreeHandle, int, bool) error
}

func (c *Coordinator) Worktrees(ctx context.Context, req protocol.WorktreesRequest) (protocol.WorktreesResponse, error) {
	out := protocol.WorktreesResponse{Items: []protocol.WorktreeInfo{}}
	req.TaskID, req.WorkerID = strings.TrimSpace(req.TaskID), strings.TrimSpace(req.WorkerID)
	if req.Apply && req.TaskID == "" {
		return out, protocol.NewError(protocol.ErrInvalidArgument, "cleanup requires an explicit task_id")
	}
	if req.TaskID != "" {
		if _, err := c.store.GetTask(ctx, req.TaskID); err != nil {
			return out, err
		}
	}
	entries, err := c.store.ManagedCheckouts(ctx, req.TaskID, req.WorkerID)
	if err != nil {
		return out, err
	}
	// A preview needs only one snapshot of live task paths. An explicit
	// removal checks them afresh under the lifecycle lock.
	var active []string
	if !req.Apply {
		active, err = c.store.ActiveCheckoutPaths(ctx)
		if err != nil {
			return out, err
		}
	}
	known := make(map[string]bool)
	for _, entry := range entries {
		known[entry.Path] = true
		if _, err := os.Lstat(entry.Path); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		var inspectErr error
		entry.Bytes, inspectErr = checkoutBytes(ctx, entry.Path)
		if inspectErr == nil {
			inspectErr = c.checkWorktree(ctx, entry, active, req.Apply)
		}
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if inspectErr != nil {
			entry.Reason = inspectErr.Error()
		} else {
			entry.Removable, entry.Removed = !req.Apply, req.Apply
		}
		out.Items = append(out.Items, entry.WorktreeInfo)
	}
	// Never infer ownership from a directory name. Unregistered and legacy
	// checkouts are counted only on a full inventory and cannot be removed.
	if req.TaskID == "" && req.WorkerID == "" && c.cfg.StateDir != "" {
		err = countUnregistered(ctx, filepath.Join(c.cfg.StateDir, "worktrees"), known, &out)
	}
	return out, err
}

func (c *Coordinator) checkWorktree(ctx context.Context, entry store.ManagedCheckout, active []string, apply bool) error {
	if !entry.Status.Closed() {
		return errors.New("task is still active")
	}
	if apply {
		// Size scans run outside this short section. Recheck lifecycle and
		// Git state at removal time, never trust a previous preview.
		c.checkoutMu.Lock()
		defer c.checkoutMu.Unlock()
		task, err := c.store.GetTask(ctx, entry.TaskID)
		if err != nil {
			return err
		}
		if !task.Status.Closed() {
			return errors.New("task reopened")
		}
		active, err = c.store.ActiveCheckoutPaths(ctx)
		if err != nil {
			return err
		}
	}
	for _, path := range active {
		if usesCheckout(entry.Path, path) {
			return errors.New("in use by an active task")
		}
	}
	home := c.cfg.HomeDir
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return errors.New("cannot check installed skill paths")
		}
	}
	for _, dir := range []string{".local/share/swarx/skills", ".agents/skills", ".codex/skills", ".claude/skills", ".gemini/config/skills"} {
		if usesCheckout(entry.Path, filepath.Join(home, dir, "swarx")) {
			return errors.New("in use by an installed Swarx skill")
		}
	}
	manager, ok := c.worktree.(managedWorktrees)
	if !ok {
		return errors.New("cannot verify managed checkout")
	}
	h := WorktreeHandle{TaskID: entry.TaskID, WorkerID: entry.WorkerID, WorkerName: entry.WorkerName,
		Path: entry.Path, BranchName: entry.Branch, NamedBranch: entry.WorktreeReason == protocol.WorktreeReasonNamedBranch,
		TaskRootBranch: entry.RootBranch, TaskRootGitKind: entry.RootKind}
	return manager.ManagedWorktree(ctx, entry.Root, h, entry.Round, apply)
}

func usesCheckout(root, path string) bool {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}

func checkoutBytes(ctx context.Context, path string) (int64, error) {
	var size int64
	err := filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !d.Type().IsRegular() && d.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		info, err := d.Info()
		if err == nil {
			size += info.Size()
		}
		return err
	})
	return size, err
}

func countUnregistered(ctx context.Context, root string, known map[string]bool, out *protocol.WorktreesResponse) error {
	root, err := filepath.EvalSymlinks(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !d.IsDir() {
			return nil
		}
		if known[path] {
			return filepath.SkipDir
		}
		// Both the old and the round-aware layout use a .git pointer file.
		info, err := os.Lstat(filepath.Join(path, ".git"))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			size, err := checkoutBytes(ctx, path)
			if err != nil {
				return err
			}
			out.OrphanCount++
			out.OrphanBytes += size
		}
		return filepath.SkipDir
	})
}
