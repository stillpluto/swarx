package main

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
)

// Only the foreground process knows which host tools or desktop are available.
// Never launch a browser from the daemon or while processing a worker request.
func (a *invocation) openTaskView(ctx context.Context, taskID, mode string) *protocol.TaskView {
	if mode == "off" || os.Getenv("SWARX_WORKER_TOKEN") != "" {
		return nil
	}
	// Opening a view is optional. In particular, do not turn a successful create
	// into a retriable failure (which could create a second task).
	viewCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	view, err := a.client().TaskView(viewCtx, taskID)
	if err != nil {
		warning := "Task view unavailable: " + err.Error()
		if protocol.IsCode(err, protocol.ErrNotFound) {
			warning = "Task or view endpoint not found. Check the task ID and daemon version with swarx doctor."
		}
		return &protocol.TaskView{Target: "link", Warning: warning}
	}
	u, err := url.Parse(view.URL)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.User != nil {
		return &protocol.TaskView{Target: "link", Warning: "The daemon returned an invalid local view URL."}
	}
	if mode == "panel" {
		view.Target = "panel"
		return view
	}
	if view.Target == "existing" && a.name != "view" {
		return view
	}
	view.Target = "link"
	if mode == "auto" && (os.Getenv("CI") != "" || os.Getenv("SSH_CONNECTION") != "" ||
		(runtime.GOOS == "linux" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "")) {
		view.Warning = "Automatic browser launch skipped in this session. Open the link on the daemon host."
		return view
	}
	if err := openBrowser(view.URL); err != nil {
		view.Warning = fmt.Sprintf("Could not open the browser (%v). Open the task link manually.", err)
		return view
	}
	view.Target = "browser"
	return view
}

func openBrowser(address string) error {
	program := "xdg-open"
	if runtime.GOOS == "darwin" {
		program = "open"
	}
	cmd := exec.Command(program, address)
	if err := cmd.Start(); err != nil {
		return err
	}
	// Some Linux launchers run for the lifetime of their browser window.
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(time.Second):
		return nil
	}
}

func printView(w io.Writer, view *protocol.TaskView) {
	if view == nil {
		return
	}
	if view.URL != "" {
		fmt.Fprintf(w, "Task view (%s): %s\n", view.Target, view.URL)
	}
	if view.Warning != "" {
		fmt.Fprintln(w, view.Warning)
	}
}

func (a *invocation) cmdView(ctx context.Context, args []string) int {
	var taskID string
	fs := a.taskFlagSet("view", &taskID)
	if code, ok := a.parseTaskFlags(ctx, fs, args, &taskID, true); !ok {
		return code
	}
	if a.viewMode == "off" {
		return a.failArg("task view is disabled; select --view panel or --view browser")
	}
	view := a.openTaskView(ctx, taskID, a.viewMode)
	if view == nil {
		return a.fail(protocol.NewError(protocol.ErrForbidden, "task views require a foreground session"))
	}
	if view.URL == "" {
		return a.fail(protocol.NewError(protocol.ErrDaemonUnavailable, view.Warning))
	}
	return a.succeed(view, func(w io.Writer) { printView(w, view) })
}

func defaultViewMode() string {
	if mode := strings.TrimSpace(os.Getenv("SWARX_VIEW")); mode != "" {
		return mode
	}
	return "auto"
}
