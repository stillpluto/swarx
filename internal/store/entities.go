package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
)

// --- Workspaces ---

const workspaceSelect = "SELECT id, root_path, created_at FROM workspaces"
const workspaceByPathQuery = workspaceSelect + " WHERE root_path = ?"

// EnsureWorkspace returns the existing workspace for rootPath or creates a new
// one atomically.
func (s *Store) EnsureWorkspace(ctx context.Context, rootPath string) (protocol.Workspace, error) {
	rootPath = strings.TrimSpace(rootPath)
	if rootPath == "" {
		return protocol.Workspace{}, protocol.NewError(protocol.ErrInvalidArgument, "workspace root_path must not be empty")
	}
	clean := filepath.Clean(rootPath)
	if abs, err := filepath.Abs(clean); err == nil {
		clean = abs
	}

	ws, err := scanWorkspace(s.db.QueryRowContext(ctx, workspaceByPathQuery, clean))
	if !errors.Is(err, sql.ErrNoRows) {
		return ws, err
	}

	err = s.withWriteTx(ctx, func(conn *sql.Conn) error {
		var err error
		ws, err = scanWorkspace(conn.QueryRowContext(ctx, workspaceByPathQuery, clean))
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		ws = protocol.Workspace{
			ID:        generateID("ws"),
			RootPath:  clean,
			CreatedAt: time.Now().UTC(),
		}
		_, err = conn.ExecContext(ctx,
			"INSERT INTO workspaces(id, root_path, created_at) VALUES (?, ?, ?)",
			ws.ID, ws.RootPath, formatTime(ws.CreatedAt),
		)
		return err
	})
	return ws, err
}

func (s *Store) GetWorkspace(ctx context.Context, id string) (protocol.Workspace, error) {
	row := s.db.QueryRowContext(ctx, workspaceSelect+" WHERE id = ?", id)
	return scanExisting(row, scanWorkspace, "workspace", id)
}

func (s *Store) GetWorkspaceByPath(ctx context.Context, rootPath string) (protocol.Workspace, error) {
	clean := filepath.Clean(strings.TrimSpace(rootPath))
	if abs, err := filepath.Abs(clean); err == nil {
		clean = abs
	}
	row := s.db.QueryRowContext(ctx, workspaceByPathQuery, clean)
	return scanExisting(row, scanWorkspace, "workspace", clean)
}

func scanWorkspace(sc scanner) (protocol.Workspace, error) {
	var ws protocol.Workspace
	var createdRaw string
	if err := sc.Scan(&ws.ID, &ws.RootPath, &createdRaw); err != nil {
		return protocol.Workspace{}, err
	}
	var err error
	ws.CreatedAt, err = parseTime(createdRaw)
	return ws, err
}

// --- Tasks ---

// TaskFilter filters ListTasks results.
type TaskFilter struct {
	WorkspaceID string
	Status      protocol.TaskStatus
	Limit       int
}

func normalizeTask(task *protocol.Task) error {
	if err := requireNonEmpty(task.WorkspaceID, "task workspace_id is required"); err != nil {
		return err
	}
	if err := requireNonEmpty(task.Title, "task title is required"); err != nil {
		return err
	}
	if err := requireNonEmpty(task.LeadAgent, "task lead_agent is required"); err != nil {
		return err
	}
	if task.LeadProfile == "" {
		task.LeadProfile = "self"
	}
	if err := defaultEnum(&task.Status, protocol.TaskActive, "task status"); err != nil {
		return err
	}
	if err := defaultEnum(&task.ActiveWorktreeMode, protocol.WorktreeAuto, "active_worktree_mode"); err != nil {
		return err
	}
	if task.ReworkLimit <= 0 {
		task.ReworkLimit = protocol.DefaultReworkLimit
	}
	return nil
}

