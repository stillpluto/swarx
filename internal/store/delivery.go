package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/stillpluto/swarx/internal/protocol"
)

// All Git operations happen before entering these transactions. Check the
// current round and delivery identities again under the SQLite writer lock.
func (s *Store) AppendAssignment(ctx context.Context, post protocol.BoardPost, a protocol.Assignment) (protocol.BoardPost, protocol.Assignment, error) {
	var inserted protocol.BoardPost
	var created protocol.Assignment
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		var err error
		inserted, created, err = appendAssignmentTx(ctx, conn, post, a)
		return err
	})
	return inserted, created, err
}

func appendAssignmentTx(ctx context.Context, conn *sql.Conn, post protocol.BoardPost, a protocol.Assignment) (protocol.BoardPost, protocol.Assignment, error) {
	round, err := requireTaskOpenRound(ctx, conn, post.TaskID)
	if err != nil {
		return post, a, err
	}
	if !a.Type.Valid() || post.Kind != protocol.PostAssignment || post.AuthorID != protocol.MemberLead {
		return post, a, protocol.NewError(protocol.ErrInvalidArgument, "a lead assignment requires an assignment type")
	}
	var name string
	err = conn.QueryRowContext(ctx, "SELECT name FROM workers WHERE task_id=? AND round=? AND id=?", post.TaskID, round, a.WorkerID).Scan(&name)
	if err != nil {
		return post, a, mapNotFound(err, "current worker", a.WorkerID)
	}
	if a.Type == protocol.AssignmentImplementation {
		if err := checkWriterSlot(ctx, conn, a.WorkerID, true); err != nil {
			return post, a, err
		}
	}
	post.Recipients = []string{name}
	var branchAuthor string
	for _, seq := range a.CoveredSubmits {
		d, err := currentDelivery(ctx, conn, post.TaskID, round, seq)
		if err != nil {
			return post, a, err
		}
		if d.VersionKind != a.VersionKind || d.AssignmentType != protocol.AssignmentImplementation || d.AuthorID == a.WorkerID ||
			d.Status == protocol.DeliveryDiscard || d.Status == protocol.DeliveryFail {
			return post, a, protocol.Errorf(protocol.ErrConflict, "delivery #%d is not available for combined verification", seq)
		}
		// An isolated checkout belongs to one worker instance for the round.
		if d.VersionKind == protocol.VersionCommit {
			if branchAuthor != "" && d.AuthorID != branchAuthor {
				return post, a, protocol.NewError(protocol.ErrConflict, "combined verification requires one isolated branch")
			}
			branchAuthor = d.AuthorID
		}
	}
	p, err := insertBoardPostTx(ctx, conn, post)
	if err != nil {
		return post, a, err
	}
	a.TaskID, a.Seq, a.Round, a.WorkerName, a.Body = p.TaskID, p.Seq, p.Round, name, p.Body
	a.Status, a.CreatedAt, a.UpdatedAt = protocol.DeliveryPending, p.CreatedAt, p.CreatedAt
	if len(a.CoveredSubmits) > 0 {
		// A newly dispatched check replaces an earlier check of this set.
		if err := supersedeReviews(ctx, conn, a.TaskID, round, a.CoveredSubmits, formatTime(p.CreatedAt)); err != nil {
			return post, a, err
		}
	}
	return p, a, insertAssignmentTx(ctx, conn, a)
}

