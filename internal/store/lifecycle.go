package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
)

// RoundActivity excludes status/board reads, cursor advances and monitor reminders.
// A worker can finish or fail without writing a board post.
func RoundActivity(t protocol.Task, workers []protocol.Worker) (last time.Time, busy bool) {
	last = t.UpdatedAt
	for _, w := range workers {
		if w.Status.Active() {
			busy = true
		}
		if w.UpdatedAt.After(last) {
			last = w.UpdatedAt
		}
		if w.LastActivityAt != nil && w.LastActivityAt.After(last) {
			last = *w.LastActivityAt
		}
	}
	return
}

func (s *Store) ArchivedTasks(ctx context.Context, root string) ([]protocol.ArchivedTask, error) {
	return queryRows(ctx, s.db, func(row scanner) (t protocol.ArchivedTask, err error) {
		err = row.Scan(&t.TaskID, &t.Title)
		return
	}, `SELECT t.id,t.title FROM tasks t JOIN workspaces ws ON ws.id=t.workspace_id
 WHERE ws.root_path=? AND t.status='archived' ORDER BY t.updated_at DESC LIMIT 5`, root)
}

func (s *Store) InactiveCandidates(ctx context.Context, before time.Time) ([]string, error) {
	return queryRows(ctx, s.db, func(row scanner) (id string, err error) {
		err = row.Scan(&id)
		return
	}, `SELECT id FROM tasks WHERE status IN ('active','waiting_confirmation','waiting_merge')
 AND updated_at<=? AND NOT EXISTS (SELECT 1 FROM workers w WHERE w.task_id=tasks.id AND w.round=tasks.round
 AND (w.status IN ('starting','running') OR w.updated_at>? OR w.last_activity_at>?))`, formatTime(before), formatTime(before), formatTime(before))
}

// ChangeArchive rechecks the activity cutoff in the same transaction as the
// transition. A concurrent retry or new activity cancels a sweep.
func (s *Store) ChangeArchive(ctx context.Context, id string, restore bool, before time.Time) (protocol.BoardPost, []protocol.Worker, error) {
	var p protocol.BoardPost
	var workers []protocol.Worker
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		t, err := scanExisting(conn.QueryRowContext(ctx, taskSelect+" WHERE id=?", id), scanTask, "task", id)
		if err != nil {
			return err
		}
		p = protocol.BoardPost{TaskID: id, Round: t.Round, AuthorID: protocol.MemberLead}
		if restore {
			if t.Status != protocol.TaskArchived {
				return protocol.NewError(protocol.ErrConflict, "only archived tasks can be restored")
			}
			if _, err = conn.ExecContext(ctx, "UPDATE tasks SET status='active' WHERE id=?", id); err != nil {
				return err
			}
			if err = syncTaskStatus(ctx, conn, id); err != nil {
				return err
			}
			paths, err := queryRows(ctx, conn, func(row scanner) (path string, err error) { err = row.Scan(&path); return },
				"SELECT DISTINCT "+checkoutPath+writerClaims+" AND t.id=?", id)
			if err != nil {
				return err
			}
			for _, path := range paths {
				if err := checkSharedWriter(ctx, conn, id, path); err != nil {
					return err
				}
			}
			p.Kind, p.Body = protocol.PostTaskRestored, "Restored this round. Review pending work before resuming members."
		} else {
			if t.Status.Closed() {
				return protocol.NewError(protocol.ErrConflict, "only open tasks can be archived")
			}
			workers, err = listWorkers(ctx, conn, id)
			if err != nil {
				return err
			}
			last, busy := RoundActivity(t, workers)
			if busy || !before.IsZero() && last.After(before) {
				return protocol.NewError(protocol.ErrConflict, "task is running or has recent activity")
			}
			if _, err = conn.ExecContext(ctx, "UPDATE tasks SET status='archived' WHERE id=?", id); err != nil {
				return err
			}
			if _, err = conn.ExecContext(ctx, "UPDATE workers SET status='stopped' WHERE task_id=? AND round=? AND status='idle'", id, t.Round); err != nil {
				return err
			}
			p.Kind, p.Body = protocol.PostTaskArchived, "Archived this round without changing its deliveries or verdicts."
			if !before.IsZero() {
				p.AuthorID = protocol.MemberMonitor
				p.Body = "Automatically archived after seven days without activity. Restore to continue this round."
			}
		}
		p, err = insertBoardPostTx(ctx, conn, p)
		return err
	})
	return p, workers, err
}

// OpenRounds batches the inputs to the same completion checks used by status.
// Do not fetch reports, assignment text, activity logs or board histories for
// every row in a task picker.
func (s *Store) OpenRounds(ctx context.Context, tasks []protocol.Task) (map[string]*protocol.TaskSnapshot, error) {
	rounds := make(map[string]*protocol.TaskSnapshot)
	ids := make(map[string]int)
	for _, t := range tasks {
		if !t.Status.Closed() {
			rounds[t.ID] = &protocol.TaskSnapshot{Task: t}
			ids[t.ID] = t.Round
		}
	}
	if len(ids) == 0 {
		return rounds, nil
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	keys := string(encoded)
	const current = ` WHERE (task_id,round) IN (SELECT key,value FROM json_each(?))`
	questions, err := queryRows(ctx, s.db, func(row scanner) (p protocol.BoardPost, err error) {
		err = row.Scan(&p.TaskID, &p.Seq, &p.AuthorID)
		return
	},
		"SELECT task_id,seq,author_id FROM board_posts"+current+" AND kind='clarification' AND "+unanswered, keys)
	if err != nil {
		return nil, err
	}
	for _, p := range questions {
		r := rounds[p.TaskID]
		r.PendingClarifications = append(r.PendingClarifications, p)
	}
	workers, err := queryRows(ctx, s.db, scanWorker, workerSelect+current, keys)
	if err != nil {
		return nil, err
	}
	for _, w := range workers {
		r := rounds[w.TaskID]
		r.Workers = append(r.Workers, w)
	}
	assignments, err := queryRows(ctx, s.db, func(row scanner) (a protocol.Assignment, err error) {
		var covered string
		if err = row.Scan(&a.TaskID, &a.Round, &a.Seq, &a.WorkerID, &a.Type, &a.VerifierID, &a.Status, &a.LatestSubmit, &covered); err == nil {
			err = json.Unmarshal([]byte(covered), &a.CoveredSubmits)
		}
		return
	}, `SELECT task_id,round,seq,worker_id,type,verifier_id,status,latest_submit_seq,covered_submits_json FROM assignments`+current+" ORDER BY task_id,seq", keys)
	if err != nil {
		return nil, err
	}
	for _, a := range assignments {
		r := rounds[a.TaskID]
		r.Assignments = append(r.Assignments, a)
	}
	deliveries, err := queryRows(ctx, s.db, func(row scanner) (d protocol.Delivery, err error) {
		err = row.Scan(&d.TaskID, &d.Seq, &d.Status, &d.VerifierID, &d.BranchName, &d.VersionKind, &d.VerifiedRef)
		return
	}, `SELECT task_id,seq,status,verifier_id,branch_name,version_kind,verified_ref FROM deliveries`+current+" AND status IN ('pending','pass') ORDER BY task_id,seq", keys)
	if err != nil {
		return nil, err
	}
	for _, d := range deliveries {
		r := rounds[d.TaskID]
		r.Deliveries = append(r.Deliveries, d)
	}
	return rounds, nil
}
