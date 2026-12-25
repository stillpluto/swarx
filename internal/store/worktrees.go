package store

import (
	"context"

	"github.com/stillpluto/swarx/internal/protocol"
)

// ManagedCheckout retains checkout identity across all rounds, including
// previous workers with the same name. The caller never supplies a path.
type ManagedCheckout struct {
	protocol.WorktreeInfo
	CurrentRound   int
	Root           string
	RootBranch     string
	RootKind       protocol.TaskRootGitKind
	WorktreeReason protocol.WorktreeReason
}

func (s *Store) ManagedCheckouts(ctx context.Context, taskID, workerID string) ([]ManagedCheckout, error) {
	return queryRows(ctx, s.db, func(row scanner) (w ManagedCheckout, err error) {
		err = row.Scan(&w.TaskID, &w.TaskTitle, &w.Status, &w.CurrentRound, &w.Round, &w.WorkerID, &w.WorkerName,
			&w.Path, &w.Branch, &w.Root, &w.RootKind, &w.RootBranch, &w.WorktreeReason)
		return
	}, `SELECT t.id,t.title,t.status,t.round,w.round,w.id,w.name,w.worktree_path,w.branch_name,
		ws.root_path,w.task_root_git_kind,w.task_root_branch,w.worktree_reason
		FROM workers w JOIN tasks t ON t.id=w.task_id JOIN workspaces ws ON ws.id=t.workspace_id
		WHERE w.worktree_scope='isolated' AND w.worktree_path!=''
		AND (?='' OR t.id=?) AND (?='' OR w.id=?)
		ORDER BY t.created_at DESC,w.round DESC,w.name`, taskID, taskID, workerID, workerID)
}

// An older checkout can itself be the workspace of another task. Include
// archived rounds: restoring them must not require recreating their files.
func (s *Store) ActiveCheckoutPaths(ctx context.Context) ([]string, error) {
	return queryRows(ctx, s.db, func(row scanner) (path string, err error) {
		err = row.Scan(&path)
		return
	}, `WITH active AS (SELECT id,workspace_id,round FROM tasks WHERE status NOT IN ('completed','failed','cancelled'))
	SELECT ws.root_path FROM workspaces ws JOIN active a ON a.workspace_id=ws.id
	UNION SELECT w.worktree_path FROM workers w JOIN active a ON a.id=w.task_id AND a.round=w.round
	WHERE w.worktree_path!=''`)
}