func supersedeReviews(ctx context.Context, conn *sql.Conn, task string, round int, seqs []int64, now string) error {
	for _, seq := range seqs {
		if seq <= 0 {
			continue
		}
		if _, err := conn.ExecContext(ctx, `UPDATE assignments SET status='superseded',updated_at=?
          WHERE task_id=? AND round=? AND status='pending' AND type='review' AND
          EXISTS(SELECT 1 FROM json_each(covered_submits_json) WHERE value=?)`, now, task, round, seq); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) AppendDelivery(ctx context.Context, post protocol.BoardPost, d protocol.Delivery, expectedLatest int64) (protocol.BoardPost, protocol.Delivery, error) {
	var inserted protocol.BoardPost
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		round, err := requireTaskOpenRound(ctx, conn, post.TaskID)
		if err != nil {
			return err
		}
		if d.AssignmentSeq <= 0 {
			return protocol.NewError(protocol.ErrInvalidArgument, "a numbered assignment is required")
		}
		a, err := scanAssignment(conn.QueryRowContext(ctx, assignmentSelect+" WHERE task_id=? AND seq=?", post.TaskID, d.AssignmentSeq))
		if err != nil {
			return mapNotFound(err, "assignment", fmt.Sprint(d.AssignmentSeq))
		}
		if a.Round != round || a.WorkerID != d.AuthorID || a.Type != d.AssignmentType || len(a.CoveredSubmits) != 0 ||
			a.LatestSubmit != expectedLatest || a.Status == protocol.DeliveryDiscard || a.Status == protocol.DeliverySuperseded ||
			(a.VerifierID != "" && a.VerifierID != d.VerifierID) {
			return protocol.Errorf(protocol.ErrConflict, "assignment #%d changed or is not open for this author", a.Seq)
		}
		inserted, err = insertBoardPostTx(ctx, conn, post)
		if err != nil {
			return err
		}
		d.TaskID, d.Round, d.Seq = post.TaskID, round, inserted.Seq
		d.Status, d.CreatedAt, d.UpdatedAt = protocol.DeliveryPending, inserted.CreatedAt, inserted.CreatedAt
		now := formatTime(inserted.CreatedAt)
		if a.LatestSubmit != 0 {
			if err := execExisting(ctx, conn, "delivery", fmt.Sprint(a.LatestSubmit),
				"UPDATE deliveries SET status='superseded',updated_at=? WHERE task_id=? AND seq=?", now, d.TaskID, a.LatestSubmit); err != nil {
				return err
			}
			if err := supersedeReviews(ctx, conn, d.TaskID, round, []int64{a.LatestSubmit}, now); err != nil {
				return err
			}
		}
		if err := insertDeliveryTx(ctx, conn, d); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "UPDATE assignments SET latest_submit_seq=?,status='pending',updated_at=? WHERE task_id=? AND seq=?", d.Seq, now, d.TaskID, a.Seq); err != nil {
			return err
		}
		if d.AssignmentType == protocol.AssignmentImplementation {
			if err := execExisting(ctx, conn, "worker", d.AuthorID, "UPDATE workers SET head_sha=?,verified_sha='',updated_at=? WHERE id=?", d.VersionRef, now, d.AuthorID); err != nil {
				return err
			}
			if err := deleteWaitingMergeTx(ctx, conn, d.TaskID, d.AuthorID); err != nil {
				return err
			}
		}
		return syncTaskStatus(ctx, conn, d.TaskID)
	})
	return inserted, d, err
}

func currentDelivery(ctx context.Context, conn *sql.Conn, task string, round int, seq int64) (protocol.Delivery, error) {
	d, err := getDeliveryTx(ctx, conn, task, seq)
	if err != nil {
		return d, err
	}
	var latest int64
	if err := conn.QueryRowContext(ctx, "SELECT latest_submit_seq FROM assignments WHERE task_id=? AND seq=?", task, d.AssignmentSeq).Scan(&latest); err != nil {
		return d, err
	}
	if d.Round != round || d.Status == protocol.DeliverySuperseded || latest != seq {
		return d, protocol.Errorf(protocol.ErrConflict, "delivery #%d is no longer current", seq)
	}
	return d, nil
}