func (s *Store) CreateTask(ctx context.Context, task protocol.Task) (protocol.Task, error) {
	if err := normalizeTask(&task); err != nil {
		return protocol.Task{}, err
	}
	if task.ID == "" {
		task.ID = generateID("task")
	}
	if task.Round <= 0 {
		task.Round = 1
	}

	now := time.Now().UTC()
	if task.CreatedAt.IsZero() {
		task.CreatedAt = now
	}
	task.UpdatedAt = task.CreatedAt

	err := s.execWrite(ctx, "INSERT INTO tasks("+taskColumns+") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		task.ID, task.WorkspaceID, task.Title, task.Goal, encodeStringSlice(task.Conventions), encodeStringSlice(task.AllowedProfiles),
		task.LeadAgent, task.LeadProfile,
		string(task.Status), task.Round, task.Isolated, string(task.ActiveWorktreeMode), task.ReworkLimit, task.LeadWaitSeq,
		formatTime(task.CreatedAt), formatTime(task.UpdatedAt), task.LeadCompletion)
	if err != nil {
		return protocol.Task{}, err
	}
	return task, nil
}

const taskColumns = `id, workspace_id, title, goal, conventions_json, allowed_profiles_json,
       lead_agent, lead_profile,
       status, round, isolated, active_worktree_mode, rework_limit, lead_wait_seq, created_at, updated_at, lead_completion`
const taskSelect = "SELECT " + taskColumns + " FROM tasks"

func (s *Store) GetTask(ctx context.Context, id string) (protocol.Task, error) {
	row := s.db.QueryRowContext(ctx, taskSelect+" WHERE id = ?", id)
	return scanExisting(row, scanTask, "task", id)
}

func (s *Store) OpenTaskIDs(ctx context.Context, root string) ([]string, error) {
	return queryRows(ctx, s.db, func(row scanner) (id string, err error) {
		err = row.Scan(&id)
		return
	}, `SELECT t.id FROM tasks t JOIN workspaces ws ON ws.id=t.workspace_id
		WHERE ws.root_path=? AND t.status NOT IN ('completed','failed','cancelled','archived')
		ORDER BY t.created_at DESC`, root)
}

func (s *Store) ListTasks(ctx context.Context, filter TaskFilter) ([]protocol.Task, error) {
	return listTasks(ctx, s.db, filter)
}

func listTasks(ctx context.Context, db rowQuerier, filter TaskFilter) ([]protocol.Task, error) {
	var conds []string
	var args []any
	if filter.WorkspaceID != "" {
		conds = append(conds, "workspace_id = ?")
		args = append(args, filter.WorkspaceID)
	}
	if filter.Status != "" {
		conds = append(conds, "status = ?")
		args = append(args, string(filter.Status))
	}

	q := taskSelect
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY created_at DESC"
	if filter.Limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", filter.Limit)
	}

	return queryRows(ctx, db, scanTask, q, args...)
}

func requireTaskOpen(ctx context.Context, conn *sql.Conn, taskID string) error {
	_, err := requireTaskOpenRound(ctx, conn, taskID)
	return err
}

func requireTaskOpenRound(ctx context.Context, conn *sql.Conn, taskID string) (int, error) {
	status, round, err := taskStatusAndRound(ctx, conn, taskID)
	if err != nil {
		return 0, err
	}
	if status == protocol.TaskArchived {
		return 0, protocol.Errorf(protocol.ErrConflict, "restore archived task %s before continuing", taskID)
	}
	if status.Closed() {
		return 0, protocol.Errorf(protocol.ErrConflict, "task %q is already %s", taskID, status)
	}
	return round, nil
}

func taskStatusAndRound(ctx context.Context, conn *sql.Conn, taskID string) (protocol.TaskStatus, int, error) {
	var (
		status protocol.TaskStatus
		round  int
	)
	if err := conn.QueryRowContext(ctx, "SELECT status, round FROM tasks WHERE id = ?", taskID).Scan(&status, &round); err != nil {
		return "", 0, mapNotFound(err, "task", taskID)
	}
	return status, max(round, 1), nil
}

