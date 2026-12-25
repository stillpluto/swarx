package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
)

// BoardQuery filters board post reads with optional round-isolation enforcement.
// Viewer is the authenticated worker ID (empty or "lead"/"user" means foreground).
type BoardQuery struct {
	Viewer      string
	AddressedTo string
	Since       int64
	Limit       int
	Seqs        []int64
}

const boardPostColumns = `id, task_id, round, seq, author_id, kind, recipients_json, ref_sha, body, metadata_json, audience_json, created_at`
const boardPostSelect = "SELECT " + boardPostColumns + " FROM board_posts"

// --- Board Posts ---

func (s *Store) AppendRoundPost(ctx context.Context, post protocol.BoardPost, expectedRound int) (protocol.BoardPost, error) {
	var created protocol.BoardPost
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		round, err := requireTaskOpenRound(ctx, conn, post.TaskID)
		if err != nil {
			return err
		}
		if round != expectedRound {
			return protocol.Errorf(protocol.ErrConflict, "task %q moved from round %d to round %d", post.TaskID, expectedRound, round)
		}
		post.Round = round
		created, err = insertBoardPostTx(ctx, conn, post)
		return err
	})
	return created, err
}

// CompleteTask atomically checks materialized workers, assignments, and
// deliveries (never scanning the full board_posts history), appends the
// completion post, and marks the task completed.
func (s *Store) CompleteTask(
	ctx context.Context,
	post protocol.BoardPost,
	check func(round int, workers []protocol.Worker, assignments []protocol.Assignment, deliveries []protocol.Delivery) error,
	discard ...int64,
) ([]protocol.BoardPost, []protocol.Worker, error) {
	var created []protocol.BoardPost
	var workers []protocol.Worker
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		created = created[:0]
		round, err := requireTaskOpenRound(ctx, conn, post.TaskID)
		if err != nil {
			return err
		}
		var questions, merges bool
		if err := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1"+pendingQuestion+"), EXISTS(SELECT 1 FROM waiting_merges WHERE task_id=?)",
			post.TaskID, round, post.TaskID).Scan(&questions, &merges); err != nil {
			return err
		}
		if questions {
			return protocol.NewError(protocol.ErrConflict, "reply to outstanding questions before completion")
		}
		if merges {
			return protocol.NewError(protocol.ErrConflict, "resolve the paused merge before completion")
		}
		// Record each numbered withdrawal exactly like a stand-alone verdict.
		// A failed completion check rolls back both the verdicts and the posts.
		for _, seq := range discard {
			verdict, err := discardAssignmentTx(ctx, conn, post.TaskID, round, seq, 0, post.Body)
			if err != nil {
				return err
			}
			created = append(created, verdict)
		}
		workers, err = listWorkers(ctx, conn, post.TaskID)
		if err != nil {
			return err
		}
		assignments, err := listAssignments(ctx, conn, post.TaskID, round)
		if err != nil {
			return err
		}
		deliveries, err := listDeliveries(ctx, conn, post.TaskID, round)
		if err != nil {
			return err
		}
		if post.Round != 0 && post.Round != round {
			return protocol.NewError(protocol.ErrConflict, "round changed before completion")
		}
		if check == nil && len(assignments) != 0 {
			return protocol.NewError(protocol.ErrConflict, "assigned work requires a completion check")
		}
		if check != nil {
			if err := check(round, workers, assignments, deliveries); err != nil {
				return err
			}
		}
		// The completion check has ruled out missing or mandatory verdicts.
		// Preserve undecided results explicitly, without inventing a verdict.
		if slices.ContainsFunc(deliveries, func(d protocol.Delivery) bool { return d.Status == protocol.DeliveryPending }) {
			if _, err := conn.ExecContext(ctx, "UPDATE deliveries SET status='unverified' WHERE task_id=? AND round=? AND status='pending'", post.TaskID, round); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, "UPDATE assignments SET status='unverified' WHERE task_id=? AND round=? AND status='pending'", post.TaskID, round); err != nil {
				return err
			}
		}
		post.Round = round
		inserted, err := insertBoardPostTx(ctx, conn, post)
		if err != nil {
			return err
		}
		if err := execExisting(ctx, conn, "task", post.TaskID,
			"UPDATE tasks SET status = ?, updated_at = ? WHERE id = ?",
			string(protocol.TaskCompleted), formatTime(time.Now().UTC()), post.TaskID,
		); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "UPDATE workers SET status='stopped' WHERE task_id=? AND round=? AND status IN ('idle','starting','running','waiting_clarification')", post.TaskID, round); err != nil {
			return err
		}
		created = append(created, inserted)
		return nil
	})
	return created, workers, err
}

