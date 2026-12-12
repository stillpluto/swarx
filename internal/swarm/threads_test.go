package swarm

import (
	"slices"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

type investigation struct {
	t         *testing.T
	c         *Coordinator
	task      string
	a, b, cID string
}

func investigators(t *testing.T) (*investigation, func()) {
	t.Helper()
	ctx := t.Context()
	cfg, db, repo := newRestartTestConfig(t)
	c := openStoredTestCoordinator(t, ctx, db, cfg)
	task := mustCreateTask(t, ctx, c, protocol.CreateTaskRequest{
		WorkspacePath: repo, Title: "Independent reads", Goal: "Explain a stale read", LeadAgent: protocol.AgentAntigravity,
	}).Task.ID
	i := &investigation{t: t, c: c, task: task}
	i.change("", protocol.ThreadRequest{Action: "isolate"})
	for j, id := range []*string{&i.a, &i.b, &i.cID} {
		*id = mustSpawnWorker(t, ctx, c, task, protocol.SpawnWorkerRequest{
			Name: []string{"a", "b", "c"}[j], Role: protocol.RoleGeneral, Brief: "Read version 2", ProfileID: "self",
		}).Worker.ID
	}
	return i, func() {
		testutil.NoError(t, i.c.Close())
		testutil.NoError(t, i.c.Store().Close())
		i.c = openStoredTestCoordinator(t, ctx, db, cfg)
	}
}

func (i *investigation) change(actor string, req protocol.ThreadRequest) protocol.ThreadResponse {
	i.t.Helper()
	resp, err := i.c.Thread(i.t.Context(), i.task, actor, req)
	testutil.NoError(i.t, err, req.Action, req.Name)
	return resp
}

func (i *investigation) post(actor, thread, content string, to ...string) protocol.BoardPost {
	i.t.Helper()
	return mustPostMessage(i.t, i.t.Context(), i.c, i.task, protocol.PostMessageRequest{
		AuthorID: actor, Thread: thread, Content: content, Body: "cache hypothesis", Evidence: "read returned 1, expected 2", Recipients: to,
	}).Post
}

func (i *investigation) read(viewer, thread string, limit int) []protocol.BoardPost {
	i.t.Helper()
	resp, err := i.c.ReadBoard(i.t.Context(), i.task, viewer, thread, 0, limit, nil)
	testutil.NoError(i.t, err)
	return resp.Posts
}

// Hold the inputs and order constant. Observe what B and C can actually
// retrieve about A before their own submission and after other submissions.
func TestThreadDisclosureModes(t *testing.T) {
	for _, trial := range []struct {
		mode, share string
		want        [4]string
	}{
		{"immediate", "full", [4]string{"full", "full", "full", "full"}},
		{"barrier", "full", [4]string{"hidden", "hidden", "hidden", "full"}},
		{"barrier", "evidence", [4]string{"hidden", "hidden", "hidden", "evidence"}},
		{"late_fusion", "full", [4]string{"hidden", "hidden", "hidden", "hidden"}},
	} {
		t.Run(trial.mode+"-"+trial.share, func(t *testing.T) {
			i, restart := investigators(t)
			const name = "initial"
			i.change("", protocol.ThreadRequest{Action: "create", Name: name, Topology: "mesh", Members: []string{"a", "b", "c"}, Mode: trial.mode, Share: trial.share})
			original := i.post(i.a, name, "hypothesis")
			exposure := func(viewer string) string {
				t.Helper()
				level := "hidden"
				for _, p := range i.read(viewer, name, 0) {
					if p.AuthorID != "a" {
						continue
					}
					if level != "hidden" {
						t.Fatalf("duplicate release of #%d to %s", original.Seq, viewer)
					}
					switch {
					case p.Body == original.Body && p.Evidence == original.Evidence:
						level = "full"
					case p.Body == original.Evidence && p.SourceSeq == original.Seq && p.Content == "evidence":
						level = "evidence"
					default:
						t.Fatalf("unexpected material: %+v", p)
					}
				}
				return level
			}
			var got [4]string
			got[0] = exposure(i.b)
			i.post(i.b, name, "hypothesis")
			got[1], got[2] = exposure(i.b), exposure(i.cID)
			if trial.mode == "barrier" && trial.share == "evidence" {
				restart()
				if got := i.change("", protocol.ThreadRequest{}); !got.Isolated || len(got.Threads) != 1 || len(got.Threads[0].Frozen) != 2 {
					t.Fatalf("restart lost the two frozen submissions: %+v", got)
				}
			}
			i.post(i.cID, name, "hypothesis")
			got[3] = exposure(i.cID)
			if got != trial.want {
				t.Fatalf("disclosure %v, want %v", got, trial.want)
			}
			t.Logf("A visible to [B before B, B after B, C before C, C after C] = %v; board posts=%d", got, len(i.read("", name, 0)))
		})
	}
}

func TestThreadRoutingAndSubscriptions(t *testing.T) {
	i, _ := investigators(t)
	ctx := t.Context()
	i.change("", protocol.ThreadRequest{Action: "create", Name: "api", Topology: "pipeline", Members: []string{"a", "b", "c"}, Subscribers: []string{"b"}, Events: []string{"evidence"}})
	for _, req := range []protocol.PostMessageRequest{
		{AuthorID: i.a, Recipients: []string{"all"}, Body: "out of band"},
		{AuthorID: i.b, Thread: "api/1", Body: "wrong direction"},
		{AuthorID: i.a, Thread: "api/1", Recipients: []string{"c"}, Body: "wrong audience"},
	} {
		if _, err := i.c.PostMessage(ctx, i.task, req); !protocol.IsCode(err, protocol.ErrForbidden) {
			t.Fatalf("unauthorized path %#v: %v", req, err)
		}
	}
	silent := i.post(i.a, "api/1", "hypothesis")
	event := i.post(i.a, "api/1", "evidence")
	i.change(i.b, protocol.ThreadRequest{Action: "unsubscribe", Name: "api/1"})
	after := i.post(i.a, "api/1", "evidence")
	direct := i.post(i.a, "api/1", "evidence", "b")
	if len(silent.Recipients)+len(after.Recipients) != 0 || !slices.Equal(event.Recipients, []string{"b"}) || !slices.Equal(direct.Recipients, []string{"b"}) {
		t.Fatalf("notifications do not match subscriptions: %v %v %v %v", silent.Recipients, event.Recipients, after.Recipients, direct.Recipients)
	}
	before, err := i.c.Store().GetMemberCursor(ctx, i.task, "b")
	testutil.NoError(t, err)
	if len(i.read(i.cID, "api/1", 0)) != 0 || len(i.read(i.b, "api/1", 0)) != 4 {
		t.Fatal("subscription changed access or pipeline leaked upstream posts")
	}
	current, err := i.c.Store().GetMemberCursor(ctx, i.task, "b")
	testutil.NoError(t, err)
	if current.LastReadSeq != before.LastReadSeq {
		t.Fatal("a filtered read consumed unrelated messages")
	}
	firstDownstream := i.post(i.b, "api/2", "conclusion")
	page, err := i.c.ListBoard(ctx, i.task, silent.Seq, 1, i.cID)
	testutil.NoError(t, err)
	if len(page.Posts) != 1 || page.Posts[0].Seq != firstDownstream.Seq {
		t.Fatalf("hidden posts consumed the visible page: %+v", page)
	}
	i.change("", protocol.ThreadRequest{Action: "create", Name: "group", Topology: "mesh", Members: []string{"a", "b"}})
	i.post(i.a, "group", "log")
	i.change("", protocol.ThreadRequest{Action: "invite", Name: "group", Members: []string{"c"}})
	future := i.post(i.a, "group", "log")
	if posts := i.read(i.cID, "group", 0); len(posts) != 1 || posts[0].Seq != future.Seq {
		t.Fatalf("invite exposed history: %+v", posts)
	}
	i.change("", protocol.ThreadRequest{Action: "close", Name: "group", Reason: "agreed"})
	if _, err := i.c.PostMessage(ctx, i.task, protocol.PostMessageRequest{AuthorID: i.a, Thread: "group", Body: "again"}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("closed route accepted message: %v", err)
	}
}

func TestThreadRetiredRoutesAfterRestart(t *testing.T) {
	i, restart := investigators(t)
	ctx := t.Context()
	i.change("", protocol.ThreadRequest{Action: "create", Name: "news", Topology: "peer", Members: []string{"a", "b"}})
	first := i.post(i.a, "news", "observation", "b")
	i.change("", protocol.ThreadRequest{Action: "create", Name: "drafts", Topology: "mesh", Members: []string{"a", "b", "c"}, Mode: "barrier"})
	draft := i.post(i.a, "drafts", "hypothesis")

	// Restore the previous wire shape. The first update reached only B, but
	// the old candidate pool included C. The second route has one frozen draft.
	_, err := i.c.Store().DB().ExecContext(ctx, `UPDATE thread_rounds SET threads_json=json_set(threads_json,
		'$[0].topology','gossip','$[0].fanout',1,'$[0].readers[#]',?,'$[0].writers[#]',?,
		'$[1].mode','after_submit') WHERE task_id=? AND round=1`, i.cID, i.cID, i.task)
	testutil.NoError(t, err)
	restart()
	for _, name := range []string{"news", "drafts"} {
		_, err := i.c.PostMessage(ctx, i.task, protocol.PostMessageRequest{AuthorID: i.b, Thread: name, Body: "unsafe fallback"})
		if !protocol.IsCode(err, protocol.ErrConflict) {
			t.Fatalf("retired route %s allowed a new delivery: %v", name, err)
		}
		i.change("", protocol.ThreadRequest{Action: "close", Name: name, Reason: "retired"})
	}
	if posts := i.read(i.b, "news", 0); len(posts) != 1 || posts[0].Seq != first.Seq || len(i.read(i.cID, "news", 0)) != 0 {
		t.Fatalf("old update changed audience: %+v", posts)
	}
	if posts := i.read(i.a, "drafts", 0); len(posts) != 1 || posts[0].Seq != draft.Seq || !posts[0].Frozen || len(i.read(i.b, "drafts", 0)) != 0 {
		t.Fatalf("old draft was lost or released: %+v", posts)
	}
}

func TestThreadPartialBarrier(t *testing.T) {
	i, _ := investigators(t)
	members := []string{"a", "b", "c"}
	i.change("", protocol.ThreadRequest{Action: "create", Name: "clock", Topology: "mesh", Members: members, Mode: "barrier"})
	i.post(i.a, "clock", "hypothesis")
	i.post(i.b, "clock", "hypothesis")
	advance := protocol.ThreadRequest{Action: "advance", Name: "clock"}
	if _, err := i.c.Thread(t.Context(), i.task, "", advance); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("unexplained early release: %v", err)
	}
	advance.Reason = "deadline expired"
	i.change("", advance)
	state := i.change("", protocol.ThreadRequest{Name: "clock"}).Threads[0]
	if !state.Closed || !slices.Equal(state.Missing, []string{i.cID}) || state.Reason != advance.Reason || len(i.read(i.cID, "clock", 0)) != 0 || len(i.read(i.a, "clock", 0)) != 3 {
		t.Fatalf("incorrect partial barrier outcome: %+v", state)
	}
}

