package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
)

const initialSchemaVersion = 1
const initialSchemaName = "swarx_v2_initial"
const currentSchemaVersion = 2
const currentSchemaName = "swarx_v2_lead_completion"

const schemaV2SQL = `
CREATE TABLE IF NOT EXISTS workspaces (
	id         TEXT PRIMARY KEY,
	root_path  TEXT NOT NULL UNIQUE,
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS tasks (
	id                    TEXT PRIMARY KEY,
	workspace_id          TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	title                 TEXT NOT NULL,
	goal                  TEXT NOT NULL,
	conventions_json      TEXT NOT NULL DEFAULT '[]',
	allowed_profiles_json TEXT NOT NULL DEFAULT '[]',
	lead_agent            TEXT NOT NULL,
	lead_profile          TEXT NOT NULL,
	status                TEXT NOT NULL DEFAULT 'active',
	round                 INTEGER NOT NULL DEFAULT 1,
	isolated              INTEGER NOT NULL DEFAULT 0,
	active_worktree_mode  TEXT NOT NULL DEFAULT 'auto',
	rework_limit          INTEGER NOT NULL DEFAULT 3,
	lead_wait_seq         INTEGER NOT NULL DEFAULT 0,
	created_at            TEXT NOT NULL,
	updated_at            TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_tasks_workspace_created
	ON tasks(workspace_id, created_at DESC);

CREATE TABLE IF NOT EXISTS workers (
	id                      TEXT PRIMARY KEY,
	task_id                 TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	round                   INTEGER NOT NULL DEFAULT 1,
	name                    TEXT NOT NULL,
	role                    TEXT NOT NULL,
	profile_id              TEXT NOT NULL,
	driver                  TEXT NOT NULL,
	model                   TEXT NOT NULL DEFAULT '',
	thinking                TEXT NOT NULL DEFAULT '',
	foreground_model        TEXT NOT NULL DEFAULT '',
	native_session_id       TEXT NOT NULL DEFAULT '',
	worktree_path           TEXT NOT NULL DEFAULT '',
	worktree_requested      TEXT NOT NULL DEFAULT '',
	worktree_mode           TEXT NOT NULL DEFAULT '',
	worktree_scope          TEXT NOT NULL DEFAULT '',
	worktree_reason         TEXT NOT NULL DEFAULT '',
	task_root_git_kind      TEXT NOT NULL DEFAULT '',
	task_root_branch        TEXT NOT NULL DEFAULT '',
	branch_name             TEXT NOT NULL DEFAULT '',
	base_sha                TEXT NOT NULL DEFAULT '',
	head_sha                TEXT NOT NULL DEFAULT '',
	verified_sha            TEXT NOT NULL DEFAULT '',
	assigned_verifier       TEXT NOT NULL DEFAULT '',
	verification_output_dir TEXT NOT NULL DEFAULT '',
	status                  TEXT NOT NULL DEFAULT 'starting',
	rework_count            INTEGER NOT NULL DEFAULT 0,
	last_error              TEXT NOT NULL DEFAULT '',
	last_activity_at        TEXT NOT NULL DEFAULT '',
	context_hint_delivered  INTEGER NOT NULL DEFAULT 0,
	updated_at              TEXT NOT NULL,
	UNIQUE(task_id, round, name)
);

CREATE INDEX IF NOT EXISTS idx_workers_task_round
	ON workers(task_id, round, name);

CREATE TABLE IF NOT EXISTS board_posts (
	id              TEXT PRIMARY KEY,
	task_id         TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	round           INTEGER NOT NULL DEFAULT 1,
	seq             INTEGER NOT NULL,
	author_id       TEXT NOT NULL,
	kind            TEXT NOT NULL,
	recipients_json TEXT NOT NULL DEFAULT '[]',
	ref_sha         TEXT NOT NULL DEFAULT '',
	body            TEXT NOT NULL,
	metadata_json   TEXT NOT NULL DEFAULT '{}',
	audience_json   TEXT NOT NULL DEFAULT 'null',
	created_at      TEXT NOT NULL,
	UNIQUE(task_id, seq)
);

CREATE INDEX IF NOT EXISTS idx_board_round ON board_posts(task_id, round, seq);
CREATE INDEX IF NOT EXISTS idx_reply ON board_posts(task_id, round, json_extract(metadata_json,'$.reply_to_seq')) WHERE kind='reply';

CREATE INDEX IF NOT EXISTS idx_board_posts_task_kind_seq
	ON board_posts(task_id, kind, seq);

CREATE TABLE IF NOT EXISTS assignments (
	task_id           TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	seq               INTEGER NOT NULL,
	round             INTEGER NOT NULL,
	worker_id         TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
	worker_name       TEXT NOT NULL,
	type              TEXT NOT NULL,
	verifier_id       TEXT NOT NULL DEFAULT '',
	version_kind      TEXT NOT NULL DEFAULT '',
	version_ref       TEXT NOT NULL DEFAULT '',
	body              TEXT NOT NULL,
	covered_submits_json TEXT NOT NULL DEFAULT '[]',
	latest_submit_seq INTEGER NOT NULL DEFAULT 0,
	status            TEXT NOT NULL DEFAULT 'pending',
	created_at        TEXT NOT NULL,
	updated_at        TEXT NOT NULL,
	PRIMARY KEY(task_id, seq)
);

CREATE INDEX IF NOT EXISTS idx_assignments_task_round_worker
	ON assignments(task_id, round, worker_id, status);

CREATE TABLE IF NOT EXISTS deliveries (
	task_id         TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	seq             INTEGER NOT NULL,
	round           INTEGER NOT NULL,
	assignment_seq  INTEGER NOT NULL CHECK(assignment_seq > 0),
	assignment_type TEXT NOT NULL DEFAULT '',
	author_id       TEXT NOT NULL,
	author_name     TEXT NOT NULL DEFAULT '',
	verifier_id     TEXT NOT NULL DEFAULT '',
	verifier_name   TEXT NOT NULL DEFAULT '',
	worktree_scope  TEXT NOT NULL DEFAULT '',
	worktree_path   TEXT NOT NULL DEFAULT '',
	branch_name     TEXT NOT NULL DEFAULT '',
	version_kind    TEXT NOT NULL DEFAULT '',
	version_ref     TEXT NOT NULL DEFAULT '',
	summary         TEXT NOT NULL,
	status          TEXT NOT NULL DEFAULT 'pending',
	verdict_seq     INTEGER NOT NULL DEFAULT 0,
	verdict_by      TEXT NOT NULL DEFAULT '',
	verdict_note    TEXT NOT NULL DEFAULT '',
	verified_ref    TEXT NOT NULL DEFAULT '',
	created_at      TEXT NOT NULL,
	updated_at      TEXT NOT NULL,
	PRIMARY KEY(task_id, seq)
);

CREATE INDEX IF NOT EXISTS idx_deliveries_task_round_status
	ON deliveries(task_id, round, status, seq);

CREATE INDEX IF NOT EXISTS idx_delivery_assignment ON deliveries(task_id, assignment_seq);

CREATE INDEX IF NOT EXISTS idx_deliveries_task_round_author
	ON deliveries(task_id, round, author_id, seq);

CREATE TABLE IF NOT EXISTS member_cursors (
	task_id            TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	member_id          TEXT NOT NULL,
	last_read_seq      INTEGER NOT NULL DEFAULT 0,
	last_processed_seq INTEGER NOT NULL DEFAULT 0,
	updated_at         TEXT NOT NULL,
	PRIMARY KEY(task_id, member_id)
);

CREATE TABLE IF NOT EXISTS waiting_merges (
	task_id         TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	worker_id       TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
	worker_name     TEXT NOT NULL,
	branch_name     TEXT NOT NULL,
	base_sha        TEXT NOT NULL DEFAULT '',
	head_sha        TEXT NOT NULL DEFAULT '',
	reason          TEXT NOT NULL,
	conflicted_json TEXT NOT NULL DEFAULT '[]',
	message         TEXT NOT NULL DEFAULT '',
	updated_at      TEXT NOT NULL,
	PRIMARY KEY(task_id, worker_id)
);

CREATE TABLE IF NOT EXISTS model_catalogs (
	cwd          TEXT NOT NULL,
	agent        TEXT NOT NULL,
	catalog_json TEXT NOT NULL,
	PRIMARY KEY(cwd, agent)
);

CREATE TABLE IF NOT EXISTS context_observations (
	id                     TEXT PRIMARY KEY,
	task_id                TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	round                  INTEGER NOT NULL,
	source_conversation_id TEXT NOT NULL,
	tool_call_id           TEXT NOT NULL,
	tool_name              TEXT NOT NULL,
	observed_at            TEXT NOT NULL,
	revision               TEXT NOT NULL,
	version_status         TEXT NOT NULL,
	body                   TEXT NOT NULL,
    body_bytes             INTEGER NOT NULL,
	truncated              INTEGER NOT NULL,
	source                 TEXT NOT NULL DEFAULT '',
	exit_code              INTEGER,
	completeness           TEXT NOT NULL DEFAULT '',
	source_range           TEXT NOT NULL DEFAULT '',
	host                   TEXT NOT NULL DEFAULT '',
	missing                TEXT NOT NULL DEFAULT '',
	recovered_from         TEXT NOT NULL DEFAULT '',
	UNIQUE(task_id, round, source_conversation_id, tool_call_id)
);

CREATE INDEX IF NOT EXISTS idx_context_observations_round
	ON context_observations(task_id, round, observed_at DESC, id DESC);
` + contextIndexSchema