// ReopenTask transitions a completed task back to active and increments its
// collaboration round so new members with the same names do not collide with
// prior-round audit records. An open task must be continued in its existing round.
func (s *Store) ReopenTask(ctx context.Context, taskID string, req protocol.ReopenTaskRequest) (protocol.Task, error) {
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		status, round, err := taskStatusAndRound(ctx, conn, taskID)
		if err != nil {
			return err
		}
		if status.Terminal() {
			return protocol.Errorf(protocol.ErrConflict, "cannot reopen %s task %q", status, taskID)
		}
		if status != protocol.TaskCompleted {
			return protocol.NewError(protocol.ErrConflict, "only a completed task can be reopened")
		}
		isolated := false
		if req.Isolated != nil {
			isolated = *req.Isolated
		}
		sets := []string{"status = ?", "round = ?", "isolated = ?", "updated_at = ?"}
		args := []any{string(protocol.TaskActive), round + 1, isolated, formatTime(time.Now().UTC())}
		if title := strings.TrimSpace(req.Title); title != "" {
			sets = append(sets, "title = ?")
			args = append(args, title)
		}
		if goal := strings.TrimSpace(req.Goal); goal != "" {
			sets = append(sets, "goal = ?")
			args = append(args, goal)
		}
		if len(req.Conventions) > 0 {
			sets = append(sets, "conventions_json = ?")
			args = append(args, encodeStringSlice(req.Conventions))
		}
		args = append(args, taskID)
		if _, err = conn.ExecContext(ctx, "UPDATE tasks SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...); err != nil {
			return err
		}
		return recordReopen(ctx, conn, taskID, round+1, req.Reason)
	})
	if err != nil {
		return protocol.Task{}, err
	}
	return s.GetTask(ctx, taskID)
}

// UpdateTaskTitle updates a task's display title.
func (s *Store) UpdateTaskTitle(ctx context.Context, taskID, title string) error {
	trimmed := strings.TrimSpace(title)
	if trimmed == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, "task title must not be empty")
	}
	return s.execExistingWrite(ctx, "task", taskID, "UPDATE tasks SET title = ?, updated_at = ? WHERE id = ?", trimmed, formatTime(time.Now().UTC()), taskID)
}

// UpdateTaskOnReuse updates an existing placeholder or completed task in-place
// while preserving its task ID.
func (s *Store) UpdateTaskOnReuse(ctx context.Context, task protocol.Task, reopen bool) (protocol.Task, error) {
	if err := normalizeTask(&task); err != nil {
		return protocol.Task{}, err
	}
	convJSON := encodeStringSlice(task.Conventions)
	allowJSON := encodeStringSlice(task.AllowedProfiles)
	updatedAt := task.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		existingStatus, existingRound, err := taskStatusAndRound(ctx, conn, task.ID)
		if err != nil {
			return err
		}
		if existingStatus.Terminal() || existingStatus == protocol.TaskArchived {
			return protocol.Errorf(protocol.ErrConflict, "task %q is already %s", task.ID, existingStatus)
		}
		if (existingStatus == protocol.TaskCompleted) != reopen || task.Round != existingRound {
			return protocol.NewError(protocol.ErrConflict, "reuse requires an empty open task, or explicit reopen of a completed task")
		}
		nextRound := existingRound
		query := `
UPDATE tasks SET
	workspace_id = ?, title = ?, goal = ?, conventions_json = ?, allowed_profiles_json = ?,
	lead_agent = ?, lead_profile = ?,
	status = ?, round = ?, isolated = ?, active_worktree_mode = ?, rework_limit = ?, updated_at = ?
WHERE id = ?`
		if existingStatus == protocol.TaskCompleted {
			var activeCount int
			if err := conn.QueryRowContext(
				ctx,
				"SELECT COUNT(*) FROM workers WHERE task_id = ? AND status IN (?, ?, ?)",
				task.ID,
				string(protocol.WorkerStarting),
				string(protocol.WorkerRunning),
				string(protocol.WorkerWaitingClarification),
			).Scan(&activeCount); err != nil {
				return err
			}
			if activeCount > 0 {
				return protocol.Errorf(protocol.ErrConflict, "cannot reuse %s: task still has active or blocked members", task.ID)
			}
			nextRound = existingRound + 1
		} else {
			query += " AND NOT EXISTS (SELECT 1 FROM workers WHERE task_id = tasks.id) AND NOT EXISTS (SELECT 1 FROM board_posts WHERE task_id = tasks.id)"
		}
		result, err := conn.ExecContext(ctx, query,
			task.WorkspaceID, task.Title, task.Goal, convJSON, allowJSON,
			task.LeadAgent, task.LeadProfile,
			string(task.Status), nextRound, task.Isolated, string(task.ActiveWorktreeMode), task.ReworkLimit, formatTime(updatedAt),
			task.ID,
		)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return protocol.Errorf(protocol.ErrConflict, "cannot reuse %s: task already has members or messages", task.ID)
		}
		if reopen {
			return recordReopen(ctx, conn, task.ID, nextRound, task.Goal)
		}
		return nil
	})
	if err != nil {
		return protocol.Task{}, err
	}
	return s.GetTask(ctx, task.ID)
}

