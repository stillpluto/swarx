package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/daemon"
	"github.com/stillpluto/swarx/internal/mcp"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/store"
)

var (
	daemonTerminateFn = terminateDaemonPID
	daemonAliveFn     = daemonPIDAlive
)

func init() {
	DefaultDaemonRunner = func(ctx context.Context, cfg DaemonConfig) error {
		inheritSystemProxy()
		return daemon.Run(ctx, daemon.Config{
			SocketPath: cfg.SocketPath,
			DBPath:     cfg.DBPath,
			StateDir:   cfg.StateDir,
			ConfigDir:  cfg.ConfigDir,
			Version:    Version,
		})
	}
}

// DaemonRestartReport summarizes the outcome of `swarx daemon restart`.
type DaemonRestartReport struct {
	SocketPath      string `json:"socket_path"`
	PreviousPID     int    `json:"previous_pid,omitempty"`
	PreviousBuildID string `json:"previous_build_id,omitempty"`
	PID             int    `json:"pid"`
	BuildID         string `json:"build_id,omitempty"`
	Restarted       bool   `json:"restarted"`
}

func (a *invocation) cmdDaemon(ctx context.Context, args []string) int {
	if len(args) > 0 && args[0] == "restart" {
		return a.cmdDaemonRestart(ctx, args[1:])
	}
	cfg := DaemonConfig{
		SocketPath: a.socketPath,
		ConfigDir:  defaultConfigDir(),
		StateDir:   strings.TrimSpace(os.Getenv(client.EnvStateDir)),
		Foreground: true,
	}

	fs := a.newFlagSet("daemon")
	fs.StringVar(&cfg.DBPath, "db", "", "SQLite database path (defaults to <state-dir>/"+store.DefaultDBName+")")
	fs.StringVar(&cfg.ConfigDir, "config-dir", cfg.ConfigDir, "Global configuration directory ($SWARX_CONFIG_DIR or ~/.config/swarx)")
	fs.StringVar(&cfg.StateDir, "state-dir", cfg.StateDir, "State directory ($SWARX_STATE_DIR or derived from --socket)")
	fs.BoolVar(&cfg.Foreground, "foreground", cfg.Foreground, "Run daemon in foreground")

	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}

	if a.socketPath != "" {
		cfg.SocketPath = a.socketPath
	}

	runner := a.DaemonRunner
	if runner == nil {
		runner = DefaultDaemonRunner
	}
	if runner == nil {
		return a.fail(protocol.NewError(
			protocol.ErrDaemonUnavailable,
			"daemon runner is not registered in this build",
		))
	}

	if err := runner(ctx, cfg); err != nil {
		return a.fail(err)
	}
	return 0
}

