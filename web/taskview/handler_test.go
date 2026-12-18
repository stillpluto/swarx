package taskview

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestViewBoundToOneTaskAndNeverConsumesEvents(t *testing.T) {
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
		{"POST", "/api/task", 405}, {"GET", "/api/task?task_id=second", 400}, {"GET", "/api/tasks", 404}, {"GET", "/api/events", 404},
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
