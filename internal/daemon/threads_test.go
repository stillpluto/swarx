package daemon

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/mcp"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/swarm"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestDaemonThreadsKeepDefaultBoard(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	task := h.createTask(protocol.CreateTaskRequest{Title: "Ordinary task", Goal: "Keep today's shared board"})
	threads, err := h.lead.Thread(ctx, task.ID, protocol.ThreadRequest{})
	testutil.NoError(t, err)
	if threads.Isolated || len(threads.Threads) != 0 {
		t.Fatalf("ordinary task unexpectedly enabled communication isolation: %+v", threads)
	}
	a, aClient, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "writer", Role: protocol.RoleGeneral, Brief: "Write a note", Worktree: protocol.WorktreeOff})
	_, bClient, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "reader", Role: protocol.RoleGeneral, Brief: "Read the board", Worktree: protocol.WorktreeOff})
	note, err := aClient.PostMessage(ctx, task.ID, protocol.PostMessageRequest{Body: "Ordinary board-only progress"})
	testutil.NoError(t, err)
	board, err := bClient.ListBoard(ctx, task.ID, client.ListBoardOptions{Seqs: []int64{note.Post.Seq}})
	testutil.NoError(t, err)
	if len(board.Posts) != 1 || board.Posts[0].Body != note.Post.Body || board.Posts[0].AuthorID != a.Worker.Name {
		t.Fatalf("ordinary peer could not read board-only progress: %+v", board)
	}
}

func TestDaemonWorkerUserMessagesRouteThroughLead(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	task := h.createTask(protocol.CreateTaskRequest{Title: "Confirm input", Goal: "Route user decisions through the foreground lead"})
	writer, worker, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "writer", Brief: "Check input options", Worktree: protocol.WorktreeOff})
	reader, _, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "reader", Brief: "Review input options", Worktree: protocol.WorktreeOff})
	_, err := h.lead.Thread(ctx, task.ID, protocol.ThreadRequest{
		Action: "create", Name: "inputs", Topology: "mesh", Members: []string{writer.Worker.ID, reader.Worker.ID},
	})
	testutil.NoError(t, err)

	before, err := h.lead.ListBoard(ctx, task.ID, client.ListBoardOptions{})
	testutil.NoError(t, err)
	for _, thread := range []string{"", "inputs"} {
		_, err := worker.PostMessage(ctx, task.ID, protocol.PostMessageRequest{
			AuthorID: protocol.MemberLead, Thread: thread, Body: "Choose the input format",
			Recipients: []string{reader.Worker.ID, " @user "},
		})
		if !protocol.IsCode(err, protocol.ErrForbidden) || !strings.Contains(err.Error(), "worker_ask_lead") {
			t.Fatalf("worker route to user in thread %q: want forbidden with clarification guidance, got %v", thread, err)
		}
	}
	_, err = worker.SubmitVerify(ctx, task.ID, protocol.SubmitVerifyRequest{
		Summary: "Input formats checked", Verifiers: []string{protocol.MemberUser},
	})
	if !protocol.IsCode(err, protocol.ErrForbidden) || !strings.Contains(err.Error(), "worker_ask_lead") {
		t.Fatalf("worker chose user as verifier: want forbidden with clarification guidance, got %v", err)
	}
	after, err := h.lead.ListBoard(ctx, task.ID, client.ListBoardOptions{})
	testutil.NoError(t, err)
	if after.LatestSeq != before.LatestSeq {
		t.Fatalf("rejected messages changed the board sequence from %d to %d", before.LatestSeq, after.LatestSeq)
	}

	peer, err := worker.PostMessage(ctx, task.ID, protocol.PostMessageRequest{
		Thread: "inputs", Body: "Check the other input format", Recipients: []string{reader.Worker.ID},
	})
	testutil.NoError(t, err)
	if !slices.Equal(peer.Post.Recipients, []string{reader.Worker.Name}) {
		t.Fatalf("worker could not address peer: %+v", peer.Post)
	}
	leadPost, err := h.lead.PostMessage(ctx, task.ID, protocol.PostMessageRequest{
		Body: "Please choose an input format", Recipients: []string{protocol.MemberUser},
	})
	testutil.NoError(t, err)
	if leadPost.Post.AuthorID != protocol.MemberLead || !slices.Equal(leadPost.Post.Recipients, []string{protocol.MemberUser}) {
		t.Fatalf("lead could not address user: %+v", leadPost.Post)
	}
	userPost, err := h.lead.PostMessage(ctx, task.ID, protocol.PostMessageRequest{
		AuthorID: protocol.MemberUser, Body: "The input may contain quotes", Recipients: []string{writer.Worker.ID},
	})
	testutil.NoError(t, err)
	if userPost.Post.AuthorID != protocol.MemberUser || !slices.Equal(userPost.Post.Recipients, []string{writer.Worker.Name}) {
		t.Fatalf("user could not address worker: %+v", userPost.Post)
	}

	mcpServer, err := mcp.NewServer(worker, mcp.Config{Mode: mcp.ModeWorker, TaskID: task.ID, WorkerID: writer.Worker.ID})
	testutil.NoError(t, err)
	var question protocol.PostMessageResponse
	callWorkerMCP(t, mcpServer, "worker_ask_lead", map[string]string{"question": "Which input format should we use?"}, &question)
	got, err := h.lead.Wait(ctx, task.ID, protocol.WaitRequest{SinceSeq: userPost.Post.Seq, TimeoutSeconds: 1})
	testutil.NoError(t, err)
	if got.Event.Type != protocol.EventClarificationRequested || got.Event.Seq != question.Post.Seq ||
		!slices.Equal(question.Post.Recipients, []string{protocol.MemberLead}) {
		t.Fatalf("clarification did not reach the lead: event=%+v post=%+v", got.Event, question.Post)
	}
}

