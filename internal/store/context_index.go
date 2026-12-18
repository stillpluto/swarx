package store

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/stillpluto/swarx/internal/protocol"
)

const (
	contextChunkBytes = 4096
	// The request permits at most 300 Unicode characters. Keep enough overlap
	// for a complete match crossing any chunk boundary, including UTF-8 text.
	contextChunkOverlap = 299
	contextRankConstant = 60
)

const contextIndexSchema = `
CREATE TABLE context_round_usage (
    task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    round INTEGER NOT NULL,
    observation_count INTEGER NOT NULL,
    body_bytes INTEGER NOT NULL,
    PRIMARY KEY(task_id, round)
);
CREATE TRIGGER context_usage_insert AFTER INSERT ON context_observations BEGIN
    INSERT INTO context_round_usage VALUES(new.task_id, new.round, 1, new.body_bytes)
    ON CONFLICT(task_id, round) DO UPDATE SET
        observation_count = observation_count + 1,
        body_bytes = body_bytes + new.body_bytes;
END;
CREATE TRIGGER context_usage_delete AFTER DELETE ON context_observations BEGIN
    UPDATE context_round_usage
    SET observation_count = observation_count - 1, body_bytes = body_bytes - old.body_bytes
    WHERE task_id = old.task_id AND round = old.round;
    DELETE FROM context_round_usage WHERE task_id = old.task_id AND round = old.round AND observation_count = 0;
END;

CREATE TABLE context_chunks (
    id INTEGER PRIMARY KEY,
    observation_id TEXT NOT NULL REFERENCES context_observations(id) ON DELETE CASCADE,
    char_offset INTEGER NOT NULL,
    body TEXT NOT NULL,
    tool_name TEXT NOT NULL,
    source TEXT NOT NULL
);
CREATE INDEX idx_context_chunks_observation ON context_chunks(observation_id);
CREATE VIRTUAL TABLE context_porter USING fts5(
    body, tool_name, source, content='context_chunks', content_rowid='id', tokenize='porter unicode61'
);
CREATE VIRTUAL TABLE context_trigram USING fts5(
    body, tool_name, source, content='context_chunks', content_rowid='id', tokenize='trigram case_sensitive 1'
);
CREATE TRIGGER context_chunks_insert AFTER INSERT ON context_chunks BEGIN
    INSERT INTO context_porter(rowid, body, tool_name, source) VALUES(new.id, new.body, new.tool_name, new.source);
    INSERT INTO context_trigram(rowid, body, tool_name, source) VALUES(new.id, new.body, new.tool_name, new.source);
END;
CREATE TRIGGER context_chunks_delete AFTER DELETE ON context_chunks BEGIN
    INSERT INTO context_porter(context_porter, rowid, body, tool_name, source)
        VALUES('delete', old.id, old.body, old.tool_name, old.source);
    INSERT INTO context_trigram(context_trigram, rowid, body, tool_name, source)
        VALUES('delete', old.id, old.body, old.tool_name, old.source);
END;
`

type contextChunk struct {
	offset int // Unicode character offset in the original observation
	body   string
}

func splitContextBody(body string) []contextChunk {
	if body == "" {
		return []contextChunk{{}}
	}
	var chunks []contextChunk
	start, offset := 0, 0
	for {
		end := min(start+contextChunkBytes, len(body))
		if end < len(body) {
			for !utf8.RuneStart(body[end]) {
				end--
			}
			// Prefer a section, fenced block or paragraph boundary in the last
			// quarter. Fall back to a line break or a UTF-8 boundary for logs.
			window := start + 3*contextChunkBytes/4
			tail := body[window:end]
			cut := max(strings.LastIndex(tail, "\n#"), strings.LastIndex(tail, "\n```"), strings.LastIndex(tail, "\n\n"))
			if cut < 0 {
				cut = strings.LastIndexByte(tail, '\n')
			}
			if cut >= 0 {
				end = window + cut + 1
			}
		}
		chunks = append(chunks, contextChunk{offset, body[start:end]})
		if end == len(body) {
			return chunks
		}
		next := end
		for range contextChunkOverlap {
			_, size := utf8.DecodeLastRuneInString(body[start:next])
			next -= size
		}
		offset += utf8.RuneCountInString(body[start:next])
		start = next
	}
}

