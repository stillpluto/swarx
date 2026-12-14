package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/stillpluto/swarx/internal/agysession"
	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
)

func (a *invocation) cmdContext(ctx context.Context, args []string) int {
	const usage = "swarx context enable|status|disable|clear --task ID (agy PostToolUse: swarx context ingest)"
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintln(a.Stdout, usage)
		return 0
	}
	switch args[0] {
	case "ingest":
		return a.ingestHook(ctx, args[1:])
	case "enable", "status", "disable", "clear":
	default:
		return a.failArg("usage: %s", usage)
	}
	if os.Getenv(client.EnvWorkerToken) != "" {
		return a.fail(protocol.NewError(protocol.ErrForbidden, "worker credentials cannot control evidence sharing"))
	}
	fs := a.newFlagSet("context " + args[0])
	id := fs.String("task", "", "Task ID (required)")
	if code, ok := a.parseFlags(fs, args[1:]); !ok {
		return code
	}
	if strings.TrimSpace(*id) == "" || fs.NArg() != 0 {
		return a.failArg("usage: %s", usage)
	}
	req := protocol.ContextControlRequest{Action: args[0]}
	if req.Action == "enable" {
		conversation, step := agysession.CurrentCommandStep()
		if conversation == "" || currentLeadSource() != "agy:"+conversation {
			return a.failArg("run context enable from the foreground agy run_command step that owns this task, before investigating")
		}
		req.Step, req.Root = step, a.defaultWorkspace("")
	}
	res, err := a.client().ControlContext(ctx, *id, req)
	return a.result(res, err, func(w io.Writer) {
		fmt.Fprintf(w, "Task %s round %d: collection=%t, observations=%d, bytes=%d\n", res.TaskID, res.Round, res.Enabled, res.Observations, res.Bytes)
		if req.Action == "enable" {
			fmt.Fprintln(w, "Use the project PostToolUse hook before running tests. Retrieved output can reach the worker's model provider.")
		}
		if res.LastSkip != "" {
			fmt.Fprintln(w, "Last skipped observation:", res.LastSkip)
		}
	})
}

// Never replace the host's result, auto-start swarxd, echo raw events or
// turn a missing daemon, bad event or slow stdin into a failed tool call.
func (a *invocation) ingestHook(ctx context.Context, args []string) int {
	defer fmt.Fprintln(a.Stdout, "{}")
	fs := a.newFlagSet("context ingest")
	fs.SetOutput(io.Discard)
	if fs.Parse(args) != nil || fs.NArg() != 0 || os.Getenv(client.EnvWorkerToken) != "" {
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	input := make(chan []byte, 1)
	go func() {
		b, err := io.ReadAll(io.LimitReader(a.Stdin, agysession.MaxHookBytes+1))
		if err != nil {
			b = nil
		}
		input <- b
	}()
	select {
	case <-ctx.Done():
		fmt.Fprintln(a.Stderr, "swarx context: input timeout")
	case b := <-input:
		req, ok := agysession.DecodeHook(b)
		if !ok {
			return 0
		}
		res, err := a.client().IngestContext(ctx, req)
		if err != nil {
			fmt.Fprintln(a.Stderr, "swarx context: collection unavailable")
		} else if res.Reason != "" {
			fmt.Fprintln(a.Stderr, "swarx context:", res.Reason)
		}
	}
	return 0
}