// AppendVerdict consumes the exact deliveries inspected by the caller.
// The review assignment, delivery rows, author counters and notification are
// committed together. Replaying an old decision cannot change a newer one.
func (s *Store) AppendVerdict(ctx context.Context, post protocol.BoardPost, expected []protocol.Delivery, result protocol.VerdictResult, actorID string, reviewSeq int64) (protocol.BoardPost, []protocol.Delivery, int, error) {
	if !result.Valid() || len(expected) == 0 {
		return protocol.BoardPost{}, nil, 0, protocol.NewError(protocol.ErrInvalidArgument, "a verdict requires a valid result and deliveries")
	}
	var inserted protocol.BoardPost
	var targets []protocol.Delivery
	var rework int
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		round, err := requireTaskOpenRound(ctx, conn, post.TaskID)
		if err != nil {
			return err
		}
		targets = make([]protocol.Delivery, 0, len(expected))
		seqs := make([]int64, 0, len(expected))
		rework = 0
		for _, want := range expected {
			d, err := currentDelivery(ctx, conn, post.TaskID, round, want.Seq)
			if err != nil {
				return err
			}
			if d != want || slices.Contains(seqs, d.Seq) || d.Status == protocol.DeliveryDiscard ||
				(d.Status != protocol.DeliveryPending && result != protocol.VerdictDiscard && !(reviewSeq > 0 && d.Status == protocol.DeliveryPass)) {
				return protocol.Errorf(protocol.ErrConflict, "delivery #%d is stale or already decided", d.Seq)
			}
			targets = append(targets, d)
			seqs = append(seqs, d.Seq)
		}
		if reviewSeq != 0 {
			review, err := scanAssignment(conn.QueryRowContext(ctx, assignmentSelect+" WHERE task_id=? AND seq=?", post.TaskID, reviewSeq))
			if err != nil {
				return mapNotFound(err, "review", fmt.Sprint(reviewSeq))
			}
			if review.Round != round || review.WorkerID != actorID || review.Status != protocol.DeliveryPending ||
				!slices.Equal(review.CoveredSubmits, seqs) || review.VersionRef != post.RefSHA {
				return protocol.NewError(protocol.ErrConflict, "the combined review has been replaced")
			}
		}
		inserted, err = insertBoardPostTx(ctx, conn, post)
		if err != nil {
			return err
		}
		now := formatTime(inserted.CreatedAt)
		if reviewSeq != 0 {
			if _, err := conn.ExecContext(ctx, "UPDATE assignments SET status='pass',updated_at=? WHERE task_id=? AND seq=?", now, post.TaskID, reviewSeq); err != nil {
				return err
			}
		}
		if err := supersedeReviews(ctx, conn, post.TaskID, round, seqs, now); err != nil {
			return err
		}
		// A paired verifier completes its initial standing instruction by
		// issuing a verdict. It need not file a second report about the check.
		if actorID != protocol.MemberLead {
			if _, err := conn.ExecContext(ctx, `UPDATE assignments SET status='pass',updated_at=?
            WHERE task_id=? AND round=? AND worker_id=? AND type='review' AND status='pending' AND latest_submit_seq=0
            AND seq=(SELECT min(seq) FROM assignments WHERE task_id=? AND round=? AND worker_id=?)`, now, post.TaskID, round, actorID, post.TaskID, round, actorID); err != nil {
				return err
			}
		}
		authors := make(map[string]bool)
		for i := range targets {
			d := &targets[i]
			d.Status, d.VerdictSeq, d.VerdictBy, d.VerdictNote, d.UpdatedAt = protocol.DeliveryStatus(result), inserted.Seq, actorID, post.Body, inserted.CreatedAt
			d.VerifiedRef = ""
			if result == protocol.VerdictPass {
				d.VerifiedRef = post.RefSHA
			}
			if _, err := conn.ExecContext(ctx, `UPDATE deliveries SET status=?,verdict_seq=?,verdict_by=?,verdict_note=?,verified_ref=?,updated_at=? WHERE task_id=? AND seq=?`, d.Status, d.VerdictSeq, actorID, post.Body, d.VerifiedRef, now, d.TaskID, d.Seq); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, "UPDATE assignments SET status=?,updated_at=? WHERE task_id=? AND seq=?", d.Status, now, d.TaskID, d.AssignmentSeq); err != nil {
				return err
			}
			authors[d.AuthorID] = authors[d.AuthorID] || d.AssignmentType == protocol.AssignmentImplementation
		}
		// One failed group counts once per author. Recompute the mergeable
		// SHA from the latest code delivery, independent of report order.
		for author, code := range authors {
			var count int
			err = conn.QueryRowContext(ctx, `UPDATE workers SET
                rework_count=CASE WHEN ?='fail' THEN rework_count+1 ELSE 0 END,
                verified_sha=coalesce((SELECT verified_ref FROM deliveries WHERE task_id=? AND round=? AND author_id=?
                    AND version_kind='commit' ORDER BY seq DESC LIMIT 1),''),
                updated_at=? WHERE id=? RETURNING rework_count`, result, post.TaskID, round, author, now, author).Scan(&count)
			if err != nil {
				return err
			}
			rework = max(rework, count)
			if code {
				if _, err := conn.ExecContext(ctx, `DELETE FROM waiting_merges WHERE task_id=? AND worker_id=? AND
                    NOT EXISTS(SELECT 1 FROM workers WHERE id=? AND verified_sha!='' AND verified_sha=waiting_merges.head_sha)`, post.TaskID, author, author); err != nil {
					return err
				}
			}
		}
		return syncTaskStatus(ctx, conn, post.TaskID)
	})
	return inserted, targets, rework, err
}

