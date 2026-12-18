package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func shortSocketPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(testutil.ShortTempDir(t, "osw-cli-*"), "d.sock")
}

func startMockClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	sock := shortSocketPath(t)
	testutil.StartUnixHTTPGracefully(t, sock, handler)
	cli := New(Options{SocketPath: sock, DisableAutoStart: true})
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

type wireExchange struct {
	line     string
	request  string
	response string
	status   int
}

func startWireClient(t *testing.T, opts Options, exchanges ...wireExchange) *Client {
	t.Helper()
	var mu sync.Mutex
	var next int
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		if next < len(exchanges) {
			t.Errorf("received %d of %d requests; next expected %s", next, len(exchanges), exchanges[next].line)
		}
	})
	opts.SocketPath, opts.DisableAutoStart = shortSocketPath(t), true
	testutil.StartUnixHTTPGracefully(t, opts.SocketPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		line := r.Method + " " + r.URL.RequestURI()
		if next >= len(exchanges) {
			t.Errorf("unexpected request %s after all exchanges", line)
			http.NotFound(w, r)
			return
		}
		exchange := exchanges[next]
		next++
		if line != exchange.line {
			t.Errorf("request %d = %s, want %s", next, line, exchange.line)
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || !equalWireBody(body, exchange.request) {
			t.Errorf("%s sent body %s, want %s (read error: %v)", line, body, exchange.request, err)
		}
		wantHeaders := map[string]string{
			"Accept":               "application/json",
			"X-Swarx-Worker-ID":    opts.WorkerID,
			"X-Swarx-Worker-Token": opts.WorkerToken,
			"Authorization":        "",
			"Content-Type":         "",
		}
		if opts.WorkerToken != "" {
			wantHeaders["Authorization"] = "Bearer " + opts.WorkerToken
		}
		if exchange.request != "" {
			wantHeaders["Content-Type"] = "application/json"
		}
		for key, want := range wantHeaders {
			if got := r.Header.Get(key); got != want {
				t.Errorf("%s header %s = %q, want %q", line, key, got, want)
			}
		}
		if exchange.response == "" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		status := exchange.status
		if status == 0 {
			status = http.StatusOK
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, exchange.response)
	}))
	cli := New(opts)
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

func equalWireBody(got []byte, want string) bool {
	if want == "" {
		return len(got) == 0
	}
	var gotJSON, wantJSON any
	return json.Unmarshal(got, &gotJSON) == nil && json.Unmarshal([]byte(want), &wantJSON) == nil && reflect.DeepEqual(gotJSON, wantJSON)
}

func TestDefaultSocketPath(t *testing.T) {
	state := t.TempDir()
	t.Setenv(EnvStateDir, state)
	t.Setenv(EnvSocketPath, "/tmp/custom-swarx.sock")
	if got := DefaultSocketPath(); got != "/tmp/custom-swarx.sock" {
		t.Fatalf("expected env override socket path, got %q", got)
	}
	t.Setenv(EnvSocketPath, "")
	if got := DefaultSocketPath(); got != filepath.Join(state, "swarxd.sock") {
		t.Fatalf("state override lost when socket omitted: %q", got)
	}
	t.Setenv(EnvStateDir, "")
	wantSuffix := filepath.Join(".local", "state", "swarx", "swarxd.sock")
	if got := DefaultSocketPath(); !strings.HasSuffix(got, wantSuffix) {
		t.Fatalf("expected default socket path ending with %q, got %q", wantSuffix, got)
	}
}

func TestDaemonProtocolMismatch(t *testing.T) {
	for _, x := range []wireExchange{
		{line: "GET /v2/health", status: 404, response: "404 page not found"},
		{line: "GET /v2/health", response: `{"status":"ok","api_version":1}`},
	} {
		cli := startWireClient(t, Options{}, x)
		if err := cli.EnsureDaemon(t.Context()); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), "Restart") {
			t.Fatalf("expected restart advice: %v", err)
		}
	}
}

