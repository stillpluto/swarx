package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

type mockDaemon struct {
	sock string
	testutil.RequestLog
}

func startMockDaemon(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, body []byte)) (*mockDaemon, *client.Client) {
	t.Helper()
	md := &mockDaemon{sock: filepath.Join(testutil.ShortTempDir(t, "osw-mcp-*"), "d.sock")}
	testutil.StartUnixHTTPGracefully(t, md.sock, md.Wrap(handler))
	cli := client.New(client.Options{SocketPath: md.sock, DisableAutoStart: true})
	t.Cleanup(func() { _ = cli.Close() })
	return md, cli
}

type stdioHarness struct{ *testutil.RPCPeer[Response] }

func startStdioServer(t *testing.T, srv *Server) *stdioHarness {
	t.Helper()
	h := &stdioHarness{testutil.StartRPC[Response](t, srv.Serve, 2*time.Second)}
	t.Cleanup(h.Close)
	return h
}

func (h *stdioHarness) sendTool(id any, name string, args map[string]any) {
	h.T.Helper()
	h.Send(map[string]any{
		"jsonrpc": "2.0", "id": id, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args},
	})
}

func decodeToolResult(t *testing.T, resp Response) CallToolResult {
	t.Helper()
	if resp.Error != nil {
		t.Fatalf("expected tool result, got RPC error: %+v", resp.Error)
	}
	b, err := json.Marshal(resp.Result)
	testutil.NoError(t, err, "re-marshal result")
	var res CallToolResult
	testutil.NoError(t, json.Unmarshal(b, &res), "unmarshal CallToolResult")
	return res
}

func listToolNames(t *testing.T, h *stdioHarness, id int) []string {
	t.Helper()
	h.Send(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/list"})
	b, _ := json.Marshal(h.Receive().Result)
	var listRes ToolsListResult
	testutil.NoError(t, json.Unmarshal(b, &listRes), "unmarshal ToolsListResult")
	names := make([]string, 0, len(listRes.Tools))
	for _, tool := range listRes.Tools {
		names = append(names, tool.Name)
	}
	sort.Strings(names)
	return names
}

func TestHandshakeAndModeToolLists(t *testing.T) {
	_, cli := startMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		w.WriteHeader(http.StatusOK)
	})

	leadSrv, err := NewServer(cli, Config{Mode: ModeLead})
	testutil.NoError(t, err, "NewServer lead")
	h := startStdioServer(t, leadSrv)

	h.Send(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"clientInfo":      map[string]any{"name": "test-client", "version": "1.0"},
		},
	})
	initResp := h.Receive()
	if initResp.Error != nil {
		t.Fatalf("initialize error: %+v", initResp.Error)
	}
	initBytes, _ := json.Marshal(initResp.Result)
	var initRes InitializeResult
	_ = json.Unmarshal(initBytes, &initRes)
	if initRes.ProtocolVersion != "2025-03-26" || initRes.ServerInfo.Name != "swarx" || initRes.Capabilities.Tools == nil {
		t.Fatalf("unexpected initialize result: %+v", initRes)
	}

	// Notification must produce NO response before next ping response.
	h.Send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	h.Send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "ping"})
	if pingResp := h.Receive(); string(pingResp.ID) != "2" || pingResp.Error != nil {
		t.Fatalf("expected ping response id=2 (proving initialized emitted nothing), got %+v", pingResp)
	}

	wantLead := []string{"swarm_board", "swarm_create", "swarm_list_profiles", "swarm_manage", "swarm_post", "swarm_set_profile", "swarm_spawn", "swarm_status", "swarm_team", "swarm_wait"}
	gotLead := listToolNames(t, h, 3)
	if !slices.Equal(gotLead, wantLead) {
		t.Fatalf("lead tools mismatch:\ngot:  %v\nwant: %v", gotLead, wantLead)
	}

	// Worker mode tools/list must expose only worker_* tools.
	workerSrv, err := NewServer(cli, Config{Mode: ModeWorker, TaskID: "t-1", WorkerID: "w-1", WorkerToken: "tok"})
	testutil.NoError(t, err, "NewServer worker")
	gotWorker := listToolNames(t, startStdioServer(t, workerSrv), 10)
	wantWorker := []string{"worker_ask_lead", "worker_diff", "worker_post", "worker_read_board", "worker_submit", "worker_verdict"}
	for _, name := range gotWorker {
		if strings.HasPrefix(name, "swarm_") {
			t.Fatalf("worker mode leaked privileged tool %q", name)
		}
	}
	if !slices.Equal(gotWorker, wantWorker) {
		t.Fatalf("worker tools mismatch:\ngot:  %v\nwant: %v", gotWorker, wantWorker)
	}
}

