package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
)

func (a *invocation) cmdDebug(ctx context.Context, args []string) int {
	const usage = "swarx debug worker-usage --task ID [--json]"
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintln(a.Stdout, usage)
		return 0
	}
	if args[0] != "worker-usage" {
		return a.failArg("usage: %s", usage)
	}
	if os.Getenv(client.EnvWorkerToken) != "" {
		return a.fail(protocol.NewError(protocol.ErrForbidden, "worker credentials cannot inspect native session usage"))
	}
	var taskID string
	fs := a.newFlagSet("debug worker-usage")
	fs.StringVar(&taskID, "task", "", "Task ID (required)")
	if code, ok := a.parseFlags(fs, args[1:]); !ok {
		return code
	}
	if strings.TrimSpace(taskID) == "" || fs.NArg() != 0 {
		return a.failArg("usage: %s", usage)
	}
	// Reuse the task's recorded worker identities without starting a daemon or
	// consuming notifications. Native usage never enters the task snapshot.
	cli := a.openClient(a.globalOpts, func(opts *client.Options) {
		opts.DisableAutoStart = true
	})
	report, err := cli.DebugWorkerUsage(ctx, strings.TrimSpace(taskID))
	if err != nil {
		return a.fail(err)
	}
	return a.succeed(report, func(w io.Writer) {
		fmt.Fprintf(w, "Task %s (round %d), protocol usage\n", report.TaskID, report.Round)
		for _, worker := range report.Workers {
			fmt.Fprintf(w, "  %s (%s)", worker.Name, worker.Driver)
			if c := worker.Context; c != nil {
				fmt.Fprintf(w, "  context=%d", c.Used)
				if c.Size > 0 {
					fmt.Fprintf(w, "/%d", c.Size)
				}
				fmt.Fprintf(w, " peak=%d", c.Peak)
			}
			if t := worker.Tokens; t != nil {
				for _, metric := range []struct {
					name  string
					value *int64
				}{{"input", t.Input}, {"output", t.Output}, {"total", t.Total}, {"reasoning", t.Reasoning}, {"cache_read", t.CacheRead}, {"cache_write", t.CacheWrite}} {
					if metric.value != nil {
						fmt.Fprintf(w, " %s=%d", metric.name, *metric.value)
					}
				}
			}
			if worker.Context == nil && worker.Tokens == nil {
				fmt.Fprint(w, "  unavailable")
			}
			fmt.Fprintln(w)
		}
	})
}
