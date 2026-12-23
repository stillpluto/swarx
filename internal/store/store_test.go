package store

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), DefaultDBName)
	s, err := Open(context.Background(), dbPath)
	testutil.NoError(t, err, "Open store")
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func assertSchemaVersionAndFKs(t *testing.T, s *Store) {
	t.Helper()
	var version int
	testutil.NoError(t, s.DB().QueryRow("SELECT MAX(version) FROM schema_migrations").Scan(&version), "query schema version")
	if version != currentSchemaVersion {
		t.Fatalf("expected schema version %d, got %d", currentSchemaVersion, version)
	}
	var fk int
	testutil.NoError(t, s.DB().QueryRow("PRAGMA foreign_keys").Scan(&fk), "query foreign_keys")
	if fk != 1 {
		t.Fatalf("expected foreign_keys=1, got %d", fk)
	}
}

func createTestWorkspace(t *testing.T, ctx context.Context, s *Store) protocol.Workspace {
	t.Helper()
	ws, err := s.EnsureWorkspace(ctx, filepath.Join(t.TempDir(), "repo"))
	testutil.NoError(t, err, "EnsureWorkspace")
	return ws
}

func createTestTask(t *testing.T, ctx context.Context, s *Store, wsID, title, goal string) protocol.Task {
	t.Helper()
	task, err := s.CreateTask(ctx, protocol.Task{
		WorkspaceID: wsID,
		Title:       title,
		Goal:        goal,
		LeadAgent:   protocol.AgentAntigravity,
	})
	testutil.NoError(t, err, "CreateTask")
	return task
}

func TestOpenPragmasAndRejectsFutureSchema(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	assertSchemaVersionAndFKs(t, s)

	var mode string
	testutil.NoError(t, s.DB().QueryRow("PRAGMA journal_mode").Scan(&mode), "journal_mode")
	if !strings.EqualFold(mode, "wal") {
		t.Fatalf("expected WAL journal mode, got %q", mode)
	}

	// Inserting a newer schema version must cause Open to refuse downgrade.
	_, err := s.DB().ExecContext(ctx, "INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, 'future', '2099-01-01T00:00:00Z')", currentSchemaVersion+1)
	testutil.NoError(t, err, "insert future schema")
	dbPath := s.Path()
	testutil.NoError(t, s.Close())

	if _, err := Open(ctx, dbPath); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected ErrConflict when opening newer schema DB, got %v", err)
	}
}

func TestRejectDifferentSchemaWithSameVersion(t *testing.T) {
	s := openTestStore(t)
	path := s.Path()
	_, err := s.DB().ExecContext(t.Context(), "UPDATE schema_migrations SET name='legacy_initial'")
	testutil.NoError(t, err)
	testutil.NoError(t, s.Close())
	if reopened, err := Open(t.Context(), path); !protocol.IsCode(err, protocol.ErrConflict) {
		if reopened != nil {
			reopened.Close()
		}
		t.Fatalf("foreign schema accepted as current database: %v", err)
	}
}

