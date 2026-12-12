package main

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
	"github.com/stillpluto/swarx/internal/worktree"
)

func TestTeamResumeChecksVerifiedWorkspace(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) {
		testutil.NoError(t, os.WriteFile(filepath.Join(dir, "count.sh"), []byte(body), 0600))
	}
	write("awk 'NF { n++ } END { print n }'")
	ref, err := worktree.SharedInputAnchor(t.Context(), dir, []string{"."})
	testutil.NoError(t, err)
	posts := []protocol.BoardPost{
		{Seq: 4, Kind: protocol.PostSubmitVerify, AuthorID: "builder", RefSHA: ref, Metadata: map[string]any{"assignment_seq": 3, "worktree_path": dir, "verify_paths": []string{"."}}},
		{Seq: 5, Kind: protocol.PostVerifyPass, AuthorID: "check", RefSHA: ref, Metadata: map[string]any{"assignment_seq": 3, "submit_post_seq": 4, "target_worker_name": "builder"}},
	}
	snap := protocol.TaskSnapshot{Task: protocol.Task{ID: "test", Status: protocol.TaskActive, Round: 1}, LatestBoardSeq: 5, Workers: []protocol.Worker{
		{Name: "builder", Role: protocol.RoleFixer, Status: protocol.WorkerIdle}, {Name: "check", Role: protocol.RoleVerifier, Status: protocol.WorkerIdle},
	}}
	md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if r.Method != http.MethodGet || r.URL.Query().Has("member_id") {
			t.Errorf("unexpected mutation or read cursor: %s %s", r.Method, r.URL)
		}
		switch r.URL.Path {
		case "/v1/tasks/test":
			testutil.WriteJSON(w, 200, snap)
		case "/v1/tasks/test/board":
			testutil.WriteJSON(w, 200, protocol.ListBoardResponse{Posts: posts, LatestSeq: 5})
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	})
	check := func(expected string) {
		t.Helper()
		got := runAppJSON[teamReport](t, md.sock, "--json", "team", "--task", "test")
		if got.State != expected {
			t.Fatalf("got %s, want %s (%s)", got.State, expected, got.Issue)
		}
	}
	check("reports_ready")
	// The daemon stops previously idle workers on restart.
	for i := range snap.Workers {
		snap.Workers[i].Status = protocol.WorkerStopped
	}
	check("reports_ready")
	write("wc -l")
	check("needs_attention")
	write("awk 'NF { n++ } END { print n }'")
	check("reports_ready")
}

func TestTeamIdleOnlyAfterDelivery(t *testing.T) {
	r := teamReport{Task: protocol.Task{Status: protocol.TaskActive}, Workers: []protocol.Worker{{Name: "builder", ID: "a", Status: protocol.WorkerIdle}, {Name: "check", ID: "b", Status: protocol.WorkerIdle}},
		Posts:   []protocol.BoardPost{{Seq: 5, Kind: protocol.PostVerifyFail, Recipients: []string{"builder"}}},
		Pending: []protocol.BoardPost{{Seq: 3, Kind: protocol.PostAssignment}},
	}
	states := []protocol.WorkerRuntimeState{{WorkerID: "a", Cursor: protocol.MemberCursor{LastProcessedSeq: 3}}}
	if got := r.state(states); got != "working" {
		t.Fatalf("failure is queued for rework, got %s", got)
	}
	states[0].Cursor.LastProcessedSeq = 5
	if got := r.state(states); got != "needs_attention" {
		t.Fatalf("idle without resubmission, got %s", got)
	}
}
