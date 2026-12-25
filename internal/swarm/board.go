package swarm

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/store"
)

func (c *Coordinator) ReadBoard(ctx context.Context, id, viewer string, since int64, limit int, seqs []int64) (protocol.ListBoardResponse, error) {
	if _, err := c.store.GetTask(ctx, id); err != nil {
		return protocol.ListBoardResponse{}, err
	}
	if viewer != "" && viewer != protocol.MemberLead && viewer != protocol.MemberUser {
		w, err := c.resolveTargetWorker(ctx, id, viewer, "")
		if err != nil {
			return protocol.ListBoardResponse{}, err
		}
		viewer = w.ID
	}
	posts, err := c.store.VisibleBoard(ctx, id, store.BoardQuery{Viewer: viewer, Since: since, Limit: limit, Seqs: seqs})
	if err != nil {
		return protocol.ListBoardResponse{}, err
	}
	if posts == nil {
		posts = []protocol.BoardPost{}
	}
	// Never skip records on a paged read, nor disclose a private last sequence.
	latest := since
	if len(posts) > 0 {
		latest = posts[len(posts)-1].Seq
	}
	return protocol.ListBoardResponse{TaskID: id, Posts: posts, LatestSeq: latest}, nil
}

func (c *Coordinator) PostMessage(ctx context.Context, id string, req protocol.PostMessageRequest) (protocol.PostMessageResponse, error) {
	var out protocol.PostMessageResponse
	req.Body = strings.TrimSpace(req.Body)
	if req.Body == "" {
		return out, protocol.NewError(protocol.ErrInvalidArgument, "body is required")
	}
	t, ws, err := c.loadTaskWorkspace(ctx, id)
	if err != nil {
		return out, err
	}
	roster, err := c.store.ListWorkers(ctx, id)
	if err != nil {
		return out, err
	}
	author := cmp.Or(req.AuthorID, protocol.MemberLead)
	kind := cmp.Or(req.Kind, protocol.PostProgress)
	if author != protocol.MemberLead {
		w := indexWorkers(roster).lookup(author)
		if w == nil || kind != protocol.PostProgress {
			return out, protocol.NewError(protocol.ErrForbidden, "only current workers can post progress")
		}
		author = w.Name
	}
	if kind != protocol.PostAssignment && (req.AssignmentType != "" || len(req.CoveredSubmits) > 0) ||
		kind != protocol.PostReply && req.ReplyToSeq != 0 || kind != protocol.PostRevision && req.AssignmentSeq != 0 {
		return out, protocol.NewError(protocol.ErrInvalidArgument, "assignment, revision and reply fields require the corresponding post kind")
	}
	if kind == protocol.PostRevision && (req.AssignmentSeq <= 0 || len(req.Recipients) != 0 || req.RefSHA != "") {
		return out, protocol.NewError(protocol.ErrInvalidArgument, "revision requires assignment_seq only; the original assignment determines the recipient")
	}
	to, err := canonicalizeRecipients(roster, author, req.Recipients)
	if err != nil {
		return out, err
	}
	p := protocol.BoardPost{TaskID: id, Round: t.Round, AuthorID: author, Kind: kind, Recipients: to, Body: req.Body, RefSHA: req.RefSHA, Metadata: req.Metadata}
	switch kind {
	case protocol.PostProgress:
		out.Post, err = c.store.AppendRoundPost(ctx, p, t.Round)
	case protocol.PostReply:
		if req.ReplyToSeq <= 0 || len(to) != 0 {
			return out, protocol.NewError(protocol.ErrInvalidArgument, "reply requires reply_to_seq only; the original question determines the recipient")
		}
		p.Metadata = map[string]any{"reply_to_seq": req.ReplyToSeq}
		out.Post, err = c.store.AppendQuestionOrReply(ctx, p)
	case protocol.PostRevision:
		c.mergeMu.Lock()
		out.Post, err = c.store.AppendRevision(ctx, p, req.AssignmentSeq)
		c.mergeMu.Unlock()
	case protocol.PostAssignment:
		if len(to) != 1 || !req.AssignmentType.Valid() {
			return out, protocol.NewError(protocol.ErrInvalidArgument, "assignment requires one worker and an assignment_type")
		}
		target := indexWorkers(roster).byName[to[0]]
		if target == nil || target.Role == protocol.RoleVerifier && req.AssignmentType != protocol.AssignmentReview {
			return out, protocol.NewError(protocol.ErrInvalidArgument, "choose a current worker eligible for this assignment")
		}
		out.Post, err = c.assign(ctx, t, ws, *target, req)
	default:
		return out, protocol.Errorf(protocol.ErrInvalidArgument, "invalid post kind %q", kind)
	}
	if err != nil {
		return out, err
	}
	return out, c.notifyBoardPost(ctx, out.Post)
}

