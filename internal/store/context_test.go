package store

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func testContextObservation(task protocol.Task) ContextObservation {
	return ContextObservation{
		TaskID: task.ID, Round: task.Round, SourceConversationID: "source-conversation",
		ToolCallID: "tool-call", ToolName: "run_command", Body: "测试输出",
		ObservedAt: time.Date(2026, 12, 14, 7, 33, 0, 0, time.UTC),
	}
}

func appendTestObservation(t *testing.T, s *Store, observation ContextObservation) {
	t.Helper()
	if inserted, err := s.AppendObservation(t.Context(), observation); !inserted || err != nil {
		t.Fatalf("AppendObservation(%q) = %t, %v", observation.ToolCallID, inserted, err)
	}
}

func searchTestContext(t *testing.T, s *Store, task protocol.Task, q protocol.SearchContextRequest) []protocol.ContextResult {
	t.Helper()
	result, err := s.SearchContext(t.Context(), task.ID, task.Round, q)
	testutil.NoError(t, err, "SearchContext")
	return result.Results
}

func TestContextMigrationPreservesExistingTask(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	workspace := createTestWorkspace(t, ctx, s)
	task := createTestTask(t, ctx, s, workspace.ID, "Task on schema v2", "Keep existing state")
	// Migration 3 only adds this table and its indexes. Removing the table
	// and the migration entry leaves a v2 database with an existing task.
	_, err := s.DB().ExecContext(ctx, `DROP TABLE context_observations; DELETE FROM schema_migrations WHERE version = 3`)
	testutil.NoError(t, err, "prepare v2 database")
	testutil.NoError(t, s.Close())
	s, err = Open(ctx, s.Path())
	testutil.NoError(t, err, "upgrade existing database")
	t.Cleanup(func() { _ = s.Close() })
	assertSchemaVersionAndFKs(t, s)

	stored, err := s.GetTask(ctx, task.ID)
	testutil.NoError(t, err, "load preexisting task")
	if stored.Title != task.Title || stored.Round != task.Round {
		t.Fatalf("migration changed existing task: %+v", stored)
	}
	observation := testContextObservation(stored)
	appendTestObservation(t, s, observation)
	if results := searchTestContext(t, s, stored, protocol.SearchContextRequest{Query: observation.Body}); len(results) != 1 {
		t.Fatalf("migration did not enable context lookup: %+v", results)
	}
}

func TestContextSearchLiteralOrderAndUnicodePages(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	workspace := createTestWorkspace(t, ctx, s)
	task := createTestTask(t, ctx, s, workspace.ID, "Context search", "Find tool output")
	needle := "[失败] %_🧪"
	observation := testContextObservation(task)
	fullBody := strings.Repeat("前", 700) + needle + strings.Repeat("后🧪", 1100) + "尾"

	for _, fixture := range []struct {
		callID string
		age    time.Duration
		body   string
	}{
		{"whole-second", 0, needle},
		{"fraction", time.Nanosecond, needle},
		{"same-time-a", 2 * time.Nanosecond, fullBody},
		{"same-time-b", 2 * time.Nanosecond, fullBody},
		{"wildcard-decoy", time.Second, "[失败] 任意字符🧪"},
	} {
		entry := observation
		entry.ToolCallID, entry.Body = fixture.callID, fixture.body
		entry.ObservedAt = observation.ObservedAt.Add(fixture.age).In(time.FixedZone("fixture", 8*60*60))
		entry.Revision, entry.VersionStatus, entry.Truncated = "abcdef0", "dirty", true
		appendTestObservation(t, s, entry)
	}

	entries := searchTestContext(t, s, task, protocol.SearchContextRequest{Query: needle})
	if len(entries) != 3 || entries[0].ID <= entries[1].ID || entries[2].ToolCallID != "fraction" ||
		!entries[0].ObservedAt.Equal(observation.ObservedAt.Add(2*time.Nanosecond)) || !entries[0].ObservedAt.Equal(entries[1].ObservedAt) {
		t.Fatalf("expected the two newest entries in ID order, then the fractional-second entry: %+v", entries)
	}
	best := entries[0]
	characters := []rune(fullBody)
	if best.Offset <= 0 || !strings.Contains(best.Text, needle) || utf8.RuneCountInString(best.Text) != 300 ||
		best.Text != string(characters[best.Offset:best.Offset+300]) || !strings.HasPrefix(best.ID, "obs_") ||
		best.SourceConversationID != observation.SourceConversationID || best.ToolName != observation.ToolName ||
		best.Revision != "abcdef0" || best.VersionStatus != "dirty" || !best.Truncated {
		t.Fatalf("incorrect context snippet or provenance: %+v", best)
	}

	entries = searchTestContext(t, s, task, protocol.SearchContextRequest{ID: best.ID})
	if len(entries) != 1 || entries[0].Offset != 0 || entries[0].Text != string(characters[:2048]) ||
		entries[0].NextOffset == nil || *entries[0].NextOffset != 2048 {
		t.Fatalf("default ID read must start at character zero with a cursor: %+v", entries)
	}
	next := searchTestContext(t, s, task, protocol.SearchContextRequest{ID: best.ID, Offset: entries[0].NextOffset})
	if len(next) != 1 || next[0].Offset != 2048 || next[0].NextOffset != nil || entries[0].Text+next[0].Text != fullBody {
		t.Fatalf("context pagination did not preserve the body or EOF: %+v", next)
	}
	tooFar := len(characters) + 1
	if _, err := s.SearchContext(ctx, task.ID, task.Round, protocol.SearchContextRequest{ID: best.ID, Offset: &tooFar}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("out-of-bounds ID read = %v", err)
	}
	if results := searchTestContext(t, s, task, protocol.SearchContextRequest{Query: "无匹配"}); results == nil || len(results) != 0 {
		t.Fatalf("missing literal should return an empty, non-nil result: %#v", results)
	}
	if _, err := s.SearchContext(ctx, task.ID, task.Round, protocol.SearchContextRequest{}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("omitted query and ID = %v", err)
	}
}

