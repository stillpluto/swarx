package main

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestParseScutilProxy(t *testing.T) {
	sample := `<dictionary> {
  ExceptionsList : <array> {
    0 : 127.0.0.1
    1 : 192.168.0.0/16
    2 : localhost
    3 : *.local
    4 : <local>
  }
  HTTPEnable : 1
  HTTPPort : 7897
  HTTPProxy : 127.0.0.1
  HTTPSEnable : 1
  HTTPSPort : 7897
  HTTPSProxy : 127.0.0.1
  SOCKSEnable : 1
  SOCKSPort : 7897
  SOCKSProxy : 127.0.0.1
}`
	got := parseScutilProxy(sample, "corp.internal")
	if got["HTTP_PROXY"] != "http://127.0.0.1:7897" || got["HTTPS_PROXY"] != "http://127.0.0.1:7897" {
		t.Fatalf("unexpected proxy endpoints: %+v", got)
	}
	if _, hasAll := got["ALL_PROXY"]; hasAll {
		t.Fatalf("should not set ALL_PROXY when HTTP/HTTPS are enabled: %+v", got)
	}
	if got["NO_PROXY"] != "corp.internal,127.0.0.1,localhost,192.168.0.0/16,*.local" {
		t.Fatalf("unexpected NO_PROXY: %q", got["NO_PROXY"])
	}

	socksOnly := `<dictionary> {
  HTTPEnable : 0
  HTTPSEnable : 0
  SOCKSEnable : 1
  SOCKSPort : 1080
  SOCKSProxy : 127.0.0.1
}`
	gotSocks := parseScutilProxy(socksOnly, "")
	if gotSocks["ALL_PROXY"] != "socks5://127.0.0.1:1080" || gotSocks["NO_PROXY"] != "127.0.0.1,localhost" {
		t.Fatalf("unexpected socks fallback: %+v", gotSocks)
	}

	disabled := `<dictionary> {
  HTTPEnable : 0
  HTTPSEnable : 0
  SOCKSEnable : 0
}`
	if gotDisabled := parseScutilProxy(disabled, ""); len(gotDisabled) != 0 {
		t.Fatalf("expected empty map when proxies disabled: %+v", gotDisabled)
	}

	if hasExplicitProxy([]string{"HOME=/tmp", "HTTP_PROXY="}) {
		t.Fatal("empty HTTP_PROXY should not count as explicit")
	}
	if !hasExplicitProxy([]string{"HOME=/tmp", "https_proxy=http://127.0.0.1:8080"}) {
		t.Fatal("lowercase https_proxy should count as explicit")
	}
}

func TestDaemonRestartRespectsActiveWorkersAndRestartsWhenIdle(t *testing.T) {
	t.Setenv(client.EnvWorkerToken, "")

	var workerStatus = protocol.WorkerRunning
	var currentPID = 4201
	var currentBuild = "build-old"
	var alive = true
	var terminated []int

	origTerm, origAlive := daemonTerminateFn, daemonAliveFn
	t.Cleanup(func() {
		daemonTerminateFn, daemonAliveFn = origTerm, origAlive
	})
	daemonTerminateFn = func(pid int) error {
		terminated = append(terminated, pid)
		alive = false
		return nil
	}
	daemonAliveFn = func(pid int) bool {
		return alive && pid == 4201
	}

	md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch r.URL.Path {
		case protocol.PathHealth:
			if !alive && currentPID == 4201 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			testutil.WriteJSON(w, http.StatusOK, protocol.HealthResponse{
				Status: "ok", PID: currentPID, BuildID: currentBuild, APIVersion: protocol.APIVersion,
			})
		case protocol.PathTasks:
			testutil.WriteJSON(w, http.StatusOK, protocol.ListTasksResponse{
				Tasks: []protocol.Task{{ID: "task-1", Status: protocol.TaskWaitingConfirmation}},
			})
		case "/v2/tasks/task-1":
			testutil.WriteJSON(w, http.StatusOK, protocol.TaskSnapshot{
				Task:    protocol.Task{ID: "task-1", Status: protocol.TaskWaitingConfirmation},
				Workers: []protocol.Worker{{ID: "w-1", Name: "builder", Status: workerStatus}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	// 1. Refuse restart while a worker is actively running.
	runAppErr(t, md.sock, protocol.ErrConflict, "daemon", "restart", "--json")
	if len(terminated) != 0 {
		t.Fatalf("should not stop daemon while worker is active: %v", terminated)
	}

	// 2. Once workers are idle, restart stops old PID and launches new daemon.
	workerStatus = protocol.WorkerIdle
	app, stdout, stderr := newTestApp(md.sock, nil)
	app.ClientFactory = func(opts client.Options) *client.Client {
		opts.SocketPath = md.sock
		opts.StartDaemon = func(_ context.Context, _ string) error {
			currentPID = 4202
			currentBuild = "build-new"
			alive = true
			return nil
		}
		return client.New(opts)
	}
	if code := app.Run(context.Background(), []string{"daemon", "restart"}); code != 0 {
		t.Fatalf("daemon restart failed: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if len(terminated) != 1 || terminated[0] != 4201 {
		t.Fatalf("expected old pid 4201 terminated, got %v", terminated)
	}
	if !strings.Contains(stdout.String(), "pid 4201 (build build-old) -> pid 4202 (build build-new)") {
		t.Fatalf("unexpected restart output: %q", stdout.String())
	}

	// 3. Worker credentials cannot restart daemon.
	t.Setenv(client.EnvWorkerToken, "secret-worker-token")
	runAppErr(t, md.sock, protocol.ErrForbidden, "daemon", "restart", "--json")
}