func scanTask(sc scanner) (protocol.Task, error) {
	var t protocol.Task
	var convRaw, allowRaw, createdRaw, updatedRaw string
	if err := sc.Scan(
		&t.ID, &t.WorkspaceID, &t.Title, &t.Goal, &convRaw, &allowRaw,
		&t.LeadAgent, &t.LeadProfile,
		&t.Status, &t.Round, &t.Isolated, &t.ActiveWorktreeMode, &t.ReworkLimit, &t.LeadWaitSeq, &createdRaw, &updatedRaw, &t.LeadCompletion,
	); err != nil {
		return protocol.Task{}, err
	}
	t.Round = max(t.Round, 1)
	var err error
	if t.Conventions, err = unmarshalStringSlice(convRaw); err != nil {
		return protocol.Task{}, err
	}
	if t.AllowedProfiles, err = unmarshalStringSlice(allowRaw); err != nil {
		return protocol.Task{}, err
	}
	if t.CreatedAt, err = parseTime(createdRaw); err != nil {
		return protocol.Task{}, err
	}
	if t.UpdatedAt, err = parseTime(updatedRaw); err != nil {
		return protocol.Task{}, err
	}
	return t, nil
}

// --- Workers ---

const workerColumns = `id, task_id, round, name, role, profile_id, driver, model, thinking, foreground_model, native_session_id,
       worktree_path, branch_name, base_sha, head_sha, verified_sha, assigned_verifier, verification_output_dir,
       status, rework_count, last_error, last_activity_at, updated_at,
       worktree_requested, worktree_mode, worktree_scope, worktree_reason, task_root_git_kind, task_root_branch`
const workerSelect = "SELECT " + workerColumns + " FROM workers"