func TestDaemonThreadsIndependentInvestigation(t *testing.T) {
	const (
		name          = "stale-value"
		hypothesisA   = "Write transaction rolled back"
		hypothesisB   = "Cache invalidation is missing"
		evidenceA     = "Put(2) returned OK; Get() returned 1; want 2"
		evidenceB     = "Primary database returned 2; cached lookup returned 1"
		privateNote   = "Inspect the transaction's error path first"
		privateDetail = "Draft diagnosis for the lead"
		readerMarker  = "Please confirm the input value"
	)
	prompts := map[string]chan string{
		"writer":   make(chan string, 16),
		"reader":   make(chan string, 16),
		"observer": make(chan string, 16),
	}
	h := newHarness(t, func(cfg *Config) {
		cfg.Runtime = &callbackRuntime{onOpen: func(cfg swarm.SessionConfig) swarm.WorkerSession {
			// No native session ID means retry must rebuild context from the board.
			return &callbackSession{onPrompt: func(prompt string) { prompts[cfg.WorkerName] <- prompt }}
		}}
	})
	ctx := t.Context()
	task := h.createTask(protocol.CreateTaskRequest{Title: "Stale value", Goal: "Independently investigate the first failed read"})
	thread := func(c *client.Client, req protocol.ThreadRequest) *protocol.ThreadResponse {
		t.Helper()
		resp, err := c.Thread(ctx, task.ID, req)
		testutil.NoError(t, err, "thread "+req.Action)
		return resp
	}
	post := func(c *client.Client, req protocol.PostMessageRequest) protocol.BoardPost {
		t.Helper()
		resp, err := c.PostMessage(ctx, task.ID, req)
		testutil.NoError(t, err, "post "+req.Body)
		return resp.Post
	}
	read := func(c *client.Client, opts client.ListBoardOptions, want ...int64) []protocol.BoardPost {
		t.Helper()
		resp, err := c.ListBoard(ctx, task.ID, opts)
		testutil.NoError(t, err, "read board")
		got := make([]int64, 0, len(resp.Posts))
		for _, p := range resp.Posts {
			got = append(got, p.Seq)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("board %+v returned sequences %v, want %v: %+v", opts, got, want, resp.Posts)
		}
		return resp.Posts
	}
	expectPrompt := func(worker, want string, hidden ...string) {
		t.Helper()
		select {
		case got := <-prompts[worker]:
			if !strings.Contains(got, want) {
				t.Fatalf("%s prompt missing %q: %s", worker, want, got)
			}
			for _, secret := range hidden {
				if strings.Contains(got, secret) {
					t.Fatalf("%s prompt exposed %q: %s", worker, secret, got)
				}
			}
		case <-time.After(4 * time.Second):
			t.Fatalf("%s did not receive a prompt containing %q", worker, want)
		}
	}
	spawn := func(worker, brief string) (protocol.SpawnWorkerResponse, *client.Client) {
		t.Helper()
		resp, c, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: worker, Role: protocol.RoleGeneral, Brief: brief, Worktree: protocol.WorktreeOff})
		expectPrompt(worker, brief, hypothesisA, hypothesisB, privateNote, evidenceA, evidenceB, readerMarker)
		h.waitIdle(task.ID, worker, resp.BriefPost.Seq)
		return resp, c
	}
	if resp := thread(h.lead, protocol.ThreadRequest{Action: "isolate"}); !resp.Isolated {
		t.Fatalf("isolate failed: %+v", resp)
	}
	a, aClient := spawn("writer", "Investigate the write path")
	b, bClient := spawn("reader", "Investigate the read path")
	c, observer := spawn("observer", "Observe coordination")
	thread(h.lead, protocol.ThreadRequest{
		Action: "create", Name: name, Topology: "mesh", Members: []string{a.Worker.ID, b.Worker.ID},
		Mode: "barrier", Share: "evidence",
	})
	bTools, err := mcp.NewServer(bClient, mcp.Config{Mode: mcp.ModeWorker, TaskID: task.ID, WorkerID: b.Worker.ID})
	testutil.NoError(t, err)
	var subscription protocol.ThreadResponse
	callWorkerMCP(t, bTools, "worker_thread", protocol.ThreadRequest{Action: "subscribe", Name: name, Events: []string{"evidence"}}, &subscription)
	if list := thread(bClient, protocol.ThreadRequest{Action: "list"}); len(list.Threads) != 1 {
		t.Fatalf("investigator could not discover topic: %+v", list)
	}
	if list := thread(observer, protocol.ThreadRequest{Action: "list"}); len(list.Threads) != 0 {
		t.Fatalf("observer could discover private topic: %+v", list)
	}
	for _, action := range []string{"subscribe", "audit", "close"} {
		if _, err := observer.Thread(ctx, task.ID, protocol.ThreadRequest{Action: action, Name: name}); !protocol.IsCode(err, protocol.ErrForbidden) {
			t.Fatalf("observer %s: expected forbidden, got %v", action, err)
		}
	}
	if _, err := bClient.Diff(ctx, task.ID, client.DiffOptions{WorkerID: a.Worker.ID}); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("reader could request the other investigator's diff: %v", err)
	}

	note := post(aClient, protocol.PostMessageRequest{Body: privateNote})
	submission := protocol.PostMessageRequest{
		Thread: name, Content: "hypothesis", Body: hypothesisA, Evidence: evidenceA,
		Cites: []int64{note.Seq}, Metadata: map[string]any{"diagnosis": privateDetail},
	}
	impersonation := submission
	impersonation.AuthorID = a.Worker.ID
	if _, err := observer.PostMessage(ctx, task.ID, impersonation); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("observer posted into investigators' topic: %v", err)
	}
	first := post(aClient, submission)
	if !first.Frozen {
		t.Fatalf("initial submission was not frozen: %+v", first)
	}
	changed := submission
	changed.Body = "Rewrite my initial hypothesis"
	if _, err := aClient.PostMessage(ctx, task.ID, changed); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("investigator could change their frozen submission: %v", err)
	}
	secondRequest := protocol.PostMessageRequest{Thread: name, Content: "hypothesis", Body: hypothesisB, Evidence: evidenceB}
	badCitation := secondRequest
	badCitation.Cites = []int64{first.Seq}
	if _, err := bClient.PostMessage(ctx, task.ID, badCitation); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("investigator could cite their peer's still-private submission: %v", err)
	}
	marker := post(h.lead, protocol.PostMessageRequest{Kind: protocol.PostReply, Recipients: []string{b.Worker.ID}, Body: readerMarker})
	expectPrompt(b.Worker.Name, marker.Body, hypothesisA, evidenceA, privateNote)
	h.waitIdle(task.ID, b.Worker.Name, marker.Seq)
	read(bClient, client.ListBoardOptions{MemberID: protocol.MemberLead, Seqs: []int64{note.Seq, first.Seq, marker.Seq}}, marker.Seq)
	read(bClient, client.ListBoardOptions{SinceSeq: a.BriefPost.Seq}, b.BriefPost.Seq, marker.Seq)
	read(observer, client.ListBoardOptions{Seqs: []int64{b.BriefPost.Seq, note.Seq, first.Seq, marker.Seq}})
	read(aClient, client.ListBoardOptions{SinceSeq: c.BriefPost.Seq}, note.Seq, first.Seq)
	if list := thread(bClient, protocol.ThreadRequest{Action: "list"}); len(list.Threads) != 1 || len(list.Threads[0].Frozen) != 0 {
		t.Fatalf("reader learned another author's frozen sequence: %+v", list)
	}
	inbox, err := h.lead.Inbox(ctx, task.ID, b.Worker.Name)
	testutil.NoError(t, err)
	if inbox.Cursor.LastReadSeq != marker.Seq || marker.Seq <= first.Seq {
		t.Fatalf("reader cursor=%d, marker=#%d, frozen source=#%d", inbox.Cursor.LastReadSeq, marker.Seq, first.Seq)
	}
	retry, err := h.lead.RetryWorker(ctx, task.ID, b.Worker.ID, protocol.RetryWorkerRequest{})
	testutil.NoError(t, err)
	if retry.Handoff != "context_injection" {
		t.Fatalf("retry did not rebuild the reader context: %+v", retry)
	}
	expectPrompt(b.Worker.Name, readerMarker, hypothesisA, evidenceA, privateNote, privateDetail)
	h.waitIdle(task.ID, b.Worker.Name, marker.Seq)

	second := post(bClient, secondRequest)
	expectPrompt(b.Worker.Name, evidenceA, hypothesisA, hypothesisB, privateNote, privateDetail, evidenceB)
	newPosts, err := bClient.ListBoard(ctx, task.ID, client.ListBoardOptions{SinceSeq: inbox.Cursor.LastReadSeq})
	testutil.NoError(t, err)
	if len(newPosts.Posts) != 3 || newPosts.Posts[0].Seq != second.Seq {
		t.Fatalf("expected own frozen submission and two appended evidence posts after cursor #%d: %+v", inbox.Cursor.LastReadSeq, newPosts)
	}
	expectedEvidence := map[int64]string{first.Seq: evidenceA, second.Seq: evidenceB}
	shared := make(map[int64]int64)
	for _, p := range newPosts.Posts[1:] {
		want := expectedEvidence[p.SourceSeq]
		if want == "" || p.Seq <= second.Seq || p.Thread != name || p.Evidence != want || len(p.Cites) != 0 {
			t.Fatalf("unexpected evidence copy: %+v", p)
		}
		if strings.Contains(p.Body, hypothesisA) || strings.Contains(p.Body, hypothesisB) || p.Metadata["diagnosis"] != nil {
			t.Fatalf("evidence copy exposed the original diagnosis: %+v", p)
		}
		shared[p.SourceSeq] = p.Seq
	}
	if len(shared) != 2 {
		t.Fatalf("expected copies of both distinct submissions, got %v", shared)
	}
	read(aClient, client.ListBoardOptions{SinceSeq: second.Seq}, newPosts.Posts[1].Seq, newPosts.Posts[2].Seq)
	read(observer, client.ListBoardOptions{SinceSeq: marker.Seq})
	read(bClient, client.ListBoardOptions{Seqs: []int64{first.Seq, shared[first.Seq]}}, shared[first.Seq])
	var toolBoard protocol.ListBoardResponse
	callWorkerMCP(t, bTools, "worker_read_board", map[string]any{"seqs": []int64{first.Seq, shared[first.Seq]}}, &toolBoard)
	if len(toolBoard.Posts) != 1 || toolBoard.Posts[0].Seq != shared[first.Seq] {
		t.Fatalf("worker_read_board must return only the released evidence: %+v", toolBoard)
	}
	leadCopies := read(h.lead, client.ListBoardOptions{Seqs: []int64{first.Seq, second.Seq}}, first.Seq, second.Seq)
	if leadCopies[0].Body != hypothesisA || leadCopies[0].Evidence != evidenceA || leadCopies[0].Metadata["diagnosis"] != privateDetail ||
		!slices.Equal(leadCopies[0].Cites, submission.Cites) || leadCopies[1].Body != hypothesisB {
		t.Fatalf("release modified original submissions: %+v", leadCopies)
	}
	h.waitIdle(task.ID, b.Worker.Name, shared[first.Seq])
	audit := thread(h.lead, protocol.ThreadRequest{Action: "audit", Name: name})
	var routed []string
	var readEvidence, delivered, cited bool
	for _, event := range audit.Audit {
		if event.Action == "delivered" && event.Member == b.Worker.ID && event.Seq == shared[first.Seq] {
			delivered = true
		}
		if event.Action == "cite" && event.Member == a.Worker.ID && event.Seq == first.Seq && event.SourceSeq == note.Seq {
			cited = true
		}
		if event.Action == "routed" && event.Seq >= first.Seq {
			if event.Seq != shared[first.Seq] {
				t.Fatalf("unexpected thread delivery: %+v", event)
			}
			routed = append(routed, event.Member)
		}
		if event.Action == "read" && event.Member == b.Worker.ID {
			if event.Seq == first.Seq {
				t.Fatalf("private source was recorded as read by its peer: %+v", event)
			}
			readEvidence = readEvidence || event.Seq == shared[first.Seq]
		}
	}
	if !slices.Equal(routed, []string{b.Worker.ID}) {
		t.Fatalf("expected one evidence delivery to the subscriber, got %v", routed)
	}
	if !readEvidence || !delivered || !cited {
		t.Fatalf("incomplete audit: read=%v delivered=%v cited=%v", readEvidence, delivered, cited)
	}
	for _, worker := range []protocol.Worker{a.Worker, c.Worker} {
		probe := post(h.lead, protocol.PostMessageRequest{Recipients: []string{worker.ID}, Body: "Directed delivery control"})
		expectPrompt(worker.Name, probe.Body, evidenceA, evidenceB, hypothesisA, hypothesisB)
		h.waitIdle(task.ID, worker.Name, probe.Seq)
	}
	t.Logf("reader advanced to #%d before release; evidence from #%d and #%d was read at #%d and #%d", marker.Seq, first.Seq, second.Seq, shared[first.Seq], shared[second.Seq])

	_, err = h.lead.CompleteTask(ctx, task.ID, protocol.CompleteTaskRequest{Interrupt: true, Reason: "Close the first investigation round"})
	testutil.NoError(t, err)
	reopened, err := h.lead.ReopenTask(ctx, task.ID, protocol.ReopenTaskRequest{Reason: "Start a fresh investigation"})
	testutil.NoError(t, err)
	b2, newReader := spawn(b.Worker.Name, "Investigate round two from the original input")
	if b2.Worker.ID == b.Worker.ID || b2.Worker.Round <= b.Worker.Round || b2.Worker.Round != reopened.Task.Round {
		t.Fatalf("reopen did not create a distinct worker for the reused name: before=%+v after=%+v", b.Worker, b2.Worker)
	}
	if list := thread(newReader, protocol.ThreadRequest{Action: "list"}); len(list.Threads) != 0 {
		t.Fatalf("same-name worker inherited old topic membership: %+v", list)
	}
	read(newReader, client.ListBoardOptions{Seqs: []int64{b.BriefPost.Seq, first.Seq, marker.Seq, second.Seq, shared[first.Seq], b2.BriefPost.Seq}}, b2.BriefPost.Seq)
	read(h.lead, client.ListBoardOptions{Seqs: []int64{first.Seq, shared[first.Seq]}}, first.Seq, shared[first.Seq])
	if _, err := bClient.PostMessage(ctx, task.ID, protocol.PostMessageRequest{Body: "Stale identity must not write"}); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("prior round's token could still post: %v", err)
	}
	t.Logf("reader name reused from round %d in round %d, with distinct authority and no historical access", b.Worker.Round, b2.Worker.Round)
}
