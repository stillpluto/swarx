package store

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestContextIndexedSearchContract(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	ws := createTestWorkspace(t, ctx, s)
	task := createTestTask(t, ctx, s, ws.ID, "Search corpus", "Verify stemming and literal lookup")
	entries := map[string]string{
		"stem":        strings.Repeat("日志行\n", 1200) + "order was cancelled successfully",
		"literal":     strings.Repeat("cancel order\n", 800),
		"identifier":  "func TestStopBeforeCreateLegacy()",
		"short":       "修复缓存失效",
		"long":        "错误:上下文回滚超时",
		"punctuation": `failed: "EPIPE" [errno=32] %_`,
		"boundary":    strings.Repeat("x", contextChunkBytes-3) + "connection reset [EPIPE]",
		"substring":   "prefixcancel order",
	}
	for id, body := range entries {
		observation := testContextObservation(task)
		observation.ToolCallID, observation.Body = id, body
		appendTestObservation(t, s, observation)
	}
	testCases := []struct{ query, wantID, wantText string }{
		{"cancel order", "stem", "order was cancelled"},
		{"StopBeforeCreate", "identifier", "StopBeforeCreate"},
		{"缓存", "short", "缓存"},
		{"上下文回滚", "long", "上下文回滚"},
		{`failed: "EPIPE" [errno=32] %_`, "punctuation", `failed: "EPIPE" [errno=32] %_`},
		{"connection reset [EPIPE]", "boundary", "connection reset [EPIPE]"},
	}
	for _, test := range testCases {
		results := searchTestContext(t, s, task, protocol.SearchContextRequest{Query: test.query})
		found := false
		for _, result := range results {
			if result.ToolCallID == test.wantID {
				found = true
				if !strings.Contains(result.Text, test.wantText) {
					t.Fatalf("query %q found wrong passage: %+v", test.query, result)
				}
				runes := []rune(entries[test.wantID])
				if result.Text != string(runes[result.Offset:result.Offset+utf8.RuneCountInString(result.Text)]) {
					t.Fatalf("query %q reported a non-original offset: %+v", test.query, result)
				}
			}
		}
		if !found {
			t.Fatalf("query %q returned no %s: %+v", test.query, test.wantID, results)
		}
	}
	ranked := searchTestContext(t, s, task, protocol.SearchContextRequest{Query: "cancel order"})
	if len(ranked) != 3 || ranked[0].ToolCallID != "literal" {
		t.Fatalf("reciprocal rank should favor observation found by both indexes: %+v", ranked)
	}
	seen := map[string]bool{}
	for _, r := range ranked {
		if seen[r.ID] {
			t.Fatalf("repeated chunks leaked duplicate observation %+v", r)
		}
		seen[r.ID] = true
	}

	testutil.NoError(t, s.ClearContext(ctx, task.ID))
	for _, table := range []string{"context_observations", "context_round_usage", "context_chunks"} {
		var count int
		testutil.NoError(t, s.DB().QueryRowContext(ctx, `SELECT count(*) FROM `+table).Scan(&count))
		if count != 0 {
			t.Fatalf("%s retained %d rows after clear", table, count)
		}
	}
	for _, table := range []string{"context_porter", "context_trigram"} {
		var count int
		testutil.NoError(t, s.DB().QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE `+table+` MATCH 'cancel'`).Scan(&count))
		if count != 0 {
			t.Fatalf("%s retained %d searchable hits after clear", table, count)
		}
	}
	for _, r := range ranked {
		if _, err := s.SearchContext(ctx, task.ID, task.Round, protocol.SearchContextRequest{ID: r.ID}); !protocol.IsCode(err, protocol.ErrNotFound) {
			t.Fatalf("cleared observation %s remained accessible: %v", r.ID, err)
		}
	}
}

func TestContextChunkPrefersStructuralBreaks(t *testing.T) {
	prefix := strings.Repeat("x", 3200) + "\n"
	for _, boundary := range []string{"## Section\n", "```go\n", "\n"} {
		body := prefix + boundary + strings.Repeat("more output\n", 100)
		chunks := splitContextBody(body)
		if chunks[0].body != prefix {
			t.Errorf("first chunk split inside %q at byte %d, want %d", boundary, len(chunks[0].body), len(prefix))
		}
	}
}

func TestContextChunkOffsetsAndBoundaries(t *testing.T) {
	body := strings.Repeat("前🧪\n", 2000) + strings.Repeat("文", 5000) + "尾"
	original := []rune(body)
	chunks := splitContextBody(body)
	if len(chunks) < 3 || chunks[0].offset != 0 {
		t.Fatalf("expected multiple chunks with first offset at zero, got %d", len(chunks))
	}
	for i, c := range chunks {
		if len(c.body) > contextChunkBytes || !utf8.ValidString(c.body) {
			t.Fatalf("invalid chunk %d size or Unicode boundary", i)
		}
		end := c.offset + utf8.RuneCountInString(c.body)
		if c.body != string(original[c.offset:end]) {
			t.Fatalf("chunk %d no longer corresponds to original character offset", i)
		}
		if i < len(chunks)-1 {
			if end-chunks[i+1].offset != contextChunkOverlap {
				t.Fatalf("chunk %d has unexpected overlap %d", i, end-chunks[i+1].offset)
			}
		} else if end != len(original) {
			t.Fatal("last chunk lost body tail")
		}
	}
}

func TestContextIndexWriteRollbackAndQuota(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	ws := createTestWorkspace(t, ctx, s)
	task := createTestTask(t, ctx, s, ws.ID, "Atomic index", "Failed index insert must roll back")
	_, err := s.DB().ExecContext(ctx, `CREATE TRIGGER reject_context_chunk BEFORE INSERT ON context_chunks BEGIN
        SELECT RAISE(ABORT, 'synthetic index failure');
    END;`)
	testutil.NoError(t, err)
	obs := testContextObservation(task)
	obs.Body = "order was cancelled"
	if inserted, err := s.AppendObservation(ctx, obs); inserted || err == nil {
		t.Fatalf("failed index insert committed the observation: %t %v", inserted, err)
	}
	for _, table := range []string{"context_round_usage", "context_observations", "context_chunks"} {
		var count int
		testutil.NoError(t, s.DB().QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&count))
		if count != 0 {
			t.Fatalf("failed insert left %d rows in %s", count, table)
		}
	}
	_, err = s.DB().ExecContext(ctx, "DROP TRIGGER reject_context_chunk")
	testutil.NoError(t, err)
	appendTestObservation(t, s, obs)
	var bytes int
	testutil.NoError(t, s.DB().QueryRowContext(ctx, `SELECT body_bytes FROM context_round_usage WHERE task_id=? AND round=?`, task.ID, task.Round).Scan(&bytes))
	if bytes != len(obs.Body) {
		t.Fatalf("retry usage=%d, want %d", bytes, len(obs.Body))
	}
	testutil.NoError(t, s.ClearContext(ctx, task.ID))
	for i := range 2 {
		obs.ToolCallID = fmt.Sprintf("after-clear-%d", i)
		appendTestObservation(t, s, obs)
	}
	testutil.NoError(t, s.DB().QueryRowContext(ctx, `SELECT body_bytes FROM context_round_usage WHERE task_id=? AND round=?`, task.ID, task.Round).Scan(&bytes))
	if bytes != 2*len(obs.Body) {
		t.Fatalf("post-clear usage=%d, want %d", bytes, 2*len(obs.Body))
	}
}
