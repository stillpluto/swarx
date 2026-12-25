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
	ManagedWorktree(context.Context, string, WorktreeHandle, int, bool, bool) error
}

func (c *Coordinator) Worktrees(ctx context.Context, req protocol.WorktreesRequest) (protocol.WorktreesResponse, error) {
	out := protocol.WorktreesResponse{Items: []protocol.WorktreeInfo{}}
	req.TaskID, req.WorkerID = strings.TrimSpace(req.TaskID), strings.TrimSpace(req.WorkerID)
	if req.Force && req.TaskID == "" {
		return out, protocol.NewError(protocol.ErrInvalidArgument, "force cleanup requires an explicit task_id")
	}
	if req.Orphans && (req.TaskID != "" || req.WorkerID != "") {
		return out, protocol.NewError(protocol.ErrInvalidArgument, "orphan cleanup cannot be combined with task_id or worker_id")
	}
	if req.Apply && req.TaskID == "" && !req.Orphans {
		return out, protocol.NewError(protocol.ErrInvalidArgument, "cleanup requires an explicit task_id or orphans=true")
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
	if !req.Apply || req.Orphans {
		active, err = c.store.ActiveCheckoutPaths(ctx)
		if err != nil {
			return out, err
		}
	}
	phases := make(map[string]protocol.TaskLifecycle)
	known := make(map[string]bool)
	for _, entry := range entries {
		known[entry.Path] = true
		if _, err := os.Lstat(entry.Path); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		switch {
		case entry.Round < entry.CurrentRound:
			entry.Phase = "completed"
		case entry.Status.Closed():
			entry.Phase = string(entry.Status)
		default:
			if _, ok := phases[entry.TaskID]; !ok {
				state, err := c.taskState(ctx, entry.TaskID)
				if err != nil {
					return out, err
				}
				phases[entry.TaskID] = state.Task.TaskLifecycle
			}
			entry.TaskLifecycle = phases[entry.TaskID]
		}
		var inspectErr error
		entry.Bytes, inspectErr = checkoutBytes(ctx, entry.Path)
		if inspectErr == nil {
			inspectErr = c.checkWorktree(ctx, entry, active, req.Apply && !req.Orphans, req.Force)
		}
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if inspectErr != nil {
			entry.Reason = inspectErr.Error()
		} else {
			entry.Removable, entry.Removed = !(req.Apply && !req.Orphans), req.Apply && !req.Orphans
		}
		out.Items = append(out.Items, entry.WorktreeInfo)
	}
	// Never infer ownership from a directory name for managed items. Unregistered
	// and legacy checkouts are counted on a full inventory, and only removed when
	// explicitly requested with orphans=true and apply=true.
	if req.TaskID == "" && req.WorkerID == "" && c.cfg.StateDir != "" {
		if req.Orphans && req.Apply {
			err = c.removeUnregistered(ctx, filepath.Join(c.cfg.StateDir, "worktrees"), known, &out)
		} else {
			err = countUnregistered(ctx, filepath.Join(c.cfg.StateDir, "worktrees"), known, &out)
		}
	}
	return out, err
}

func (c *Coordinator) checkWorktree(ctx context.Context, entry store.ManagedCheckout, active []string, apply, force bool) error {
	if entry.Round == entry.CurrentRound && entry.Status == protocol.TaskArchived {
		return errors.New("archived round retained for restore")
	}
	if force && !entry.Status.Finished() {
		return errors.New("force requires a completed, cancelled or failed task")
	}
	if !entry.Status.Finished() && entry.Round >= entry.CurrentRound {
		return errors.New("active round retained for recovery")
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
		if !task.Status.Finished() && (entry.Round >= task.Round || force) {
			return errors.New("task reopened")
		}
		active, err = c.store.ActiveCheckoutPaths(ctx)
		if err != nil {
			return err
		}
	}
	for _, path := range active {
		if usesCheckout(entry.Path, path) {
			return errors.New("in use by an active or archived task")
		}
	}
	if err := c.checkSkillProtection(entry.Path); err != nil {
		return err
	}
	manager, ok := c.worktree.(managedWorktrees)
	if !ok {
		return errors.New("cannot verify managed checkout")
	}
	h := WorktreeHandle{TaskID: entry.TaskID, WorkerID: entry.WorkerID, WorkerName: entry.WorkerName,
		Path: entry.Path, BranchName: entry.Branch, NamedBranch: entry.WorktreeReason == protocol.WorktreeReasonNamedBranch,
		TaskRootBranch: entry.RootBranch, TaskRootGitKind: entry.RootKind}
	return manager.ManagedWorktree(ctx, entry.Root, h, entry.Round, apply, force)
}

func (c *Coordinator) checkSkillProtection(target string) error {
	home := c.cfg.HomeDir
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return errors.New("cannot check installed skill paths")
		}
	}
	for _, dir := range []string{".local/share/swarx/skills", ".agents/skills", ".codex/skills", ".claude/skills", ".gemini/config/skills"} {
		if usesCheckout(target, filepath.Join(home, dir, "swarx")) {
			return errors.New("in use by an installed Swarx skill")
		}
	}
	return nil
}

