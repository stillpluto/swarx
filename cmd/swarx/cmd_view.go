package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/web/taskview"
)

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

// The foreground command owns this loopback listener. Closing it stops observation.
func (a *invocation) cmdView(ctx context.Context, args []string) int {
	fs := a.newFlagSet("view")
	task := fs.String("task", "", "Task ID (required)")
	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}
	id := strings.TrimSpace(*task)
	if fs.NArg() != 0 || id == "" || id == "." || id == ".." || strings.Contains(id, "/") {
		return a.failArg("usage: swarx view --task ID")
	}
	if os.Getenv("SWARX_WORKER_TOKEN") != "" || os.Getenv("SWARX_WORKER_ID") != "" {
		return a.fail(protocol.NewError(protocol.ErrForbidden, "view requires a foreground session"))
	}
	cli := a.client()
	if _, err := cli.GetTask(ctx, id); err != nil {
		return a.fail(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return a.fail(err)
	}
	defer listener.Close()
	host := listener.Addr().String()
	server := &http.Server{Handler: taskview.NewHandler(host, id, cli), ReadHeaderTimeout: 5 * time.Second}
	defer server.Close()
	stop := context.AfterFunc(ctx, func() { server.Close() })
	defer stop()
	address := "http://" + host + "/"
	a.succeed(map[string]string{"url": address, "task_id": id}, func(w io.Writer) {
		fmt.Fprintf(w, "Task %s: %s  (Ctrl+C to stop)\n", id, address)
		if err := openBrowser(address); err != nil {
			fmt.Fprintf(a.Stderr, "Browser unavailable (%v). Open the link manually.\n", err)
		}
	})
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return a.fail(err)
	}
	return 0
}
