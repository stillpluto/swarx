package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
)

func (a *invocation) cmdThread(ctx context.Context, args []string) int {
	var req protocol.ThreadRequest
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") && args[0] != "help" {
		req.Action, args = args[0], args[1:]
	}
	switch req.Action {
	case "", "list", "isolate", "create", "close", "subscribe", "unsubscribe", "advance", "audit", "invite":
	default:
		return a.failArg("unknown thread action %q (run 'swarx thread --help' for usage)", req.Action)
	}

	var taskID, workerID string
	fs := a.taskFlagSet("thread", &taskID)
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: swarx thread [list|isolate|create|close|subscribe|unsubscribe|advance|audit|invite] [flags]")
		fmt.Fprintln(fs.Output(), "  With no action, list threads. Use isolate before spawning members in the round.")
		fs.PrintDefaults()
	}
	fs.StringVar(&req.Name, "name", "", "Thread name or prefix (optional filter for list and audit)")
	fs.StringVar(&req.Topology, "topology", "", "Topology for create (custom, star, peer, mesh, or pipeline)")
	fs.StringVar(&req.Mode, "mode", "", "Communication mode for create (immediate, barrier, or late_fusion)")
	fs.StringVar(&req.Share, "share", "", "Material released by a barrier (full or evidence)")
	fs.StringVar(&req.Member, "member", "", "Member whose subscription to change")
	fs.StringVar(&workerID, "worker-id", "", "Act as this worker using SWARX_WORKER_TOKEN")
	fs.StringVar(&req.Reason, "reason", "", "Reason required for advance and optional for close")
	fs.Var((*stringSliceFlag)(&req.Members), "members", "Members to include or invite (repeatable or comma-separated)")
	fs.Var((*stringSliceFlag)(&req.Readers), "readers", "Members who may read the new thread (repeatable or comma-separated)")
	fs.Var((*stringSliceFlag)(&req.Writers), "writers", "Members who may write to the new thread (repeatable or comma-separated)")
	fs.Var((*stringSliceFlag)(&req.Subscribers), "subscribers", "Initial subscribers (repeatable or comma-separated)")
	fs.Var((*stringSliceFlag)(&req.Events), "events", "Content types to subscribe to (repeatable or comma-separated)")
	if len(args) == 1 && args[0] == "help" {
		fs.Usage()
		return 0
	}
	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, false); !ok {
		return code
	}
	if fs.NArg() != 0 {
		return a.failArg("unexpected arguments after thread flags: %s", strings.Join(fs.Args(), " "))
	}

	cli, err := a.threadActorClient(workerID, "worker-id", explicitFlags(fs)["worker-id"])
	if err != nil {
		return a.fail(err)
	}
	resp, err := cli.Thread(ctx, taskID, req)
	return a.result(resp, err, func(w io.Writer) {
		if resp.Viewer != "" {
			fmt.Fprintf(w, "Round %d · %s\n", resp.Round, resp.Viewer)
		}
		if resp.Isolated {
			fmt.Fprintln(w, "Communication isolation is enabled for this round.")
		}
		if len(resp.Threads) == 0 && (req.Action == "" || req.Action == "list") {
			fmt.Fprintln(w, "No communication threads.")
		}
		if len(resp.Audit) == 0 && req.Action == "audit" {
			fmt.Fprintln(w, "No thread activity.")
		}
		for _, thread := range resp.Threads {
			writeThread(w, thread)
		}
		for _, post := range resp.Posts {
			writeBoardPost(w, post)
		}
		for _, entry := range resp.Audit {
			fmt.Fprintf(w, "%s %s round=%d thread=%q member=%q seq=%d", entry.At.Format(time.RFC3339), entry.Action, entry.Round, entry.Thread, entry.Member, entry.Seq)
			if entry.SourceSeq > 0 {
				fmt.Fprintf(w, " source=#%d", entry.SourceSeq)
			}
			fmt.Fprintln(w)
		}
	})
}

// A worker flag or token selects worker scope. Both credentials must be present
// before opening a connection so the request cannot fall back to lead scope.
func (a *invocation) threadActorClient(workerID, workerFlag string, workerRequested bool) (*client.Client, error) {
	token := strings.TrimSpace(os.Getenv(client.EnvWorkerToken))
	if !workerRequested && token == "" {
		return a.client(), nil
	}
	workerID = strings.TrimSpace(workerID)
	if workerID == "" || workerID == protocol.MemberLead || workerID == protocol.MemberUser {
		return nil, protocol.Errorf(protocol.ErrInvalidArgument, "--%s must identify the current worker", workerFlag)
	}
	if token == "" {
		return nil, protocol.Errorf(protocol.ErrUnauthorized, "%s is required for worker access", client.EnvWorkerToken)
	}
	return a.openClient(a.globalOpts, func(opts *client.Options) {
		opts.WorkerID = workerID
		opts.WorkerToken = token
	}), nil
}

func writeThread(w io.Writer, thread protocol.Thread) {
	state := "open"
	if thread.Closed {
		state = "closed"
	}
	fmt.Fprintf(w, "%s (%s, %s, %s)\n", thread.Name, thread.Topology, thread.Mode, state)
	fmt.Fprintf(w, "  readers=%v writers=%v subscribers=%v\n", thread.Readers, thread.Writers, thread.Subscribers)
	for _, member := range thread.Subscribers {
		if seq, ok := thread.Since[member]; ok {
			fmt.Fprintf(w, "  subscription %s since=#%d events=%s\n", member, seq, fallback(strings.Join(thread.Events[member], ","), "all"))
		}
	}
	if thread.Share != "" {
		fmt.Fprintf(w, "  share=%s\n", thread.Share)
	}
	if len(thread.Frozen) > 0 {
		fmt.Fprintf(w, "  frozen=%v\n", thread.Frozen)
	}
	if len(thread.Missing) > 0 {
		fmt.Fprintf(w, "  missing=%v\n", thread.Missing)
	}
	if thread.Reason != "" {
		fmt.Fprintf(w, "  reason=%s\n", thread.Reason)
	}
}
