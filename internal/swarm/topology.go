package swarm

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/stillpluto/swarx/internal/protocol"
)

// Check stored routes too. A retired delivery policy must never fall back to
// publishing to every eligible reader.
func validateThreadRoute(topology, mode string) error {
	switch topology {
	case "custom", "star", "peer", "mesh", "pipeline":
	default:
		return protocol.Errorf(protocol.ErrInvalidArgument, "unknown thread topology %q; choose custom, star, peer, mesh or pipeline", topology)
	}
	switch mode {
	case "immediate", "barrier", "late_fusion":
		return nil
	default:
		return protocol.Errorf(protocol.ErrInvalidArgument, "unknown thread mode %q; choose immediate, barrier or late_fusion", mode)
	}
}

// expandTopology resolves references against the current round's roster. Every
// grant it returns is bound to a worker ID or the lead role.
func expandTopology(req protocol.ThreadRequest, workers []protocol.Worker) ([]protocol.Thread, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "thread name is required")
	}
	topology := cmp.Or(req.Topology, "custom")
	mode := cmp.Or(req.Mode, "immediate")
	if err := validateThreadRoute(topology, mode); err != nil {
		return nil, err
	}
	share := cmp.Or(req.Share, "full")
	switch share {
	case "full":
	case "evidence":
		if mode != "barrier" {
			return nil, protocol.NewError(protocol.ErrInvalidArgument, "share=evidence requires mode=barrier")
		}
	default:
		return nil, protocol.Errorf(protocol.ErrInvalidArgument, "unknown thread share policy %q", share)
	}

	index := indexWorkers(workers)
	subscribers, err := threadMemberIDs(index, "subscribers", req.Subscribers)
	if err != nil {
		return nil, err
	}
	base := protocol.Thread{Name: name, Topology: topology, Mode: mode, Share: share}
	var threads []protocol.Thread
	add := func(name string, readers, writers []string) {
		thread := base
		thread.Name = name
		thread.Readers = slices.Clone(readers)
		thread.Writers = slices.Clone(writers)
		threads = append(threads, thread)
	}
	addLink := func(readers, writers []string) {
		add(fmt.Sprintf("%s/%d", name, len(threads)+1), readers, writers)
	}
	if topology == "custom" {
		if len(req.Members) != 0 || len(req.Readers) == 0 || len(req.Writers) == 0 {
			return nil, protocol.Errorf(protocol.ErrInvalidArgument, "topology=%s requires readers and writers; omit members", topology)
		}
		readers, err := threadMemberIDs(index, "readers", req.Readers)
		if err != nil {
			return nil, err
		}
		writers, err := threadMemberIDs(index, "writers", req.Writers)
		if err != nil {
			return nil, err
		}
		add(name, readers, writers)
	} else {
		if len(req.Readers) != 0 || len(req.Writers) != 0 {
			return nil, protocol.Errorf(protocol.ErrInvalidArgument, "topology=%s takes members; omit readers and writers", topology)
		}
		members, err := threadMemberIDs(index, "members", req.Members)
		if err != nil {
			return nil, err
		}
		if topology == "star" && len(members) == 0 {
			return nil, protocol.NewError(protocol.ErrInvalidArgument, "topology=star requires one or more members")
		}
		if topology != "star" && len(members) < 2 {
			return nil, protocol.Errorf(protocol.ErrInvalidArgument, "topology=%s requires at least two members", topology)
		}
		switch topology {
		case "star":
			if slices.Contains(members, protocol.MemberLead) {
				return nil, protocol.NewError(protocol.ErrInvalidArgument, "topology=star pairs each member with lead; omit lead from members")
			}
			for _, member := range members {
				spoke := []string{protocol.MemberLead, member}
				addLink(spoke, spoke)
			}
		case "peer":
			if len(members) != 2 {
				return nil, protocol.NewError(protocol.ErrInvalidArgument, "topology=peer requires exactly two members")
			}
			add(name, members, members)
		case "mesh":
			add(name, members, members)
		case "pipeline":
			for i := 1; i < len(members); i++ {
				addLink(members[i:i+1], members[i-1:i])
			}
		}
	}

	if mode != "immediate" {
		if len(threads) != 1 || !sameThreadWorkerGroup(threads[0].Readers, threads[0].Writers) {
			return nil, protocol.Errorf(protocol.ErrInvalidArgument, "mode=%s requires one thread with the same group of at least two workers as readers and writers", mode)
		}
		if mode == "late_fusion" {
			threads[0].Readers = []string{protocol.MemberLead}
		}
	}
	for subscriberIndex, subscriber := range subscribers {
		canRead := false
		for i := range threads {
			thread := &threads[i]
			if subscriber == protocol.MemberLead || slices.Contains(thread.Readers, subscriber) {
				thread.Subscribers = append(thread.Subscribers, subscriber)
				canRead = true
			}
		}
		if !canRead {
			return nil, protocol.Errorf(protocol.ErrInvalidArgument, "subscriber %q must have read access to a thread in the topology", req.Subscribers[subscriberIndex])
		}
	}
	return threads, nil
}

func sameThreadWorkerGroup(readers, writers []string) bool {
	if len(writers) < 2 || len(readers) != len(writers) || slices.Contains(writers, protocol.MemberLead) {
		return false
	}
	for _, member := range writers {
		if !slices.Contains(readers, member) {
			return false
		}
	}
	return true
}

func threadMemberIDs(index workerIndex, field string, refs []string) ([]string, error) {
	var ids []string
	seen := make(map[string]bool, len(refs))
	for _, ref := range refs {
		member := strings.TrimPrefix(strings.TrimSpace(ref), "@")
		if member == "" {
			return nil, protocol.Errorf(protocol.ErrInvalidArgument, "%s must not contain an empty member", field)
		}
		if member != protocol.MemberLead {
			worker := index.lookup(member)
			if worker == nil {
				return nil, protocol.Errorf(protocol.ErrInvalidArgument, "%s reference %q is not a worker in the current round or lead", field, ref)
			}
			member = worker.ID
		}
		if seen[member] {
			return nil, protocol.Errorf(protocol.ErrInvalidArgument, "%s repeat member %q", field, ref)
		}
		seen[member] = true
		ids = append(ids, member)
	}
	return ids, nil
}
