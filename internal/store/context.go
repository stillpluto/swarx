package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/stillpluto/swarx/internal/protocol"
)

const (
	ContextObservationMaxBytes = 1 << 20
	ContextRoundMaxBytes       = 8 << 20
	ContextRoundMaxCount       = 256
	contextSearchResultLimit   = 3
	contextSearchResultRunes   = 300
	contextReadRunes           = 2048
)

// ContextObservation is one already filtered and redacted tool observation.
type ContextObservation struct {
	TaskID               string
	Round                int
	SourceConversationID string
	ToolCallID           string
	ToolName             string
	Source               string
	ExitCode             *int
	Completeness         string
	Missing              string
	RecoveredFrom        string
	Range                string
	Host                 string
	Revision             string
	VersionStatus        string
	Body                 string
	Truncated            bool
	ObservedAt           time.Time
}

const currentContextScope = `task_id = ? AND round = ?
	AND round = (SELECT round FROM tasks WHERE id = context_observations.task_id)`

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

		if len(observation.Body) > ContextObservationMaxBytes {
			return protocol.NewError(protocol.ErrQuotaExhausted, "context observation exceeds the body size limit")
		}
		if !utf8.ValidString(observation.Body) {
			return protocol.NewError(protocol.ErrInvalidArgument, "context observation body must be UTF-8")
		}
		switch observation.Completeness {
		case "", "full", "preview", "range", "truncated":
		default:
			return protocol.NewError(protocol.ErrInvalidArgument, "unknown context observation completeness")
		}
		switch observation.Missing {
		case "", "head", "middle", "tail", "unknown", "head_and_possibly_tail", "middle_and_possibly_tail":
		default:
			return protocol.NewError(protocol.ErrInvalidArgument, "invalid missing output region")
		}
		switch observation.RecoveredFrom {
		case "", "host_file", "structured":
		default:
			return protocol.NewError(protocol.ErrInvalidArgument, "invalid output recovery source")
		}
		if len(observation.Range) > 128 || !utf8.ValidString(observation.Range) ||
			len(observation.Host) > 64 || !utf8.ValidString(observation.Host) {
			return protocol.NewError(protocol.ErrInvalidArgument, "context observation requires short UTF-8 range and host labels")
		}
		var count, bytes int
		if err := conn.QueryRowContext(ctx, `SELECT observation_count, body_bytes FROM context_round_usage
            WHERE task_id = ? AND round = ?`, observation.TaskID, round).Scan(&count, &bytes); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if count >= ContextRoundMaxCount || bytes+len(observation.Body) > ContextRoundMaxBytes {
			return protocol.NewError(protocol.ErrQuotaExhausted, "context observation quota reached for this round")
		}

		// Keep a fixed fractional width so textual order is chronological even
		// when one observation falls exactly on a whole second.
		observedAt := observation.ObservedAt.UTC().Format("2006-01-02T15:04:05.000000000Z07:00")
		id := generateID("obs")
		_, err = conn.ExecContext(ctx, `INSERT INTO context_observations (
			id, task_id, round, source_conversation_id, tool_call_id, tool_name,
			observed_at, revision, version_status, body, truncated, source, exit_code, completeness, source_range, host, missing, recovered_from, body_bytes
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, observation.TaskID, round,
			observation.SourceConversationID, observation.ToolCallID, observation.ToolName, observedAt,
			observation.Revision, observation.VersionStatus, observation.Body, observation.Truncated,
			observation.Source, observation.ExitCode, observation.Completeness, observation.Range, observation.Host, observation.Missing, observation.RecoveredFrom, len(observation.Body))
		if err != nil {
			return err
		}
		if err := indexContextObservation(ctx, conn, id, observation.Body, observation.ToolName, observation.Source); err != nil {
			return err
		}
		inserted = true
		return nil
	})
	return inserted && err == nil, err
}

const contextResultSQL = `SELECT id, tool_name, source_conversation_id, tool_call_id,
	observed_at, revision, version_status, body, truncated, source, exit_code, completeness, source_range, host, missing, recovered_from
	FROM context_observations WHERE ` + currentContextScope

// SearchContext searches the current round or returns one bounded page by ID.
func (s *Store) SearchContext(ctx context.Context, taskID string, round int, q protocol.SearchContextRequest) (protocol.SearchContextResponse, error) {
	if err := q.Validate(); err != nil {
		return protocol.SearchContextResponse{}, err
	}
	if q.ID != "" {
		return s.readContextByID(ctx, taskID, round, q)
	}
	if q.Recent == nil && utf8.RuneCountInString(q.Query) >= 3 {
		return s.searchIndexedContext(ctx, taskID, round, q)
	}

	return s.searchLiteralContext(ctx, taskID, round, q)
}

// searchLiteralContext handles recent records and queries too short for trigrams.
func (s *Store) searchLiteralContext(ctx context.Context, taskID string, round int, q protocol.SearchContextRequest) (protocol.SearchContextResponse, error) {
	query := contextResultSQL
	args := []any{taskID, round}
	limit, skip := contextSearchResultLimit, 0
	if q.Recent != nil {
		limit = *q.Recent
	} else {
		query += ` AND (instr(body, ?) > 0 OR instr(tool_name, ?) > 0 OR instr(source, ?) > 0)`
		args = append(args, q.Query, q.Query, q.Query)
	}
	if q.Skip != nil {
		skip = *q.Skip
	}
	results, err := queryRows(ctx, s.db, scanContextResult, query+` ORDER BY observed_at DESC, id DESC LIMIT ? OFFSET ?`,
		append(args, limit+1, skip)...)
	if err != nil {
		return protocol.SearchContextResponse{}, err
	}
	var response protocol.SearchContextResponse
	if len(results) > limit {
		next := skip + limit
		response.NextSkip = &next
		// Clear the look-ahead row so its full body is no longer retained.
		results[limit] = protocol.ContextResult{}
		results = results[:limit]
	}
	for i := range results {
		previewContextResult(&results[i], q.Query, 0)
	}
	if results == nil {
		results = []protocol.ContextResult{}
	}
	response.Results = results
	return response, nil
}

// previewContextResult preserves the original body offset for expansion by ID.
// A literal match takes precedence; a stemmed hit uses its matched chunk offset.
func previewContextResult(result *protocol.ContextResult, query string, matchedOffset int) {
	text := []rune(result.Text)
	if query != "" {
		matchRunes := 1
		if match := strings.Index(result.Text, query); match >= 0 {
			matchedOffset = utf8.RuneCountInString(result.Text[:match])
			matchRunes = utf8.RuneCountInString(query)
		}
		before := (contextSearchResultRunes - matchRunes) / 2
		result.Offset = min(max(0, matchedOffset-before), max(0, len(text)-contextSearchResultRunes))
	}
	result.Text = string(text[result.Offset:min(len(text), result.Offset+contextSearchResultRunes)])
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
		&observedAt, &result.Revision, &result.VersionStatus, &result.Text, &result.Truncated,
		&result.Source, &result.ExitCode, &result.Completeness, &result.Range, &result.Host, &result.Missing, &result.RecoveredFrom)
	if err != nil {
		return result, err
	}
	// Older entries have no reliable information about the omitted region.
	if result.Truncated && result.Missing == "" {
		result.Missing = "unknown"
	}
	result.ObservedAt, err = parseTime(observedAt)
	return result, err
}

type ContextStats struct {
	Count, Bytes, Previews, Truncated int
}

func (s *Store) ContextStats(ctx context.Context, taskID string, round int) (ContextStats, error) {
	var stats ContextStats
	// Count incomplete evidence separately so a host preview cannot be
	// mistaken for complete data by a lead inspecting only the status.
	row := s.db.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(body_bytes), 0),
  count(*) FILTER (WHERE completeness='preview'),
  count(*) FILTER (WHERE truncated AND completeness!='preview')
  FROM context_observations WHERE `+currentContextScope, taskID, round)
	err := row.Scan(&stats.Count, &stats.Bytes, &stats.Previews, &stats.Truncated)
	return stats, err
}

func (s *Store) ClearContext(ctx context.Context, taskID string) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		// Drop resume pointers for affected rounds before removing the record
		// of which rounds had evidence. Do not delete native client history.
		if _, err := conn.ExecContext(ctx, `UPDATE workers SET native_session_id = '', context_hint_delivered = 0
			WHERE task_id = ? AND round IN (SELECT round FROM context_observations WHERE task_id = ?)`, taskID, taskID); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `DELETE FROM context_observations WHERE task_id = ?`, taskID)
		return err
	})
}
