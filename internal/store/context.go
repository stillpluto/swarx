package store

import (
	"context"
	"database/sql"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/stillpluto/swarx/internal/protocol"
)

const (
	observationMaxBytes      = 32 << 10
	contextRoundMaxBytes     = 2 << 20
	contextRoundMaxCount     = 256
	contextSearchResultLimit = 3
	contextSearchResultRunes = 300
	contextReadRunes         = 2048
)

// ContextObservation is one already filtered and redacted tool observation.
type ContextObservation struct {
	TaskID               string
	Round                int
	SourceConversationID string
	ToolCallID           string
	ToolName             string
	Revision             string
	VersionStatus        string
	Body                 string
	Truncated            bool
	ObservedAt           time.Time
}

const currentContextScope = `task_id = ? AND round = ?
	AND round = (SELECT round FROM tasks WHERE id = context_observations.task_id)`

const contextStatsSQL = `SELECT count(*), coalesce(sum(length(CAST(body AS BLOB))), 0)
	FROM context_observations WHERE ` + currentContextScope

// AppendObservation returns false with no error for an already recorded call
// in the current round, even when that round has reached its storage limit.
func (s *Store) AppendObservation(ctx context.Context, observation ContextObservation) (bool, error) {
	if strings.TrimSpace(observation.TaskID) == "" || observation.Round < 1 ||
		strings.TrimSpace(observation.SourceConversationID) == "" || strings.TrimSpace(observation.ToolCallID) == "" ||
		strings.TrimSpace(observation.ToolName) == "" || observation.ObservedAt.IsZero() {
		return false, protocol.NewError(protocol.ErrInvalidArgument, "context observation requires a task, round, source conversation, tool call, tool name and observation time")
	}

	var inserted bool
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		inserted = false
		round, err := requireTaskOpenRound(ctx, conn, observation.TaskID)
		if err != nil {
			return err
		}
		if round != observation.Round {
			return protocol.NewError(protocol.ErrConflict, "context observation round is no longer current")
		}

		var duplicate bool
		err = conn.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM context_observations
			WHERE task_id = ? AND round = ? AND source_conversation_id = ? AND tool_call_id = ?
		)`, observation.TaskID, round, observation.SourceConversationID, observation.ToolCallID).Scan(&duplicate)
		if err != nil || duplicate {
			return err
		}

		if len(observation.Body) > observationMaxBytes {
			return protocol.NewError(protocol.ErrQuotaExhausted, "context observation exceeds the body size limit")
		}
		if !utf8.ValidString(observation.Body) {
			return protocol.NewError(protocol.ErrInvalidArgument, "context observation body must be UTF-8")
		}
		var count, bytes int
		if err := conn.QueryRowContext(ctx, contextStatsSQL, observation.TaskID, round).Scan(&count, &bytes); err != nil {
			return err
		}
		if count >= contextRoundMaxCount || bytes+len(observation.Body) > contextRoundMaxBytes {
			return protocol.NewError(protocol.ErrQuotaExhausted, "context observation quota reached for this round")
		}

		// Keep a fixed fractional width so textual order is chronological even
		// when one observation falls exactly on a whole second.
		observedAt := observation.ObservedAt.UTC().Format("2006-01-02T15:04:05.000000000Z07:00")
		_, err = conn.ExecContext(ctx, `INSERT INTO context_observations (
			id, task_id, round, source_conversation_id, tool_call_id, tool_name,
			observed_at, revision, version_status, body, truncated
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, generateID("obs"), observation.TaskID, round,
			observation.SourceConversationID, observation.ToolCallID, observation.ToolName, observedAt,
			observation.Revision, observation.VersionStatus, observation.Body, observation.Truncated)
		inserted = err == nil
		return err
	})
	return inserted && err == nil, err
}

const contextResultSQL = `SELECT id, tool_name, source_conversation_id, tool_call_id,
	observed_at, revision, version_status, body, truncated
	FROM context_observations WHERE ` + currentContextScope

// SearchContext searches the current round or returns one bounded page by ID.
func (s *Store) SearchContext(ctx context.Context, taskID string, round int, q protocol.SearchContextRequest) (protocol.SearchContextResponse, error) {
	if err := q.Validate(); err != nil {
		return protocol.SearchContextResponse{}, err
	}
	if q.ID != "" {
		return s.readContextByID(ctx, taskID, round, q)
	}

	results, err := queryRows(ctx, s.db, scanContextResult,
		contextResultSQL+` AND instr(body, ?) > 0 ORDER BY observed_at DESC, id DESC LIMIT ?`,
		taskID, round, q.Query, contextSearchResultLimit)
	if err != nil {
		return protocol.SearchContextResponse{}, err
	}
	for i := range results {
		result := &results[i]
		match := strings.Index(result.Text, q.Query)
		matchOffset := utf8.RuneCountInString(result.Text[:match])
		before := (contextSearchResultRunes - utf8.RuneCountInString(q.Query)) / 2
		text := []rune(result.Text)
		result.Offset = min(max(0, matchOffset-before), max(0, len(text)-contextSearchResultRunes))
		result.Text = string(text[result.Offset:min(len(text), result.Offset+contextSearchResultRunes)])
	}
	if results == nil {
		results = []protocol.ContextResult{}
	}
	return protocol.SearchContextResponse{Results: results}, nil
}

func (s *Store) readContextByID(ctx context.Context, taskID string, round int, q protocol.SearchContextRequest) (protocol.SearchContextResponse, error) {
	row := s.db.QueryRowContext(ctx, contextResultSQL+` AND id = ?`, taskID, round, q.ID)
	result, err := scanExisting(row, scanContextResult, "context observation", q.ID)
	if err != nil {
		return protocol.SearchContextResponse{}, err
	}
	if q.Offset != nil {
		result.Offset = *q.Offset
	}
	text := []rune(result.Text)
	if result.Offset > len(text) {
		return protocol.SearchContextResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "context observation offset is past the end of the body")
	}
	end := min(len(text), result.Offset+contextReadRunes)
	result.Text = string(text[result.Offset:end])
	if end < len(text) {
		result.NextOffset = &end
	}
	return protocol.SearchContextResponse{Results: []protocol.ContextResult{result}}, nil
}

func scanContextResult(row scanner) (protocol.ContextResult, error) {
	var result protocol.ContextResult
	var observedAt string
	err := row.Scan(&result.ID, &result.ToolName, &result.SourceConversationID, &result.ToolCallID,
		&observedAt, &result.Revision, &result.VersionStatus, &result.Text, &result.Truncated)
	if err != nil {
		return result, err
	}
	result.ObservedAt, err = parseTime(observedAt)
	return result, err
}

func (s *Store) ContextStats(ctx context.Context, taskID string, round int) (count, bytes int, err error) {
	err = s.db.QueryRowContext(ctx, contextStatsSQL, taskID, round).Scan(&count, &bytes)
	return count, bytes, err
}

func (s *Store) ClearContext(ctx context.Context, taskID string) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		// Drop resume pointers for affected rounds before removing the record
		// of which rounds had evidence. Do not delete native client history.
		if _, err := conn.ExecContext(ctx, `UPDATE workers SET native_session_id = ''
			WHERE task_id = ? AND round IN (SELECT round FROM context_observations WHERE task_id = ?)`, taskID, taskID); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `DELETE FROM context_observations WHERE task_id = ?`, taskID)
		return err
	})
}
