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
	var checkout string
	for _, seq := range a.CoveredSubmits {
		d, err := currentDelivery(ctx, conn, post.TaskID, round, seq)
		if err != nil {
			return post, a, err
		}
		if d.VersionKind != a.VersionKind || d.AssignmentType != protocol.AssignmentImplementation || d.AuthorID == a.WorkerID ||
			d.Status == protocol.DeliveryDiscard || d.Status == protocol.DeliveryFail {
			return post, a, protocol.Errorf(protocol.ErrConflict, "delivery #%d is not available for combined verification", seq)
		}
		// A tree may belong to the shared checkout or to one isolated author.
		owner := "shared"
		if d.WorktreeScope == protocol.WorktreeIsolated {
			owner = d.AuthorID
		}
		if checkout != "" && checkout != owner {
			return post, a, protocol.NewError(protocol.ErrConflict, "combined verification requires one checkout")
		}
		checkout = owner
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

// AppendRevision preserves the assignment and its history while reopening it
// for the original worker. Its previous delivery cannot be judged or merged.
func (s *Store) AppendRevision(ctx context.Context, post protocol.BoardPost, seq int64) (protocol.BoardPost, error) {
	var inserted protocol.BoardPost
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		round, err := requireTaskOpenRound(ctx, conn, post.TaskID)
		if err != nil {
			return err
		}
		if post.AuthorID != protocol.MemberLead || post.Kind != protocol.PostRevision || seq <= 0 {
			return protocol.NewError(protocol.ErrInvalidArgument, "a lead revision requires an assignment number")
		}
		a, err := scanAssignment(conn.QueryRowContext(ctx, assignmentSelect+" WHERE task_id=? AND seq=?", post.TaskID, seq))
		if err != nil {
			return mapNotFound(err, "assignment", fmt.Sprint(seq))
		}
		if a.Round != round || a.Status == protocol.DeliveryDiscard || a.Status == protocol.DeliverySuperseded || len(a.CoveredSubmits) != 0 {
			return protocol.Errorf(protocol.ErrConflict, "assignment #%d cannot be revised", seq)
		}
		var name string
		if err := conn.QueryRowContext(ctx, "SELECT name FROM workers WHERE task_id=? AND round=? AND id=?", post.TaskID, round, a.WorkerID).Scan(&name); err != nil {
			return mapNotFound(err, "current worker", a.WorkerID)
		}
		if a.Type == protocol.AssignmentImplementation {
			if err := checkWriterSlot(ctx, conn, a.WorkerID, true); err != nil {
				return err
			}
		}
		post.Recipients = []string{name}
		post.Metadata = map[string]any{"assignment_seq": a.Seq, "assignment_type": string(a.Type), "worker_id": a.WorkerID, "worker_name": name}
		inserted, err = insertBoardPostTx(ctx, conn, post)
		if err != nil {
			return err
		}
		now := formatTime(inserted.CreatedAt)
		if a.LatestSubmit > 0 {
			if err := supersedeDelivery(ctx, conn, a, now); err != nil {
				return err
			}
			if a.Type == protocol.AssignmentImplementation {
				if err := execExisting(ctx, conn, "worker", a.WorkerID, "UPDATE workers SET verified_sha='',updated_at=? WHERE id=?", now, a.WorkerID); err != nil {
					return err
				}
				if err := deleteWaitingMergeTx(ctx, conn, a.TaskID, a.WorkerID); err != nil {
					return err
				}
			}
		}
		if _, err := conn.ExecContext(ctx, "UPDATE assignments SET latest_submit_seq=0,status='pending',updated_at=? WHERE task_id=? AND seq=?", now, a.TaskID, a.Seq); err != nil {
			return err
		}
		return syncTaskStatus(ctx, conn, a.TaskID)
	})
	return inserted, err
}

