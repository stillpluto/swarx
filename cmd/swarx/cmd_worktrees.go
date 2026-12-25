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

func (a *invocation) cmdWorktrees(ctx context.Context, args []string) int {
	const usage = `Usage:
  swarx worktrees list [--task ID] [--worker ID] [--json]
  swarx worktrees cleanup [--task ID] [--worker ID] [--force] [--orphans] [--apply] [--json]

Cleanup previews by default. --apply requires an explicit --task ID or --orphans.
--force allows removing dirty, switched or unmerged checkouts of a finished --task ID (branches are retained).
`
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		fmt.Fprint(a.Stdout, usage)
		return 0
	}
	if args[0] != "list" && args[0] != "cleanup" {
		return a.failArg("unknown worktrees subcommand %q (want list or cleanup)", args[0])
	}

	var req protocol.WorktreesRequest
	fs := a.newFlagSet("worktrees " + args[0])
	fs.StringVar(&req.TaskID, "task", "", "Limit to this task ID (required for --apply unless --orphans is set)")
	fs.StringVar(&req.WorkerID, "worker", "", "Limit to this worker ID")
	if args[0] == "cleanup" {
		fs.BoolVar(&req.Apply, "apply", false, "Remove eligible worktrees and retain their branches")
		fs.BoolVar(&req.Force, "force", false, "Allow removing dirty or unmerged worktrees for a finished --task ID (retains branches)")
		fs.BoolVar(&req.Orphans, "orphans", false, "Remove unregistered legacy worktree directories under the Swarx state dir")
	}
	if code, ok := a.parseFlags(fs, args[1:]); !ok {
		return code
	}
	if fs.NArg() != 0 {
		return a.failArg("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	req.TaskID = strings.TrimSpace(req.TaskID)
	req.WorkerID = strings.TrimSpace(req.WorkerID)
	if req.Force && req.TaskID == "" {
		return a.failArg("--force requires an explicit --task ID")
	}
	if req.Orphans && (req.TaskID != "" || req.WorkerID != "") {
		return a.failArg("--orphans cannot be combined with --task or --worker")
	}
	if req.Apply && req.TaskID == "" && !req.Orphans {
		return a.failArg("--apply requires an explicit --task ID (or --orphans)")
	}
	if os.Getenv(client.EnvWorkerToken) != "" {
		return a.fail(protocol.NewError(protocol.ErrForbidden, "worker credentials cannot manage worktrees"))
	}

	resp, err := a.client().Worktrees(ctx, req)
	return a.result(resp, err, func(w io.Writer) {
		switch {
		case req.Apply:
			fmt.Fprintln(w, "Cleanup results (estimated sizes):")
		case args[0] == "cleanup":
			fmt.Fprintln(w, "Cleanup preview (estimated sizes, no worktrees removed):")
		default:
			fmt.Fprintln(w, "Worktrees (estimated sizes):")
		}
		if len(resp.Items) == 0 {
			fmt.Fprintln(w, "  No registered worktrees found.")
		}
		var totalBytes, cleanupBytes int64
		for _, item := range resp.Items {
			totalBytes += item.Bytes
			if item.Removed || (!req.Apply && item.Removable) {
				cleanupBytes += item.Bytes
			}
			state := "protected"
			if item.Removable {
				state = "eligible for cleanup"
			}
			if item.Removed {
				state = "removed"
			}
			fmt.Fprintf(w, "  Task %s (%s, round %d, %s), worker %s (%s): %s\n", item.TaskID, item.TaskTitle, item.Round, item.Label(item.Status), item.WorkerName, item.WorkerID, formatWorktreeSize(item.Bytes))
			fmt.Fprintf(w, "    Path: %s\n    Branch: %s\n    %s", item.Path, item.Branch, state)
			if item.Reason != "" {
				fmt.Fprintf(w, ": %s", item.Reason)
			}
			fmt.Fprintln(w)
		}
		if req.TaskID == "" && req.WorkerID == "" {
			totalBytes += resp.OrphanBytes + resp.OrphansRemovedBytes
			if resp.OrphansRemoved > 0 {
				cleanupBytes += resp.OrphansRemovedBytes
				fmt.Fprintf(w, "Removed unregistered or legacy directories: %d, estimated %s\n", resp.OrphansRemoved, formatWorktreeSize(resp.OrphansRemovedBytes))
			}
			fmt.Fprintf(w, "Unregistered or legacy directories (remaining): %d, estimated %s\n", resp.OrphanCount, formatWorktreeSize(resp.OrphanBytes))
		}
		if req.Apply {
			fmt.Fprintf(w, "Estimated size before cleanup: %s\nEstimated size of removed worktrees: %s\n", formatWorktreeSize(totalBytes), formatWorktreeSize(cleanupBytes))
		} else {
			fmt.Fprintf(w, "Total estimated size: %s\nEstimated reclaimable size: %s\n", formatWorktreeSize(totalBytes), formatWorktreeSize(cleanupBytes))
		}
		fmt.Fprintln(w, "Sizes sum regular file and symlink lengths, excluding shared Git history. Reclaimed disk space may differ.")
		fmt.Fprintln(w, "Cleanup retains branches.")
	})
}

func formatWorktreeSize(bytes int64) string {
	if bytes >= 1024 {
		size := float64(bytes)
		for _, unit := range []string{"KiB", "MiB", "GiB", "TiB", "PiB", "EiB"} {
			size /= 1024
			if size < 1024 {
				return fmt.Sprintf("%.1f %s (%d bytes)", size, unit, bytes)
			}
		}
	}
	return fmt.Sprintf("%d bytes", bytes)
}