func TestThreadScopedWorkflowAndRestart(t *testing.T) {
	ctx := t.Context()
	i, restart := investigators(t)
	v := mustSpawnWorker(t, ctx, i.c, i.task, protocol.SpawnWorkerRequest{
		Name: "reviewer", Role: protocol.RoleVerifier, ProfileID: "self",
	}).Worker
	writer := mustSpawnWorker(t, ctx, i.c, i.task, protocol.SpawnWorkerRequest{
		Name: "writer", Role: protocol.RoleFixer, ProfileID: "self", Verifier: v.ID,
	}).Worker
	// An available but unpaired verifier must not acquire a private submission.
	sub := mustSubmitVerify(t, ctx, i.c, i.task, protocol.SubmitVerifyRequest{WorkerID: i.a, Summary: "lead only"})
	if !slices.Equal(sub.Post.Recipients, []string{"lead"}) {
		t.Fatalf("unexpected submission route %v", sub.Post.Recipients)
	}
	if _, err := i.c.ReportVerify(ctx, i.task, protocol.ReportVerifyRequest{
		VerifierID: v.ID, TargetID: i.a, Result: protocol.VerifyPass, SubmitPostSeq: sub.Post.Seq,
	}); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("unpaired verifier could deliver a verdict: %v", err)
	}
	paired := mustSubmitVerify(t, ctx, i.c, i.task, protocol.SubmitVerifyRequest{WorkerID: writer.ID, Summary: "assigned review"})
	verdict, err := i.c.ReportVerify(ctx, i.task, protocol.ReportVerifyRequest{
		VerifierID: v.ID, TargetID: writer.ID, Result: protocol.VerifyPass, RefSHA: paired.RefSHA, SubmitPostSeq: paired.Post.Seq, Summary: "verified",
	})
	testutil.NoError(t, err)
	for _, viewer := range []string{writer.ID, v.ID, i.cID} {
		page, err := i.c.ListBoardBySeqs(ctx, i.task, []int64{sub.Post.Seq, paired.Post.Seq, verdict.Post.Seq}, viewer)
		testutil.NoError(t, err)
		if viewer == i.cID && len(page.Posts) > 0 || viewer != i.cID && (len(page.Posts) != 2 || page.Posts[1].Seq != verdict.Post.Seq || page.Posts[0].Seq != paired.Post.Seq) {
			t.Fatalf("submission/verdict audience for %s: %+v", viewer, page.Posts)
		}
	}
	restart()
	ev, err := i.c.Wait(ctx, i.task, 0, time.Second)
	testutil.NoError(t, err)
	if ev.Type != protocol.EventReadyForLead || ev.Post == nil || ev.Post.Seq != sub.Post.Seq {
		t.Fatalf("restart lost the lead-routed submission: %+v", ev)
	}
	q, err := i.c.AskLead(ctx, i.task, protocol.AskLeadRequest{WorkerID: i.b, Question: "private clarification"})
	testutil.NoError(t, err)
	_, err = i.c.CompleteTask(ctx, i.task, protocol.CompleteTaskRequest{Interrupt: true, Reason: "Start a fresh review"})
	testutil.NoError(t, err)
	_, err = i.c.ReopenTask(ctx, i.task, protocol.ReopenTaskRequest{})
	testutil.NoError(t, err)
	second := mustSpawnWorker(t, ctx, i.c, i.task, protocol.SpawnWorkerRequest{Name: "b", ProfileID: "self"}).Worker
	if second.ID == i.b {
		t.Fatal("expected fresh identity")
	}
	if _, err := i.c.ReplyClarification(ctx, i.task, protocol.ReplyRequest{WorkerID: i.b, ReplyToSeq: q.Post.Seq, Body: "old answer"}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("old clarification reached successor: %v", err)
	}
	if _, err := i.c.SpawnWorker(ctx, i.task, protocol.SpawnWorkerRequest{Name: "new", ProfileID: "self", Verifier: v.ID}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("old verifier ID accepted: %v", err)
	}
	if _, err := i.c.DiffForMember(ctx, i.task, second.ID, writer.ID, ""); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("member could read past-round diffs: %v", err)
	}
	diffs, err := i.c.DiffForMember(ctx, i.task, second.ID, "", "")
	testutil.NoError(t, err)
	if len(diffs.Diffs) != 1 || diffs.Diffs[0].WorkerID != second.ID {
		t.Fatalf("aggregate diff crossed rounds: %+v", diffs)
	}
}

