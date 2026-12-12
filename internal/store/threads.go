package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
)

// The normal board stays public unless the lead explicitly isolates the round.
// Apply the policy here so briefs, handoffs and workflow-generated posts cannot
// accidentally bypass it by skipping the ordinary post API.
func scopeWorkflowPost(ctx context.Context, conn *sql.Conn, p *protocol.BoardPost) error {
	var round int
	err := conn.QueryRowContext(ctx, `SELECT r.round FROM thread_rounds r JOIN tasks t ON t.id=r.task_id AND t.round=r.round
		WHERE t.id=? AND r.isolated=1`, p.TaskID).Scan(&round)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	p.Round = round
	p.Audience = []string{protocol.MemberLead}
	workers, err := listWorkers(ctx, conn, p.TaskID)
	if err != nil {
		return err
	}
	for _, w := range workers {
		if w.Round != round {
			continue
		}
		if w.Name == p.AuthorID && (p.Kind == protocol.PostProgress || p.Kind == protocol.PostReply) {
			for _, target := range p.Recipients {
				if target != protocol.MemberLead && target != protocol.MemberUser {
					return protocol.NewError(protocol.ErrForbidden, "ordinary worker updates in this isolated round go to lead; use a named thread to contact peers")
				}
			}
		}
		// A pass is routed to the lead, but the author still needs the
		// verdict on their own submission when rebuilding context.
		ownsVerdict := (p.Kind == protocol.PostVerifyPass || p.Kind == protocol.PostVerifyFail) && p.MetaString("target_worker_id") == w.ID
		if ownsVerdict || w.Name == p.AuthorID || slices.Contains(p.Recipients, w.Name) || slices.Contains(p.Recipients, protocol.MemberAll) {
			p.Audience = append(p.Audience, w.ID)
		}
	}
	return nil
}

// BoardQuery.Viewer is the actual worker ID, not a cursor/display name.
// A missing viewer is the foreground read-only view.
type BoardQuery struct {
	Viewer string
	Thread string
	Since  int64
	Limit  int
	Seqs   []int64
}

func (s *Store) VisibleBoard(ctx context.Context, taskID string, q BoardQuery) ([]protocol.BoardPost, error) {
	query := boardPostSelect + " WHERE task_id=? AND seq>?"
	args := []any{taskID, q.Since}
	if q.Viewer != "" && q.Viewer != protocol.MemberLead && q.Viewer != protocol.MemberUser {
		// Never fall back to an earlier public round while working in isolation.
		query += ` AND ((audience_json='null' AND NOT EXISTS (
			SELECT 1 FROM thread_rounds r JOIN tasks t ON t.id=r.task_id AND t.round=r.round
			WHERE t.id=? AND r.isolated=1)) OR EXISTS (SELECT 1 FROM json_each(audience_json) WHERE value=?))`
		args = append(args, taskID, q.Viewer)
	}
	if q.Thread != "" {
		query += " AND json_extract(message_json,'$.thread')=?"
		args = append(args, q.Thread)
	}
	if len(q.Seqs) != 0 {
		seqs, err := json.Marshal(q.Seqs)
		if err != nil {
			return nil, err
		}
		query += " AND seq IN (SELECT value FROM json_each(?))"
		args = append(args, string(seqs))
	}
	query += " ORDER BY seq"
	if q.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, q.Limit)
	}
	return queryRows(ctx, s.db, scanBoardPost, query, args...)
}

func (s *Store) memberBoard(ctx context.Context, taskID, name string, since int64) ([]protocol.BoardPost, error) {
	viewer := name
	if name != protocol.MemberLead && name != protocol.MemberUser {
		w, err := s.GetWorkerByName(ctx, taskID, name)
		if err == nil {
			viewer = w.ID
		} else if !protocol.IsCode(err, protocol.ErrNotFound) {
			return nil, err
		}
	}
	return s.VisibleBoard(ctx, taskID, BoardQuery{Viewer: viewer, Since: since})
}

type threadReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readThreads(ctx context.Context, db threadReader, taskID string) (protocol.ThreadResponse, error) {
	var out protocol.ThreadResponse
	var raw string
	err := db.QueryRowContext(ctx, `SELECT t.round, COALESCE(r.isolated,0), COALESCE(r.threads_json,'[]')
		FROM tasks t LEFT JOIN thread_rounds r ON t.id=r.task_id AND t.round=r.round WHERE t.id=?`, taskID).
		Scan(&out.Round, &out.Isolated, &raw)
	if err != nil {
		return out, mapNotFound(err, "task", taskID)
	}
	err = json.Unmarshal([]byte(raw), &out.Threads)
	return out, err
}

func (s *Store) Threads(ctx context.Context, taskID string) (protocol.ThreadResponse, error) {
	return readThreads(ctx, s.db, taskID)
}

// EditThreads serializes membership, first submissions and any derived releases
// in one write transaction. A rolled-back publication cannot open a barrier.
func (s *Store) EditThreads(ctx context.Context, taskID string, edit func(*protocol.ThreadResponse, []protocol.Worker, []protocol.BoardPost) error) (protocol.ThreadResponse, error) {
	var out protocol.ThreadResponse
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		if err := requireTaskOpen(ctx, conn, taskID); err != nil {
			return err
		}
		state, err := readThreads(ctx, conn, taskID)
		if err != nil {
			return err
		}
		workers, history, err := loadTaskBoard(ctx, conn, taskID)
		if err != nil {
			return err
		}
		if err := edit(&state, workers, history); err != nil {
			return err
		}
		raw, err := json.Marshal(state.Threads)
		if err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx, `INSERT INTO thread_rounds(task_id,round,isolated,threads_json) VALUES(?,?,?,?)
			ON CONFLICT(task_id,round) DO UPDATE SET isolated=excluded.isolated,threads_json=excluded.threads_json`,
			taskID, state.Round, state.Isolated, string(raw))
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		for i := range state.Posts {
			p := &state.Posts[i]
			if p.Audience == nil || p.Thread == "" {
				return fmt.Errorf("thread post lacks a delivery scope")
			}
			p.ID, p.TaskID, p.Round, p.CreatedAt = generateID("post"), taskID, state.Round, now
			if err := insertBoardPost(ctx, conn, *p); err != nil {
				return err
			}
		}
		if err := insertThreadActivity(ctx, conn, taskID, state.Audit); err != nil {
			return err
		}
		state.Audit = nil
		out = state
		return nil
	})
	return out, err
}

func insertThreadActivity(ctx context.Context, conn *sql.Conn, taskID string, activity []protocol.ThreadActivity) error {
	now := formatTime(time.Now().UTC())
	for _, a := range activity {
		if _, err := conn.ExecContext(ctx, `INSERT INTO thread_activity(task_id, round, thread, seq, source_seq, member, action, at)
			VALUES(?,?,?,?,?,?,?,?)`, taskID, a.Round, a.Thread, a.Seq, a.SourceSeq, a.Member, a.Action, now); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) RecordThreadAccess(ctx context.Context, taskID, member, action string, posts []protocol.BoardPost) error {
	var events []protocol.ThreadActivity
	for _, p := range posts {
		if p.Thread != "" {
			events = append(events, protocol.ThreadActivity{Round: p.Round, Thread: p.Thread, Member: member, Action: action, Seq: p.Seq})
		}
	}
	if len(events) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		return insertThreadActivity(ctx, conn, taskID, events)
	})
}

func (s *Store) ThreadAudit(ctx context.Context, taskID, name string) ([]protocol.ThreadActivity, error) {
	return queryRows(ctx, s.db, func(row scanner) (protocol.ThreadActivity, error) {
		var a protocol.ThreadActivity
		var at string
		if err := row.Scan(&a.Round, &a.Thread, &a.Seq, &a.SourceSeq, &a.Member, &a.Action, &at); err != nil {
			return a, err
		}
		var err error
		a.At, err = parseTime(at)
		return a, err
	}, `SELECT round,thread,seq,source_seq,member,action,at FROM thread_activity WHERE task_id=? AND (?='' OR thread=?) ORDER BY id`, taskID, name, name)
}
