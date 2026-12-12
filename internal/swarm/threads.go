package swarm

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/stillpluto/swarx/internal/protocol"
)

func validContent(content string) bool {
	switch content {
	case "observation", "evidence", "hypothesis", "conclusion", "artifact", "log":
		return true
	}
	return false
}

func threadView(state protocol.ThreadResponse, actor, name string) protocol.ThreadResponse {
	state.Viewer = actor
	threads := make([]protocol.Thread, 0, len(state.Threads))
	for _, t := range state.Threads {
		if name != "" && t.Name != name {
			continue
		}
		if actor != protocol.MemberLead {
			if !slices.Contains(t.Readers, actor) && !slices.Contains(t.Writers, actor) {
				continue
			}
			// A participant may inspect their own subscription and submission.
			// A private source sequence is not a public progress indicator.
			if seq := t.Frozen[actor]; seq > 0 {
				t.Frozen = map[string]int64{actor: seq}
			} else {
				t.Frozen = nil
			}
			if slices.Contains(t.Subscribers, actor) {
				t.Subscribers = []string{actor}
				t.Events = map[string][]string{actor: t.Events[actor]}
				t.Since = map[string]int64{actor: t.Since[actor]}
			} else {
				t.Subscribers, t.Events, t.Since = nil, nil, nil
			}
		}
		threads = append(threads, t)
	}
	state.Threads = threads
	return state
}

// Thread is the single control surface for all topologies. The authenticated
// worker ID is supplied by the daemon, never taken from the request body.
func (c *Coordinator) Thread(ctx context.Context, taskID, workerID string, req protocol.ThreadRequest) (protocol.ThreadResponse, error) {
	actor := cmp.Or(workerID, protocol.MemberLead)
	req.Action = cmp.Or(strings.TrimSpace(req.Action), "list")
	req.Name = strings.TrimSpace(req.Name)
	req.Reason = strings.TrimSpace(req.Reason)
	var state protocol.ThreadResponse
	if workerID != "" {
		switch req.Action {
		case "list", "subscribe", "unsubscribe":
		default:
			return state, protocol.NewError(protocol.ErrForbidden, "thread administration requires the lead")
		}
		if req.Member != "" && req.Member != workerID {
			return state, protocol.NewError(protocol.ErrForbidden, "workers can manage only their own subscription")
		}
	}
	if req.Action == "list" || req.Action == "audit" {
		state, err := c.store.Threads(ctx, taskID)
		if err != nil {
			return state, err
		}
		if req.Action == "audit" {
			state.Audit, err = c.store.ThreadAudit(ctx, taskID, req.Name)
		}
		return threadView(state, actor, req.Name), err
	}
	state, err := c.editThreads(ctx, taskID, actor, func(tx *threadEdit) error {
		return tx.apply(req)
	})
	if err != nil {
		return protocol.ThreadResponse{}, err
	}
	return threadView(state, actor, ""), nil
}

type threadEdit struct {
	*protocol.ThreadResponse
	actor   string
	workers []protocol.Worker
	index   workerIndex
	history []protocol.BoardPost
	latest  int64
}

func (c *Coordinator) editThreads(ctx context.Context, taskID, actor string, edit func(*threadEdit) error) (protocol.ThreadResponse, error) {
	result, err := c.store.EditThreads(ctx, taskID, func(state *protocol.ThreadResponse, workers []protocol.Worker, posts []protocol.BoardPost) error {
		workers = currentRoundWorkers(state.Round, workers)
		tx := &threadEdit{ThreadResponse: state, workers: workers, index: indexWorkers(workers), actor: actor, history: posts}
		if actor != protocol.MemberLead && tx.index.byID[actor] == nil {
			return protocol.NewError(protocol.ErrForbidden, "a current-round worker is required")
		}
		if len(posts) > 0 {
			tx.latest = posts[len(posts)-1].Seq
		}
		return edit(tx)
	})
	if err != nil {
		return protocol.ThreadResponse{}, err
	}
	for _, p := range result.Posts {
		c.notifyBoardPost(ctx, taskID, p)
	}
	return result, nil
}

func (tx *threadEdit) record(thread, member, action string, seq, source int64) {
	tx.Audit = append(tx.Audit, protocol.ThreadActivity{
		Round: tx.Round, Thread: thread, Member: member, Action: action, Seq: seq, SourceSeq: source,
	})
}