func TestLeadModeTools(t *testing.T) {
	t.Setenv("SWARX_TASK_ID", "")
	md, cli := startMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) { fmt.Fprint(w, `{}`) })
	srv, err := NewServer(cli, Config{Mode: ModeLead, DefaultWorkspacePath: "/repo", DefaultLeadAgent: "pi"})
	testutil.NoError(t, err, "server")
	h := startStdioServer(t, srv)
	for i, tc := range []struct{ name, arguments, path, key, want string }{
		{"swarm_create", `{"title":"x","goal":"y","isolated":true}`, "/v2/tasks", "isolated", "true"},
		{"swarm_create", `{"title":"x","goal":"y","reuse_task_id":"t","reopen":true}`, "/v2/tasks", "reopen", "true"},
		{"swarm_list_profiles", `{}`, "/v2/profiles", "include_models", "<nil>"},
		{"swarm_list_profiles", `{"include_models":true}`, "/v2/profiles", "include_models", "true"},
		{"swarm_list_profiles", `{"include_models":true,"agent":"opencode"}`, "/v2/profiles", "agent", "opencode"},
		{"swarm_set_profile", `{"scope":"repo","id":"review","agent":"agy"}`, "/v2/profiles/set", "workspace_path", "/repo"},
		{"swarm_spawn", `{"task_id":"t","profile_id":"self","name":"a","role":"general","initial_assignment":"review","brief":"check"}`, "/v2/tasks/t/workers", "initial_assignment", "review"},
		{"swarm_status", `{"task_id":"t"}`, "/v2/tasks/t", "", ""},
		{"swarm_board", `{"task_id":"t","seqs":[1,3]}`, "/v2/tasks/t/board", "", ""},
		{"swarm_wait", `{"task_id":"t"}`, "/v2/tasks/t/wait", "since_seq", "<nil>"},
		{"swarm_wait", `{"task_ids":["a","b"]}`, "/v2/tasks/wait", "task_ids", "[a b]"},
		{"swarm_post", `{"task_id":"t","to":["a"],"kind":"assignment","assignment_type":"review","body":"check"}`, "/v2/tasks/t/board", "to", "[a]"},
		{"swarm_manage", `{"task_id":"t","worker_id":"a","action":"stop","reason":"pause"}`, "/v2/tasks/t/workers/a/stop", "reason", "pause"},
		{"swarm_manage", `{"task_id":"t","worker_id":"a","action":"retry","prompt":"again"}`, "/v2/tasks/t/workers/a/retry", "prompt", "again"},
		{"swarm_manage", `{"task_id":"t","worker_id":"a","action":"switch_profile","profile_id":"b"}`, "/v2/tasks/t/workers/a/switch-profile", "profile_id", "b"},
		{"swarm_manage", `{"task_id":"t","action":"accept","delivery_seq":2,"summary":"checked"}`, "/v2/tasks/t/verdict", "result", "pass"},
		{"swarm_manage", `{"task_id":"t","action":"discard","assignment_seq":1,"summary":"draft only"}`, "/v2/tasks/t/verdict", "assignment_seq", "1"},
		{"swarm_manage", `{"task_id":"t","action":"discard","assignment_seq":3,"replacement_seq":11,"summary":"review replaced"}`, "/v2/tasks/t/verdict", "replacement_seq", "11"},
		{"swarm_manage", `{"task_id":"t","action":"discard","delivery_seqs":[2,3],"summary":"not selected"}`, "/v2/tasks/t/verdict", "result", "discard"},
		{"swarm_manage", `{"task_id":"t","action":"merge","worker_id":"w","target_branch":"main","expected_sha":"abc","user_authorized":true}`, "/v2/tasks/t/merge", "user_authorized", "true"},
		{"swarm_manage", `{"task_id":"t","action":"archive"}`, "/v2/tasks/t/archive", "", ""},
		{"swarm_manage", `{"task_id":"t","action":"restore"}`, "/v2/tasks/t/restore", "", ""},
		{"swarm_manage", `{"task_id":"t","action":"complete","discard_assignments":[1,3],"summary":"covered"}`, "/v2/tasks/t/complete", "discard_assignments", "[1 3]"},
		{"swarm_manage", `{"task_id":"t","action":"complete","summary":"done"}`, "/v2/tasks/t/complete", "summary", "done"},
	} {
		var args map[string]any
		testutil.NoError(t, json.Unmarshal([]byte(tc.arguments), &args), "args")
		h.sendTool(i+1, tc.name, args)
		res := decodeToolResult(t, h.Receive())
		req := md.Last()
		if res.IsError || md.Count() != i+1 || req.Path != tc.path || (tc.key != "" && fmt.Sprint(req.Body[tc.key]) != tc.want) {
			t.Fatalf("%s: %+v request %+v", tc.name, res, req)
		}
	}
	before := md.Count()
	for _, args := range []map[string]any{
		{"task_id": "t", "action": "complete", "interrupt": true, "reason": "skip review"},
		{"task_id": "t", "action": "complete", "reason": "skip review"},
		{"task_id": "t", "action": "cancel", "reason": "skip review"},
	} {
		h.sendTool(97, "swarm_manage", args)
		if !decodeToolResult(t, h.Receive()).IsError || md.Count() != before {
			t.Fatalf("lead MCP allowed interruption: %v", args)
		}
	}
	for _, args := range []map[string]any{
		{"task_ids": []string{}},
		{"task_ids": []string{"a", "b"}, "task_id": "a"},
		{"task_ids": []string{"a", "b"}, "since_seq": 0},
	} {
		h.sendTool(98, "swarm_wait", args)
		if !decodeToolResult(t, h.Receive()).IsError || md.Count() != before {
			t.Fatalf("ambiguous wait sent to daemon: %v", args)
		}
	}
	for _, key := range []string{"worker_id", "target_branch", "expected_sha", "user_authorized"} {
		args := map[string]any{"task_id": "t", "action": "merge", "worker_id": "w", "target_branch": "main", "expected_sha": "abc", "user_authorized": true}
		delete(args, key)
		h.sendTool(99, "swarm_manage", args)
		if !decodeToolResult(t, h.Receive()).IsError || md.Count() != before {
			t.Fatalf("merge without %s", key)
		}
	}
}