func TestClientRESTAllEndpointsAndAuthHeaders(t *testing.T) {
	cli := startWireClient(t, Options{WorkerToken: "tok-secret", WorkerID: "w-1"},
		wireExchange{line: "GET /v2/health", response: `{"status":"ok","api_version":2,"pid":4242}`},
		wireExchange{line: "POST /v2/profiles", request: `{"workspace_path":"/repo","include_detect":true}`,
			response: `{"profiles":[{"id":"self","agent":"agy","available":true}],"candidates":[{"agent":"codex","binary":"codex","installed":true}]}`},
		wireExchange{line: "POST /v2/profiles/set", request: `{"id":"codex-v","agent":"codex","best_for":"verify"}`,
			response: `{"id":"codex-v","agent":"codex","best_for":"verify","available":true}`},
		wireExchange{line: "POST /v2/profiles/allow", request: `{"workspace_path":"/repo","allow_profiles":["self"]}`,
			response: `{"profiles":[{"id":"self","agent":"agy","available":true}]}`},
		wireExchange{line: "POST /v2/profiles/validate", request: `{"workspace_path":"/repo"}`,
			response: `{"valid":true,"profiles":[{"id":"self"}],"issues":[{"profile_id":"codex","severity":"warning","code":"unsupported_thinking","message":"ignored"}]}`},
		wireExchange{line: "POST /v2/tasks", status: http.StatusCreated,
			request:  `{"workspace_path":"/repo","title":"Fix CSV","goal":"Fix export","lead_agent":"agy","isolated":true}`,
			response: `{"task":{"id":"t-1","title":"Fix CSV","goal":"Fix export","lead_agent":"agy","isolated":true,"status":"active"}}`},
		wireExchange{line: "GET /v2/tasks?status=active&workspace_id=ws-1", response: `{"tasks":[{"id":"t-1","title":"Fix CSV","status":"active"}]}`},
		wireExchange{line: "GET /v2/tasks/t-1", response: `{"task":{"id":"t-1","title":"Fix CSV","status":"active"},"latest_board_seq":5}`},
		wireExchange{line: "POST /v2/tasks/t-1/workers", status: http.StatusCreated,
			request:  `{"name":"fixer","role":"fixer","profile_id":"self","brief":"fix it"}`,
			response: `{"worker":{"id":"w-1","name":"fixer","role":"fixer","profile_id":"self","status":"running"},"assignment_post":{"id":"p-1","seq":1,"kind":"assignment","body":"fix it"}}`},
		wireExchange{line: "POST /v2/tasks/t-1/workers/w-1/stop", request: `{"reason":"pause"}`, response: `{"worker":{"id":"w-1","status":"stopped"}}`},
		wireExchange{line: "POST /v2/tasks/t-1/workers/w-1/retry", request: `{"prompt":"continue"}`, response: `{"worker":{"id":"w-1","status":"running"},"resumed":true}`},
		wireExchange{line: "POST /v2/tasks/t-1/workers/w-1/switch-profile", request: `{"profile_id":"codex-v","reason":"quota"}`,
			response: `{"worker":{"id":"w-1","profile_id":"codex-v","status":"running"},"resumed":true,"handoff":"context_injection"}`},
		wireExchange{line: "GET /v2/tasks/t-1/board?limit=20&member_id=w-1&since_seq=1",
			response: `{"task_id":"t-1","posts":[{"id":"p-1","seq":2,"body":"hello"}],"latest_seq":2}`},
		wireExchange{line: "POST /v2/tasks/t-1/board", status: http.StatusCreated,
			request:  `{"author_id":"lead","kind":"progress","body":"update"}`,
			response: `{"post":{"id":"p-2","seq":3,"author_id":"lead","kind":"progress","body":"update"}}`},
		wireExchange{line: "POST /v2/tasks/t-1/submit", request: `{"worker_id":"w-1","summary":"ready"}`,
			response: `{"worker":{"id":"w-1","head_sha":"abc123"},"ref_sha":"abc123","post":{"id":"p-4","seq":5,"kind":"submit","ref_sha":"abc123"}}`},
		wireExchange{line: "POST /v2/tasks/t-1/verdict",
			request:  `{"actor_id":"w-2","delivery_seq":5,"ref_sha":"abc123","result":"fail","summary":"failed"}`,
			response: `{"post":{"id":"p-5","seq":6,"kind":"verdict"},"escalated":true,"rework_num":3,"task_status":"waiting_confirmation"}`},
		wireExchange{line: "POST /v2/tasks/t-1/ask-lead", request: `{"worker_id":"w-1","question":"quote all fields?"}`,
			response: `{"post":{"id":"p-6","seq":7,"kind":"clarification","body":"quote all fields?"}}`},
		wireExchange{line: "POST /v2/tasks/t-1/wait", request: `{"since_seq":1,"timeout_seconds":5}`,
			response: `{"event":{"type":"ready_for_lead","task_id":"t-1","seq":7,"summary":"verified"}}`},
		wireExchange{line: "POST /v2/tasks/t-1/merge", request: `{"worker_name":"fixer","target_branch":"main","expected_sha":"def456","user_authorized":true}`,
			response: `{"merged":true,"task_status":"active","branch_name":"swarm/t-1/fixer","merged_sha":"def456"}`},
		wireExchange{line: "GET /v2/tasks/t-1/diff?worker_name=fixer",
			response: `{"task_id":"t-1","diffs":[{"worker_name":"fixer","head_sha":"abc123","patch":"+fixed"}]}`},
		wireExchange{line: "POST /v2/tasks/t-1/complete", request: `{"summary":"done"}`, response: `{"id":"t-1","status":"completed"}`},
		wireExchange{line: "POST /v2/tasks/t-1/cancel", request: `{"reason":"test"}`, response: `{"id":"t-1","status":"cancelled"}`},
	)
	ctx := t.Context()
	check := func(name string, ok bool, err error) {
		t.Helper()
		if err != nil || !ok {
			t.Fatalf("%s failed: ok=%v err=%v", name, ok, err)
		}
	}

	h, err := cli.Health(ctx)
	check("Health", h != nil && h.PID == 4242, err)
	profs, err := cli.ListProfiles(ctx, protocol.ListProfilesRequest{WorkspacePath: "/repo", IncludeDetect: true})
	check("ListProfiles", profs != nil && len(profs.Profiles) == 1 && len(profs.Candidates) == 1, err)
	pv, err := cli.SetProfile(ctx, protocol.SetProfileRequest{ID: "codex-v", Agent: protocol.AgentCodex, BestFor: "verify"})
	check("SetProfile", pv != nil && pv.ID == "codex-v", err)
	allowed, err := cli.AllowProfiles(ctx, protocol.AllowProfilesRequest{WorkspacePath: "/repo", AllowProfiles: []string{"self"}})
	check("AllowProfiles", allowed != nil && len(allowed.Profiles) == 1, err)
	val, err := cli.ValidateProfiles(ctx, protocol.ValidateProfilesRequest{WorkspacePath: "/repo"})
	check("ValidateProfiles", val != nil && val.Valid && len(val.Issues) == 1, err)
	created, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: "/repo", Title: "Fix CSV", Goal: "Fix export",
		LeadAgent: protocol.AgentAntigravity, Isolated: true,
	})
	check("CreateTask", created != nil && created.Task.ID == "t-1" && created.Task.Isolated, err)
	tasks, err := cli.ListTasks(ctx, ListTasksFilter{WorkspaceID: "ws-1", Status: protocol.TaskActive})
	check("ListTasks", tasks != nil && len(tasks.Tasks) == 1, err)
	snap, err := cli.GetTask(ctx, "t-1")
	check("GetTask", snap != nil && snap.LatestBoardSeq == 5, err)
	spawned, err := cli.SpawnWorker(ctx, "t-1", protocol.SpawnWorkerRequest{Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "fix it"})
	check("SpawnWorker", spawned != nil && spawned.Worker.ID == "w-1" && spawned.AssignmentPost != nil, err)
	stopped, err := cli.StopWorker(ctx, "t-1", "w-1", protocol.StopWorkerRequest{Reason: "pause"})
	check("StopWorker", stopped != nil && stopped.Worker.Status == protocol.WorkerStopped, err)
	retry, err := cli.RetryWorker(ctx, "t-1", "w-1", protocol.RetryWorkerRequest{Prompt: "continue"})
	check("RetryWorker", retry != nil && retry.Resumed && retry.Worker.Status == protocol.WorkerRunning, err)
	sw, err := cli.SwitchProfile(ctx, "t-1", "w-1", protocol.SwitchProfileRequest{ProfileID: "codex-v", Reason: "quota"})
	check("SwitchProfile", sw != nil && sw.Worker.ProfileID == "codex-v" && sw.Handoff == "context_injection", err)
	board, err := cli.ListBoard(ctx, "t-1", ListBoardOptions{SinceSeq: 1, Limit: 20, MemberID: "w-1"})
	check("ListBoard", board != nil && board.LatestSeq == 2, err)
	posted, err := cli.PostMessage(ctx, "t-1", protocol.PostMessageRequest{AuthorID: "lead", Kind: protocol.PostProgress, Body: "update"})
	check("PostMessage", posted != nil && posted.Post.Seq == 3, err)
	sub, err := cli.Submit(ctx, "t-1", protocol.SubmitRequest{WorkerID: "w-1", Summary: "ready"})
	check("Submit", sub != nil && sub.RefSHA == "abc123", err)
	rep, err := cli.Verdict(ctx, "t-1", protocol.VerdictRequest{ActorID: "w-2", DeliverySeq: 5, RefSHA: "abc123", Result: protocol.VerdictFail, Summary: "failed"})
	check("Verdict", rep != nil && rep.Escalated && rep.ReworkNum == 3, err)
	question, err := cli.AskLead(ctx, "t-1", protocol.AskLeadRequest{WorkerID: "w-1", Question: "quote all fields?"})
	check("AskLead", question != nil && question.Post.Seq == 7 && question.Post.Kind == protocol.PostClarification, err)
	waitResp, err := cli.Wait(ctx, "t-1", protocol.WaitRequest{SinceSeq: new(int64(1)), TimeoutSeconds: 5})
	check("Wait", waitResp != nil && waitResp.Event.Type == protocol.EventReadyForLead, err)
	mergeResp, err := cli.Merge(ctx, "t-1", protocol.MergeRequest{WorkerName: "fixer", TargetBranch: "main", ExpectedSHA: "def456", UserAuthorized: true})
	check("Merge", mergeResp != nil && mergeResp.Merged && mergeResp.MergedSHA == "def456", err)
	diffResp, err := cli.Diff(ctx, "t-1", DiffOptions{WorkerName: "fixer"})
	check("Diff", diffResp != nil && len(diffResp.Diffs) == 1, err)
	completed, err := cli.CompleteTask(ctx, "t-1", protocol.CompleteTaskRequest{Summary: "done"})
	check("CompleteTask", completed != nil && completed.Status == protocol.TaskCompleted, err)
	cancelled, err := cli.CancelTask(ctx, "t-1", protocol.CancelTaskRequest{Reason: "test"})
	check("CancelTask", cancelled != nil && cancelled.Status == protocol.TaskCancelled, err)
}

