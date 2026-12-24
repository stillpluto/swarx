package mcp

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestCompactStatusExplainsFailuresWithoutProviderDiagnostics(t *testing.T) {
	const private = "private-provider-output"
	s := compactStatus(&protocol.TaskSnapshot{Workers: []protocol.Worker{
		{Status: protocol.WorkerFailed, LastError: "driver_unavailable: Unknown model ID: " + private},
		{Status: protocol.WorkerQuotaExhausted, LastError: "quota_exhausted: " + private},
		{Status: protocol.WorkerFailed, LastError: "driver_unavailable: OpenCode worker tools were not listed by the client"},
		{Status: protocol.WorkerStopped, LastError: private},
	}})
	if !strings.Contains(s.Workers[0].LastError, "catalog") || !strings.Contains(s.Workers[1].LastError, "reset") ||
		!strings.Contains(s.Workers[2].LastError, "MCP") || s.Workers[3].LastError != "" {
		t.Fatalf("missing failure guidance: %+v", s.Workers)
	}
	out, err := json.Marshal(s)
	testutil.NoError(t, err)
	if strings.Contains(string(out), private) {
		t.Fatal("raw provider diagnostics leaked into compact status")
	}
}

func TestLeadStatusCompactAndDetail(t *testing.T) {
	largeText := strings.Repeat("long content for board retrieval ", 1024)
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	verifiedSHA := strings.Repeat("c", 40)
	question := protocol.BoardPost{TaskID: "t", Round: 2, Seq: 12, AuthorID: "writer", Kind: protocol.PostClarification, Body: largeText,
		Metadata: map[string]any{"worker_id": "w", "context": largeText}}
	snapshot := protocol.TaskSnapshot{
		Task: protocol.Task{ID: "t", Title: largeText, Goal: largeText, Status: protocol.TaskWaitingMerge, Round: 2, LeadCompletion: true,
			Conventions: []string{largeText}, ActiveWorktreeMode: protocol.WorktreeAuto, ReworkLimit: 3, LeadWaitSeq: 7},
		Workspace: protocol.Workspace{ID: "ws", RootPath: "/repo"},
		Workers: []protocol.Worker{
			{ID: "w", Name: "writer", Role: protocol.RoleFixer, Status: protocol.WorkerIdle, ProfileID: "self", Driver: "codex", Round: 2,
				WorktreePath: "/work/w", BranchName: "swarx/w", WorktreeRequested: protocol.WorktreeOn, WorktreeMode: protocol.WorktreeOn,
				WorktreeScope: protocol.WorktreeIsolated, WorktreeReason: protocol.WorktreeReasonModeOn, BaseSHA: baseSHA, HeadSHA: headSHA,
				VerifiedSHA: verifiedSHA, AssignedVerifier: "v", LastError: largeText},
			{ID: "v", Name: "verifier", Role: protocol.RoleVerifier, Status: protocol.WorkerRunning, Round: 2},
			{ID: "r", Name: "reviewer", Role: protocol.RoleGeneral, Status: protocol.WorkerIdle, Round: 2},
		},
		WorkerStates: []protocol.WorkerRuntimeState{
			{WorkerID: "w", WorkerName: "writer", WaitingOn: "verifier", LastActivity: &protocol.WorkerActivityEvent{Text: largeText}},
			{WorkerID: "r", WorkerName: "reviewer"},
		},
		MemberCursors: []protocol.MemberCursor{{TaskID: "t", MemberID: "lead", LastReadSeq: 7}},
		Assignments: []protocol.Assignment{
			{Seq: 1, WorkerID: "w", WorkerName: "writer", Type: protocol.AssignmentImplementation, Status: protocol.DeliveryPass, LatestSubmit: 4, Body: largeText},
			{Seq: 5, WorkerID: "w", WorkerName: "writer", Type: protocol.AssignmentImplementation, Status: protocol.DeliveryPending, LatestSubmit: 9, VerifierID: "v", Body: largeText},
			{Seq: 6, WorkerID: "r", WorkerName: "reviewer", Type: protocol.AssignmentReview, Status: protocol.DeliveryPending, LatestSubmit: 10, Body: largeText},
			{Seq: 11, WorkerID: "v", WorkerName: "verifier", Type: protocol.AssignmentReview, Status: protocol.DeliveryPending, CoveredSubmits: []int64{9}, VersionKind: protocol.VersionCommit, VersionRef: headSHA, Body: largeText},
		},
		Deliveries: []protocol.Delivery{
			{Seq: 3, AssignmentSeq: 1, AuthorID: "w", Status: protocol.DeliverySuperseded, Summary: largeText},
			{Seq: 4, AssignmentSeq: 1, AuthorID: "w", Status: protocol.DeliveryPass, VersionKind: protocol.VersionCommit, VersionRef: headSHA, VerifiedRef: verifiedSHA, VerdictSeq: 7, VerdictBy: "v", Summary: largeText, VerdictNote: largeText},
			{Seq: 9, AssignmentSeq: 5, AuthorID: "w", AuthorName: "writer", VerifierID: "v", VerifierName: "verifier", Status: protocol.DeliveryPending, VersionKind: protocol.VersionCommit, VersionRef: headSHA, Summary: largeText},
			{Seq: 10, AssignmentSeq: 6, AuthorID: "r", AuthorName: "reviewer", Status: protocol.DeliveryPending, VersionKind: protocol.VersionReport, Summary: largeText},
		},
		PendingClarifications: []protocol.BoardPost{question},
		WaitingMerge: []protocol.MergeConflictInfo{{WorkerID: "w", WorkerName: "writer", BranchName: "swarx/w", HeadSHA: verifiedSHA, BaseSHA: baseSHA,
			Reason: "dirty_worktree", Message: largeText, ConflictedFiles: []string{largeText}}},
		RecentActivities: []protocol.WorkerActivityEvent{{WorkerID: "w", Kind: "tool_result", Text: largeText, Data: map[string]any{"output": largeText}}},
		Verification:     "mixed",
		LatestBoardSeq:   12,
		UnreadLeadCount:  3,
		NextAction:       "Resolve paused merge for writer.",
	}
	md, cli := startMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v2/tasks/t":
			testutil.WriteJSON(w, http.StatusOK, snapshot)
		case "GET /v2/tasks/t/board":
			if r.URL.Query().Get("seqs") != "12" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			testutil.WriteJSON(w, http.StatusOK, protocol.ListBoardResponse{Posts: []protocol.BoardPost{question}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	srv, err := NewServer(cli, Config{Mode: ModeLead})
	testutil.NoError(t, err, "NewServer")
	h := startStdioServer(t, srv)
	h.sendTool(1, "swarm_status", map[string]any{"task_id": "t"})
	res := decodeToolResult(t, h.Receive())
	if res.IsError || md.Count() != 1 || md.Last().Method != "GET" || md.Last().Path != "/v2/tasks/t" {
		t.Fatalf("compact status did not read the task once through HTTP: %+v", md.Last())
	}
	compact := res.Content[0].Text
	if strings.Contains(compact, largeText[:128]) {
		t.Fatal("compact status contains long text")
	}
	for _, omitted := range []string{`"title":`, `"body":`, `"summary":`, `"verdict_note":`, `"last_activity":`, `"recent_activities":`, `"member_cursors":`, `"conflicted_files":`, `"profile_id":`, `"worktree_reason":`} {
		if strings.Contains(compact, omitted) {
			t.Fatalf("compact status contains %s", omitted)
		}
	}
	var actual taskStatus
	testutil.NoError(t, json.Unmarshal([]byte(compact), &actual), "decode compact status")
	if actual.Task.ID != "t" || actual.Task.Status != protocol.TaskWaitingMerge || actual.Task.Round != 2 || !actual.Task.LeadCompletion || actual.Workspace.RootPath != "/repo" ||
		actual.Verification != "mixed" || actual.LatestBoardSeq != 12 || actual.UnreadLeadCount != 3 || actual.NextAction != snapshot.NextAction {
		t.Fatalf("compact status lost task identity or state: %+v", actual)
	}
	if len(actual.Workers) != 3 || actual.Workers[0].ID != "w" || actual.Workers[0].WorktreePath != "/work/w" || actual.Workers[0].BranchName != "swarx/w" ||
		actual.Workers[0].VerifiedSHA != verifiedSHA || actual.Workers[0].WaitingOn != "verifier" || actual.Workers[2].WaitingOn != "" {
		t.Fatalf("compact status lost member state: %+v", actual.Workers)
	}
	if len(actual.Assignments) != 4 || actual.Assignments[1].Seq != 5 || actual.Assignments[1].WorkerID != "w" || actual.Assignments[1].LatestSubmit != 9 ||
		actual.Assignments[3].Seq != 11 || len(actual.Assignments[3].CoveredSubmits) != 1 || actual.Assignments[3].CoveredSubmits[0] != 9 || actual.Assignments[3].VersionRef != headSHA {
		t.Fatalf("compact status lost assignment references: %+v", actual.Assignments)
	}
	if len(actual.Deliveries) != 3 || actual.Deliveries[0].Seq != 4 || actual.Deliveries[0].VerdictSeq != 7 || actual.Deliveries[0].VerifiedRef != verifiedSHA ||
		actual.Deliveries[1].Seq != 9 || actual.Deliveries[1].Status != protocol.DeliveryPending || actual.Deliveries[1].VerifierID != "v" ||
		actual.Deliveries[2].Seq != 10 || actual.Deliveries[2].Status != protocol.DeliveryPending || actual.Deliveries[2].VerifierID != "" {
		t.Fatalf("compact status lost delivery identity, verification or pairing: %+v", actual.Deliveries)
	}
	if len(actual.PendingClarifications) != 1 || actual.PendingClarifications[0].Seq != 12 || actual.PendingClarifications[0].WorkerID != "w" ||
		len(actual.WaitingMerge) != 1 || actual.WaitingMerge[0].WorkerID != "w" || actual.WaitingMerge[0].HeadSHA != verifiedSHA || actual.WaitingMerge[0].Reason != "dirty_worktree" {
		t.Fatalf("compact status lost actionable blockers: %+v", actual)
	}

	h.sendTool(2, "swarm_status", map[string]any{"task_id": "t", "detail": false})
	if res := decodeToolResult(t, h.Receive()); res.IsError || res.Content[0].Text != compact {
		t.Fatal("explicit detail=false differs from the default")
	}
	h.sendTool(3, "swarm_status", map[string]any{"task_id": "t", "detail": true})
	full := decodeToolResult(t, h.Receive())
	wantFull, err := json.Marshal(snapshot)
	testutil.NoError(t, err, "marshal full fixture")
	if full.IsError || full.Content[0].Text != string(wantFull) || md.Count() != 3 {
		t.Fatal("detail=true did not return exactly the full task snapshot")
	}
	t.Logf("compact status: %d bytes; full detail: %d bytes", len(compact), len(wantFull))
	if len(compact)*10 >= len(wantFull) {
		t.Fatal("compact status failed to reduce the large fixture by 90%")
	}

	// The question can be inspected using the sequence number from compact status.
	h.sendTool(4, "swarm_board", map[string]any{"task_id": actual.Task.ID, "seqs": []int64{actual.PendingClarifications[0].Seq}})
	board := decodeToolResult(t, h.Receive())
	var posts protocol.ListBoardResponse
	testutil.NoError(t, json.Unmarshal([]byte(board.Content[0].Text), &posts), "decode board")
	if board.IsError || md.Count() != 4 || len(posts.Posts) != 1 || posts.Posts[0].Body != largeText {
		t.Fatal("could not retrieve the original full post by its compact reference")
	}
}

func TestMCPStatusSurfacesStaleDaemonWarning(t *testing.T) {
	origBuild := mcpBuildID
	mcpBuildID = func() string { return "mcp-build-new" }
	t.Cleanup(func() { mcpBuildID = origBuild })

	daemonBuild := "daemon-build-old"
	_, cli := startMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		w.Header().Set(client.HeaderBuildID, daemonBuild)
		testutil.WriteJSON(w, http.StatusOK, protocol.TaskSnapshot{
			Task: protocol.Task{ID: "t", Status: protocol.TaskActive, Round: 1},
		})
	})
	srv, err := NewServer(cli, Config{Mode: ModeLead})
	testutil.NoError(t, err)
	h := startStdioServer(t, srv)

	h.sendTool(1, "swarm_status", map[string]any{"task_id": "t"})
	res := decodeToolResult(t, h.Receive())
	if res.IsError || !strings.Contains(res.Content[0].Text, `"daemon_warning"`) || !strings.Contains(res.Content[0].Text, "daemon-build-old") {
		t.Fatalf("expected daemon_warning on stale daemon: %+v", res)
	}

	daemonBuild = "mcp-build-new"
	h.sendTool(2, "swarm_status", map[string]any{"task_id": "t"})
	res = decodeToolResult(t, h.Receive())
	if res.IsError || strings.Contains(res.Content[0].Text, `"daemon_warning"`) {
		t.Fatalf("unexpected daemon_warning when builds match: %+v", res)
	}
}