func insertBoardPostTx(ctx context.Context, conn *sql.Conn, post protocol.BoardPost) (protocol.BoardPost, error) {
	if err := requireNonEmpty(post.TaskID, "board post task_id is required"); err != nil {
		return protocol.BoardPost{}, err
	}
	if err := requireNonEmpty(post.AuthorID, "board post author_id is required"); err != nil {
		return protocol.BoardPost{}, err
	}
	if err := defaultEnum(&post.Kind, protocol.PostProgress, "board post kind"); err != nil {
		return protocol.BoardPost{}, err
	}

	var round int
	var isolated bool
	if err := conn.QueryRowContext(ctx, "SELECT round, isolated FROM tasks WHERE id = ?", post.TaskID).Scan(&round, &isolated); err != nil {
		return protocol.BoardPost{}, mapNotFound(err, "task", post.TaskID)
	}
	round = max(round, 1)
	if post.Round <= 0 {
		post.Round = round
	}

	if post.Round != round {
		return protocol.BoardPost{}, protocol.NewError(protocol.ErrConflict, "post belongs to a different round")
	}
	if isolated {
		if err := computeIsolatedAudience(ctx, conn, &post, round); err != nil {
			return protocol.BoardPost{}, err
		}
	}

	var maxSeq int64
	if err := conn.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq), 0) FROM board_posts WHERE task_id = ?", post.TaskID).Scan(&maxSeq); err != nil {
		return protocol.BoardPost{}, err
	}
	post.Seq = maxSeq + 1
	if post.ID == "" {
		post.ID = generateID("post")
	}
	if post.CreatedAt.IsZero() {
		post.CreatedAt = time.Now().UTC()
	}

	recJSON := encodeStringSlice(post.Recipients)
	metaJSON := "{}"
	if len(post.Metadata) > 0 {
		b, err := json.Marshal(post.Metadata)
		if err != nil {
			return protocol.BoardPost{}, fmt.Errorf("marshal board post metadata: %w", err)
		}
		metaJSON = string(b)
	}
	audJSON := "null"
	if post.Audience != nil {
		b, err := json.Marshal(post.Audience)
		if err != nil {
			return protocol.BoardPost{}, fmt.Errorf("marshal board post audience: %w", err)
		}
		audJSON = string(b)
	}

	_, err := conn.ExecContext(ctx,
		`INSERT INTO board_posts(`+boardPostColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		post.ID, post.TaskID, post.Round, post.Seq, post.AuthorID, string(post.Kind),
		recJSON, post.RefSHA, post.Body, metaJSON, audJSON, formatTime(post.CreatedAt),
	)
	if err != nil {
		return protocol.BoardPost{}, err
	}
	if post.Kind != protocol.PostMonitorPing {
		if _, err := conn.ExecContext(ctx, `UPDATE tasks SET updated_at = ? WHERE id = ?`, formatTime(post.CreatedAt), post.TaskID); err != nil {
			return protocol.BoardPost{}, err
		}
	}
	return post, nil
}