func TestContextScopeSurvivesRestartAndRoundChange(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	workspace := createTestWorkspace(t, ctx, s)
	task := createTestTask(t, ctx, s, workspace.ID, "First task", "Collect observations")
	otherTask := createTestTask(t, ctx, s, workspace.ID, "Other task", "Keep observations separate")
	observation := testContextObservation(task)
	appendTestObservation(t, s, observation)
	other := testContextObservation(otherTask)
	appendTestObservation(t, s, other)
	testutil.NoError(t, s.Close())
	s, err := Open(ctx, s.Path())
	testutil.NoError(t, err, "reopen database")
	t.Cleanup(func() { _ = s.Close() })

	oldResults := searchTestContext(t, s, task, protocol.SearchContextRequest{Query: observation.Body})
	if len(oldResults) != 1 || oldResults[0].Text != observation.Body {
		t.Fatalf("stored observation did not survive reopening SQLite: %+v", oldResults)
	}
	oldID := protocol.SearchContextRequest{ID: oldResults[0].ID}
	for _, query := range []protocol.SearchContextRequest{oldID, {ID: "obs_missing"}} {
		if _, err := s.SearchContext(ctx, otherTask.ID, otherTask.Round, query); !protocol.IsCode(err, protocol.ErrNotFound) {
			t.Fatalf("other task ID lookup = %v", err)
		}
	}
	if inserted, err := s.AppendObservation(ctx, observation); inserted || err != nil {
		t.Fatalf("retry after restart = %t, %v", inserted, err)
	}

	testutil.NoError(t, s.UpdateTaskStatus(ctx, task.ID, protocol.TaskCompleted))
	late := observation
	late.ToolCallID = "late-tool-call"
	if inserted, err := s.AppendObservation(ctx, late); inserted || !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("append to closed task = %t, %v", inserted, err)
	}
	reopened, err := s.ReopenTask(ctx, task.ID, protocol.ReopenTaskRequest{})
	testutil.NoError(t, err, "reopen task")
	if reopened.Round == task.Round {
		t.Fatal("reopened task must have a distinct round")
	}
	if inserted, err := s.AppendObservation(ctx, late); inserted || !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("append from previous round = %t, %v", inserted, err)
	}
	for _, round := range []protocol.Task{task, reopened} {
		if _, err := s.SearchContext(ctx, round.ID, round.Round, oldID); !protocol.IsCode(err, protocol.ErrNotFound) {
			t.Fatalf("round %d old ID lookup = %v", round.Round, err)
		}
		if results := searchTestContext(t, s, round, protocol.SearchContextRequest{Query: observation.Body}); len(results) != 0 {
			t.Fatalf("round %d returned previous-round observations: %+v", round.Round, results)
		}
	}
	current := observation
	current.Round = reopened.Round
	appendTestObservation(t, s, current)
	secondSource := current
	secondSource.SourceConversationID = "other-source-conversation"
	appendTestObservation(t, s, secondSource)
	count, bytes, err := s.ContextStats(ctx, reopened.ID, reopened.Round)
	if count != 2 || bytes != 2*len(current.Body) || err != nil {
		t.Fatalf("current-round count/bytes = %d/%d, %v", count, bytes, err)
	}
	count, bytes, err = s.ContextStats(ctx, task.ID, task.Round)
	if count != 0 || bytes != 0 || err != nil {
		t.Fatalf("stale-round count/bytes = %d/%d, %v", count, bytes, err)
	}

	testutil.NoError(t, s.ClearContext(ctx, task.ID), "clear task observations")
	err = s.DB().QueryRowContext(ctx, `SELECT count(*) FROM context_observations WHERE task_id = ?`, task.ID).Scan(&count)
	if count != 0 || err != nil {
		t.Fatalf("remaining observations across all cleared rounds = %d, %v", count, err)
	}
	if results := searchTestContext(t, s, otherTask, protocol.SearchContextRequest{Query: other.Body}); len(results) != 1 {
		t.Fatalf("unrelated task lost its observation: %+v", results)
	}
}