// Exercise the publication and retrieval paths for the routes that are
// otherwise only covered by the topology compiler's shape checks.
func TestThreadReaderBoundaries(t *testing.T) {
	i, _ := investigators(t)
	for _, tc := range []struct {
		topology string
		target   string
		author   string
		members  []string
		want     string
	}{
		{"star", "star/1", "lead", []string{"a", "b", "c"}, "a"},
		{"peer", "peer", i.a, []string{"a", "b"}, "ab"},
		{"mesh", "mesh", i.a, []string{"a", "b", "c"}, "abc"},
		{"custom", "custom", i.a, nil, "abc"},
	} {
		t.Run(tc.topology, func(t *testing.T) {
			req := protocol.ThreadRequest{Action: "create", Name: tc.topology, Topology: tc.topology, Members: tc.members}
			if tc.topology == "custom" {
				req.Writers, req.Readers, req.Subscribers = []string{"a"}, []string{"b", "c"}, []string{"c"}
			}
			i.change("", req)
			msg := protocol.PostMessageRequest{AuthorID: tc.author, Thread: tc.target, Content: "artifact", Body: "reproduction sample"}
			msg.RefSHA = "74da971"
			p := mustPostMessage(t, t.Context(), i.c, i.task, msg).Post
			var got string
			for j, viewer := range []string{i.a, i.b, i.cID} {
				page, err := i.c.ListBoardBySeqs(t.Context(), i.task, []int64{p.Seq}, viewer)
				testutil.NoError(t, err)
				if len(page.Posts) == 1 && page.Posts[0].Body == msg.Body && page.Posts[0].RefSHA == msg.RefSHA {
					got += "abc"[j : j+1]
				}
			}
			if got != tc.want || (tc.topology == "custom" && !slices.Equal(p.Recipients, []string{"c"})) {
				t.Fatalf("readers=%s receivers=%v", got, p.Recipients)
			}
		})
	}
}