func syncTaskStatus(ctx context.Context, conn *sql.Conn, id string) error {
	_, err := conn.ExecContext(ctx, `UPDATE tasks SET status=CASE
        WHEN EXISTS(SELECT 1 FROM waiting_merges WHERE task_id=tasks.id) THEN 'waiting_merge'
        WHEN EXISTS(SELECT 1 FROM workers w WHERE w.task_id=tasks.id AND w.round=tasks.round AND
            (w.status='waiting_clarification' OR w.rework_count>=tasks.rework_limit)) THEN 'waiting_confirmation'
        ELSE 'active' END WHERE id=? AND status IN ('active','waiting_merge','waiting_confirmation')`, id)
	return err
}

// DiscardDraft releases an unsubmitted candidate without inventing a delivery
// or a commit. Once submitted, only that delivery's number can be judged.
func (s *Store) DiscardDraft(ctx context.Context, id string, seq int64, note string) (protocol.BoardPost, error) {
	var post protocol.BoardPost
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		round, err := requireTaskOpenRound(ctx, conn, id)
		if err != nil {
			return err
		}
		var workerID, name string
		err = conn.QueryRowContext(ctx, `SELECT w.id,w.name FROM assignments a JOIN workers w ON w.id=a.worker_id
          JOIN tasks t ON t.id=a.task_id WHERE a.task_id=? AND a.seq=? AND a.round=? AND t.isolated=1
          AND w.worktree_scope='isolated' AND w.status IN ('idle','stopped','failed','quota_exhausted')
          AND a.type='implementation' AND a.latest_submit_seq=0 AND a.status='pending'`, id, seq, round).Scan(&workerID, &name)
		if errors.Is(err, sql.ErrNoRows) {
			return protocol.NewError(protocol.ErrConflict, "choose a stopped or idle unsubmitted isolated candidate; use the delivery number for submitted work")
		}
		if err != nil {
			return err
		}
		post, err = insertBoardPostTx(ctx, conn, protocol.BoardPost{TaskID: id, Round: round, AuthorID: protocol.MemberLead,
			Kind: protocol.PostVerdict, Body: note, Metadata: map[string]any{"assignment_seq": seq, "worker_id": workerID, "worker_name": name,
				"target_worker_ids": []string{workerID}, "result": string(protocol.VerdictDiscard)}})
		if err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "UPDATE assignments SET status='discard',updated_at=? WHERE task_id=? AND seq=?", formatTime(post.CreatedAt), id, seq); err != nil {
			return err
		}
		return syncTaskStatus(ctx, conn, id)
	})
	return post, err
}