// CreateAssignedWorker makes a member visible together with its first numbered
// assignment. If launch fails, retry can still deliver that exact instruction.
func (s *Store) CreateAssignedWorker(ctx context.Context, w protocol.Worker, initial protocol.BoardPost, kind protocol.AssignmentType) (protocol.Worker, protocol.BoardPost, error) {
	if err := requireNonEmpty(w.TaskID, "worker task_id is required"); err != nil {
		return protocol.Worker{}, protocol.BoardPost{}, err
	}
	w.Name = strings.TrimSpace(w.Name)
	if w.Name == "" {
		return protocol.Worker{}, protocol.BoardPost{}, protocol.NewError(protocol.ErrInvalidArgument, "worker name is required")
	}
	if protocol.IsReservedMemberName(w.Name) {
		return protocol.Worker{}, protocol.BoardPost{}, protocol.Errorf(protocol.ErrInvalidArgument, "worker name %q is reserved", w.Name)
	}
	if err := defaultEnum(&w.Role, protocol.RoleGeneral, "worker role"); err != nil {
		return protocol.Worker{}, protocol.BoardPost{}, err
	}
	if err := defaultEnum(&w.Status, protocol.WorkerStarting, "worker status"); err != nil {
		return protocol.Worker{}, protocol.BoardPost{}, err
	}
	if w.ID == "" {
		w.ID = generateID("wrk")
	}
	if w.UpdatedAt.IsZero() {
		w.UpdatedAt = time.Now().UTC()
	}
	var lastActivityRaw string
	if w.LastActivityAt != nil && !w.LastActivityAt.IsZero() {
		utc := w.LastActivityAt.UTC()
		w.LastActivityAt = &utc
		lastActivityRaw = formatTime(utc)
	} else {
		w.LastActivityAt = nil
	}

	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		taskRound, err := requireTaskOpenRound(ctx, conn, w.TaskID)
		if err != nil {
			return err
		}
		if w.Round <= 0 {
			w.Round = taskRound
		} else if w.Round != taskRound {
			return protocol.NewError(protocol.ErrConflict, "task round changed while preparing worker")
		}
		_, err = conn.ExecContext(ctx, "INSERT INTO workers("+workerColumns+") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
			w.ID, w.TaskID, w.Round, w.Name, string(w.Role), w.ProfileID, w.Driver, w.Model, w.Thinking, w.ForegroundModel, w.NativeSessionID,
			w.WorktreePath, w.BranchName, w.BaseSHA, w.HeadSHA, w.VerifiedSHA, w.AssignedVerifier, w.VerificationOutputDir,
			string(w.Status), w.ReworkCount, w.LastError, lastActivityRaw, formatTime(w.UpdatedAt),
			w.WorktreeRequested, w.WorktreeMode, w.WorktreeScope, w.WorktreeReason, w.TaskRootGitKind, w.TaskRootBranch,
		)
		if isSQLiteConstraint(err) && strings.Contains(strings.ToLower(err.Error()), "unique") {
			return protocol.Errorf(protocol.ErrConflict, "worker %q already exists in task %q round %d", w.Name, w.TaskID, w.Round)
		}
		if err != nil {
			return err
		}
		a := protocol.Assignment{WorkerID: w.ID, WorkerName: w.Name, Type: kind, Body: initial.Body, VerifierID: w.AssignedVerifier}
		inserted, _, err := appendAssignmentTx(ctx, conn, initial, a)
		if err != nil {
			return err
		}
		initial = inserted
		_, err = conn.ExecContext(ctx, "INSERT INTO member_cursors(task_id,member_id,last_read_seq,last_processed_seq,updated_at) VALUES (?,?,?,?,?)", w.TaskID, w.ID, inserted.Seq-1, inserted.Seq-1, formatTime(inserted.CreatedAt))
		return err
	})
	if err != nil {
		return protocol.Worker{}, protocol.BoardPost{}, err
	}
	return w, initial, nil
}

func (s *Store) GetWorker(ctx context.Context, id string) (protocol.Worker, error) {
	row := s.db.QueryRowContext(ctx, workerSelect+" WHERE id = ?", id)
	return scanExisting(row, scanWorker, "worker", id)
}

func (s *Store) GetWorkerByName(ctx context.Context, taskID, name string) (protocol.Worker, error) {
	row := s.db.QueryRowContext(ctx, workerSelect+" WHERE task_id = ? AND name = ? AND round=(SELECT round FROM tasks WHERE id=workers.task_id)", taskID, name)
	return scanExisting(row, scanWorker, "worker", name)
}

func (s *Store) ListWorkers(ctx context.Context, taskID string) ([]protocol.Worker, error) {
	return listWorkers(ctx, s.db, taskID)
}

func listWorkers(ctx context.Context, db rowQuerier, taskID string) ([]protocol.Worker, error) {
	return queryRows(ctx, db, scanWorker, workerSelect+" WHERE task_id = ? AND round=(SELECT round FROM tasks WHERE id=workers.task_id) ORDER BY name ASC", taskID)
}

func (s *Store) UpdateWorkerStatus(ctx context.Context, workerID string, status protocol.WorkerStatus, lastError string) error {
	if !status.Valid() {
		return protocol.Errorf(protocol.ErrInvalidArgument, "invalid worker status %q", status)
	}
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		var taskID string
		if err := conn.QueryRowContext(ctx, "SELECT task_id FROM workers WHERE id = ?", workerID).Scan(&taskID); err != nil {
			return mapNotFound(err, "worker", workerID)
		}
		if err := requireTaskOpen(ctx, conn, taskID); err != nil {
			return err
		}
		if status == protocol.WorkerStarting {
			if err := checkWriterSlot(ctx, conn, workerID, false); err != nil {
				return err
			}
		}
		_, err := conn.ExecContext(ctx, "UPDATE workers SET status = ?, last_error = ?, updated_at = ? WHERE id = ?",
			string(status), lastError, formatTime(time.Now().UTC()), workerID)
		return err
	})
}