func indexContextObservation(ctx context.Context, conn *sql.Conn, id, body, toolName, source string) error {
	for i, chunk := range splitContextBody(body) {
		// Metadata belongs to the observation, not to each repeated chunk.
		if i > 0 {
			toolName, source = "", ""
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO context_chunks(observation_id, char_offset, body, tool_name, source)
            VALUES (?, ?, ?, ?, ?)`, id, chunk.offset, chunk.body, toolName, source); err != nil {
			return err
		}
	}
	return nil
}

type contextHit struct {
	id      string
	chunkID int64
	offset  int
}

func quoteFTS(term string) string {
	return `"` + strings.ReplaceAll(term, `"`, `""`) + `"`
}

// Search ordinary English words using Porter stemming and AND semantics.
// Queries with punctuation or non-Latin characters retain literal semantics.
func porterQuery(query string) string {
	terms := strings.Fields(query)
	for i, term := range terms {
		for _, ch := range term {
			if !(ch >= 'A' && ch <= 'Z' || ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9') {
				return ""
			}
		}
		terms[i] = quoteFTS(term)
	}
	return strings.Join(terms, " AND ")
}

// Only fixed table names are passed to this function. Filter by task and
// current round before assigning ranks and deduplicating observations.
func rankedContextHits(ctx context.Context, tx *sql.Tx, table, query, taskID string, round int) ([]contextHit, error) {
	return queryRows(ctx, tx, func(row scanner) (contextHit, error) {
		var hit contextHit
		err := row.Scan(&hit.id, &hit.chunkID, &hit.offset)
		return hit, err
	}, `SELECT o.id, c.id, c.char_offset
        FROM `+table+`
        JOIN context_chunks c ON c.id = `+table+`.rowid
        JOIN context_observations o ON o.id = c.observation_id
        JOIN tasks t ON t.id = o.task_id AND t.round = o.round
        WHERE `+table+` MATCH ? AND o.task_id = ? AND o.round = ?
        ORDER BY bm25(`+table+`), o.observed_at DESC, o.id DESC, c.char_offset, c.id`, query, taskID, round)
}

type fusedContextHit struct {
	hit   contextHit
	table string
	query string
	score float64
}

func fuseContextHits(trigram, porter []contextHit, trigramQuery, stemQuery string) []fusedContextHit {
	byID := make(map[string]fusedContextHit)
	add := func(hits []contextHit, table, query string) {
		seen := make(map[string]bool)
		for _, hit := range hits {
			if seen[hit.id] {
				continue
			}
			seen[hit.id] = true
			result, found := byID[hit.id]
			if !found {
				result.hit, result.table, result.query = hit, table, query
			}
			result.score += 1.0 / float64(contextRankConstant+len(seen))
			byID[hit.id] = result
		}
	}
	add(trigram, "context_trigram", trigramQuery)
	add(porter, "context_porter", stemQuery)
	results := make([]fusedContextHit, 0, len(byID))
	for _, hit := range byID {
		results = append(results, hit)
	}
	slices.SortFunc(results, func(a, b fusedContextHit) int {
		if a.score > b.score {
			return -1
		}
		if a.score < b.score {
			return 1
		}
		return strings.Compare(b.hit.id, a.hit.id)
	})
	return results
}

func (s *Store) searchIndexedContext(ctx context.Context, taskID string, round int, q protocol.SearchContextRequest) (protocol.SearchContextResponse, error) {
	// Both index reads and the body expansion share one SQLite snapshot.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return protocol.SearchContextResponse{}, err
	}
	defer tx.Rollback()
	literal := quoteFTS(q.Query)
	trigram, err := rankedContextHits(ctx, tx, "context_trigram", literal, taskID, round)
	if err != nil {
		return protocol.SearchContextResponse{}, err
	}
	stem := porterQuery(q.Query)
	var porter []contextHit
	if stem != "" {
		porter, err = rankedContextHits(ctx, tx, "context_porter", stem, taskID, round)
		if err != nil {
			return protocol.SearchContextResponse{}, err
		}
	}
	hits := fuseContextHits(trigram, porter, literal, stem)
	skip := 0
	if q.Skip != nil {
		skip = *q.Skip
	}
	response := protocol.SearchContextResponse{Results: []protocol.ContextResult{}}
	if skip < len(hits) {
		end := min(skip+contextSearchResultLimit, len(hits))
		for _, fused := range hits[skip:end] {
			row := tx.QueryRowContext(ctx, contextResultSQL+` AND id = ?`, taskID, round, fused.hit.id)
			result, err := scanContextResult(row)
			if err != nil {
				return protocol.SearchContextResponse{}, err
			}
			offset := fused.hit.offset
			// Exact substring hits can use the original body. For a stemmed
			// match use FTS5 highlight to locate the actual token in its chunk.
			if !strings.Contains(result.Text, q.Query) {
				marker := generateID("context_match")
				var highlighted string
				err := tx.QueryRowContext(ctx, `SELECT highlight(`+fused.table+`, 0, ?, ?)
                    FROM `+fused.table+` WHERE rowid = ? AND `+fused.table+` MATCH ?`,
					marker, marker, fused.hit.chunkID, fused.query).Scan(&highlighted)
				if err != nil {
					return protocol.SearchContextResponse{}, err
				}
				if at := strings.Index(highlighted, marker); at >= 0 {
					offset += utf8.RuneCountInString(highlighted[:at])
				}
			}
			previewContextResult(&result, q.Query, offset)
			response.Results = append(response.Results, result)
		}
		if end < len(hits) {
			response.NextSkip = &end
		}
	}
	return response, tx.Commit()
}