func (c *Coordinator) removeUnregistered(ctx context.Context, root string, known map[string]bool, out *protocol.WorktreesResponse) error {
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	c.checkoutMu.Lock()
	defer c.checkoutMu.Unlock()
	active, err := c.store.ActiveCheckoutPaths(ctx)
	if err != nil {
		return err
	}
	var candidates []string
	err = filepath.WalkDir(resolvedRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !d.IsDir() || path == resolvedRoot {
			return nil
		}
		if known[path] {
			return filepath.SkipDir
		}
		info, statErr := os.Lstat(filepath.Join(path, ".git"))
		if errors.Is(statErr, fs.ErrNotExist) {
			return nil
		}
		if statErr != nil {
			return statErr
		}
		if info.Mode().IsRegular() {
			candidates = append(candidates, path)
		}
		return filepath.SkipDir
	})
	if err != nil {
		return err
	}
	for _, path := range candidates {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		size, sizeErr := checkoutBytes(ctx, path)
		if sizeErr != nil {
			return sizeErr
		}
		protected := false
		for _, act := range active {
			if usesCheckout(path, act) {
				protected = true
				break
			}
		}
		if !protected && c.checkSkillProtection(path) != nil {
			protected = true
		}
		if protected {
			out.OrphanCount++
			out.OrphanBytes += size
			continue
		}
		rel, relErr := filepath.Rel(resolvedRoot, path)
		if relErr != nil || rel == "." || !filepath.IsLocal(rel) {
			out.OrphanCount++
			out.OrphanBytes += size
			continue
		}
		if rmErr := os.RemoveAll(path); rmErr != nil {
			out.OrphanCount++
			out.OrphanBytes += size
			continue
		}
		out.OrphansRemoved++
		out.OrphansRemovedBytes += size
		for parent := filepath.Dir(path); parent != resolvedRoot && parent != filepath.Dir(parent); parent = filepath.Dir(parent) {
			if os.Remove(parent) != nil {
				break
			}
		}
	}
	// Clean up empty legacy repo-* wrapper directories left inside worktrees root.
	entries, readErr := os.ReadDir(resolvedRoot)
	if readErr == nil {
		for _, ent := range entries {
			if !ent.IsDir() {
				continue
			}
			dir := filepath.Join(resolvedRoot, ent.Name())
			if known[dir] {
				continue
			}
			_ = removeIfEmptyTree(dir, resolvedRoot)
		}
	}
	return nil
}

func removeIfEmptyTree(dir, root string) error {
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, ent := range entries {
		if !ent.IsDir() {
			return nil
		}
		if err := removeIfEmptyTree(filepath.Join(dir, ent.Name()), root); err != nil {
			return err
		}
	}
	entries, err = os.ReadDir(dir)
	if err == nil && len(entries) == 0 {
		return os.Remove(dir)
	}
	return nil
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
