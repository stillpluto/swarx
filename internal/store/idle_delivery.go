package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
)

// FinishWorkerTurn makes the idle transition and its reminder visible together.
// Only a normal turn ending can create a reminder. The initial unbound verifier
// instruction is a standing instruction to await a submission.
func (s *Store) FinishWorkerTurn(ctx context.Context, w protocol.Worker, normal bool) ([]protocol.BoardPost, error) {
	var notices []protocol.BoardPost
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		notices = notices[:0]
		round, err := requireTaskOpenRound(ctx, conn, w.TaskID)
		if err != nil {
			return err
		}
		if round != w.Round {
			return protocol.NewError(protocol.ErrConflict, "worker belongs to a previous round")
		}
		result, err := conn.ExecContext(ctx, `UPDATE workers SET status='idle',last_error='',updated_at=?
			WHERE id=? AND status IN ('starting','running')`, formatTime(time.Now().UTC()), w.ID)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n == 0 || !normal {
			return err
		}

		// The latest revision must have been processed, and each assignment
		// generation can remind the lead at most once, including after retry.
		type dueAssignment struct{ seq, trigger int64 }
		due, err := queryRows(ctx, conn, func(sc scanner) (dueAssignment, error) {
			var a dueAssignment
			err := sc.Scan(&a.seq, &a.trigger)
			return a, err
		}, `WITH due AS (
			SELECT a.seq, COALESCE((SELECT MAX(r.seq) FROM board_posts r
				WHERE r.task_id=a.task_id AND r.round=a.round AND r.kind='revision'
				AND json_extract(r.metadata_json,'$.assignment_seq')=a.seq),a.seq) AS trigger_seq,
				c.last_processed_seq
			FROM assignments a JOIN member_cursors c ON c.task_id=a.task_id AND c.member_id=a.worker_id
			WHERE a.task_id=? AND a.round=? AND a.worker_id=? AND a.status='pending' AND a.latest_submit_seq=0
			AND NOT (?='verifier' AND a.type='review' AND json_array_length(a.covered_submits_json)=0
				AND a.seq=(SELECT MIN(first.seq) FROM assignments first WHERE first.task_id=a.task_id AND first.round=a.round AND first.worker_id=a.worker_id))
		) SELECT seq,trigger_seq FROM due WHERE trigger_seq<=last_processed_seq
			AND NOT EXISTS(SELECT 1 FROM board_posts p WHERE p.task_id=? AND p.round=? AND p.kind='monitor_ping'
				AND json_extract(p.metadata_json,'$.reason')='idle_without_delivery'
				AND json_extract(p.metadata_json,'$.worker_id')=?
				AND json_extract(p.metadata_json,'$.trigger_seq')=due.trigger_seq)
			ORDER BY seq`, w.TaskID, w.Round, w.ID, w.Role, w.TaskID, w.Round, w.ID)
		if err != nil {
			return err
		}
		for _, a := range due {
			p, err := insertBoardPostTx(ctx, conn, protocol.BoardPost{
				TaskID: w.TaskID, Round: w.Round, AuthorID: protocol.MemberMonitor,
				Kind: protocol.PostMonitorPing, Recipients: []string{protocol.MemberLead},
				Body: fmt.Sprintf("Worker @%s ended its turn without delivering assignment #%d. Ask for the missing delivery or clarify the assignment.", w.Name, a.seq),
				Metadata: map[string]any{"reason": string(protocol.EventIdleWithoutDelivery), "worker_id": w.ID,
					"worker_name": w.Name, "assignment_seq": a.seq, "trigger_seq": a.trigger},
			})
			if err != nil {
				return err
			}
			notices = append(notices, p)
		}
		return nil
	})
	return notices, err
}

// A delivered, discarded, revised or no longer idle assignment cannot produce
// an actionable idle reminder, including when replaying historical wait events.
const idleNoticeCurrent = `EXISTS(SELECT 1 FROM assignments a JOIN workers w ON w.id=a.worker_id
	WHERE a.task_id=board_posts.task_id AND a.round=board_posts.round
	AND a.seq=json_extract(board_posts.metadata_json,'$.assignment_seq')
	AND a.worker_id=json_extract(board_posts.metadata_json,'$.worker_id')
	AND a.status='pending' AND a.latest_submit_seq=0 AND w.status='idle'
	AND NOT EXISTS(SELECT 1 FROM board_posts r WHERE r.task_id=a.task_id AND r.round=a.round AND r.kind='revision'
		AND json_extract(r.metadata_json,'$.assignment_seq')=a.seq
		AND r.seq>json_extract(board_posts.metadata_json,'$.trigger_seq')))`

// IdleWithoutDelivery returns current reminders independently of the lead's
// consumed notification cursor.
func (s *Store) IdleWithoutDelivery(ctx context.Context, taskID string, round int) (map[int64]bool, error) {
	seqs, err := queryRows(ctx, s.db, func(sc scanner) (int64, error) {
		var seq int64
		err := sc.Scan(&seq)
		return seq, err
	}, `SELECT json_extract(metadata_json,'$.assignment_seq') FROM board_posts
		WHERE task_id=? AND round=? AND kind='monitor_ping' AND json_extract(metadata_json,'$.reason')='idle_without_delivery'
		AND `+idleNoticeCurrent, taskID, round)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]bool, len(seqs))
	for _, seq := range seqs {
		out[seq] = true
	}
	return out, nil
}
