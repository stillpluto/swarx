package main

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestStatusOverviewCLI(t *testing.T) {
	t.Setenv("SWARX_TASK_ID", "unrelated")
	md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method != "POST" || r.URL.Path != "/v2/tasks/status" {
			t.Errorf("unexpected route %s %s", r.Method, r.URL.Path)
		}
		testutil.WriteJSON(w, http.StatusOK, protocol.OverviewResponse{Tasks: []protocol.TaskOverview{{TaskID: "a", Title: "Ready", ReadyToComplete: true, NextAction: "Inspect the report."}}, Next: map[string]int64{"a": 4, "b": 7}})
	})
	out := runAppOK(t, md.sock, "status", "--task", "a", "--task", "b")
	if !strings.Contains(out, "Inspect the report.") || !strings.Contains(out, `--since-seqs '{"a":4,"b":7}'`) || !reflect.DeepEqual(md.Last().Body["task_ids"], []any{"a", "b"}) {
		t.Fatalf("wrong overview output or task set: %s", out)
	}
	resp := runAppJSON[protocol.OverviewResponse](t, md.sock, "--json", "status", "--since-seqs", `{"a":4,"b":7}`, "--timeout", "30")
	if resp.Next["b"] != 7 || md.Last().Body["task_ids"] != nil || md.Last().Body["timeout_seconds"] != float64(30) {
		t.Fatal("continuation lost cursors or included unrelated context")
	}
	for _, args := range [][]string{{"--task", "a,a"}, {"--task", "a,b", "--since-seqs", `{"c":2}`}, {"--since-seqs", `{"a":-1}`}, {"--task", "a,b", "--timeout", "10"}} {
		runAppErr(t, md.sock, protocol.ErrInvalidArgument, append([]string{"--json", "status"}, args...)...)
	}
	if md.Count() != 2 {
		t.Fatal("invalid overview started a request")
	}
}

func TestWaitManyCLI(t *testing.T) {
	t.Setenv("SWARX_TASK_ID", "unrelated")
	events := []protocol.WaitEvent{
		{Type: protocol.EventReadyForLead, TaskID: "a", Seq: 4, WorkerID: "w-1", WorkerName: "fixer", Summary: "ready", Timestamp: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
		{Type: protocol.EventClarificationRequested, TaskID: "b", Seq: 2, WorkerID: "w-2", WorkerName: "reviewer", Summary: "question", Timestamp: time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)},
	}
	md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method != http.MethodPost || r.URL.Path != "/v2/tasks/wait" {
			t.Errorf("unexpected multi-task wait route: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req protocol.WaitManyRequest
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("invalid wait request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.TimeoutSeconds == 1 {
			testutil.WriteJSON(w, http.StatusOK, protocol.WaitManyResponse{Events: []protocol.WaitEvent{}})
			return
		}
		testutil.WriteJSON(w, http.StatusOK, protocol.WaitManyResponse{Events: events})
	})

	for _, args := range [][]string{
		{"--task", "a", "--task", "b"},
		{"--task", " a, b "},
	} {
		before := md.Count()
		resp := runAppJSON[protocol.WaitManyResponse](t, md.sock, append([]string{"--json", "wait", "--timeout", "5"}, args...)...)
		if !reflect.DeepEqual(resp.Events, events) {
			t.Fatalf("unexpected events for %v: %+v", args, resp)
		}
		wantBody := map[string]any{"task_ids": []any{"a", "b"}, "timeout_seconds": float64(5)}
		if md.Count() != before+1 || !reflect.DeepEqual(md.Last().Body, wantBody) {
			t.Fatalf("unexpected requests for %v: %+v", args, md.Last())
		}
	}

	out := runAppOK(t, md.sock, "wait", "--task", "a,b")
	if want := "[ready_for_lead] task=a seq=4 worker=fixer: ready\n[clarification_requested] task=b seq=2 worker=reviewer: question\n"; out != want {
		t.Fatalf("unexpected wait output: %q", out)
	}
	if md.Last().Body["timeout_seconds"] != float64(60) {
		t.Fatalf("unexpected default timeout: %+v", md.Last().Body)
	}

	resp := runAppJSON[protocol.WaitManyResponse](t, md.sock, "--json", "wait", "--task", "a,b", "--timeout", "1")
	if resp.Events == nil || len(resp.Events) != 0 {
		t.Fatalf("timeout must return an empty event array: %+v", resp)
	}
	if out := runAppOK(t, md.sock, "wait", "--task", "a,b", "--timeout", "1"); out != "[heartbeat] no actionable events\n" {
		t.Fatalf("unexpected timeout output: %q", out)
	}

	before := md.Count()
	for _, args := range [][]string{
		{"--task", "a,b", "--since-seq", "0"},
		{"--task", "a", "--task", "a"},
		{"--task", "a, "},
		{"--task", "", "--task", "b"},
		{"--task", "a,b", "c"},
	} {
		runAppErr(t, md.sock, protocol.ErrInvalidArgument, append([]string{"--json", "wait"}, args...)...)
	}
	if md.Count() != before {
		t.Fatal("invalid multi-task waits must not contact the daemon")
	}
}

func TestWaitSingleCLI(t *testing.T) {
	t.Setenv("SWARX_TASK_ID", "context-task")
	md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if r.Method != http.MethodPost || (r.URL.Path != "/v2/tasks/a/wait" && r.URL.Path != "/v2/tasks/context-task/wait") {
			t.Errorf("unexpected single-task wait route: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		testutil.WriteJSON(w, http.StatusOK, protocol.WaitResponse{Event: protocol.WaitEvent{Type: protocol.EventHeartbeat}})
	})

	for _, args := range [][]string{nil, {"--task", " "}} {
		resp := runAppJSON[protocol.WaitResponse](t, md.sock, append([]string{"--json", "wait"}, args...)...)
		req := md.Last()
		if resp.Event.Type != protocol.EventHeartbeat || req.Path != "/v2/tasks/context-task/wait" || req.Body["since_seq"] != nil || req.Body["timeout_seconds"] != float64(60) {
			t.Fatalf("unexpected default single-task wait: %+v %+v", req, resp)
		}
	}

	runAppJSON[protocol.WaitResponse](t, md.sock, "--json", "wait", "--task", " a ", "--since-seq", "0", "--timeout", "5")
	if req := md.Last(); req.Path != "/v2/tasks/a/wait" || req.Body["since_seq"] != float64(0) || req.Body["timeout_seconds"] != float64(5) {
		t.Fatalf("single-task replay must preserve explicit parameters: %+v", req)
	}

	t.Setenv("SWARX_TASK_ID", "")
	before := md.Count()
	runAppErr(t, md.sock, protocol.ErrInvalidArgument, "--json", "wait")
	if md.Count() != before {
		t.Fatal("missing task must not contact the daemon")
	}
}
