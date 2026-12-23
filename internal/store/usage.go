package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/stillpluto/swarx/internal/protocol"
)

// Optional debug data. A worker ID belongs to one task round. A fresh native
// session for the same worker must not inherit the previous session's counts.
const usageSchema = `CREATE TABLE IF NOT EXISTS worker_usage (
	worker_id TEXT PRIMARY KEY REFERENCES workers(id) ON DELETE CASCADE,
	driver TEXT NOT NULL, session_id TEXT NOT NULL, usage_json TEXT NOT NULL
)`

func (s *Store) SaveWorkerUsage(ctx context.Context, u protocol.WorkerUsage) error {
	data, err := json.Marshal(u.Usage)
	if err != nil {
		return err
	}
	return s.execWrite(ctx, `INSERT OR REPLACE INTO worker_usage(worker_id,driver,session_id,usage_json)
		VALUES(?,?,?,?)`, u.WorkerID, u.Driver, u.SessionID, string(data))
}

func (s *Store) LoadWorkerUsage(ctx context.Context, u *protocol.WorkerUsage) error {
	var data string
	err := s.db.QueryRowContext(ctx, `SELECT usage_json FROM worker_usage
		WHERE worker_id=? AND driver=? AND session_id=?`, u.WorkerID, u.Driver, u.SessionID).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(data), &u.Usage)
}
