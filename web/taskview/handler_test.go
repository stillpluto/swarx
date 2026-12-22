package taskview

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestDefaultViewReadsOnlyInitialTask(t *testing.T) {
	socket := filepath.Join(testutil.ShortTempDir(t, "swarx-web-*"), "d.sock")
	var count atomic.Int32
	testutil.StartUnixHTTPGracefully(t, socket, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.RequestURI() != protocol.PathTasks+"/first" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		count.Add(1)
		testutil.WriteJSON(w, 200, protocol.TaskSnapshot{Task: protocol.Task{ID: "first", Round: 2}, NextAction: "Ask the user", Deliveries: []protocol.Delivery{{Seq: 9}}})
	}))
	cli := client.New(client.Options{SocketPath: socket, DisableAutoStart: true})
	defer cli.Close()
	host := "127.0.0.1:7777"
	h := NewHandler(host, "first", cli)
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/", 200}, {"GET", "/page.js", 200}, {"GET", "/api/task", 200}, {"GET", "/api/task", 200},
		{"GET", "/lib/markdown-it.min.js", 200}, {"GET", "/lib/temml.min.js", 200},
		{"POST", "/api/task", 405}, {"GET", "/api/task?task_id=second", 400}, {"POST", "/api/tasks", 405}, {"GET", "/api/tasks/second/events", 404}, {"GET", "/api/events", 404},
	} {
		r := httptest.NewRequest(tc.method, "http://"+host+tc.path, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Errorf("%s: %d", tc.path, w.Code)
		}
		if tc.path == "/api/task" && tc.status == 200 {
			var snap protocol.TaskSnapshot
			testutil.NoError(t, json.Unmarshal(w.Body.Bytes(), &snap))
			if snap.Task.ID != "first" || snap.Task.Round != 2 || snap.NextAction != "Ask the user" || len(snap.Deliveries) != 1 || snap.Deliveries[0].Seq != 9 {
				t.Fatalf("unexpected snapshot: %+v", snap)
			}
		}
	}
	if count.Load() != 2 {
		t.Errorf("expected only two snapshot reads, got %d", count.Load())
	}
}

func TestMessagesReadCurrentBoardIncrementally(t *testing.T) {
	socket := filepath.Join(testutil.ShortTempDir(t, "swarx-web-*"), "d.sock")
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	posts := []protocol.BoardPost{
		{ID: "private-id", TaskID: "first", Round: 2, Seq: 4, AuthorID: "lead", Kind: protocol.PostAssignment,
			Recipients: []string{"worker"}, Body: "Please review", CreatedAt: created, RefSHA: "private-sha",
			Metadata: map[string]any{"assignment_type": "review", "covered_submits": []int64{1, 3}, "worktree_path": "/private/path"}},
		{TaskID: "first", Round: 2, Seq: 5, AuthorID: "worker", Kind: protocol.PostVerdict,
			Body: "Review passed", CreatedAt: created, Metadata: map[string]any{"result": "pass", "delivery_seq": 3,
				"delivery_seqs": []int64{3}, "review_assignment_seq": 4, "target_worker_ids": []string{"private-id"}}},
	}
	var count atomic.Int32
	testutil.StartUnixHTTPGracefully(t, socket, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != protocol.PathTasks+"/first/board" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		resp := protocol.ListBoardResponse{TaskID: "first", LatestSeq: 5}
		switch r.URL.RawQuery {
		case "":
			resp.Posts = posts
		case "since_seq=4":
			resp.Posts = posts[1:]
		case "since_seq=5":
		default:
			t.Errorf("unexpected board filter %q", r.URL.RawQuery)
		}
		testutil.WriteJSON(w, http.StatusOK, resp)
	}))
	cli := client.New(client.Options{SocketPath: socket, DisableAutoStart: true})
	defer cli.Close()
	host := "127.0.0.1:7777"
	h := NewHandler(host, "first", cli)
	const assignment = `{"seq":4,"round":2,"author_id":"lead","kind":"assignment","body":"Please review","recipients":["worker"],"created_at":"2026-01-02T03:04:05Z","metadata":{"assignment_type":"review","covered_submits":[1,3]}}`
	const verdict = `{"seq":5,"round":2,"author_id":"worker","kind":"verdict","body":"Review passed","recipients":[],"created_at":"2026-01-02T03:04:05Z","metadata":{"delivery_seq":3,"delivery_seqs":[3],"result":"pass","review_assignment_seq":4}}`
	for _, tc := range []struct{ query, want string }{
		{"", `{"posts":[` + assignment + `,` + verdict + `]}`},
		{"?since=0", `{"posts":[` + assignment + `,` + verdict + `]}`},
		{"?since=4", `{"posts":[` + verdict + `]}`},
		{"?since=5", `{"posts":[]}`},
	} {
		t.Run(tc.query, func(t *testing.T) {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://"+host+"/api/messages"+tc.query, nil))
			if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("unexpected response: %d %s", w.Code, w.Body.String())
			}
			var got, want any
			testutil.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
			testutil.NoError(t, json.Unmarshal([]byte(tc.want), &want))
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %s, want %s", w.Body.String(), tc.want)
			}
		})
	}
	if count.Load() != 4 {
		t.Fatalf("expected only four board reads, got %d", count.Load())
	}
}