// computeIsolatedAudience enforces round-level board isolation: ordinary peers
// cannot read or forward each other's messages. Members only see their own
// posts, posts addressed to them, paired deliveries, and verdicts on their own
// deliveries. Lead always has full visibility.
func computeIsolatedAudience(ctx context.Context, conn *sql.Conn, p *protocol.BoardPost, round int) error {
	p.Audience = []string{protocol.MemberLead}
	workers, err := listWorkers(ctx, conn, p.TaskID)
	if err != nil {
		return err
	}
	for _, w := range workers {
		if w.Round != round {
			continue
		}
		if (w.Name == p.AuthorID || w.ID == p.AuthorID) && (p.Kind == protocol.PostProgress || p.Kind == protocol.PostReply) {
			for _, target := range p.Recipients {
				if target != protocol.MemberLead && target != protocol.MemberUser {
					return protocol.NewError(protocol.ErrForbidden, "in an isolated round, ordinary worker messages can only target lead")
				}
			}
		}
		ownsVerdict := p.Kind == protocol.PostVerdict && slices.Contains(p.MetaStrings("target_worker_ids"), w.ID)
		addressed := slices.Contains(p.Recipients, w.Name) || slices.Contains(p.Recipients, w.ID) || slices.Contains(p.Recipients, protocol.MemberAll)
		if ownsVerdict || w.Name == p.AuthorID || w.ID == p.AuthorID || addressed {
			p.Audience = append(p.Audience, w.ID)
		}
	}
	return nil
}

func (s *Store) VisibleBoard(ctx context.Context, taskID string, q BoardQuery) ([]protocol.BoardPost, error) {
	query := boardPostSelect + " WHERE task_id = ? AND seq > ?"
	args := []any{taskID, q.Since}
	if len(q.Seqs) == 0 || q.Viewer != "" && q.Viewer != protocol.MemberLead && q.Viewer != protocol.MemberUser {
		query += " AND round=(SELECT round FROM tasks WHERE id=board_posts.task_id)"
	}
	if q.Viewer != "" && q.Viewer != protocol.MemberLead && q.Viewer != protocol.MemberUser {
		query += ` AND EXISTS (SELECT 1 FROM workers w WHERE w.id=? AND w.task_id=board_posts.task_id AND w.round=board_posts.round)
            AND (audience_json='null' OR EXISTS (SELECT 1 FROM json_each(audience_json) WHERE value=?))`
		args = append(args, q.Viewer, q.Viewer)
	}
	if q.AddressedTo != "" {
		// A failed turn may never have advanced its cursor. Keep retired
		// instructions on the board without replaying them as new work.
		query += ` AND author_id!=? AND EXISTS (SELECT 1 FROM json_each(recipients_json) WHERE value IN (?, 'all'))
			AND (kind NOT IN ('assignment','revision') OR NOT EXISTS (
				SELECT 1 FROM assignments a WHERE a.task_id=board_posts.task_id AND a.status='discard'
				AND a.seq=CASE board_posts.kind WHEN 'assignment' THEN board_posts.seq ELSE json_extract(board_posts.metadata_json,'$.assignment_seq') END))`
		args = append(args, q.AddressedTo, q.AddressedTo)
	}
	if len(q.Seqs) != 0 {
		raw, err := json.Marshal(q.Seqs)
		if err != nil {
			return nil, err
		}
		query += " AND seq IN (SELECT value FROM json_each(?))"
		args = append(args, string(raw))
	}
	query += " ORDER BY seq ASC"
	if q.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, q.Limit)
	}
	return queryRows(ctx, s.db, scanBoardPost, query, args...)
}

func (s *Store) LatestBoardSeq(ctx context.Context, taskID string) (int64, error) {
	var seq int64
	if err := s.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq), 0) FROM board_posts WHERE task_id = ?", taskID).Scan(&seq); err != nil {
		return 0, err
	}
	return seq, nil
}