func (tx *threadEdit) activeThread(name, action string) (*protocol.Thread, error) {
	for i := range tx.Threads {
		t := &tx.Threads[i]
		if t.Name != name {
			continue
		}
		if t.Closed {
			return nil, protocol.Errorf(protocol.ErrConflict, "thread %q is closed; start a new thread for the next phase", name)
		}
		if action != "close" && validateThreadRoute(t.Topology, t.Mode) != nil {
			return nil, protocol.Errorf(protocol.ErrConflict, "thread %q uses a retired route and is read-only; close it and create a new thread", name)
		}
		return t, nil
	}
	return nil, protocol.Errorf(protocol.ErrNotFound, "thread %q not found in this round", name)
}

func (tx *threadEdit) apply(req protocol.ThreadRequest) error {
	if len(req.Events) > 0 && req.Action != "subscribe" && !(req.Action == "create" && len(req.Subscribers) > 0) {
		return protocol.NewError(protocol.ErrInvalidArgument, "events requires subscribers or a subscribe action")
	}
	for _, event := range req.Events {
		if !validContent(event) {
			return protocol.Errorf(protocol.ErrInvalidArgument, "unknown subscription event %q", event)
		}
	}
	switch req.Action {
	case "isolate":
		if tx.Isolated {
			return nil
		}
		if len(tx.workers) != 0 {
			return protocol.NewError(protocol.ErrConflict, "isolate before spawning this round's workers; start a fresh round for independent work")
		}
		tx.Isolated = true
	case "create":
		threads, err := expandTopology(req, tx.workers)
		if err != nil {
			return err
		}
		for _, t := range threads {
			for _, existing := range tx.Threads {
				if existing.Name == t.Name {
					return protocol.Errorf(protocol.ErrConflict, "thread %q already exists in this round", t.Name)
				}
			}
			tx.record(t.Name, tx.actor, req.Action, 0, 0)
			for _, id := range t.Subscribers {
				tx.subscribe(&t, id, req.Events)
			}
			tx.Threads = append(tx.Threads, t)
		}
		return nil
	case "invite", "close", "subscribe", "unsubscribe", "advance":
		t, err := tx.activeThread(req.Name, req.Action)
		if err != nil {
			return err
		}
		switch req.Action {
		case "subscribe", "unsubscribe":
			member := tx.actor
			if req.Member != "" {
				ids, err := threadMemberIDs(tx.index, "member", []string{req.Member})
				if err != nil {
					return err
				}
				member = ids[0]
			}
			if member != protocol.MemberLead && !slices.Contains(t.Readers, member) {
				return protocol.NewError(protocol.ErrForbidden, "a subscription requires read access")
			}
			if req.Action == "subscribe" {
				tx.subscribe(t, member, req.Events)
			} else {
				t.Subscribers = slices.DeleteFunc(t.Subscribers, func(id string) bool { return id == member })
				delete(t.Events, member)
				delete(t.Since, member)
				tx.record(t.Name, member, req.Action, 0, 0)
			}
			return nil
		case "invite":
			if t.Mode != "immediate" || t.Topology != "mesh" || len(req.Members) == 0 {
				return protocol.NewError(protocol.ErrInvalidArgument, "invite requires members and an immediate mesh")
			}
			ids, err := threadMemberIDs(tx.index, "members", req.Members)
			if err != nil {
				return err
			}
			for _, id := range ids {
				if !slices.Contains(t.Writers, id) {
					t.Writers = append(t.Writers, id)
					t.Readers = append(t.Readers, id)
					tx.record(t.Name, id, req.Action, 0, 0)
				}
			}
			return nil
		case "close", "advance":
			if req.Action == "advance" {
				if t.Mode != "barrier" || req.Reason == "" || len(t.Frozen) == 0 {
					return protocol.NewError(protocol.ErrInvalidArgument, "advance requires a partially submitted barrier and an explicit reason")
				}
				if err := tx.releaseBarrier(t); err != nil {
					return err
				}
			}
			if t.Mode != "immediate" {
				for _, id := range t.Writers {
					if t.Frozen[id] == 0 {
						t.Missing = append(t.Missing, id)
					}
				}
			}
			t.Closed, t.Reason = true, req.Reason
		}
	default:
		return protocol.Errorf(protocol.ErrInvalidArgument, "unknown thread action %q", req.Action)
	}
	tx.record(req.Name, tx.actor, req.Action, 0, 0)
	return nil
}

func (tx *threadEdit) subscribe(t *protocol.Thread, id string, events []string) {
	if !slices.Contains(t.Subscribers, id) {
		t.Subscribers = append(t.Subscribers, id)
	}
	if t.Events == nil {
		t.Events = make(map[string][]string)
	}
	if t.Since == nil {
		t.Since = make(map[string]int64)
	}
	t.Events[id], t.Since[id] = events, tx.latest
	tx.record(t.Name, id, "subscribe", 0, 0)
}
