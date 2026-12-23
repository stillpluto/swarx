package main

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
)

func TestDebugWorkerUsage(t *testing.T) {
	t.Setenv(client.EnvWorkerToken, "")
	md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if r.Method != http.MethodGet || r.URL.Path != "/v2/tasks/task-demo/debug/worker-usage" {
			t.Errorf("unexpected debug request: %s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"task_id":"task-demo","round":2,"workers":[
			{"name":"one","driver":"codex","context":{"used":35,"size":200,"peak_used":110},"session_totals":{"input":75,"output":5,"cache_read":0}},
			{"name":"other","driver":"agy","unavailable":"no usage reported"}]}`))
	})
	report := runAppJSON[protocol.WorkerUsageReport](t, md.sock, "debug", "worker-usage", "--task", "task-demo", "--json")
	if report.Round != 2 || len(report.Workers) != 2 || report.Workers[0].Context.Peak != 110 || report.Workers[0].Tokens.Reasoning != nil {
		t.Fatalf("debug report: %+v", report)
	}
	out := runAppOK(t, md.sock, "debug", "worker-usage", "--task", "task-demo")
	for _, want := range []string{"context=35/200 peak=110", "input=75 output=5 cache_read=0", "unavailable"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in %q", want, out)
		}
	}
	t.Setenv(client.EnvWorkerToken, "fixture-token")
	runAppErr(t, md.sock, protocol.ErrForbidden, "--json", "debug", "worker-usage", "--task", "task-demo")
	if md.Count() != 2 {
		t.Fatal("worker-authenticated debug called daemon")
	}
}

func TestDebugWorkerUsageNeverStartsDaemon(t *testing.T) {
	t.Setenv(client.EnvWorkerToken, "")
	app, _, _ := newTestApp("", nil)
	var resolved bool
	app.ClientFactory = func(opts client.Options) *client.Client {
		resolved = opts.DisableAutoStart
		opts.SocketPath = filepath.Join(t.TempDir(), "missing.sock")
		opts.StartDaemon = func(context.Context, string) error {
			t.Error("debug attempted to start a daemon")
			return errors.New("unexpected daemon start")
		}
		return client.New(opts)
	}
	if code := app.Run(context.Background(), []string{"debug", "worker-usage", "--task", "task-demo"}); code != 1 || !resolved {
		t.Fatalf("debug should fail when daemon is offline (exit %d, no-auto-start %v)", code, resolved)
	}
}
