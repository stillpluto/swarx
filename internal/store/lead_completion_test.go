package store

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func createV1State(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), DefaultDBName)
	db, err := sql.Open("sqlite", path)
	testutil.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(), schemaV2SQL)
	testutil.NoError(t, err, "create original schema")
	_, err = db.ExecContext(t.Context(), `
CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TEXT NOT NULL);
INSERT INTO schema_migrations VALUES (1, ?, '2026-01-01T00:00:00Z');
INSERT INTO workspaces VALUES ('ws_old', '/repo', '2026-01-01T00:00:00Z');
INSERT INTO tasks (id, workspace_id, title, goal, lead_agent, lead_profile, round, created_at, updated_at)
VALUES ('task_old', 'ws_old', 'Original task', 'Original goal', 'codex', 'self', 3, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z');`, name)
	testutil.NoError(t, err, "populate original schema")
	return path
}

func TestMigrateLeadCompletionPolicy(t *testing.T) {
	ctx := t.Context()
	path := createV1State(t, "swarx_v2_initial")
	s, err := Open(ctx, path)
	testutil.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	assertSchemaVersionAndFKs(t, s)

	task, err := s.GetTask(ctx, "task_old")
	testutil.NoError(t, err)
	if task.LeadCompletion || task.Title != "Original task" || task.Goal != "Original goal" || task.Round != 3 || task.Status != protocol.TaskActive {
		t.Fatalf("migration changed old task: %+v", task)
	}
	task.LeadCompletion = true
	reused, err := s.UpdateTaskOnReuse(ctx, task, false)
	testutil.NoError(t, err)
	if reused.LeadCompletion {
		t.Fatalf("reuse changed original completion policy: %+v", reused)
	}
	_, _, err = s.CompleteTask(ctx, protocol.BoardPost{
		TaskID: task.ID, AuthorID: protocol.MemberLead, Kind: protocol.PostTaskCompleted, Body: "done",
	}, nil)
	testutil.NoError(t, err)
	reopened, err := s.ReopenTask(ctx, task.ID, protocol.ReopenTaskRequest{Reason: "continue original task"})
	testutil.NoError(t, err)
	if reopened.LeadCompletion || reopened.Round != 4 {
		t.Fatalf("reopen changed original completion policy: %+v", reopened)
	}
}

func TestRejectMismatchedV1Migration(t *testing.T) {
	path := createV1State(t, "legacy_initial")
	s, err := Open(t.Context(), path)
	if s != nil {
		_ = s.Close()
	}
	if !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("foreign version 1 schema accepted: %v", err)
	}
}

func TestLeadCompletionPolicySurvivesReuseAndReopen(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	ws := createTestWorkspace(t, ctx, s)
	task, err := s.CreateTask(ctx, protocol.Task{
		WorkspaceID: ws.ID, Title: "New task", LeadAgent: protocol.AgentCodex, LeadCompletion: true,
	})
	testutil.NoError(t, err)
	task, err = s.GetTask(ctx, task.ID)
	testutil.NoError(t, err)
	if !task.LeadCompletion {
		t.Fatalf("created task lost completion policy: %+v", task)
	}

	task.LeadCompletion = false
	reused, err := s.UpdateTaskOnReuse(ctx, task, false)
	testutil.NoError(t, err)
	if !reused.LeadCompletion {
		t.Fatalf("placeholder reuse changed completion policy: %+v", reused)
	}
	done := protocol.BoardPost{TaskID: task.ID, AuthorID: protocol.MemberLead, Kind: protocol.PostTaskCompleted, Body: "done"}
	_, _, err = s.CompleteTask(ctx, done, nil)
	testutil.NoError(t, err)
	reopened, err := s.ReopenTask(ctx, task.ID, protocol.ReopenTaskRequest{Reason: "continue new task"})
	testutil.NoError(t, err)
	if !reopened.LeadCompletion || reopened.Round != 2 {
		t.Fatalf("reopen changed completion policy: %+v", reopened)
	}
	_, _, err = s.CompleteTask(ctx, done, nil)
	testutil.NoError(t, err)
	reopened.LeadCompletion = false
	reused, err = s.UpdateTaskOnReuse(ctx, reopened, true)
	testutil.NoError(t, err)
	if !reused.LeadCompletion || reused.Round != 3 {
		t.Fatalf("completed task reuse changed completion policy: %+v", reused)
	}

	path := s.Path()
	testutil.NoError(t, s.Close())
	afterRestart, err := Open(ctx, path)
	testutil.NoError(t, err)
	t.Cleanup(func() { _ = afterRestart.Close() })
	tasks, err := afterRestart.ListTasks(ctx, TaskFilter{WorkspaceID: ws.ID})
	testutil.NoError(t, err)
	if len(tasks) != 1 || tasks[0].ID != task.ID || !tasks[0].LeadCompletion || tasks[0].Round != 3 {
		t.Fatalf("restarting store changed completion policy: %+v", tasks)
	}
}