func scanBoardPost(sc scanner) (protocol.BoardPost, error) {
	var p protocol.BoardPost
	var recRaw, metaRaw, audRaw, createdRaw string
	if err := sc.Scan(
		&p.ID, &p.TaskID, &p.Round, &p.Seq, &p.AuthorID, &p.Kind,
		&recRaw, &p.RefSHA, &p.Body, &metaRaw, &audRaw, &createdRaw,
	); err != nil {
		return protocol.BoardPost{}, err
	}
	var err error
	if p.Recipients, err = unmarshalStringSlice(recRaw); err != nil {
		return protocol.BoardPost{}, err
	}
	if metaRaw != "" && metaRaw != "{}" {
		if err := json.Unmarshal([]byte(metaRaw), &p.Metadata); err != nil {
			return protocol.BoardPost{}, fmt.Errorf("unmarshal board post metadata: %w", err)
		}
	}
	if audRaw != "" && audRaw != "null" {
		if err := json.Unmarshal([]byte(audRaw), &p.Audience); err != nil {
			return protocol.BoardPost{}, fmt.Errorf("unmarshal board post audience: %w", err)
		}
	}
	if p.CreatedAt, err = parseTime(createdRaw); err != nil {
		return protocol.BoardPost{}, err
	}
	return p, nil
}

// --- Materialized Assignments & Deliveries ---

const assignmentColumns = `task_id, seq, round, worker_id, worker_name, type, verifier_id, version_kind, version_ref, body, covered_submits_json, latest_submit_seq, status, created_at, updated_at`
const assignmentSelect = "SELECT " + assignmentColumns + " FROM assignments"

func insertAssignmentTx(ctx context.Context, conn *sql.Conn, a protocol.Assignment) error {
	covered, _ := json.Marshal(a.CoveredSubmits)
	_, err := conn.ExecContext(ctx,
		`INSERT INTO assignments(`+assignmentColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.TaskID, a.Seq, a.Round, a.WorkerID, a.WorkerName, string(a.Type), a.VerifierID,
		string(a.VersionKind), a.VersionRef, a.Body, string(covered), a.LatestSubmit, string(a.Status),
		formatTime(a.CreatedAt), formatTime(a.UpdatedAt),
	)
	return err
}

func (s *Store) GetAssignment(ctx context.Context, taskID string, seq int64) (protocol.Assignment, error) {
	row := s.db.QueryRowContext(ctx, assignmentSelect+" WHERE task_id = ? AND seq = ?", taskID, seq)
	return scanExisting(row, scanAssignment, "assignment", fmt.Sprintf("%s#%d", taskID, seq))
}

func (s *Store) ListAssignments(ctx context.Context, taskID string, round int) ([]protocol.Assignment, error) {
	return listAssignments(ctx, s.db, taskID, round)
}

func listAssignments(ctx context.Context, db rowQuerier, taskID string, round int) ([]protocol.Assignment, error) {
	if round > 0 {
		return queryRows(ctx, db, scanAssignment, assignmentSelect+" WHERE task_id = ? AND round = ? ORDER BY seq ASC", taskID, round)
	}
	return queryRows(ctx, db, scanAssignment, assignmentSelect+" WHERE task_id = ? ORDER BY seq ASC", taskID)
}

func scanAssignment(sc scanner) (protocol.Assignment, error) {
	var a protocol.Assignment
	var covered string
	var createdRaw, updatedRaw string
	if err := sc.Scan(
		&a.TaskID, &a.Seq, &a.Round, &a.WorkerID, &a.WorkerName, &a.Type, &a.VerifierID,
		&a.VersionKind, &a.VersionRef, &a.Body, &covered, &a.LatestSubmit, &a.Status, &createdRaw, &updatedRaw,
	); err != nil {
		return protocol.Assignment{}, err
	}
	var err error
	if err := json.Unmarshal([]byte(covered), &a.CoveredSubmits); err != nil {
		return protocol.Assignment{}, err
	}
	if a.CreatedAt, err = parseTime(createdRaw); err != nil {
		return protocol.Assignment{}, err
	}
	if a.UpdatedAt, err = parseTime(updatedRaw); err != nil {
		return protocol.Assignment{}, err
	}
	return a, nil
}