func supersedeDelivery(ctx context.Context, conn *sql.Conn, a protocol.Assignment, now string) error {
	if err := execExisting(ctx, conn, "delivery", fmt.Sprint(a.LatestSubmit),
		"UPDATE deliveries SET status='superseded',updated_at=? WHERE task_id=? AND seq=?", now, a.TaskID, a.LatestSubmit); err != nil {
		return err
	}
	return supersedeReviews(ctx, conn, a.TaskID, a.Round, []int64{a.LatestSubmit}, now)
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
		// A reused worker can accidentally submit the new result under the
		// original brief. Keep the previous report until replacement is explicit.
		if a.LatestSubmit != 0 && a.Status != protocol.DeliveryFail && post.MetaInt64("previous_delivery_seq") != a.LatestSubmit {
			var newer int64
			if err := conn.QueryRowContext(ctx, `SELECT coalesce(min(seq),0) FROM assignments WHERE task_id=? AND round=? AND worker_id=?
				AND seq>? AND status='pending' AND latest_submit_seq=0 AND json_array_length(covered_submits_json)=0`,
				post.TaskID, round, a.WorkerID, a.Seq).Scan(&newer); err != nil {
				return err
			}
			if newer != 0 {
				return protocol.Errorf(protocol.ErrConflict, "assignment #%d already has delivery #%d. Use assignment_seq=%d for the newer assignment. To intentionally replace #%d, retry with previous_delivery_seq=%d", a.Seq, a.LatestSubmit, newer, a.LatestSubmit, a.LatestSubmit)
			}
		}
		// A revision can arrive while the previous prompt is still running,
		// even before its first submission. Bind the result to the exact
		// instructions the worker saw, under the same writer lock.
		var revision int64
		if err := conn.QueryRowContext(ctx, `SELECT coalesce(max(seq),0) FROM board_posts
			WHERE task_id=? AND round=? AND kind='revision' AND seq>?
			AND json_extract(metadata_json,'$.assignment_seq')=?`, post.TaskID, round, a.Seq, a.Seq).Scan(&revision); err != nil {
			return err
		}
		if post.MetaInt64("revision_seq") != revision {
			if revision == 0 {
				return protocol.Errorf(protocol.ErrConflict, "assignment #%d has no revision. Omit revision_seq", a.Seq)
			}
			return protocol.Errorf(protocol.ErrConflict, "apply revision #%d to assignment #%d before resubmitting with revision_seq=%d", revision, a.Seq, revision)
		}
		inserted, err = insertBoardPostTx(ctx, conn, post)
		if err != nil {
			return err
		}
		d.TaskID, d.Round, d.Seq = post.TaskID, round, inserted.Seq
		d.Status, d.CreatedAt, d.UpdatedAt = protocol.DeliveryPending, inserted.CreatedAt, inserted.CreatedAt
		now := formatTime(inserted.CreatedAt)
		if a.LatestSubmit != 0 {
			if err := supersedeDelivery(ctx, conn, a, now); err != nil {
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

// CheckPendingReviews also applies to previously passed deliveries when the
// lead requests a new check before merging.
func (s *Store) CheckPendingReviews(ctx context.Context, task string, round int, seqs []int64) error {
	return checkReviewOverlap(ctx, s.db, task, round, seqs, false)
}

// A new dispatch can race an individual verdict. Check the current groups
// inside the verdict transaction. A rejected candidate can still be discarded
// in full, but a partial discard must not release the remaining checks.
func checkReviewOverlap(ctx context.Context, db rowQuerier, task string, round int, seqs []int64, discard bool) error {
	reviews, err := queryRows(ctx, db, scanAssignment, assignmentSelect+
		" WHERE task_id=? AND round=? AND type='review' AND status='pending' AND json_array_length(covered_submits_json)>0 ORDER BY seq", task, round)
	if err != nil {
		return err
	}
	for _, a := range reviews {
		matched := 0
		for _, seq := range a.CoveredSubmits {
			if slices.Contains(seqs, seq) {
				matched++
			}
		}
		if matched > 0 && (!discard || matched != len(a.CoveredSubmits)) {
			return protocol.Errorf(protocol.ErrConflict, "combined review #%d is pending. Use the review assignment and its complete delivery group", a.Seq)
		}
	}
	return nil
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
		} else if err := checkReviewOverlap(ctx, conn, post.TaskID, round, seqs, result == protocol.VerdictDiscard); err != nil {
			return err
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
		} else if result == protocol.VerdictDiscard {
			if err := supersedeReviews(ctx, conn, post.TaskID, round, seqs, now); err != nil {
				return err
			}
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
		if result == protocol.VerdictDiscard {
			// Check after the whole batch so an unselected branch can still
			// be discarded in full. A partial discard must not erase the need
			// to verify different revisions on the same checkout together.
			for _, d := range expected {
				if d.Status != protocol.DeliveryPass || (d.VersionKind != protocol.VersionCommit && d.VersionKind != protocol.VersionTree) {
					continue
				}
				var mixed bool
				err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM deliveries
					WHERE task_id=? AND round=? AND branch_name=? AND assignment_type='implementation'
					AND status='pass' AND verified_ref<>?)`, d.TaskID, round, d.BranchName, d.VerifiedRef).Scan(&mixed)
				if err != nil {
					return err
				}
				if mixed {
					return protocol.Errorf(protocol.ErrSHADrift, "cannot discard delivery #%d to resolve different verified versions on one checkout. Request combined verification or resubmit at the final version", d.Seq)
				}
			}
		}
		// One failed group counts once per author. Recompute the mergeable
		// SHA from the latest code delivery, independent of report order.
		for author, code := range authors {
			var count int
			err = conn.QueryRowContext(ctx, `UPDATE workers SET
                rework_count=CASE WHEN ?='fail' THEN rework_count+1 ELSE 0 END,
                verified_sha=CASE WHEN EXISTS(SELECT 1 FROM assignments a
                    WHERE a.task_id=workers.task_id AND a.round=workers.round AND a.worker_id=workers.id
                        AND a.type='implementation' AND a.status='pending' AND a.latest_submit_seq=0
                        AND EXISTS(SELECT 1 FROM deliveries d WHERE d.task_id=a.task_id AND d.assignment_seq=a.seq))
                    THEN ''
                    ELSE coalesce((SELECT CASE WHEN status='pass' AND version_kind='commit' THEN verified_ref ELSE '' END FROM deliveries
                        WHERE task_id=workers.task_id AND round=workers.round AND author_id=workers.id
                        AND assignment_type='implementation' ORDER BY seq DESC LIMIT 1),'') END,
                updated_at=? WHERE id=? RETURNING rework_count`, result, now, author).Scan(&count)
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
            (w.status='waiting_clarification' OR w.rework_count>=tasks.rework_limit))
            OR EXISTS(SELECT 1 FROM board_posts WHERE task_id=tasks.id AND round=tasks.round AND kind='clarification' AND `+unanswered+`) THEN 'waiting_confirmation'
        ELSE 'active' END WHERE id=? AND status IN ('active','waiting_merge','waiting_confirmation')`, id)
	return err
}

// DiscardAssignment retires an unsubmitted unpaired assignment.
// A replacement is evidence for the lead's decision, never a verdict on it.
func (s *Store) DiscardAssignment(ctx context.Context, id string, seq, replacement int64, note string) (protocol.BoardPost, error) {
	var post protocol.BoardPost
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		round, err := requireTaskOpenRound(ctx, conn, id)
		if err != nil {
			return err
		}
		post, err = discardAssignmentTx(ctx, conn, id, round, seq, replacement, note)
		if err != nil {
			return err
		}
		return syncTaskStatus(ctx, conn, id)
	})
	return post, err
}

func discardAssignmentTx(ctx context.Context, conn *sql.Conn, id string, round int, seq, replacement int64, note string) (protocol.BoardPost, error) {
	var post protocol.BoardPost
	a, err := scanAssignment(conn.QueryRowContext(ctx, assignmentSelect+" WHERE task_id=? AND round=? AND seq=?", id, round, seq))
	if errors.Is(err, sql.ErrNoRows) {
		return post, protocol.Errorf(protocol.ErrConflict, "assignment #%d is not in this round", seq)
	}
	if err != nil {
		return post, err
	}
	w, err := scanWorker(conn.QueryRowContext(ctx, workerSelect+" WHERE id=?", a.WorkerID))
	if err != nil {
		return post, err
	}
	if !a.CanDiscard(w) {
		return post, protocol.Errorf(protocol.ErrConflict, "assignment #%d must be inactive, unsubmitted and unpaired; use the delivery number for submitted work", seq)
	}
	workerID, name, kind := w.ID, w.Name, a.Type
	meta := map[string]any{"assignment_seq": seq, "worker_id": workerID, "worker_name": name,
		"target_worker_ids": []string{workerID}, "result": string(protocol.VerdictDiscard)}
	if replacement != 0 {
		d, err := currentDelivery(ctx, conn, id, round, replacement)
		if err != nil {
			return post, err
		}
		if d.AssignmentType != kind || d.AuthorID == workerID ||
			(d.Status != protocol.DeliveryPass && d.Status != protocol.DeliveryPending) {
			return post, protocol.Errorf(protocol.ErrConflict, "replacement must be a current %s delivery from another member of this round", kind)
		}
		meta["replacement_seq"] = replacement
	}
	post, err = insertBoardPostTx(ctx, conn, protocol.BoardPost{TaskID: id, Round: round, AuthorID: protocol.MemberLead,
		Kind: protocol.PostVerdict, Body: note, Metadata: meta})
	if err != nil {
		return post, err
	}
	if _, err := conn.ExecContext(ctx, "UPDATE assignments SET status='discard',updated_at=? WHERE task_id=? AND seq=?", formatTime(post.CreatedAt), id, seq); err != nil {
		return post, err
	}
	return post, nil
}