func (s *Store) UpdateWorkerSession(ctx context.Context, workerID, nativeSessionID, profileID, driver, foregroundModel string, restored bool) error {
	return s.execWorkerUpdate(ctx, workerID, `native_session_id = ?, profile_id = ?, driver = ?, foreground_model = ?,
		model = CASE WHEN ? = '' THEN model ELSE '' END, thinking = CASE WHEN ? = '' THEN thinking ELSE '' END,
		context_hint_delivered = CASE WHEN ? AND native_session_id = ? AND driver = ? THEN context_hint_delivered ELSE 0 END`,
		nativeSessionID, profileID, driver, foregroundModel, profileID, profileID,
		restored, nativeSessionID, driver,
	)
}

const currentWorkerSession = `id = ? AND round = ? AND driver = ? AND native_session_id = ? AND native_session_id != ''`

func (s *Store) WorkerContextHintDelivered(ctx context.Context, workerID string, round int, driver, sessionID string) (bool, error) {
	var delivered bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM workers WHERE context_hint_delivered != 0 AND `+currentWorkerSession+`)`,
		workerID, round, driver, sessionID).Scan(&delivered)
	return delivered, err
}

func (s *Store) MarkWorkerContextHintDelivered(ctx context.Context, workerID string, round int, driver, sessionID string) error {
	return s.execWrite(ctx, `UPDATE workers SET context_hint_delivered = 1 WHERE `+currentWorkerSession,
		workerID, round, driver, sessionID)
}

// UpdateWorkerLastActivity persists the worker's latest observed runtime activity timestamp.
func (s *Store) UpdateWorkerLastActivity(ctx context.Context, workerID string, at time.Time) error {
	if err := requireNonEmpty(workerID, "worker_id is required"); err != nil {
		return err
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	return s.execExistingWrite(ctx, "worker", workerID, "UPDATE workers SET last_activity_at = ? WHERE id = ?", formatTime(at), workerID)
}

func (s *Store) UpdateWorkerVerificationOutputDir(ctx context.Context, workerID, dir string) error {
	if err := requireNonEmpty(workerID, "worker_id is required"); err != nil {
		return err
	}
	return s.execExistingWrite(ctx, "worker", workerID, "UPDATE workers SET verification_output_dir = ? WHERE id = ?", strings.TrimSpace(dir), workerID)
}

func (s *Store) execWorkerUpdate(ctx context.Context, id, assignments string, args ...any) error {
	return s.execExistingWrite(ctx, "worker", id, "UPDATE workers SET "+assignments+", updated_at = ? WHERE id = ?",
		append(args, formatTime(time.Now().UTC()), id)...)
}

func scanWorker(sc scanner) (protocol.Worker, error) {
	var w protocol.Worker
	var lastActivityRaw, updatedRaw string
	if err := sc.Scan(
		&w.ID, &w.TaskID, &w.Round, &w.Name, &w.Role, &w.ProfileID, &w.Driver, &w.Model, &w.Thinking, &w.ForegroundModel, &w.NativeSessionID,
		&w.WorktreePath, &w.BranchName, &w.BaseSHA, &w.HeadSHA, &w.VerifiedSHA, &w.AssignedVerifier, &w.VerificationOutputDir,
		&w.Status, &w.ReworkCount, &w.LastError, &lastActivityRaw, &updatedRaw,
		&w.WorktreeRequested, &w.WorktreeMode, &w.WorktreeScope, &w.WorktreeReason, &w.TaskRootGitKind, &w.TaskRootBranch,
	); err != nil {
		return protocol.Worker{}, err
	}
	w.WorktreeScope = w.WorkspaceScope()
	w.Round = max(w.Round, 1)
	var err error
	if w.LastActivityAt, err = parseOptionalTime(lastActivityRaw); err != nil {
		return protocol.Worker{}, err
	}
	if w.UpdatedAt, err = parseTime(updatedRaw); err != nil {
		return protocol.Worker{}, err
	}
	return w, nil
}

// --- JSON Helpers ---

func encodeStringSlice(v []string) string {
	if len(v) == 0 {
		return "[]"
	}
	// String slices always have a JSON representation.
	b, _ := json.Marshal(v)
	return string(b)
}

func unmarshalStringSlice(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" || raw == "null" {
		return nil, nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func recordReopen(ctx context.Context, conn *sql.Conn, id string, round int, reason string) error {
	// A lead may request a merge after completing the previous round.
	// Its pause remains on that round's board, never in the new work list.
	if _, err := conn.ExecContext(ctx, "DELETE FROM waiting_merges WHERE task_id=?", id); err != nil {
		return err
	}
	_, err := insertBoardPostTx(ctx, conn, protocol.BoardPost{TaskID: id, Round: round, AuthorID: protocol.MemberLead, Kind: protocol.PostTaskReopened, Body: strings.TrimSpace(fmt.Sprintf("Round %d opened. %s", round, reason))})
	return err
}

// Process handles do not survive a daemon restart. Preserve deliveries and
// blocked questions for explicit retry and reply.
func (s *Store) StopOrphanedWorkers(ctx context.Context) error {
	return s.execWrite(ctx, `UPDATE workers SET
        last_error=CASE WHEN status='idle' THEN '' ELSE 'daemon restarted' END,status='stopped'
        WHERE status IN ('idle','starting','running') AND EXISTS
        (SELECT 1 FROM tasks WHERE tasks.id=workers.task_id AND tasks.round=workers.round
            AND tasks.status IN ('active','waiting_merge','waiting_confirmation'))`)
}

// CancelTask records why this round stopped without issuing a completion or
// changing any assignment or delivery verdict.
func (s *Store) CancelTask(ctx context.Context, id, reason string) (protocol.BoardPost, []protocol.Worker, error) {
	var post protocol.BoardPost
	var workers []protocol.Worker
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return post, nil, protocol.NewError(protocol.ErrInvalidArgument, "a cancellation reason is required")
	}
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		round, err := requireTaskOpenRound(ctx, conn, id)
		if err != nil {
			return err
		}
		workers, err = listWorkers(ctx, conn, id)
		if err != nil {
			return err
		}
		post, err = insertBoardPostTx(ctx, conn, protocol.BoardPost{
			TaskID: id, Round: round, AuthorID: protocol.MemberLead, Kind: protocol.PostTaskCancelled, Body: reason,
		})
		if err != nil {
			return err
		}
		if _, err = conn.ExecContext(ctx, "UPDATE workers SET status='stopped',last_error=? WHERE task_id=? AND round=?", reason, id, round); err != nil {
			return err
		}
		if _, err = conn.ExecContext(ctx, "DELETE FROM waiting_merges WHERE task_id=?", id); err != nil {
			return err
		}
		return execExisting(ctx, conn, "task", id, "UPDATE tasks SET status='cancelled',updated_at=? WHERE id=?", formatTime(post.CreatedAt), id)
	})
	return post, workers, err
}

// CheckSharedWriter reports whether a different open task owns the prospective
// working directory. workspacePath must already identify the checkout root for
// Git workspaces. The same check runs again within assignment and resume writes.
func (s *Store) CheckSharedWriter(ctx context.Context, taskID, workspacePath string) error {
	return checkSharedWriter(ctx, s.db, taskID, workspacePath)
}

// Start with open tasks and use the worker and assignment indexes for each
// round. CROSS JOIN keeps SQLite from scanning the full assignment history.
// A stopped writer's submission is protected until the lead closes or
// archives the task. Restore checks the same claims before taking them back.
const checkoutPath = "coalesce(nullif(w.worktree_path,''),ws.root_path)"
const writerClaims = ` FROM tasks t JOIN workspaces ws ON ws.id=t.workspace_id
	CROSS JOIN workers w ON w.task_id=t.id AND w.round=t.round
	CROSS JOIN assignments a ON a.task_id=t.id AND a.round=t.round AND a.worker_id=w.id
	WHERE t.status NOT IN ('completed','failed','cancelled','archived')
	AND a.type='implementation' AND a.status!='discard'
	AND (w.status NOT IN ('failed','quota_exhausted','stopped') OR a.latest_submit_seq!=0)`

const checkoutReservations = `SELECT t.id,w.name,w.status,a.seq,a.latest_submit_seq,a.status` + writerClaims +
	" AND t.id!=? AND " + checkoutPath + "=? ORDER BY a.latest_submit_seq!=0,a.seq"

func scanReservation(row scanner) (r protocol.CheckoutReservation, err error) {
	err = row.Scan(&r.TaskID, &r.WorkerName, &r.WorkerStatus, &r.AssignmentSeq, &r.LatestSubmit, &r.Status)
	return
}

func (s *Store) CheckoutReservations(ctx context.Context, path string) ([]protocol.CheckoutReservation, error) {
	return queryRows(ctx, s.db, scanReservation, checkoutReservations, "", path)
}

func checkSharedWriter(ctx context.Context, db rowQuerier, taskID, workspacePath string) error {
	if workspacePath == "" {
		return nil
	}
	r, err := scanReservation(db.QueryRowContext(ctx, checkoutReservations+" LIMIT 1", taskID, workspacePath))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	delivery := "no delivery"
	if r.LatestSubmit != 0 {
		delivery = fmt.Sprintf("delivery #%d (%s)", r.LatestSubmit, r.Status)
	}
	return protocol.Errorf(protocol.ErrConflict, "task %s already uses this directory for @%s (%s), assignment #%d, %s. Inspect swarm_status(task_id=%q) or swarx status --task %s to resolve missing assignments. Complete finished work or archive the inactive task to release this directory. Independent Git edits may use worktree=on",
		r.TaskID, r.WorkerName, r.WorkerStatus, r.AssignmentSeq, delivery, r.TaskID, r.TaskID).
		WithDetails(map[string]any{"reservation": r, "worktree_path": workspacePath})
}

// A worker can become a writer after registration, or resume after another
// writer has taken the shared checkout. Check all such transitions in the
// transaction that reserves the slot. Explicit off permits sharing in Git
// within the same task.
func checkWriterSlot(ctx context.Context, conn *sql.Conn, workerID string, addingWork bool) error {
	var taskID, path string
	var writes bool
	err := conn.QueryRowContext(ctx, `SELECT w.task_id,coalesce(nullif(w.worktree_path,''),ws.root_path),
		(? OR EXISTS (SELECT 1 FROM assignments a WHERE a.task_id=w.task_id AND a.round=w.round
			AND a.worker_id=w.id AND a.type='implementation' AND a.status!='discard'))
		FROM workers w JOIN tasks t ON t.id=w.task_id JOIN workspaces ws ON ws.id=t.workspace_id
		WHERE w.id=? AND w.round=t.round`, addingWork, workerID).Scan(&taskID, &path, &writes)
	if err != nil {
		return mapNotFound(err, "current worker", workerID)
	}
	if !writes {
		return nil
	}
	if err := checkSharedWriter(ctx, conn, taskID, path); err != nil {
		return err
	}
	var conflict bool
	err = conn.QueryRowContext(ctx, `SELECT EXISTS(
        SELECT 1 FROM workers w
        JOIN workers other ON other.task_id=w.task_id AND other.round=w.round AND other.id!=w.id
        JOIN assignments a ON a.task_id=w.task_id AND a.round=w.round AND a.worker_id=other.id
        WHERE w.id=? AND w.worktree_scope='shared' AND other.worktree_scope='shared'
          AND (w.worktree_mode='auto' OR w.base_sha='')
          AND other.status NOT IN ('failed','quota_exhausted','stopped')
          AND a.type='implementation' AND a.status!='discard'
        )`, workerID).Scan(&conflict)
	if err != nil {
		return err
	}
	if conflict {
		return protocol.NewError(protocol.ErrConflict, "another writer is using this shared directory; stop it first or spawn an isolated worker")
	}
	return nil
}