func TestContextLimitsAndDuplicateAtCapacity(t *testing.T) {
	for _, limit := range []struct {
		name  string
		count int
		body  string
	}{
		{"body bytes per round", 64, strings.Repeat("界", 10922) + "ab"},
		{"records per round", 256, "界"},
	} {
		t.Run(limit.name, func(t *testing.T) {
			ctx := t.Context()
			s := openTestStore(t)
			workspace := createTestWorkspace(t, ctx, s)
			task := createTestTask(t, ctx, s, workspace.ID, "Context limits", "Bound observations")
			observation := testContextObservation(task)
			observation.Body = strings.Repeat("x", (32<<10)+1)
			if inserted, err := s.AppendObservation(ctx, observation); inserted || !protocol.IsCode(err, protocol.ErrQuotaExhausted) {
				t.Fatalf("oversized body append = %t, %v", inserted, err)
			}
			observation.Body = limit.body
			for i := range limit.count {
				observation.ToolCallID = fmt.Sprintf("call-%d", i)
				appendTestObservation(t, s, observation)
			}
			duplicate := observation
			duplicate.Body = "changed retry"
			if inserted, err := s.AppendObservation(ctx, duplicate); inserted || err != nil {
				t.Fatalf("duplicate append at capacity = %t, %v", inserted, err)
			}
			observation.ToolCallID = "beyond-limit"
			observation.Body = "x"
			if inserted, err := s.AppendObservation(ctx, observation); inserted || !protocol.IsCode(err, protocol.ErrQuotaExhausted) {
				t.Fatalf("append beyond quota = %t, %v", inserted, err)
			}
			count, bytes, err := s.ContextStats(ctx, task.ID, task.Round)
			if count != limit.count || bytes != limit.count*len(limit.body) || err != nil {
				t.Fatalf("quota changed after ignored or rejected appends: %d observations, %d bytes, %v", count, bytes, err)
			}
		})
	}
}

func TestContextObservationRequiresExplicitSourceAndRound(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	workspace := createTestWorkspace(t, ctx, s)
	task := createTestTask(t, ctx, s, workspace.ID, "Context source", "Require observer identity")
	valid := testContextObservation(task)
	for _, invalidate := range []func(*ContextObservation){
		func(o *ContextObservation) { o.SourceConversationID = "" },
		func(o *ContextObservation) { o.ToolCallID = "" },
		func(o *ContextObservation) { o.Round = 0 },
		func(o *ContextObservation) { o.ObservedAt = time.Time{} },
	} {
		observation := valid
		invalidate(&observation)
		if inserted, err := s.AppendObservation(ctx, observation); inserted || !protocol.IsCode(err, protocol.ErrInvalidArgument) {
			t.Fatalf("incomplete observation %+v = %t, %v", observation, inserted, err)
		}
	}
}