const deliveryColumns = `task_id, seq, round, assignment_seq, assignment_type, author_id, author_name, verifier_id, verifier_name,
	worktree_scope, worktree_path, branch_name, version_kind, version_ref, summary, status, verdict_seq, verdict_by, verdict_note, verified_ref, created_at, updated_at`

// The warning records a fact at submission time. Never inspect the live
// checkout when reading a delivery, including after a restart.
const deliverySelect = "SELECT " + deliveryColumns + `,
	CASE WHEN version_kind='tree' AND worktree_scope='shared' THEN COALESCE((
		SELECT json_extract(p.metadata_json,'$.workspace_warning') FROM board_posts p
		WHERE p.task_id=deliveries.task_id AND p.seq=deliveries.seq
	),'') ELSE '' END FROM deliveries`

func insertDeliveryTx(ctx context.Context, conn *sql.Conn, d protocol.Delivery) error {
	_, err := conn.ExecContext(ctx,
		`INSERT INTO deliveries(`+deliveryColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.TaskID, d.Seq, d.Round, d.AssignmentSeq, string(d.AssignmentType), d.AuthorID, d.AuthorName, d.VerifierID, d.VerifierName,
		string(d.WorktreeScope), d.WorktreePath, d.BranchName, string(d.VersionKind), d.VersionRef, d.Summary, string(d.Status),
		d.VerdictSeq, d.VerdictBy, d.VerdictNote, d.VerifiedRef, formatTime(d.CreatedAt), formatTime(d.UpdatedAt),
	)
	return err
}

func (s *Store) GetDelivery(ctx context.Context, taskID string, seq int64) (protocol.Delivery, error) {
	row := s.db.QueryRowContext(ctx, deliverySelect+" WHERE task_id = ? AND seq = ?", taskID, seq)
	return scanExisting(row, scanDelivery, "delivery", fmt.Sprintf("%s#%d", taskID, seq))
}

func getDeliveryTx(ctx context.Context, conn *sql.Conn, taskID string, seq int64) (protocol.Delivery, error) {
	row := conn.QueryRowContext(ctx, deliverySelect+" WHERE task_id = ? AND seq = ?", taskID, seq)
	return scanExisting(row, scanDelivery, "delivery", fmt.Sprintf("%s#%d", taskID, seq))
}

func (s *Store) ListDeliveries(ctx context.Context, taskID string, round int) ([]protocol.Delivery, error) {
	return listDeliveries(ctx, s.db, taskID, round)
}

func listDeliveries(ctx context.Context, db rowQuerier, taskID string, round int) ([]protocol.Delivery, error) {
	if round > 0 {
		return queryRows(ctx, db, scanDelivery, deliverySelect+" WHERE task_id = ? AND round = ? ORDER BY seq ASC", taskID, round)
	}
	return queryRows(ctx, db, scanDelivery, deliverySelect+" WHERE task_id = ? ORDER BY seq ASC", taskID)
}

func scanDelivery(sc scanner) (protocol.Delivery, error) {
	var d protocol.Delivery
	var createdRaw, updatedRaw string
	if err := sc.Scan(
		&d.TaskID, &d.Seq, &d.Round, &d.AssignmentSeq, &d.AssignmentType, &d.AuthorID, &d.AuthorName, &d.VerifierID, &d.VerifierName,
		&d.WorktreeScope, &d.WorktreePath, &d.BranchName, &d.VersionKind, &d.VersionRef, &d.Summary, &d.Status,
		&d.VerdictSeq, &d.VerdictBy, &d.VerdictNote, &d.VerifiedRef, &createdRaw, &updatedRaw, &d.WorkspaceWarning,
	); err != nil {
		return protocol.Delivery{}, err
	}
	var err error
	if d.CreatedAt, err = parseTime(createdRaw); err != nil {
		return protocol.Delivery{}, err
	}
	if d.UpdatedAt, err = parseTime(updatedRaw); err != nil {
		return protocol.Delivery{}, err
	}
	return d, nil
}

