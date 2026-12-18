package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/stillpluto/swarx/internal/agysession"
	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/evidence"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/store"
)

func (a *invocation) cmdContext(ctx context.Context, args []string) int {
	const usage = "swarx context hook --host HOST [--install|--remove] | enable --task ID [--scope tools] [--mcp SERVER] | import --task ID (--path PATH | --stdin --source LABEL) | status|disable|clear --task ID"
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintln(a.Stdout, usage)
		return 0
	}
	switch args[0] {
	case "ingest":
		return a.ingestHook(ctx, args[1:])
	case "enable", "status", "disable", "clear", "import", "hook":
	default:
		return a.failArg("usage: %s", usage)
	}
	if os.Getenv(client.EnvWorkerToken) != "" {
		return a.fail(protocol.NewError(protocol.ErrForbidden, "worker credentials cannot control evidence sharing"))
	}
	if args[0] == "hook" {
		return a.contextHook(args[1:])
	}
	req := protocol.ContextControlRequest{Action: args[0]}
	fs := a.newFlagSet("context " + args[0])
	var stdin bool
	switch req.Action {
	case "enable":
		fs.StringVar(&req.Scope, "scope", "", "Share tools or only supported agy tests (default)")
		fs.Var((*stringSliceFlag)(&req.MCPServers), "mcp", "MCP server or exact server/tool to share with --scope tools (repeatable)")
	case "import":
		fs.StringVar(&req.Path, "path", "", "Project file or directory")
		fs.BoolVar(&stdin, "stdin", false, "Read text from standard input")
		fs.StringVar(&req.Source, "source", "", "Short label or source URL for stdin")
	}
	id := fs.String("task", "", "Task ID (required)")
	if code, ok := a.parseFlags(fs, args[1:]); !ok {
		return code
	}
	if strings.TrimSpace(*id) == "" || fs.NArg() != 0 {
		return a.failArg("usage: %s", usage)
	}
	var source string
	switch req.Action {
	case "enable":
		source = foregroundSessionSource()
		host, conversation, _ := strings.Cut(source, ":")
		if !evidence.KnownHost(host) || !evidence.ValidID(conversation) {
			return a.failArg("run context enable in the foreground host session")
		}
		if host != "agy" && (req.Scope != evidence.ScopeTools || os.Getenv("ANTIGRAVITY_SOURCE_METADATA") != "" || os.Getenv("ANTIGRAVITY_CONVERSATION_ID") != "") {
			return a.failArg("use --scope tools from the current foreground session; tests-only sharing requires agy")
		}
		if host == "agy" {
			id, step := agysession.CurrentCommandStep()
			if id == "" || id != conversation {
				return a.failArg("run context enable from the foreground agy run_command step")
			}
			req.Step = &step
		}
		req.Root = a.defaultWorkspace("")
	case "import":
		source = foregroundSessionSource()
		req.Root = a.defaultWorkspace("")
		if stdin {
			if req.Path != "" || evidence.ImportSource(req.Source) == "" {
				return a.failArg("use --stdin with a short --source label or URL and no --path")
			}
			req.Source = evidence.ImportSource(req.Source)
			raw, err := io.ReadAll(io.LimitReader(a.Stdin, store.ContextObservationMaxBytes+1))
			if err != nil || len(raw) == 0 || len(raw) > store.ContextObservationMaxBytes || !utf8.Valid(raw) {
				return a.failArg("expected nonempty UTF-8 input up to 1 MiB")
			}
			req.Text = string(raw)
		} else if req.Path == "" || req.Source != "" {
			return a.failArg("provide --path or --stdin --source LABEL")
		}
	}
	cli := a.openClient(a.globalOpts, func(opts *client.Options) {
		opts.ContextSource = source
	})
	res, err := cli.ControlContext(ctx, *id, req)
	if err == nil && req.Action == "enable" && req.Scope == evidence.ScopeTools && res.Scope != req.Scope {
		return a.fail(protocol.NewError(protocol.ErrConflict, "daemon did not confirm tools scope; check swarx doctor and restart the daemon"))
	}
	return a.result(res, err, func(w io.Writer) {
		fmt.Fprintf(w, "Task %s round %d: collection=%t, observations=%d, bytes=%d\n", res.TaskID, res.Round, res.Enabled, res.Observations, res.Bytes)
		if res.Scope != "" {
			fmt.Fprintf(w, "Scope: %s", res.Scope)
			if len(res.MCPServers) > 0 {
				fmt.Fprintf(w, " (MCP: %s)", strings.Join(res.MCPServers, ", "))
			}
			fmt.Fprintln(w)
		}
		if res.Previews != 0 || res.Truncated != 0 {
			fmt.Fprintf(w, "Incomplete results: host previews=%d, other truncated=%d. Import an approved full source if needed.\n", res.Previews, res.Truncated)
		}
		if res.Quota != "" {
			fmt.Fprintln(w, "Round quota:", res.Quota)
		}
		if req.Action == "import" {
			stored := 0
			for _, item := range res.Imports {
				if item.Skipped != "" {
					fmt.Fprintf(w, "Skipped %s: %s\n", item.Source, item.Skipped)
				} else {
					stored++
					fmt.Fprintln(w, "Imported", item.Source)
				}
			}
			fmt.Fprintf(w, "Imported %d, skipped %d\n", stored, len(res.Imports)-stored)
		}
		if req.Action == "enable" {
			if res.Scope == evidence.ScopeTools {
				fmt.Fprintln(w, "Tools sharing includes verified full shell output when available, even if the host displayed a preview.")
			}
			fmt.Fprintln(w, "Use the project context hook before investigating. Retrieved output can reach the worker's model provider.")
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
	host := fs.String("host", "agy", "Originating host")
	fs.SetOutput(io.Discard)
	if fs.Parse(args) != nil || fs.NArg() != 0 || os.Getenv(client.EnvWorkerToken) != "" {
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	input := make(chan []byte, 1)
	go func() {
		b, err := io.ReadAll(io.LimitReader(a.Stdin, evidence.MaxHookBytes+1))
		if err != nil {
			b = nil
		}
		input <- b
	}()
	select {
	case <-ctx.Done():
		fmt.Fprintln(a.Stderr, "swarx context: input timeout")
	case b := <-input:
		if len(b) > evidence.MaxHookBytes {
			fmt.Fprintln(a.Stderr, "swarx context: event too large")
			return 0
		}
		req, ok := evidence.DecodeHook(*host, b)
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

func foregroundSessionSource() string {
	for _, pair := range [][2]string{
		{"agy:", agysession.CurrentConversationID()},
		// A project plugin identifies the active OpenCode shell even when
		// the client was launched from a parent with its own thread ID.
		{"opencode:", os.Getenv("SWARX_OPENCODE_SESSION_ID")},
		{"pi:", os.Getenv("PI_SESSION_ID")},
		{"codex:", os.Getenv("CODEX_THREAD_ID")},
		{"claude:", os.Getenv("CLAUDE_CODE_SESSION_ID")},
		{"claude:", os.Getenv("CLAUDE_SESSION_ID")},
	} {
		if id := strings.TrimSpace(pair[1]); id != "" {
			return pair[0] + id
		}
	}
	return ""
}
