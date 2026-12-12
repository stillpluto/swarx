package swarm

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/stillpluto/swarx/internal/protocol"
)

func (c *Coordinator) postToThread(ctx context.Context, taskID string, req protocol.PostMessageRequest) (protocol.PostMessageResponse, error) {
	var out protocol.PostMessageResponse
	if req.AssignmentType != "" || req.AssignmentSeq != 0 || req.Result != "" || req.ReviewSeq != 0 ||
		(req.Kind != "" && req.Kind != protocol.PostProgress && req.Kind != protocol.PostReply) {
		return out, protocol.NewError(protocol.ErrInvalidArgument, "threads accept progress and reply messages only; use the dedicated workflow for assignments and verdicts")
	}
	req.Content = cmp.Or(req.Content, "log")
	if !validContent(req.Content) || strings.TrimSpace(req.Body) == "" {
		return out, protocol.NewError(protocol.ErrInvalidArgument, "a nonempty body and a valid thread content type are required")
	}
	actor := cmp.Or(req.AuthorID, protocol.MemberLead)
	state, err := c.editThreads(ctx, taskID, actor, func(tx *threadEdit) error {
		t, err := tx.activeThread(req.Thread, "publish")
		if err != nil {
			return err
		}
		if !slices.Contains(t.Writers, actor) {
			return protocol.NewError(protocol.ErrForbidden, "no publish access to this thread")
		}
		for _, seq := range req.Cites {
			p, ok := tx.find(seq)
			if !ok || !tx.canRead(p) {
				return protocol.NewError(protocol.ErrForbidden, "cited posts must be visible to the publisher")
			}
		}
		p := protocol.BoardPost{
			AuthorID: tx.name(actor), Kind: cmp.Or(req.Kind, protocol.PostProgress), Body: req.Body,
			Metadata: req.Metadata, RefSHA: strings.TrimSpace(req.RefSHA),
			MessageInfo: protocol.MessageInfo{Thread: t.Name, Content: req.Content, Evidence: req.Evidence, Cites: req.Cites},
		}
		audience := t.Readers
		if t.Mode != "immediate" {
			if t.Frozen[actor] != 0 {
				return protocol.NewError(protocol.ErrConflict, "this first submission is frozen; use a new thread for revisions")
			}
			if t.Share == "evidence" && strings.TrimSpace(req.Evidence) == "" {
				return protocol.NewError(protocol.ErrInvalidArgument, "supply evidence separately from your private body")
			}
			p.Frozen = true
			audience = []string{actor}
		}
		direct, err := canonicalizeRecipients(tx.workers, p.AuthorID, req.Recipients)
		if err != nil {
			return err
		}
		for _, name := range direct {
			if name == protocol.MemberLead {
				continue
			}
			w := tx.index.byName[name]
			if w == nil || !slices.Contains(audience, w.ID) {
				return protocol.NewError(protocol.ErrForbidden, "address individual authorized readers only; a frozen submission may notify lead")
			}
		}
		p.Recipients = direct
		tx.appendMessage(t, p, actor, audience, "publish")
		if p.Frozen {
			if t.Frozen == nil {
				t.Frozen = make(map[string]int64)
			}
			t.Frozen[actor] = tx.latest
			complete := len(t.Frozen) == len(t.Writers)
			if t.Mode == "barrier" && complete {
				if err := tx.releaseBarrier(t); err != nil {
					return err
				}
			}
			t.Closed = complete
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	out.Post = state.Posts[0]
	return out, nil
}

func (tx *threadEdit) name(id string) string {
	if w := tx.index.byID[id]; w != nil {
		return w.Name
	}
	return id
}

func (tx *threadEdit) find(seq int64) (protocol.BoardPost, bool) {
	for _, posts := range [][]protocol.BoardPost{tx.Posts, tx.history} {
		i, ok := slices.BinarySearchFunc(posts, seq, func(p protocol.BoardPost, n int64) int { return cmp.Compare(p.Seq, n) })
		if ok {
			return posts[i], true
		}
	}
	return protocol.BoardPost{}, false
}

func (tx *threadEdit) canRead(p protocol.BoardPost) bool {
	return tx.actor == protocol.MemberLead || (p.Audience == nil && !tx.Isolated) || slices.Contains(p.Audience, tx.actor)
}

// Subscriptions add wakeups only within this particular post's audience.
// Addressing and membership are deliberately independent.
func (tx *threadEdit) appendMessage(t *protocol.Thread, p protocol.BoardPost, author string, readers []string, action string) {
	tx.latest++
	p.Seq = tx.latest
	p.Audience = slices.Clone(readers)
	if !slices.Contains(p.Audience, author) {
		p.Audience = append(p.Audience, author)
	}
	for _, id := range t.Subscribers {
		if id == author || (id != protocol.MemberLead && !slices.Contains(readers, id)) {
			continue
		}
		if events := t.Events[id]; len(events) > 0 && !slices.Contains(events, p.Content) {
			continue
		}
		if name := tx.name(id); !slices.Contains(p.Recipients, name) {
			p.Recipients = append(p.Recipients, name)
		}
	}
	tx.Posts = append(tx.Posts, p)
	tx.record(t.Name, author, action, p.Seq, p.SourceSeq)
	if action == "publish" {
		for _, seq := range p.Cites {
			tx.record(t.Name, author, "cite", p.Seq, seq)
		}
	}
	for _, name := range p.Recipients {
		id := name
		if w := tx.index.byName[name]; w != nil {
			id = w.ID
		}
		tx.record(t.Name, id, "routed", p.Seq, 0)
	}
}

// A barrier releases fresh copies only to participants who submitted.
// The frozen originals retain their original audience.
func (tx *threadEdit) releaseBarrier(t *protocol.Thread) error {
	var submitted []string
	for _, id := range t.Writers {
		if t.Frozen[id] != 0 {
			submitted = append(submitted, id)
		}
	}
	for _, author := range submitted {
		source, ok := tx.find(t.Frozen[author])
		if !ok || !source.Frozen || source.Thread != t.Name {
			return protocol.Errorf(protocol.ErrConflict, "missing frozen source #%d", t.Frozen[author])
		}
		p := protocol.BoardPost{
			AuthorID: source.AuthorID, Kind: protocol.PostProgress,
			MessageInfo: protocol.MessageInfo{Thread: t.Name, SourceSeq: source.Seq, Content: "evidence", Evidence: source.Evidence},
			Body:        source.Evidence,
		}
		if t.Share == "full" {
			p.Content, p.Body, p.RefSHA = source.Content, source.Body, source.RefSHA
			p.Metadata, p.Cites = source.Metadata, source.Cites
		}
		tx.appendMessage(t, p, author, submitted, "release")
	}
	return nil
}