func TestThreadConcurrentFreeze(t *testing.T) {
	i, _ := investigators(t)
	i.change("", protocol.ThreadRequest{Action: "create", Name: "race", Topology: "peer", Members: []string{"a", "b"}, Mode: "barrier"})
	results := make(chan error, 3)
	start := make(chan struct{})
	for _, id := range []string{i.a, i.a, i.b} {
		go func() {
			<-start
			_, err := i.c.PostMessage(t.Context(), i.task, protocol.PostMessageRequest{AuthorID: id, Thread: "race", Body: "first finding"})
			results <- err
		}()
	}
	close(start)
	conflicts := 0
	for range 3 {
		if err := <-results; protocol.IsCode(err, protocol.ErrConflict) {
			conflicts++
		} else {
			testutil.NoError(t, err)
		}
	}
	posts := i.read("", "race", 0)
	if conflicts != 1 || len(posts) != 4 || !posts[0].Frozen || !posts[1].Frozen || posts[0].AuthorID == posts[1].AuthorID ||
		posts[2].SourceSeq == posts[3].SourceSeq || posts[2].SourceSeq == 0 || posts[3].SourceSeq == 0 {
		t.Fatalf("expected two distinct submissions and one release each, conflicts=%d posts=%+v", conflicts, posts)
	}
}