// --- Member Cursors ---

func (s *Store) GetMemberCursor(ctx context.Context, taskID, memberID string) (protocol.MemberCursor, error) {
	row := s.db.QueryRowContext(ctx,
		"SELECT task_id, member_id, last_read_seq, last_processed_seq, updated_at FROM member_cursors WHERE task_id = ? AND member_id = ?",
		taskID, memberID,
	)
	c, err := scanMemberCursor(row)
	if errors.Is(err, sql.ErrNoRows) {
		return protocol.MemberCursor{TaskID: taskID, MemberID: memberID}, nil
	}
	return c, err
}

func (s *Store) ListMemberCursors(ctx context.Context, taskID string) ([]protocol.MemberCursor, error) {
	return queryRows(ctx, s.db, scanMemberCursor,
		"SELECT task_id, member_id, last_read_seq, last_processed_seq, updated_at FROM member_cursors WHERE task_id = ? AND member_id IN (SELECT w.id FROM workers w JOIN tasks t ON t.id=w.task_id AND w.round=t.round WHERE w.task_id=member_cursors.task_id) ORDER BY member_id ASC",
		taskID,
	)
}

func (s *Store) MarkRead(ctx context.Context, taskID, memberID string, seq int64) (protocol.MemberCursor, error) {
	return s.advanceCursor(ctx, taskID, memberID, seq, 0)
}

func (s *Store) MarkProcessed(ctx context.Context, taskID, memberID string, seq int64) (protocol.MemberCursor, error) {
	return s.advanceCursor(ctx, taskID, memberID, seq, seq)
}

func (s *Store) advanceCursor(ctx context.Context, taskID, memberID string, readSeq, processedSeq int64) (protocol.MemberCursor, error) {
	if err := requireNonEmpty(taskID, "cursor task_id is required"); err != nil {
		return protocol.MemberCursor{}, err
	}
	if err := requireNonEmpty(memberID, "cursor member_id is required"); err != nil {
		return protocol.MemberCursor{}, err
	}
	now := time.Now().UTC()
	err := s.execWrite(ctx, `
INSERT INTO member_cursors(task_id, member_id, last_read_seq, last_processed_seq, updated_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(task_id, member_id) DO UPDATE SET
	last_read_seq      = MAX(member_cursors.last_read_seq, excluded.last_read_seq),
	last_processed_seq = MAX(member_cursors.last_processed_seq, excluded.last_processed_seq),
	updated_at         = excluded.updated_at`,
		taskID, memberID, readSeq, processedSeq, formatTime(now),
	)
	if err != nil {
		return protocol.MemberCursor{}, err
	}
	return s.GetMemberCursor(ctx, taskID, memberID)
}

func (s *Store) ListUnprocessedAddressedPosts(ctx context.Context, taskID, workerID string) ([]protocol.BoardPost, error) {
	worker, err := s.GetWorker(ctx, workerID)
	if err != nil {
		return nil, err
	}
	cur, err := s.GetMemberCursor(ctx, taskID, workerID)
	if err != nil {
		return nil, err
	}
	return s.VisibleBoard(ctx, taskID, BoardQuery{Viewer: workerID, Since: cur.LastProcessedSeq, AddressedTo: worker.Name})
}

// IsAddressedTo reports whether recipients includes memberID or the broadcast alias "all".
func IsAddressedTo(recipients []string, memberID string) bool {
	want := strings.TrimSpace(memberID)
	for _, r := range recipients {
		r = strings.TrimSpace(r)
		if r == want || r == protocol.MemberAll {
			return true
		}
	}
	return false
}