func (c *Coordinator) assign(ctx context.Context, t protocol.Task, ws protocol.Workspace, w protocol.Worker, req protocol.PostMessageRequest) (protocol.BoardPost, error) {
	p := assignmentPost(w, req.AssignmentType, req.Body)
	a := protocol.Assignment{Type: req.AssignmentType, WorkerID: w.ID}
	if a.Type == protocol.AssignmentImplementation {
		a.VerifierID = w.AssignedVerifier
	}
	if len(req.CoveredSubmits) > 0 {
		if w.Role != protocol.RoleVerifier || a.Type != protocol.AssignmentReview {
			return p, protocol.NewError(protocol.ErrInvalidArgument, "combined verification requires a verifier and review assignment")
		}
		seqs, err := deliveryNumbers(0, req.CoveredSubmits)
		if err != nil {
			return p, err
		}
		var target protocol.Delivery
		for _, seq := range seqs {
			d, err := c.store.GetDelivery(ctx, t.ID, seq)
			if err != nil {
				return p, err
			}
			if d.Round != t.Round || d.AssignmentType != protocol.AssignmentImplementation || d.AuthorID == w.ID ||
				(t.Isolated && d.VerifierID != w.ID) {
				return p, protocol.Errorf(protocol.ErrConflict, "delivery #%d cannot be checked together by this verifier", seq)
			}
			target = d
		}
		// Sequence numbers are sorted. An isolated branch must still be at
		// the newest covered submission, never an unsubmitted successor.
		if target.WorktreeScope == protocol.WorktreeIsolated {
			if err := c.worktree.VerifyAnchor(ctx, ws.RootPath, deliveryHandle(target), target.VersionRef); err != nil {
				return p, err
			}
			a.VersionKind, a.VersionRef = target.VersionKind, target.VersionRef
			p.Metadata["worktree_path"], p.Metadata["branch_name"] = target.WorktreePath, target.BranchName
		} else {
			if w.WorkspaceScope() != protocol.WorktreeShared {
				return p, protocol.NewError(protocol.ErrInvalidArgument, "shared verification requires a shared verifier")
			}
			anchor, err := c.worktree.Anchor(ctx, ws.RootPath, worktreeHandleFromWorker(w, ws.RootPath))
			if err != nil {
				return p, err
			}
			a.VersionKind, a.VersionRef = anchor.VersionKind, anchor.HeadSHA
		}
		a.CoveredSubmits = seqs
		p.RefSHA = a.VersionRef
		p.Metadata["covered_submits"] = seqs
		p.Metadata["version_kind"] = a.VersionKind
		// A new review can revoke a previously verified branch's merge eligibility.
		c.mergeMu.Lock()
		defer c.mergeMu.Unlock()
	}
	created, _, err := c.store.AppendAssignment(ctx, p, a)
	return created, err
}

func (c *Coordinator) AskLead(ctx context.Context, id string, req protocol.AskLeadRequest) (protocol.PostMessageResponse, error) {
	var out protocol.PostMessageResponse
	w, err := c.resolveTargetWorker(ctx, id, req.WorkerID, "")
	if err != nil {
		return out, err
	}
	body := strings.TrimSpace(req.Question)
	if body == "" {
		return out, protocol.NewError(protocol.ErrInvalidArgument, "question is required")
	}
	if len(req.Options) > 0 {
		body += "\nOptions: " + strings.Join(req.Options, " | ")
	}
	if req.Context != "" {
		body += "\nContext: " + req.Context
	}
	out.Post, err = c.store.AppendQuestionOrReply(ctx, protocol.BoardPost{TaskID: id, Round: w.Round, AuthorID: w.Name,
		Kind: protocol.PostClarification, Recipients: []string{protocol.MemberLead}, Body: body,
		Metadata: map[string]any{"worker_id": w.ID, "worker_name": w.Name, "options": req.Options, "context": req.Context}})
	if err != nil {
		return out, err
	}
	return out, c.notifyBoardPost(ctx, out.Post)
}

func (c *Coordinator) notifyBoardPost(ctx context.Context, p protocol.BoardPost) error {
	c.touchTaskActivity(p.TaskID)
	c.events.PublishStream(protocol.StreamBoardPosted, p.TaskID, p)
	if p.AuthorID != protocol.MemberLead && slices.Contains(p.Recipients, protocol.MemberLead) {
		c.events.PublishStream(protocol.StreamWaitEvent, p.TaskID, waitEvent(p))
	}
	if len(p.Recipients) > 0 && !slices.Equal(p.Recipients, []string{protocol.MemberLead}) {
		return c.wakeAddressedWorkers(context.WithoutCancel(ctx), p)
	}
	return nil
}