func TestMessagesRejectUnboundQueriesAndCrossOrigin(t *testing.T) {
	// Requests failing the HTTP checks must never reach the daemon.
	host := "127.0.0.1:7777"
	h := NewHandler(host, "first", nil)
	for _, tc := range []struct {
		method, path, host, origin, site string
		status                           int
	}{
		{"GET", "?task_id=second", host, "", "", 400},
		{"GET", "?since=1&since=2", host, "", "", 400},
		{"GET", "?since=1&limit=1", host, "", "", 400},
		{"GET", "?since=", host, "", "", 400},
		{"GET", "?since=-1", host, "", "", 400},
		{"GET", "?since=1.5", host, "", "", 400},
		{"GET", "?since=9223372036854775808", host, "", "", 400},
		{"GET", "?since=1&%", host, "", "", 400},
		{"POST", "", host, "", "", 405},
		{"GET", "", "example.test", "", "", 403},
		{"GET", "", host, "http://example.test", "", 403},
		{"GET", "", host, "", "cross-site", 403},
	} {
		r := httptest.NewRequest(tc.method, "http://"+tc.host+"/api/messages"+tc.path, nil)
		r.Header.Set("Origin", tc.origin)
		r.Header.Set("Sec-Fetch-Site", tc.site)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Errorf("%+v: got %d", tc, w.Code)
		}
	}
}

func TestMessagesRejectDaemonErrorsAndMismatches(t *testing.T) {
	for _, tc := range []struct {
		name       string
		daemonCode int
		response   any
		wantCode   int
	}{
		{"not found", 404, protocol.ErrorEnvelope{Error: protocol.NewError(protocol.ErrNotFound, "private details")}, 404},
		{"read failure", 500, protocol.ErrorEnvelope{Error: protocol.NewError(protocol.ErrInternal, "private details")}, 502},
		{"wrong board", 200, protocol.ListBoardResponse{TaskID: "second"}, 502},
		{"wrong post", 200, protocol.ListBoardResponse{TaskID: "first", Posts: []protocol.BoardPost{
			{TaskID: "first", Seq: 3, Body: "first post"}, {TaskID: "second", Seq: 4, Body: "private details"},
		}}, 502},
		{"stale post", 200, protocol.ListBoardResponse{TaskID: "first", Posts: []protocol.BoardPost{{TaskID: "first", Seq: 2}}}, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			socket := filepath.Join(testutil.ShortTempDir(t, "swarx-web-*"), "d.sock")
			testutil.StartUnixHTTPGracefully(t, socket, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.RequestURI() != protocol.PathTasks+"/first/board?since_seq=2" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
				testutil.WriteJSON(w, tc.daemonCode, tc.response)
			}))
			cli := client.New(client.Options{SocketPath: socket, DisableAutoStart: true})
			defer cli.Close()
			host := "127.0.0.1:7777"
			h := NewHandler(host, "first", cli)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://"+host+"/api/messages?since=2", nil))
			var body map[string]any
			testutil.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			if w.Code != tc.wantCode || len(body) != 1 || body["error"] == nil {
				t.Fatalf("unexpected response: %d %s", w.Code, w.Body.String())
			}
			if body["error"] == "private details" {
				t.Fatalf("exposed daemon details: %s", w.Body.String())
			}
		})
	}
}

func TestTaskPickerAndSelectedBoard(t *testing.T) {
	socket := filepath.Join(testutil.ShortTempDir(t, "swarx-web-*"), "d.sock")
	first := protocol.Task{ID: "first", WorkspaceID: "a", Status: protocol.TaskWaitingMerge, Goal: "private"}
	second := protocol.Task{ID: "second", WorkspaceID: "b", Status: protocol.TaskCompleted, Title: "Review"}
	testutil.StartUnixHTTPGracefully(t, socket, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.RequestURI() {
		case "GET /v2/tasks":
			testutil.WriteJSON(w, 200, protocol.ListTasksResponse{Tasks: []protocol.Task{first, second}})
		case "GET /v2/tasks/second":
			testutil.WriteJSON(w, 200, protocol.TaskSnapshot{Task: second})
		case "GET /v2/tasks/second/board?since_seq=3":
			testutil.WriteJSON(w, 200, protocol.ListBoardResponse{TaskID: second.ID, Posts: []protocol.BoardPost{{TaskID: second.ID, Seq: 4, Body: "Done"}}})
		case "GET /v2/tasks/first":
			testutil.WriteJSON(w, 200, protocol.TaskSnapshot{Task: first})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
	}))
	cli := client.New(client.Options{SocketPath: socket, DisableAutoStart: true})
	defer cli.Close()
	host := "127.0.0.1:7777"
	h := NewHandler(host, first.ID, cli)
	read := func(path string, dst any) {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "http://"+host+path, nil))
		if w.Code != 200 {
			t.Fatalf("%s: %d", path, w.Code)
		}
		testutil.NoError(t, json.Unmarshal(w.Body.Bytes(), dst))
	}
	var tasks []map[string]any
	read("/api/tasks", &tasks)
	if len(tasks) != 2 || tasks[0]["closed"] != false || tasks[0]["goal"] != nil || tasks[1]["closed"] != true || tasks[1]["title"] != "Review" {
		t.Fatalf("unexpected task summaries: %+v", tasks)
	}
	var selected, original protocol.TaskSnapshot
	read("/api/tasks/second", &selected)
	var board struct{ Posts []message }
	read("/api/tasks/second/messages?since=3", &board)
	read("/api/task", &original)
	if selected.Task.ID != second.ID || len(board.Posts) != 1 || board.Posts[0].Body != "Done" || original.Task.ID != first.ID {
		t.Fatal("selecting a task should switch both details and messages without affecting other tabs")
	}
}