func (a *invocation) cmdDaemonRestart(ctx context.Context, args []string) int {
	var force bool
	fs := a.newFlagSet("daemon restart")
	fs.BoolVar(&force, "force", false, "Restart even when active tasks have running or starting workers")
	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() != 0 {
		return a.failArg("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if os.Getenv(client.EnvWorkerToken) != "" {
		return a.fail(protocol.NewError(protocol.ErrForbidden, "worker credentials cannot restart swarxd"))
	}

	probe := a.openClient(a.globalOpts, func(opts *client.Options) {
		opts.DisableAutoStart = true
	})

	report := DaemonRestartReport{SocketPath: probe.SocketPath()}
	if health, err := probe.Health(ctx); err == nil && health != nil {
		report.PreviousPID = health.PID
		report.PreviousBuildID = health.BuildID
		if !force {
			if busy, err := activeBusyWorkers(ctx, probe); err != nil {
				return a.fail(err)
			} else if len(busy) > 0 {
				return a.fail(protocol.Errorf(protocol.ErrConflict,
					"refusing restart while workers are active (%s); wait for them to finish or re-run with --force",
					strings.Join(busy, ", ")))
			}
		}
		if err := daemonTerminateFn(health.PID); err != nil {
			return a.fail(protocol.WrapError(protocol.ErrInternal, fmt.Sprintf("stop swarxd pid %d", health.PID), err))
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if !daemonAliveFn(health.PID) {
				if _, herr := probe.Health(ctx); herr != nil {
					break
				}
			}
			select {
			case <-ctx.Done():
				return a.fail(ctx.Err())
			case <-time.After(100 * time.Millisecond):
			}
		}
		if daemonAliveFn(health.PID) {
			return a.fail(protocol.Errorf(protocol.ErrTimeout, "swarxd pid %d did not exit within 5s", health.PID))
		}
	}

	starter := a.openClient(a.globalOpts, func(opts *client.Options) {
		opts.DisableAutoStart = false
	})
	if err := starter.EnsureDaemon(ctx); err != nil {
		return a.fail(err)
	}
	fresh, err := starter.Health(ctx)
	if err != nil {
		return a.fail(err)
	}
	report.PID = fresh.PID
	report.BuildID = fresh.BuildID
	report.Restarted = true

	return a.succeed(report, func(w io.Writer) {
		if report.PreviousPID > 0 {
			fmt.Fprintf(w, "Restarted swarxd: pid %d (build %s) -> pid %d (build %s)\n",
				report.PreviousPID, report.PreviousBuildID, report.PID, report.BuildID)
		} else {
			fmt.Fprintf(w, "Started swarxd: pid %d (build %s)\n", report.PID, report.BuildID)
		}
	})
}

func activeBusyWorkers(ctx context.Context, cli *client.Client) ([]string, error) {
	list, err := cli.ListTasks(ctx, client.ListTasksFilter{})
	if err != nil {
		return nil, err
	}
	var busy []string
	for _, t := range list.Tasks {
		if t.Status.Closed() {
			continue
		}
		snap, err := cli.GetTask(ctx, t.ID)
		if err != nil {
			return nil, err
		}
		for _, w := range snap.Workers {
			if w.Status.Active() {
				busy = append(busy, fmt.Sprintf("%s/@%s (%s)", t.ID, w.Name, w.Status))
			}
		}
	}
	return busy, nil
}

func (a *invocation) cmdMCP(ctx context.Context, args []string) int {
	var (
		modeStr   = string(mcp.ModeLead)
		taskID    string
		workerID  string
		token     string
		workspace string
		leadAgent string
	)

	fs := a.newFlagSet("mcp")
	fs.StringVar(&modeStr, "mode", modeStr, "MCP server isolation mode: lead or worker")
	fs.StringVar(&taskID, "task", "", "Task ID (required in worker mode)")
	fs.StringVar(&workerID, "worker", "", "Worker ID (required in worker mode)")
	fs.StringVar(&token, "token", token, "Worker authentication token (defaults to $SWARX_WORKER_TOKEN)")
	fs.StringVar(&workspace, "workspace", "", "Default workspace root path for lead mode")
	fs.StringVar(&leadAgent, "lead-agent", "", "Default foreground lead agent identifier")

	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}

	if token == "" {
		token = os.Getenv(client.EnvWorkerToken)
	}
	mode := mcp.Mode(strings.TrimSpace(modeStr))
	if !mode.Valid() {
		return a.failArg("invalid --mode %q (want lead or worker)", modeStr)
	}
	if mode == mcp.ModeWorker && strings.TrimSpace(token) == "" {
		return a.failArg("worker mode requires --token or %s", client.EnvWorkerToken)
	}
	if mode == mcp.ModeLead && workspace == "" {
		workspace = a.defaultWorkspace("")
	}

	cli := a.openClient(a.globalOpts, func(opts *client.Options) {
		if mode == mcp.ModeWorker {
			opts.WorkerToken = token
			opts.WorkerID = workerID
		}
	})

	var toolsListed func() error
	if path := os.Getenv(protocol.EnvWorkerToolsReady); mode == mcp.ModeWorker && path != "" {
		// The ACP launcher removes its private directory before prompting.
		// Further tools/list requests on this binding need no acknowledgement.
		toolsListed = sync.OnceValue(func() error {
			err := os.Mkdir(path, 0700)
			// A later relaunch by the client may outlive the startup check.
			if os.IsNotExist(err) || os.IsExist(err) {
				return nil
			}
			return err
		})
	}
	srv, err := mcp.NewServer(cli, mcp.Config{
		Mode: mode,

		TaskID:               taskID,
		WorkerID:             workerID,
		WorkerToken:          token,
		OnToolsListed:        toolsListed,
		ContextEnabled:       mode == mcp.ModeWorker && os.Getenv(protocol.EnvContextEnabled) == "1",
		DefaultWorkspacePath: workspace,
		DefaultLeadAgent:     leadAgent,
		ServerVersion:        Version,
		Stderr:               a.Stderr,
	})
	if err != nil {
		return a.fail(err)
	}

	if err := srv.Serve(ctx, a.Stdin, a.Stdout); err != nil {
		return a.fail(err)
	}
	return 0
}