func (s *Store) migrate(ctx context.Context) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		const createTable = `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version    INTEGER PRIMARY KEY,
	name       TEXT NOT NULL,
	applied_at TEXT NOT NULL
);`
		if _, err := conn.ExecContext(ctx, createTable); err != nil {
			return fmt.Errorf("create schema_migrations: %w", err)
		}

		var version int
		var name string
		err := conn.QueryRowContext(ctx, "SELECT version,name FROM schema_migrations ORDER BY version DESC LIMIT 1").Scan(&version, &name)
		if errors.Is(err, sql.ErrNoRows) {
			if _, err := conn.ExecContext(ctx, schemaV2SQL); err != nil {
				return fmt.Errorf("apply v2 schema: %w", err)
			}
			if err := recordMigration(ctx, conn, initialSchemaVersion, initialSchemaName); err != nil {
				return err
			}
		} else if err != nil {
			return fmt.Errorf("check schema version: %w", err)
		} else if version == currentSchemaVersion && name == currentSchemaName {
			_, err := conn.ExecContext(ctx, usageSchema)
			return err
		} else if version != initialSchemaVersion || name != initialSchemaName {
			return protocol.Errorf(protocol.ErrConflict, "incompatible state database (schema version %d); use a separate %s for this version of swarx", version, DefaultDBName)
		}

		if _, err := conn.ExecContext(ctx, "ALTER TABLE tasks ADD COLUMN lead_completion INTEGER NOT NULL DEFAULT 0"); err != nil {
			return fmt.Errorf("add lead completion policy: %w", err)
		}
		if err := recordMigration(ctx, conn, currentSchemaVersion, currentSchemaName); err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx, usageSchema)
		return err
	})
}

func recordMigration(ctx context.Context, conn *sql.Conn, version int, name string) error {
	if _, err := conn.ExecContext(ctx,
		"INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, ?)",
		version, name, formatTime(time.Now().UTC()),
	); err != nil {
		return fmt.Errorf("record schema migration: %w", err)
	}
	return nil
}