func TestTaskLifecycleDeliveriesVerdictsAndSupersededRejection(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	ws := createTestWorkspace(t, ctx, s)
	task := createTestTask(t, ctx, s, ws.ID, "CSV export", "Fix quoting")

	fixer, assignPost, err := s.CreateAssignedWorker(ctx, protocol.Worker{
		TaskID: task.ID, Round: 1, Name: "fixer", Role: protocol.RoleFixer,
		ProfileID: "self", Driver: protocol.AgentCodex, Status: protocol.WorkerRunning,
	}, protocol.BoardPost{TaskID: task.ID, AuthorID: protocol.MemberLead, Kind: protocol.PostAssignment, Body: "Fix CSV export"}, protocol.AssignmentImplementation)
	testutil.NoError(t, err, "CreateAssignedWorker fixer")
	assign, err := s.GetAssignment(ctx, task.ID, assignPost.Seq)
	testutil.NoError(t, err)
	if assign.Seq != assignPost.Seq || assign.Status != protocol.DeliveryPending {
		t.Fatalf("unexpected assignment: %+v", assign)
	}

	// First submission.
	d1Post, d1, err := s.AppendDelivery(ctx, protocol.BoardPost{
		TaskID: task.ID, AuthorID: fixer.Name, Kind: protocol.PostSubmit,
		Recipients: []string{protocol.MemberLead}, RefSHA: "sha1", Body: "first try",
	}, protocol.Delivery{
		AssignmentSeq: assign.Seq, AssignmentType: protocol.AssignmentImplementation,
		AuthorID: fixer.ID, AuthorName: fixer.Name, VersionKind: protocol.VersionCommit, VersionRef: "sha1", Summary: "first try",
	}, 0)
	testutil.NoError(t, err, "AppendDelivery #1")

	// Fail verdict increments rework_count.
	_, updated, rework, err := s.AppendVerdict(ctx, protocol.BoardPost{
		TaskID: task.ID, AuthorID: "verifier", Kind: protocol.PostVerdict,
		Recipients: []string{fixer.Name}, RefSHA: "sha1", Body: "quotes broken",
	}, []protocol.Delivery{d1}, protocol.VerdictFail, "verifier", 0)
	testutil.NoError(t, err, "AppendVerdict fail")
	if rework != 1 || len(updated) != 1 || updated[0].Status != protocol.DeliveryFail {
		t.Fatalf("unexpected fail verdict: rework=%d updated=%+v", rework, updated)
	}

	// Second submission supersedes prior pending/replaces latest on assignment.
	d2Post, d2, err := s.AppendDelivery(ctx, protocol.BoardPost{
		TaskID: task.ID, AuthorID: fixer.Name, Kind: protocol.PostSubmit,
		Recipients: []string{protocol.MemberLead}, RefSHA: "sha2", Body: "second try",
	}, protocol.Delivery{
		AssignmentSeq: assign.Seq, AssignmentType: protocol.AssignmentImplementation,
		AuthorID: fixer.ID, AuthorName: fixer.Name, VersionKind: protocol.VersionCommit, VersionRef: "sha2", Summary: "second try",
	}, d1.Seq)
	testutil.NoError(t, err, "AppendDelivery #2")

	if _, _, _, err := s.AppendVerdict(ctx, protocol.BoardPost{TaskID: task.ID, AuthorID: "verifier", Kind: protocol.PostVerdict, Body: "late pass"}, updated, protocol.VerdictPass, "verifier", 0); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("late pass of failed delivery #%d after #%d: %v", d1Post.Seq, d2Post.Seq, err)
	}
	latest, err := s.GetAssignment(ctx, task.ID, assign.Seq)
	testutil.NoError(t, err)
	if latest.LatestSubmit != d2Post.Seq || latest.Status != protocol.DeliveryPending {
		t.Fatalf("late verdict changed assignment: %+v", latest)
	}

	// A third submission supersedes #2 so judging #2 must fail.
	_, d3, err := s.AppendDelivery(ctx, protocol.BoardPost{
		TaskID: task.ID, AuthorID: fixer.Name, Kind: protocol.PostSubmit,
		Recipients: []string{protocol.MemberLead}, RefSHA: "sha3", Body: "third try",
	}, protocol.Delivery{
		AssignmentSeq: assign.Seq, AssignmentType: protocol.AssignmentImplementation,
		AuthorID: fixer.ID, AuthorName: fixer.Name, VersionKind: protocol.VersionCommit, VersionRef: "sha3", Summary: "third try",
	}, d2.Seq)
	testutil.NoError(t, err, "AppendDelivery #3")

	if _, _, _, err := s.AppendVerdict(ctx, protocol.BoardPost{
		TaskID: task.ID, AuthorID: "verifier", Kind: protocol.PostVerdict, Body: "stale pass",
	}, []protocol.Delivery{d2}, protocol.VerdictPass, "verifier", 0); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected ErrConflict judging superseded delivery #%d, got %v", d2Post.Seq, err)
	}

	// Pass on #3 resets rework_count and sets verified_sha.
	_, updated, rework, err = s.AppendVerdict(ctx, protocol.BoardPost{
		TaskID: task.ID, AuthorID: "verifier", Kind: protocol.PostVerdict,
		Recipients: []string{protocol.MemberLead}, RefSHA: "sha3", Body: "looks good",
	}, []protocol.Delivery{d3}, protocol.VerdictPass, "verifier", 0)
	testutil.NoError(t, err, "AppendVerdict pass")
	if rework != 0 || updated[0].Status != protocol.DeliveryPass {
		t.Fatalf("unexpected pass verdict: rework=%d updated=%+v", rework, updated)
	}
	w, err := s.GetWorker(ctx, fixer.ID)
	testutil.NoError(t, err, "GetWorker")
	if w.VerifiedSHA != "sha3" || w.ReworkCount != 0 {
		t.Fatalf("expected verified_sha=sha3 rework=0, got %+v", w)
	}

	// Discard verdict resolves a delivery without error.
	_, review, err := s.AppendAssignment(ctx, protocol.BoardPost{TaskID: task.ID, AuthorID: protocol.MemberLead, Kind: protocol.PostAssignment, Body: "compare B"}, protocol.Assignment{WorkerID: fixer.ID, Type: protocol.AssignmentReview})
	testutil.NoError(t, err)
	_, d4, err := s.AppendDelivery(ctx, protocol.BoardPost{
		TaskID: task.ID, AuthorID: fixer.Name, Kind: protocol.PostSubmit, Body: "candidate B",
	}, protocol.Delivery{
		AssignmentSeq: review.Seq, AssignmentType: review.Type, AuthorID: fixer.ID, AuthorName: fixer.Name, VersionKind: protocol.VersionReport, Summary: "candidate B",
	}, 0)
	testutil.NoError(t, err, "AppendDelivery #4")
	_, discarded, _, err := s.AppendVerdict(ctx, protocol.BoardPost{
		TaskID: task.ID, AuthorID: protocol.MemberLead, Kind: protocol.PostVerdict, Body: "not selected",
	}, []protocol.Delivery{d4}, protocol.VerdictDiscard, protocol.MemberLead, 0)
	testutil.NoError(t, err, "AppendVerdict discard")
	if discarded[0].Status != protocol.DeliveryDiscard {
		t.Fatalf("expected discard status, got %+v", discarded[0])
	}
}