func TestWorkerToolsAndPrivilegeIsolation(t *testing.T) {
	md, _ := startMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v2/tasks/t-9/board":
			testutil.WriteJSON(w, http.StatusCreated, protocol.PostMessageResponse{Post: protocol.BoardPost{Seq: 1, AuthorID: "w-9"}})
		case "POST /v2/tasks/t-9/context/search":
			testutil.WriteJSON(w, http.StatusOK, protocol.SearchContextResponse{Results: []protocol.ContextResult{}})
		case "POST /v2/tasks/t-9/submit":
			testutil.WriteJSON(w, http.StatusOK, protocol.SubmitResponse{RefSHA: "1234567"})
		case "POST /v2/tasks/t-9/verdict":
			testutil.WriteJSON(w, http.StatusOK, protocol.VerdictResponse{TaskStatus: protocol.TaskActive})
		case "POST /v2/tasks/t-9/ask-lead":
			testutil.WriteJSON(w, http.StatusOK, protocol.PostMessageResponse{Post: protocol.BoardPost{Seq: 4, Kind: protocol.PostClarification}})
		case "GET /v2/tasks/t-9/board":
			testutil.WriteJSON(w, http.StatusOK, protocol.ListBoardResponse{TaskID: "t-9", LatestSeq: 4})
		case "GET /v2/tasks/t-9/diff":
			testutil.WriteJSON(w, http.StatusOK, protocol.DiffResponse{TaskID: "t-9"})
		default:
			testutil.WriteJSON(w, http.StatusNotFound, protocol.ErrorEnvelope{Error: protocol.NewError(protocol.ErrNotFound, r.URL.Path)})
		}
	})

	workerCli := client.New(client.Options{
		SocketPath: md.sock, DisableAutoStart: true, WorkerToken: "worker-tok-9", WorkerID: "w-9",
	})
	defer workerCli.Close()

	// Constructor must fail fast when worker context is incomplete.
	if _, err := NewServer(workerCli, Config{Mode: ModeWorker, TaskID: "t-9"}); err == nil {
		t.Fatal("expected error when WorkerID missing in worker mode")
	}
	if _, err := NewServer(workerCli, Config{Mode: ModeWorker, WorkerID: "w-9"}); err == nil {
		t.Fatal("expected error when TaskID missing in worker mode")
	}

	srv, err := NewServer(workerCli, Config{Mode: ModeWorker, TaskID: "t-9", WorkerID: "w-9", WorkerToken: "worker-tok-9", ContextEnabled: true})
	testutil.NoError(t, err, "NewServer worker")
	h := startStdioServer(t, srv)
	if names := listToolNames(t, h, 1); len(names) != 7 || !slices.Contains(names, "worker_search_context") {
		t.Fatalf("context tool not injected: %v", names)
	}

	// HARD ISOLATION CHECK: every privileged swarm_* tool MUST be rejected at
	// the protocol/dispatcher level with CodeForbidden (-32003) and 0 HTTP calls.
	privilegedTools := append(LeadToolNames(),
		"swarm_arbitrary_future_tool",
	)
	for i, name := range privilegedTools {
		h.sendTool(100+i, name, map[string]any{"task_id": "t-9"})
		if resp := h.Receive(); resp.Error == nil || resp.Error.Code != CodeForbidden {
			t.Fatalf("expected CodeForbidden (%d) for %q in worker mode, got %+v", CodeForbidden, name, resp)
		}
	}
	if got := md.Count(); got != 0 {
		t.Fatalf("privileged swarm_* calls in worker mode must NEVER reach daemon, got %d requests", got)
	}

	// Anti-spoofing: supplying another task_id or worker_id MUST be rejected with CodeForbidden.
	spoofCases := []map[string]any{
		{"name": "worker_post", "arguments": map[string]any{"task_id": "t-OTHER", "body": "hijack"}},
		{"name": "worker_post", "arguments": map[string]any{"worker_id": "w-OTHER", "body": "hijack"}},
		{"name": "worker_post", "arguments": map[string]any{"author_id": "lead", "body": "hijack"}},
		{"name": "worker_verdict", "arguments": map[string]any{"actor_id": "w-OTHER", "delivery_seq": 5, "ref_sha": "abc", "result": "pass", "summary": "ok"}},
		{"name": "worker_post", "arguments": map[string]any{"kind": "escalation", "body": "forged escalation"}},
	}
	for i, tc := range spoofCases {
		h.Send(map[string]any{"jsonrpc": "2.0", "id": 200 + i, "method": "tools/call", "params": tc})
		if resp := h.Receive(); resp.Error == nil || resp.Error.Code != CodeForbidden {
			t.Fatalf("expected CodeForbidden for spoof case %d (%v), got %+v", i, tc, resp)
		}
	}
	if got := md.Count(); got != 0 {
		t.Fatalf("spoofed worker calls must NEVER reach daemon, got %d requests", got)
	}

	workerCases := []struct {
		name  string
		args  map[string]any
		path  string
		check func(testutil.RecordedRequest) bool
	}{
		{"worker_post", map[string]any{"body": "working on csv escaping", "to": []string{"lead"}}, "/v2/tasks/t-9/board", func(r testutil.RecordedRequest) bool { return r.Body["author_id"] == "w-9" }},
		{"worker_submit", map[string]any{"summary": "fixed escaping", "sample_paths": []string{"csv.go", "csv_test.go"}, "verify_commands": []string{"go test ./..."}}, "/v2/tasks/t-9/submit", func(r testutil.RecordedRequest) bool {
			return r.Body["worker_id"] == "w-9" && len(r.Body["sample_paths"].([]any)) == 2 && len(r.Body["verify_commands"].([]any)) == 1
		}},
		{"worker_verdict", map[string]any{"delivery_seq": 5, "ref_sha": "1234567", "result": "pass", "summary": "all green"}, "/v2/tasks/t-9/verdict", func(r testutil.RecordedRequest) bool { return r.Body["actor_id"] == "w-9" }},
		{"worker_verdict", map[string]any{"result": "pass", "summary": "combined", "review_assignment_seq": 12, "delivery_seqs": []int64{5, 9}}, "/v2/tasks/t-9/verdict", func(r testutil.RecordedRequest) bool { return r.Body["review_assignment_seq"] == float64(12) }},
		// Non-git shared workspace: allow empty ref_sha and pass delivery_seq.
		{"worker_verdict", map[string]any{"result": "fail", "summary": "test failed", "delivery_seq": 12}, "/v2/tasks/t-9/verdict", func(r testutil.RecordedRequest) bool { return r.Body["delivery_seq"] == float64(12) }},
		{"worker_ask_lead", map[string]any{"question": "preserve CRLF?", "options": []string{"LF", "CRLF"}}, "/v2/tasks/t-9/ask-lead", func(r testutil.RecordedRequest) bool { return r.Body["worker_id"] == "w-9" }},
		{"worker_search_context", map[string]any{"query": "错误:42%"}, "/v2/tasks/t-9/context/search", func(r testutil.RecordedRequest) bool {
			return r.Headers.Get(client.HeaderWorkerID) == "w-9" && len(r.Body) == 1 && r.Body["query"] == "错误:42%"
		}},
		{"worker_read_board", map[string]any{"since_seq": 2, "limit": 10}, "/v2/tasks/t-9/board", func(r testutil.RecordedRequest) bool { return strings.Contains(r.Query, "member_id=w-9") }},
		{"worker_read_board", map[string]any{"seqs": []int64{2, 5}}, "/v2/tasks/t-9/board", func(r testutil.RecordedRequest) bool {
			return strings.Contains(r.Query, "seqs=2%2C5") || strings.Contains(r.Query, "seqs=2,5")
		}},
		// worker_diff: passing target_id of another worker (w-1 != w-9) MUST NOT trigger identity spoof guard.
		{"worker_diff", map[string]any{"target_id": "w-1", "target_name": "fixer"}, "/v2/tasks/t-9/diff", func(r testutil.RecordedRequest) bool {
			return strings.Contains(r.Query, "worker_id=w-1") && strings.Contains(r.Query, "worker_name=fixer")
		}},
	}
	for i, tc := range workerCases {
		h.sendTool(300+i, tc.name, tc.args)
		res := decodeToolResult(t, h.Receive())
		if res.IsError {
			t.Fatalf("worker tool %s failed: %s", tc.name, res.Content[0].Text)
		}
		last := md.Last()
		if last.Headers.Get(client.HeaderWorkerToken) != "worker-tok-9" {
			t.Fatalf("expected worker token header on %s", tc.name)
		}
		if last.Path != tc.path || (tc.check != nil && !tc.check(last)) {
			t.Fatalf("%s mismatch: %+v", tc.name, last)
		}
	}

	// Worker argument validation checks (must reject without hitting daemon).
	beforeInvalid := md.Count()
	for idx, tc := range []struct {
		name string
		args map[string]any
	}{
		{"worker_search_context", map[string]any{"query": " "}},
		{"worker_submit", map[string]any{"summary": "test", "commit_message": "legacy"}},
		{"worker_verdict", map[string]any{"result": "discard", "summary": "x", "delivery_seq": 2}},
		{"worker_search_context", map[string]any{"query": "test", "id": "obs_fixture"}},
		{"worker_search_context", map[string]any{"query": "test", "offset": 0}},
		{"worker_search_context", map[string]any{"id": "obs_fixture", "offset": -1}},
		{"worker_search_context", map[string]any{"id": "obs_fixture", "round": 1}},
		{"worker_search_context", map[string]any{"query": "test", "worker_id": "w-9"}},
		{"worker_search_context", map[string]any{"query": "test", "task_id": "t-9"}},
		{"worker_read_board", map[string]any{"seqs": []int64{0}}},
		{"worker_read_board", map[string]any{"seqs": []int64{1}, "limit": 1}},
		{"worker_read_board", map[string]any{"since_seq": -1}},
		{"worker_read_board", map[string]any{"seqs": []int64{1}, "since_seq": 2}},
		{"worker_verdict", map[string]any{"result": "pass", "summary": "ok", "delivery_seq": -1}},
	} {
		h.sendTool(400+idx, tc.name, tc.args)
		if res := decodeToolResult(t, h.Receive()); !res.IsError {
			t.Fatalf("expected validation error for %s(%+v), got success", tc.name, tc.args)
		}
	}
	if md.Count() != beforeInvalid {
		t.Fatalf("invalid worker tool calls should not hit daemon: got %d requests, want %d", md.Count(), beforeInvalid)
	}
}

