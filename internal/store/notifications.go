package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/stillpluto/swarx/internal/protocol"
)

const unanswered = `NOT EXISTS (
    SELECT 1 FROM board_posts r WHERE r.task_id=board_posts.task_id AND r.round=board_posts.round
    AND r.kind='reply' AND json_extract(r.metadata_json,'$.reply_to_seq')=board_posts.seq
)`

const pendingQuestion = ` FROM board_posts WHERE task_id=? AND round=? AND kind='clarification' AND ` + unanswered

func (s *Store) PendingQuestions(ctx context.Context, taskID string, round int) ([]protocol.BoardPost, error) {
	return queryRows(ctx, s.db, scanBoardPost, "SELECT "+boardPostColumns+pendingQuestion+" ORDER BY seq", taskID, round)
}

func (s *Store) HasQuestion(ctx context.Context, taskID string, round int, workerID string) (bool, error) {
	var pending bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1"+pendingQuestion+" AND json_extract(metadata_json,'$.worker_id')=?)", taskID, round, workerID).Scan(&pending)
	return pending, err
}

// A reply always targets the author of one still-open question. Keep a
// worker paused until every question has an answer, including across retries.
func (s *Store) AppendQuestionOrReply(ctx context.Context, p protocol.BoardPost) (protocol.BoardPost, error) {
	var created protocol.BoardPost
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		round, err := requireTaskOpenRound(ctx, conn, p.TaskID)
		if err != nil {
			return err
		}
		var workerID string
		switch p.Kind {
		case protocol.PostClarification:
			workerID = p.MetaString("worker_id")
		case protocol.PostReply:
			seq := p.MetaInt64("reply_to_seq")
			question, err := scanBoardPost(conn.QueryRowContext(ctx, "SELECT "+boardPostColumns+pendingQuestion+" AND seq=?", p.TaskID, round, seq))
			if errors.Is(err, sql.ErrNoRows) {
				return protocol.Errorf(protocol.ErrConflict, "question #%d is not open in this round", seq)
			}
			if err != nil {
				return err
			}
			workerID = question.MetaString("worker_id")
			p.Recipients = []string{question.AuthorID}
			p.Metadata["target_worker_id"] = workerID
		default:
			return protocol.NewError(protocol.ErrInvalidArgument, "expected clarification or reply")
		}
		created, err = insertBoardPostTx(ctx, conn, p)
		if err != nil {
			return err
		}
		var pending bool
		err = conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1"+pendingQuestion+" AND json_extract(metadata_json,'$.worker_id')=?)", p.TaskID, round, workerID).Scan(&pending)
		if err != nil {
			return err
		}
		if err := execExisting(ctx, conn, "worker", workerID, `UPDATE workers SET status=CASE WHEN ? THEN 'waiting_clarification'
            WHEN status='waiting_clarification' THEN 'idle' ELSE status END, updated_at=?
            WHERE task_id=? AND round=? AND id=?`, pending, formatTime(created.CreatedAt), p.TaskID, round, workerID); err != nil {
			return err
		}
		return syncTaskStatus(ctx, conn, p.TaskID)
	})
	return created, err
}

// Blocking consumers and read-only snapshots share the same durable queue.
// An acknowledgement only moves the wait cursor. Reading the board never does.
const actionable = ` FROM board_posts WHERE task_id=? AND round=? AND seq>? AND author_id!='lead'
    AND EXISTS(SELECT 1 FROM json_each(recipients_json) WHERE value='lead')
    AND (kind!='clarification' OR ` + unanswered + `)
    AND (kind!='escalation' OR EXISTS(SELECT 1 FROM workers w
        WHERE w.id=json_extract(board_posts.metadata_json,'$.worker_id') AND w.status IN ('failed','quota_exhausted')
        AND NOT EXISTS (SELECT 1 FROM board_posts p WHERE p.task_id=board_posts.task_id AND p.round=board_posts.round
            AND p.seq>board_posts.seq AND p.kind IN ('escalation','verdict') AND json_extract(p.metadata_json,'$.worker_id')=w.id
            AND (p.kind='escalation' OR (p.author_id='lead' AND json_extract(p.metadata_json,'$.result')='discard'
                AND json_extract(p.metadata_json,'$.assignment_seq')>0)))))
    AND (kind!='monitor_ping' OR json_extract(metadata_json,'$.assignment_seq') IS NULL OR ` + idleNoticeCurrent + `)
    AND (kind!='submit' OR EXISTS(SELECT 1 FROM deliveries d WHERE d.task_id=board_posts.task_id AND d.seq=board_posts.seq AND d.status='pending'))
    AND (kind!='verdict' OR EXISTS(SELECT 1 FROM deliveries d WHERE d.task_id=board_posts.task_id AND d.verdict_seq=board_posts.seq AND d.status!='superseded'))
    AND (kind!='merge_paused' OR EXISTS(SELECT 1 FROM waiting_merges m WHERE m.task_id=board_posts.task_id AND m.worker_id=json_extract(metadata_json,'$.worker_id')
        AND m.updated_at=board_posts.created_at))`

func (s *Store) NextLeadPost(ctx context.Context, taskID string, round int, since int64) (protocol.BoardPost, error) {
	p, err := scanBoardPost(s.db.QueryRowContext(ctx, "SELECT "+boardPostColumns+actionable+" ORDER BY seq LIMIT 1", taskID, round, since))
	if errors.Is(err, sql.ErrNoRows) {
		return protocol.BoardPost{}, nil
	}
	return p, err
}

// LeadUpdates follows the same eligibility rules as wait, with a snapshot
// boundary and no cursor write. Fetch the tail on first use, pages thereafter.
func (s *Store) LeadUpdates(ctx context.Context, taskID string, round int, since, through int64, tail bool, limit int) ([]protocol.BoardPost, error) {
	order := "ASC"
	if tail {
		order = "DESC"
	}
	// Older daemons also posted whole-task silence pings without a
	// corresponding assignment. They cannot identify work for this view.
	query := "SELECT " + boardPostColumns + actionable + ` AND seq<=?
		AND (kind!='monitor_ping' OR json_extract(metadata_json,'$.assignment_seq') IS NOT NULL)
		ORDER BY seq ` + order + " LIMIT ?"
	return queryRows(ctx, s.db, scanBoardPost, query, taskID, round, since, through, limit)
}

// ClaimLeadPosts advances the selected cursors atomically. Overlapping waits
// must not both return a post or acknowledge a previous round after a reopen.
func (s *Store) ClaimLeadPosts(ctx context.Context, posts []protocol.BoardPost) ([]protocol.BoardPost, error) {
	var claimed []protocol.BoardPost
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		claimed = claimed[:0]
		for _, p := range posts {
			result, err := conn.ExecContext(ctx, "UPDATE tasks SET lead_wait_seq=? WHERE id=? AND round=? AND lead_wait_seq<?", p.Seq, p.TaskID, p.Round, p.Seq)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n > 0 {
				claimed = append(claimed, p)
			}
		}
		return nil
	})
	return claimed, err
}

func (s *Store) UnreadLeadCount(ctx context.Context, t protocol.Task) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, "SELECT count(*)"+actionable, t.ID, t.Round, t.LeadWaitSeq).Scan(&n)
	return n, err
}