func scanMemberCursor(sc scanner) (protocol.MemberCursor, error) {
	var c protocol.MemberCursor
	var updatedRaw string
	if err := sc.Scan(&c.TaskID, &c.MemberID, &c.LastReadSeq, &c.LastProcessedSeq, &updatedRaw); err != nil {
		return protocol.MemberCursor{}, err
	}
	var err error
	c.UpdatedAt, err = parseTime(updatedRaw)
	return c, err
}

// --- Waiting Merges ---

// RecordMergeResult persists a pause and its actionable event together.
func (s *Store) RecordMergeResult(ctx context.Context, worker protocol.Worker, info *protocol.MergeConflictInfo) (protocol.BoardPost, error) {
	var post protocol.BoardPost
	taskID := worker.TaskID
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		status, round, err := taskStatusAndRound(ctx, conn, taskID)
		if err != nil {
			return err
		}
		if worker.Round != round {
			return protocol.NewError(protocol.ErrConflict, "merge worker belongs to another round")
		}
		if status.Terminal() || status == protocol.TaskArchived {
			return protocol.Errorf(protocol.ErrConflict, "cannot record merge for %s task", status)
		}
		if info == nil {
			if err := deleteWaitingMergeTx(ctx, conn, taskID, worker.ID); err != nil {
				return err
			}
		} else {
			post, err = insertBoardPostTx(ctx, conn, protocol.BoardPost{TaskID: taskID, AuthorID: protocol.MemberMonitor,
				Kind: protocol.PostMergePaused, Recipients: []string{protocol.MemberLead}, Body: info.Message, RefSHA: worker.VerifiedSHA,
				Metadata: map[string]any{"worker_id": worker.ID, "worker_name": worker.Name, "branch_name": worker.BranchName, "base_sha": worker.BaseSHA, "reason": info.Reason, "conflicted_files": info.ConflictedFiles}})
			if err != nil {
				return err
			}
			_, err = conn.ExecContext(ctx, `
INSERT INTO waiting_merges(task_id, worker_id, worker_name, branch_name, base_sha, head_sha, reason, conflicted_json, message, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(task_id, worker_id) DO UPDATE SET
	worker_name     = excluded.worker_name,
	branch_name     = excluded.branch_name,
	base_sha        = excluded.base_sha,
	head_sha        = excluded.head_sha,
	reason          = excluded.reason,
	conflicted_json = excluded.conflicted_json,
	message         = excluded.message,
	updated_at      = excluded.updated_at`,
				taskID, info.WorkerID, info.WorkerName, info.BranchName, info.BaseSHA, info.HeadSHA,
				info.Reason, encodeStringSlice(info.ConflictedFiles), info.Message, formatTime(post.CreatedAt),
			)
			if err != nil {
				return err
			}
		}
		return syncTaskStatus(ctx, conn, taskID)
	})
	return post, err
}

func deleteWaitingMergeTx(ctx context.Context, conn *sql.Conn, taskID, workerID string) error {
	_, err := conn.ExecContext(ctx, "DELETE FROM waiting_merges WHERE task_id = ? AND worker_id = ?", taskID, workerID)
	return err
}

func (s *Store) ListWaitingMerges(ctx context.Context, taskID string) ([]protocol.MergeConflictInfo, error) {
	return queryRows(ctx, s.db, func(sc scanner) (protocol.MergeConflictInfo, error) {
		var m protocol.MergeConflictInfo
		var conflictedRaw string
		if err := sc.Scan(&m.WorkerID, &m.WorkerName, &m.BranchName, &m.BaseSHA, &m.HeadSHA, &m.Reason, &conflictedRaw, &m.Message); err != nil {
			return protocol.MergeConflictInfo{}, err
		}
		var err error
		m.ConflictedFiles, err = unmarshalStringSlice(conflictedRaw)
		return m, err
	},
		"SELECT worker_id, worker_name, branch_name, base_sha, head_sha, reason, conflicted_json, message FROM waiting_merges WHERE task_id = ? ORDER BY updated_at ASC",
		taskID,
	)
}