func TestIsolatedRoundVisibilityAndReopen(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	ws := createTestWorkspace(t, ctx, s)
	task, err := s.CreateTask(ctx, protocol.Task{
		WorkspaceID: ws.ID, Title: "Blind review", Goal: "Compare", LeadAgent: protocol.AgentCodex, Isolated: true,
	})
	testutil.NoError(t, err, "CreateTask isolated")

	addReviewer := func(name string, round int) (protocol.Worker, protocol.BoardPost) {
		t.Helper()
		worker, assignment, err := s.CreateAssignedWorker(ctx, protocol.Worker{
			TaskID: task.ID, Round: round, Name: name, Role: protocol.RoleGeneral,
			ProfileID: "self", Driver: protocol.AgentCodex, Status: protocol.WorkerIdle,
		}, protocol.BoardPost{TaskID: task.ID, AuthorID: protocol.MemberLead, Kind: protocol.PostAssignment, Body: "review the export"}, protocol.AssignmentReview)
		testutil.NoError(t, err)
		return worker, assignment
	}
	wA, initial := addReviewer("a", 1)
	wB, second := addReviewer("b", 1)

	// Peer-to-peer message in isolated round is rejected.
	if _, err := s.AppendRoundPost(ctx, protocol.BoardPost{
		TaskID: task.ID, AuthorID: "a", Kind: protocol.PostProgress, Recipients: []string{"b"}, Body: "secret",
	}, task.Round); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("expected ErrForbidden for peer post in isolated round, got %v", err)
	}

	// A submits report to lead; B cannot see it even by explicit seq.
	postA, reportA, err := s.AppendDelivery(ctx, protocol.BoardPost{
		TaskID: task.ID, AuthorID: "a", Kind: protocol.PostSubmit, Recipients: []string{protocol.MemberLead}, Body: "report A",
	}, protocol.Delivery{AssignmentSeq: initial.Seq, AssignmentType: protocol.AssignmentReview, AuthorID: wA.ID, AuthorName: wA.Name, VersionKind: protocol.VersionReport, Summary: "report A"}, 0)
	testutil.NoError(t, err, "post A")

	seenByB, err := s.VisibleBoard(ctx, task.ID, BoardQuery{Viewer: wB.ID, Seqs: []int64{postA.Seq}})
	testutil.NoError(t, err, "VisibleBoard B")
	if len(seenByB) != 0 {
		t.Fatalf("isolated worker B leaked A's post: %+v", seenByB)
	}
	seenByA, err := s.VisibleBoard(ctx, task.ID, BoardQuery{Viewer: wA.ID})
	testutil.NoError(t, err, "VisibleBoard A")
	if len(seenByA) != 2 || seenByA[0].Seq != initial.Seq || seenByA[1].Seq != postA.Seq {
		t.Fatalf("worker A should see its own post, got %+v", seenByA)
	}
	seenByLead, err := s.VisibleBoard(ctx, task.ID, BoardQuery{Viewer: protocol.MemberLead})
	testutil.NoError(t, err, "VisibleBoard lead")
	if len(seenByLead) != 3 {
		t.Fatalf("lead should see all posts, got %+v", seenByLead)
	}

	// Complete and reopen into round 2 (shared by default); round 2 same-name worker "b" still cannot see round 1 isolated postA.
	done := protocol.BoardPost{TaskID: task.ID, AuthorID: protocol.MemberLead, Kind: protocol.PostTaskCompleted, Body: "done"}
	if _, _, err = s.CompleteTask(ctx, done, nil); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("assigned work completed without checks: %v", err)
	}
	_, reportB, err := s.AppendDelivery(ctx, protocol.BoardPost{
		TaskID: task.ID, AuthorID: "b", Kind: protocol.PostSubmit, Recipients: []string{protocol.MemberLead}, Body: "report B",
	}, protocol.Delivery{AssignmentSeq: second.Seq, AssignmentType: protocol.AssignmentReview, AuthorID: wB.ID, AuthorName: wB.Name, VersionKind: protocol.VersionReport, Summary: "report B"}, 0)
	testutil.NoError(t, err)
	for _, report := range []protocol.Delivery{reportA, reportB} {
		_, _, _, err = s.AppendVerdict(ctx, protocol.BoardPost{
			TaskID: task.ID, AuthorID: protocol.MemberLead, Kind: protocol.PostVerdict, Body: "reviewed",
		}, []protocol.Delivery{report}, protocol.VerdictPass, protocol.MemberLead, 0)
		testutil.NoError(t, err)
	}
	_, _, err = s.CompleteTask(ctx, done, func(_ int, _ []protocol.Worker, _ []protocol.Assignment, deliveries []protocol.Delivery) error {
		if len(deliveries) != 2 || deliveries[0].Status != protocol.DeliveryPass || deliveries[1].Status != protocol.DeliveryPass {
			return fmt.Errorf("expected two accepted reports, got %+v", deliveries)
		}
		return nil
	})
	testutil.NoError(t, err, "CompleteTask")
	reopened, err := s.ReopenTask(ctx, task.ID, protocol.ReopenTaskRequest{Reason: "round 2"})
	testutil.NoError(t, err, "ReopenTask")
	if reopened.Round != 2 || reopened.Isolated {
		t.Fatalf("expected round 2 shared task, got %+v", reopened)
	}
	wB2, _ := addReviewer("b", 2)
	seenByB2, err := s.VisibleBoard(ctx, task.ID, BoardQuery{Viewer: wB2.ID, Seqs: []int64{postA.Seq}})
	testutil.NoError(t, err, "VisibleBoard B2")
	if len(seenByB2) != 0 {
		t.Fatalf("round 2 worker B2 leaked round 1 private post: %+v", seenByB2)
	}
}

func TestConcurrentBoardAppendsProduceGaplessSequences(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	ws := createTestWorkspace(t, ctx, s)
	task := createTestTask(t, ctx, s, ws.ID, "Concurrent", "Check seqs")

	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, err := s.AppendRoundPost(ctx, protocol.BoardPost{
				TaskID: task.ID, AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Body: fmt.Sprintf("msg %d", idx),
			}, task.Round)
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent AppendRoundPost failed: %v", err)
	}
	posts, err := s.VisibleBoard(ctx, task.ID, BoardQuery{})
	testutil.NoError(t, err, "VisibleBoard")
	if len(posts) != n {
		t.Fatalf("expected %d posts, got %d", n, len(posts))
	}
	for i, p := range posts {
		if p.Seq != int64(i+1) {
			t.Fatalf("expected seq %d, got %d", i+1, p.Seq)
		}
	}
}