func TestClientStructuredErrorDecoding(t *testing.T) {
	cli := startMockClient(t, func(w http.ResponseWriter, r *http.Request) {
		testutil.WriteJSON(w, http.StatusConflict, protocol.ErrorEnvelope{
			Error: protocol.NewError(protocol.ErrMergeConflict, "conflict in exporter.go").
				WithDetails(map[string]any{"files": []string{"exporter.go"}}).
				WithRetryable(false),
		})
	})

	_, err := cli.Merge(t.Context(), "t-1", protocol.MergeRequest{WorkerName: "fixer", TargetBranch: "main", ExpectedSHA: "abc", UserAuthorized: true})
	var pe *protocol.Error
	if !protocol.IsCode(err, protocol.ErrMergeConflict) || !errors.As(err, &pe) || pe.Details["files"] == nil {
		t.Fatalf("expected structured ErrMergeConflict with details, got %v", err)
	}
}

func TestClientLazyStartSingleflightDisabledAndTimeout(t *testing.T) {
	// 1) Concurrent requests trigger exactly one lazy-start.
	sock := shortSocketPath(t)
	var starts atomic.Int32
	cli := New(Options{
		SocketPath: sock, StartTimeout: 2 * time.Second,
		StartDaemon: func(ctx context.Context, socketPath string) error {
			starts.Add(1)
			go func() {
				time.Sleep(40 * time.Millisecond)
				testutil.StartUnixHTTPGracefully(t, socketPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case protocol.PathHealth:
						testutil.WriteJSON(w, http.StatusOK, protocol.HealthResponse{Status: "ok", APIVersion: 2, PID: 99})
					case protocol.PathTasks:
						testutil.WriteJSON(w, http.StatusOK, protocol.ListTasksResponse{Tasks: []protocol.Task{{ID: "t-lazy"}}})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				}))
			}()
			return nil
		},
	})
	defer cli.Close()

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := cli.ListTasks(t.Context(), ListTasksFilter{})
			if err != nil {
				errs <- err
			} else if len(resp.Tasks) != 1 || resp.Tasks[0].ID != "t-lazy" {
				errs <- fmt.Errorf("unexpected tasks: %+v", resp)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent lazy-start call failed: %v", err)
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("expected StartDaemon called once, got %d", got)
	}

	// 2) Auto-start disabled and startup timeout both surface ErrDaemonUnavailable.
	unused := shortSocketPath(t)
	noAuto := New(Options{SocketPath: unused, DisableAutoStart: true})
	defer noAuto.Close()
	if _, err := noAuto.ListTasks(t.Context(), ListTasksFilter{}); !protocol.IsCode(err, protocol.ErrDaemonUnavailable) {
		t.Fatalf("expected ErrDaemonUnavailable when disabled, got %v", err)
	}
	timeoutCli := New(Options{
		SocketPath: unused, StartTimeout: 120 * time.Millisecond,
		StartDaemon: func(context.Context, string) error { return nil },
	})
	defer timeoutCli.Close()
	if _, err := timeoutCli.ListTasks(t.Context(), ListTasksFilter{}); !protocol.IsCode(err, protocol.ErrDaemonUnavailable) {
		t.Fatalf("expected ErrDaemonUnavailable on timeout, got %v", err)
	}
}

