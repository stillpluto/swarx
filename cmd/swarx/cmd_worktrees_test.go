package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestWorktreesCLI(t *testing.T) {
	t.Setenv(client.EnvWorkerToken, "")
	t.Setenv("SWARX_TASK_ID", "context-task")
	md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method != http.MethodPost || r.URL.Path != "/v2/worktrees" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		var req protocol.WorktreesRequest
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("invalid worktrees request: %v", err)
		}
		items := []protocol.WorktreeInfo{
			{TaskID: "task-1", TaskTitle: "Fix tests", WorkerID: "worker-1", WorkerName: "builder", Round: 2, Status: protocol.TaskCompleted, Path: "/tmp/clean", Branch: "swarx/clean", Bytes: 2048, Removable: !req.Apply, Removed: req.Apply},
			{TaskID: "task-1", TaskTitle: "Fix tests", WorkerID: "worker-2", WorkerName: "reviewer", Round: 2, Status: protocol.TaskCompleted, Path: "/tmp/dirty", Branch: "swarx/dirty", Bytes: 128, Reason: "uncommitted changes"},
		}
		if req.WorkerID == "worker-1" {
			items = items[:1]
		}
		resp := protocol.WorktreesResponse{Items: items}
		if req.TaskID == "" && req.WorkerID == "" {
			resp.OrphanCount = 1
			resp.OrphanBytes = 256
		}
		testutil.WriteJSON(w, http.StatusOK, resp)
	})
	checkRequest := func(want protocol.WorktreesRequest, count int) {
		t.Helper()
		if md.Count() != count {
			t.Fatalf("requests: got %d want %d", md.Count(), count)
		}
		raw, err := json.Marshal(md.Last().Body)
		if err != nil {
			t.Fatal(err)
		}
		var got protocol.WorktreesRequest
		if err := json.Unmarshal(raw, &got); err != nil || got != want {
			t.Fatalf("request: got %+v, want %+v (err %v)", got, want, err)
		}
	}
	checkText := func(out string, fragments ...string) {
		t.Helper()
		for _, want := range fragments {
			if !strings.Contains(out, want) {
				t.Fatalf("missing %q in %q", want, out)
			}
		}
	}

	out := runAppOK(t, md.sock, "worktrees", "list")
	checkRequest(protocol.WorktreesRequest{}, 1)
	checkText(out, "estimated sizes", "worker builder (worker-1): 2.0 KiB (2048 bytes)", "eligible for cleanup", "protected: uncommitted changes", "swarx/clean", "Cleanup retains branches", "1, estimated 256 bytes", "Total estimated size: 2.4 KiB (2432 bytes)", "Estimated reclaimable size: 2.0 KiB (2048 bytes)", "Reclaimed disk space may differ")

	out = runAppOK(t, md.sock, "worktrees", "cleanup")
	checkRequest(protocol.WorktreesRequest{}, 2)
	checkText(out, "Cleanup preview", "no worktrees removed")

	report := runAppJSON[protocol.WorktreesResponse](t, md.sock, "worktrees", "list", "--task", "task-1", "--worker", "worker-1", "--json")
	checkRequest(protocol.WorktreesRequest{TaskID: "task-1", WorkerID: "worker-1"}, 3)
	if len(report.Items) != 1 || report.Items[0].WorkerID != "worker-1" || !report.Items[0].Removable || report.Items[0].Removed || report.OrphanCount != 0 || report.OrphanBytes != 0 {
		t.Fatalf("list response: %+v", report)
	}

	report = runAppJSON[protocol.WorktreesResponse](t, md.sock, "worktrees", "cleanup", "--task", "task-1", "--worker", "worker-1", "--apply", "--json")
	checkRequest(protocol.WorktreesRequest{TaskID: "task-1", WorkerID: "worker-1", Apply: true}, 4)
	if len(report.Items) != 1 || report.Items[0].WorkerID != "worker-1" || !report.Items[0].Removed {
		t.Fatalf("cleanup response: %+v", report)
	}
	out = runAppOK(t, md.sock, "worktrees", "cleanup", "--task", "task-1", "--apply")
	checkRequest(protocol.WorktreesRequest{TaskID: "task-1", Apply: true}, 5)
	checkText(out, "Cleanup results", "Estimated size before cleanup: 2.1 KiB (2176 bytes)", "Estimated size of removed worktrees: 2.0 KiB (2048 bytes)")
	if strings.Contains(out, "Unregistered or legacy directories") {
		t.Fatalf("filtered cleanup should not display unknown directory estimates: %q", out)
	}

	runAppErr(t, md.sock, protocol.ErrInvalidArgument, "worktrees", "cleanup", "--apply", "--json")
	runAppErr(t, md.sock, protocol.ErrInvalidArgument, "worktrees", "cleanup", "--apply", "--task", " ", "--json")
	runAppErr(t, md.sock, protocol.ErrInvalidArgument, "worktrees", "cleanup", "--force", "--json")
	runAppErr(t, md.sock, protocol.ErrInvalidArgument, "worktrees", "cleanup", "--orphans", "--task", "task-1", "--json")
	runAppErr(t, md.sock, protocol.ErrInvalidArgument, "--json", "worktrees", "list", "--task", "task-1", "--apply")

	_ = runAppJSON[protocol.WorktreesResponse](t, md.sock, "worktrees", "cleanup", "--task", "task-1", "--force", "--apply", "--json")
	checkRequest(protocol.WorktreesRequest{TaskID: "task-1", Force: true, Apply: true}, 6)
	_ = runAppJSON[protocol.WorktreesResponse](t, md.sock, "worktrees", "cleanup", "--orphans", "--apply", "--json")
	checkRequest(protocol.WorktreesRequest{Orphans: true, Apply: true}, 7)

	t.Setenv(client.EnvWorkerToken, "fixture-token")
	runAppErr(t, md.sock, protocol.ErrForbidden, "worktrees", "list", "--json")
	runAppErr(t, md.sock, protocol.ErrForbidden, "worktrees", "cleanup", "--task", "task-1", "--apply", "--json")
	if md.Count() != 7 {
		t.Fatal("invalid or worker-authenticated worktrees command called daemon")
	}
}