func TestLeadModeRejectsWorkerToolsAndHandlesErrorsAndCancel(t *testing.T) {
	waitStarted := make(chan struct{})
	var waitCancelled atomic.Bool

	md, cli := startMockDaemon(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/v2/tasks/t-1/wait":
			close(waitStarted)
			<-r.Context().Done()
			waitCancelled.Store(true)
			return
		case "/v2/tasks/t-1/merge":
			testutil.WriteJSON(w, http.StatusForbidden, protocol.ErrorEnvelope{
				Error: protocol.NewError(protocol.ErrMergeNotAuthorized, "user has not authorized lead merge"),
			})
		case "/v2/tasks/t-1/board":
			var req protocol.PostMessageRequest
			_ = json.Unmarshal(body, &req)
			testutil.WriteJSON(w, http.StatusCreated, protocol.PostMessageResponse{Post: protocol.BoardPost{Seq: 9, Body: req.Body}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	srv, err := NewServer(cli, Config{Mode: ModeLead})
	testutil.NoError(t, err, "NewServer")
	h := startStdioServer(t, srv)

	// Lead mode rejects worker_* tools with CodeForbidden.
	h.sendTool(1, "worker_submit", map[string]any{"summary": "x"})
	if resp := h.Receive(); resp.Error == nil || resp.Error.Code != CodeForbidden {
		t.Fatalf("expected CodeForbidden for worker_* in lead mode, got %+v", resp)
	}
	if md.Count() != 0 {
		t.Fatalf("rejected worker_* call should not hit daemon")
	}

	// Malformed JSON -> ParseError (-32700).
	if _, err := h.Input.Write([]byte("{not-json\n")); err != nil {
		t.Fatalf("write bad json: %v", err)
	}
	if parseResp := h.Receive(); parseResp.Error == nil || parseResp.Error.Code != CodeParseError {
		t.Fatalf("expected CodeParseError, got %+v", parseResp)
	}

	// Unknown method -> MethodNotFound (-32601).
	h.Send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "resources/unknown"})
	if unkResp := h.Receive(); unkResp.Error == nil || unkResp.Error.Code != CodeMethodNotFound {
		t.Fatalf("expected CodeMethodNotFound, got %+v", unkResp)
	}

	// Domain error from daemon surfaces as MCP CallToolResult{IsError: true} with structured error code.
	h.sendTool(3, "swarm_manage", map[string]any{"task_id": "t-1", "action": "merge", "worker_id": "w", "target_branch": "main", "expected_sha": "abc", "user_authorized": true})
	if mergeRes := decodeToolResult(t, h.Receive()); !mergeRes.IsError || !strings.Contains(mergeRes.Content[0].Text, string(protocol.ErrMergeNotAuthorized)) {
		t.Fatalf("expected structured merge_not_authorized tool error, got %+v", mergeRes)
	}

	// Large payload (>128KB) must not truncate on stdio.
	bigBody := strings.Repeat("Z", 140*1024)
	h.sendTool(4, "swarm_post", map[string]any{"task_id": "t-1", "body": bigBody})
	if bigRes := decodeToolResult(t, h.Receive()); bigRes.IsError || !strings.Contains(bigRes.Content[0].Text, bigBody[:100]) {
		t.Fatalf("large stdio payload failed: isError=%v len=%d", bigRes.IsError, len(bigRes.Content[0].Text))
	}

	// notifications/cancelled aborts in-flight blocking swarm_wait.
	h.sendTool("wait-99", "swarm_wait", map[string]any{"task_id": "t-1", "timeout_seconds": 30})
	select {
	case <-waitStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("wait request did not reach daemon")
	}
	h.Send(map[string]any{
		"jsonrpc": "2.0", "method": "notifications/cancelled",
		"params": map[string]any{"requestId": "wait-99", "reason": "user interrupted"},
	})
	if cancelResp := h.Receive(); string(cancelResp.ID) != `"wait-99"` {
		t.Fatalf("expected response for cancelled wait-99, got %+v", cancelResp)
	}
	deadline := time.Now().Add(time.Second)
	for !waitCancelled.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !waitCancelled.Load() {
		t.Fatal("expected daemon request context to be cancelled by notifications/cancelled")
	}
}

func TestHandleMessageDirectNotification(t *testing.T) {
	_, cli := startMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		w.WriteHeader(http.StatusOK)
	})
	srv, err := NewServer(cli, Config{Mode: ModeLead})
	testutil.NoError(t, err, "NewServer")
	if out, ok := srv.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)); ok || out != nil {
		t.Fatalf("expected no response for notification, got ok=%v out=%s", ok, string(out))
	}
	out, ok := srv.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":7,"method":"ping"}`))
	if !ok || !strings.Contains(string(out), `"id":7`) {
		t.Fatalf("unexpected direct ping response: ok=%v out=%s", ok, string(out))
	}
}
