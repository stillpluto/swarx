package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestOnlyExplicitViewLaunchesBrowser(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("SWARX_WORKER_ID", "")
	t.Setenv("SWARX_WORKER_TOKEN", "")
	t.Setenv("SWARX_TASK_ID", "different")
	log := filepath.Join(dir, "browser")
	t.Setenv("LAUNCH_LOG", log)
	for _, command := range []string{"open", "xdg-open"} {
		testutil.NoError(t, os.WriteFile(filepath.Join(dir, command), []byte("#!/bin/sh\necho \"$1\" >> \"$LAUNCH_LOG\"\n"), 0755))
	}
	md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		task := protocol.Task{ID: "first", Round: 2}
		switch r.Method + " " + r.URL.RequestURI() {
		case "POST /v2/tasks":
			testutil.WriteJSON(w, 201, protocol.CreateTaskResponse{Task: task})
		case "POST /v2/tasks/first/reopen", "GET /v2/tasks/first":
			testutil.WriteJSON(w, 200, protocol.TaskSnapshot{Task: task, NextAction: "inspect report"})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
	})
	runAppOK(t, md.sock, "create", "--lead-agent", "claude", "--title", "check", "--goal", "review")
	runAppOK(t, md.sock, "reopen", "--task", "first", "--isolated")
	if _, err := os.Stat(log); !os.IsNotExist(err) || md.Count() != 2 || md.Last().Body["isolated"] != true {
		t.Fatal("create or reopen opened a view, or omitted round isolation")
	}

	app, _, stderr := newTestApp(md.sock, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- app.Run(ctx, []string{"view", "--task", "first"}) }()
	var url string
	for url == "" {
		select {
		case code := <-done:
			t.Fatalf("view exited %d: %s", code, stderr)
		case <-time.After(10 * time.Millisecond):
			raw, _ := os.ReadFile(log)
			url = strings.TrimSpace(string(raw))
		}
	}
	if !strings.HasPrefix(url, "http://127.0.0.1:") || strings.Contains(url, "\n") {
		t.Fatal("expected one loopback launch")
	}
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Get(url + "api/task")
	testutil.NoError(t, err)
	defer resp.Body.Close()
	var snap protocol.TaskSnapshot
	testutil.NoError(t, json.NewDecoder(resp.Body).Decode(&snap))
	if snap.Task.ID != "first" || snap.NextAction != "inspect report" {
		t.Fatalf("wrong snapshot %+v", snap)
	}
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("view exited %d: %s", code, stderr)
	}
}
