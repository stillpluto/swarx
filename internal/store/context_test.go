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
	_, err := s.DB().ExecContext(ctx, `DROP TABLE context_observations; ALTER TABLE workers DROP COLUMN context_hint_delivered;
		DELETE FROM schema_migrations WHERE version >= 3`)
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

func TestContextMigrationPreservesV3Observation(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	workspace := createTestWorkspace(t, ctx, s)
	task := createTestTask(t, ctx, s, workspace.ID, "Task on schema v3", "Preserve captured context")
	_, err := s.DB().ExecContext(ctx, `DROP TABLE context_observations; ALTER TABLE workers DROP COLUMN context_hint_delivered;
		DELETE FROM schema_migrations WHERE version >= 4`)
	testutil.NoError(t, err, "remove current context schema")
	_, err = s.DB().ExecContext(ctx, migrations[2].sql)
	testutil.NoError(t, err, "restore context schema v3")
	_, err = s.DB().ExecContext(ctx, `INSERT INTO context_observations (
		id, task_id, round, source_conversation_id, tool_call_id, tool_name,
		observed_at, revision, version_status, body, truncated
	) VALUES ('obs_v3', ?, ?, 'old-conversation', 'call-v3', 'run_command',
		'2026-12-14T07:33:00.000000000Z', '', 'unknown', '旧输出', 1)`, task.ID, task.Round)
	testutil.NoError(t, err, "insert v3 observation")
	testutil.NoError(t, s.Close())
	s, err = Open(ctx, s.Path())
	testutil.NoError(t, err, "upgrade v3 database")
	t.Cleanup(func() { _ = s.Close() })
	assertSchemaVersionAndFKs(t, s)

	results := searchTestContext(t, s, task, protocol.SearchContextRequest{Query: "旧输出"})
	if len(results) != 1 || results[0].ID != "obs_v3" || results[0].Text != "旧输出" || !results[0].Truncated ||
		results[0].Source != "" || results[0].ExitCode != nil || results[0].Completeness != "" || results[0].Range != "" || results[0].Host != "" ||
		results[0].Missing != "unknown" || results[0].RecoveredFrom != "" {
		t.Fatalf("v3 observation changed on upgrade: %+v", results)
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

func TestContextSearchExpandsLargeUnicodeBody(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	workspace := createTestWorkspace(t, ctx, s)
	task := createTestTask(t, ctx, s, workspace.ID, "Large context", "Expand a match inside long output")
	prefix, needle := strings.Repeat("前🧪", 70_000), "中段错误"
	observation := testContextObservation(task)
	observation.Body = prefix + needle + strings.Repeat("z", (1<<20)-len(prefix)-len(needle))
	observation.Completeness = "full"
	appendTestObservation(t, s, observation)

	results := searchTestContext(t, s, task, protocol.SearchContextRequest{Query: needle})
	if len(results) != 1 {
		t.Fatalf("large body match count = %d, want 1", len(results))
	}
	hit := results[0]
	wantOffset := 140_000 - (300-4)/2
	if hit.Offset != wantOffset || !strings.Contains(hit.Text, needle) || utf8.RuneCountInString(hit.Text) != 300 ||
		hit.Completeness != "full" || hit.Truncated {
		t.Fatalf("incorrect large body hit: %+v", hit)
	}
	page := searchTestContext(t, s, task, protocol.SearchContextRequest{ID: hit.ID, Offset: &hit.Offset})
	if len(page) != 1 || page[0].Offset != wantOffset || page[0].NextOffset == nil ||
		*page[0].NextOffset != wantOffset+2048 || !strings.HasPrefix(page[0].Text, hit.Text) {
		t.Fatal("reported match offset did not expand to a page around the same match")
	}
}

func TestContextSearchMetadataAndListingPages(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	workspace := createTestWorkspace(t, ctx, s)
	task := createTestTask(t, ctx, s, workspace.ID, "Context listings", "Find source-only matches")
	entry := testContextObservation(task)
	entry.Source = "TestStopBeforeCreateLegacy"
	entry.Body = "ok example/im\n" + strings.Repeat("文", 500)
	entry.Host, entry.Completeness, entry.Range = "claude", "range", "lines 1-501"
	exitCode := 0
	entry.ExitCode = &exitCode
	appendTestObservation(t, s, entry)
	for i := range 4 {
		newer := testContextObservation(task)
		newer.ObservedAt = entry.ObservedAt.Add(time.Duration(i+1) * time.Second)
		newer.Source = "TestStopBeforeCreate"
		newer.ToolCallID = fmt.Sprintf("newer-%d", i)
		newer.ToolName = "read_file"
		appendTestObservation(t, s, newer)
	}

	page, err := s.SearchContext(ctx, task.ID, task.Round, protocol.SearchContextRequest{Query: "StopBeforeCreate"})
	testutil.NoError(t, err, "source search")
	if len(page.Results) != 3 || page.Results[2].ToolCallID != "newer-1" || page.NextSkip == nil || *page.NextSkip != 3 {
		t.Fatalf("default first source page = %+v", page)
	}
	second, err := s.SearchContext(ctx, task.ID, task.Round, protocol.SearchContextRequest{Query: "StopBeforeCreate", Skip: page.NextSkip})
	testutil.NoError(t, err, "source search next page")
	if len(second.Results) != 2 || second.Results[0].ToolCallID != "newer-0" || second.NextSkip != nil {
		t.Fatalf("source search final page = %+v", second)
	}
	hit := second.Results[1]
	if hit.ToolCallID != entry.ToolCallID || hit.Offset != 0 || !strings.HasPrefix(hit.Text, "ok example/im\n") ||
		utf8.RuneCountInString(hit.Text) != 300 || hit.Source != entry.Source || hit.Completeness != entry.Completeness ||
		hit.ExitCode == nil || *hit.ExitCode != 0 || hit.Range != entry.Range || hit.Host != entry.Host {
		t.Fatalf("missing source-only preview or provenance: %+v", hit)
	}
	byTool := searchTestContext(t, s, task, protocol.SearchContextRequest{Query: "run_command"})
	if len(byTool) != 1 || byTool[0].ID != hit.ID || byTool[0].Offset != 0 || byTool[0].Text != hit.Text {
		t.Fatalf("tool-only match = %+v", byTool)
	}

	recent := 4
	page, err = s.SearchContext(ctx, task.ID, task.Round, protocol.SearchContextRequest{Recent: &recent})
	testutil.NoError(t, err, "recent preview")
	if len(page.Results) != 4 || page.Results[0].ToolCallID != "newer-3" || page.Results[3].ToolCallID != "newer-0" ||
		page.NextSkip == nil || *page.NextSkip != 4 {
		t.Fatalf("recent preview first page = %+v", page)
	}
	page, err = s.SearchContext(ctx, task.ID, task.Round, protocol.SearchContextRequest{Recent: &recent, Skip: page.NextSkip})
	testutil.NoError(t, err, "recent preview next page")
	if len(page.Results) != 1 || page.Results[0].ID != hit.ID || page.Results[0].Text != hit.Text || page.NextSkip != nil {
		t.Fatalf("recent preview final page = %+v", page)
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
		recent := 5
		if results := searchTestContext(t, s, round, protocol.SearchContextRequest{Recent: &recent}); len(results) != 0 {
			t.Fatalf("round %d recently listed stale or unrelated observations: %+v", round.Round, results)
		}
	}
	current := observation
	current.Round = reopened.Round
	appendTestObservation(t, s, current)
	secondSource := current
	secondSource.SourceConversationID = "other-source-conversation"
	appendTestObservation(t, s, secondSource)
	stats, err := s.ContextStats(ctx, reopened.ID, reopened.Round)
	if stats.Count != 2 || stats.Bytes != 2*len(current.Body) || err != nil {
		t.Fatalf("current-round count/bytes = %d/%d, %v", stats.Count, stats.Bytes, err)
	}
	stats, err = s.ContextStats(ctx, task.ID, task.Round)
	if stats.Count != 0 || stats.Bytes != 0 || err != nil {
		t.Fatalf("stale-round count/bytes = %d/%d, %v", stats.Count, stats.Bytes, err)
	}

	testutil.NoError(t, s.ClearContext(ctx, task.ID), "clear task observations")
	var count int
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
		{"body bytes per round", 8, strings.Repeat("界", (1<<20)/3) + "a"},
		{"records per round", 256, "界"},
	} {
		t.Run(limit.name, func(t *testing.T) {
			ctx := t.Context()
			s := openTestStore(t)
			workspace := createTestWorkspace(t, ctx, s)
			task := createTestTask(t, ctx, s, workspace.ID, "Context limits", "Bound observations")
			observation := testContextObservation(task)
			observation.Body = strings.Repeat("x", (1<<20)+1)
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
			stats, err := s.ContextStats(ctx, task.ID, task.Round)
			if stats.Count != limit.count || stats.Bytes != limit.count*len(limit.body) || err != nil {
				t.Fatalf("quota changed after ignored or rejected appends: %d observations, %d bytes, %v", stats.Count, stats.Bytes, err)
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
		func(o *ContextObservation) { o.Completeness = "unknown" },
		func(o *ContextObservation) { o.Missing = "not-a-region" },
		func(o *ContextObservation) { o.RecoveredFrom = "/private/artifact" },
		func(o *ContextObservation) { o.Range = strings.Repeat("x", 129) },
		func(o *ContextObservation) { o.Host = strings.Repeat("x", 65) },
	} {
		observation := valid
		invalidate(&observation)
		if inserted, err := s.AppendObservation(ctx, observation); inserted || !protocol.IsCode(err, protocol.ErrInvalidArgument) {
			t.Fatalf("incomplete observation %+v = %t, %v", observation, inserted, err)
		}
	}
}