func TestClientSubscribeEventsSSE(t *testing.T) {
	largeText := strings.Repeat("A", 140*1024) // > 64KB bufio.Scanner limit
	cli := startMockClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != protocol.PathEvents {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("task_id") != "t-1" || r.Header.Get("Last-Event-ID") != "ev-0" {
			t.Errorf("unexpected SSE query/header: q=%v lastID=%q", r.URL.Query(), r.Header.Get("Last-Event-ID"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, ": keepalive comment\n\n")
		ev1, _ := json.Marshal(protocol.StreamEvent{Type: protocol.StreamTaskUpdated, TaskID: "t-1", Payload: json.RawMessage(`{"status":"active"}`)})
		fmt.Fprintf(w, "id: ev-1\nevent: task_updated\ndata: %s\n\n", ev1)
		bigPayload, _ := json.Marshal(map[string]string{"diff": largeText})
		ev2, _ := json.Marshal(protocol.StreamEvent{ID: "ev-2", Type: protocol.StreamWorkerActivity, TaskID: "t-1", Payload: bigPayload})
		fmt.Fprintf(w, "data: %s\n\n", ev2)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})

	stream, err := cli.SubscribeEvents(t.Context(), SubscribeOptions{TaskID: "t-1", LastEventID: "ev-0"})
	testutil.NoError(t, err, "SubscribeEvents")
	if ev1 := <-stream.Events(); ev1.ID != "ev-1" || ev1.Type != protocol.StreamTaskUpdated || ev1.TaskID != "t-1" {
		t.Fatalf("unexpected ev1: %+v", ev1)
	}
	if ev2 := <-stream.Events(); ev2.ID != "ev-2" || ev2.Type != protocol.StreamWorkerActivity || len(ev2.Payload) < len(largeText) {
		t.Fatalf("unexpected ev2 len=%d", len(ev2.Payload))
	}
	testutil.NoError(t, stream.Close(), "stream.Close")
	testutil.NoError(t, stream.Err(), "stream.Err")
}

func TestClientListBoardSeqs(t *testing.T) {
	var gotSeqsQuery string

	cli := startMockClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/tasks/t-1/board":
			gotSeqsQuery = r.URL.Query().Get("seqs")
			testutil.WriteJSON(w, http.StatusOK, protocol.ListBoardResponse{
				TaskID: "t-1", Posts: []protocol.BoardPost{{Seq: 1}, {Seq: 4}, {Seq: 7}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	ctx := t.Context()
	if resp, err := cli.ListBoard(ctx, "t-1", ListBoardOptions{Seqs: []int64{1, 4, 7}}); err != nil || len(resp.Posts) != 3 || gotSeqsQuery != "1,4,7" {
		t.Fatalf("ListBoard(Seqs): resp=%+v query=%q err=%v", resp, gotSeqsQuery, err)
	}
}
