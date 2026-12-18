package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
)

const comparisonObservations = 128

func comparisonStore(tb testing.TB, path string) (*Store, protocol.Task) {
	tb.Helper()
	ctx := tb.Context()
	s, err := Open(ctx, path)
	if err != nil {
		tb.Fatal(err)
	}
	workspace, err := s.EnsureWorkspace(ctx, filepath.Join(filepath.Dir(path), "fixture"))
	if err != nil {
		tb.Fatal(err)
	}
	task, err := s.CreateTask(ctx, protocol.Task{WorkspaceID: workspace.ID, Title: "Search experiment", Goal: "Compare context search modes", LeadAgent: protocol.AgentAntigravity})
	if err != nil {
		tb.Fatal(err)
	}
	return s, task
}

func comparisonCorpus(task protocol.Task) []ContextObservation {
	entries := make([]ContextObservation, comparisonObservations)
	for i := range entries {
		var body strings.Builder
		for j := range 90 {
			fmt.Fprintf(&body, "2026-12-18 10:%02d:%02d trace=%03d-%03d status=ok component=runtime event=observed elapsed=%dms\n", i%60, j%60, i, j, (i*7+j*13)%307)
		}
		switch i {
		case 21:
			body.WriteString("order was cancelled by the customer\n")
		case 42:
			body.WriteString("func TestStopBeforeCreateLegacy() {\n")
		case 63:
			body.WriteString("缓存命中失败\n")
		case 84:
			body.WriteString("上下文回滚超时\n")
		case 105:
			body.WriteString(`Error: "EPIPE" [errno=32] %_` + "\n")
		}
		entries[i] = ContextObservation{
			TaskID: task.ID, Round: task.Round, SourceConversationID: "fixture-conversation",
			ToolCallID: fmt.Sprintf("call-%03d", i), ToolName: "run_command", Source: fmt.Sprintf("fixture-%03d.go", i),
			Body: body.String(), Completeness: "full", ObservedAt: time.Date(2026, 12, 18, 10, 0, 0, i, time.UTC),
		}
	}
	return entries
}

func appendComparisonCorpus(tb testing.TB, s *Store, entries []ContextObservation) {
	tb.Helper()
	for _, entry := range entries {
		inserted, err := s.AppendObservation(tb.Context(), entry)
		if !inserted || err != nil {
			tb.Fatalf("append comparison observation %s: %t %v", entry.ToolCallID, inserted, err)
		}
	}
}

func comparisonDBBytes(tb testing.TB, s *Store) int64 {
	tb.Helper()
	var pages, pageSize int64
	if err := s.DB().QueryRow("PRAGMA page_count").Scan(&pages); err != nil {
		tb.Fatal(err)
	}
	if err := s.DB().QueryRow("PRAGMA page_size").Scan(&pageSize); err != nil {
		tb.Fatal(err)
	}
	return pages * pageSize
}

var comparisonQueries = []struct{ query, id string }{
	{"cancel order", "call-021"},
	{"StopBeforeCreate", "call-042"},
	{"缓存", "call-063"},
	{"上下文回滚", "call-084"},
	{`Error: "EPIPE" [errno=32] %_`, "call-105"},
}

// Run the old literal lookup and production search against the same records.
// Tool availability and collection are covered by the daemon and CLI tests.
func TestContextComparisonCorpus(t *testing.T) {
	for _, mode := range []string{"off", "literal", "fts"} {
		t.Run(mode, func(t *testing.T) {
			s, task := comparisonStore(t, filepath.Join(t.TempDir(), "comparison.db"))
			defer s.Close()
			search := s.SearchContext
			if mode == "literal" {
				search = s.searchLiteralContext
			}
			if mode != "off" {
				appendComparisonCorpus(t, s, comparisonCorpus(task))
			}
			recalled := 0
			for _, item := range comparisonQueries {
				result, err := search(t.Context(), task.ID, task.Round, protocol.SearchContextRequest{Query: item.query})
				if err != nil {
					t.Fatal(err)
				}
				found := false
				for _, r := range result.Results {
					found = found || r.ToolCallID == item.id
				}
				want := mode == "fts" || mode == "literal" && item.query != "cancel order"
				if found != want || mode == "off" && len(result.Results) != 0 {
					t.Errorf("query=%q relevant=%t (want %t) returned=%d", item.query, found, want, len(result.Results))
				}
				if found {
					recalled++
				}
			}
			t.Logf("recalled=%d/%d database_bytes=%d", recalled, len(comparisonQueries), comparisonDBBytes(t, s))
		})
	}
}

func BenchmarkContextIngestCorpus(b *testing.B) {
	root := b.TempDir()
	var dbBytes, bodyBytes int64
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		s, task := comparisonStore(b, filepath.Join(root, fmt.Sprintf("%d.db", i)))
		entries := comparisonCorpus(task)
		if i == 0 {
			for _, entry := range entries {
				bodyBytes += int64(len(entry.Body))
			}
		}
		b.StartTimer()
		appendComparisonCorpus(b, s, entries)
		b.StopTimer()
		dbBytes += comparisonDBBytes(b, s)
		if err := s.Close(); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
	}
	b.ReportMetric(float64(bodyBytes), "body-B/corpus")
	b.ReportMetric(float64(dbBytes)/float64(b.N), "db-B/corpus")
}

func BenchmarkContextSearchCorpus(b *testing.B) {
	s, task := comparisonStore(b, filepath.Join(b.TempDir(), "comparison.db"))
	defer s.Close()
	appendComparisonCorpus(b, s, comparisonCorpus(task))
	for _, mode := range []string{"literal", "fts"} {
		search := s.SearchContext
		if mode == "literal" {
			search = s.searchLiteralContext
		}
		for _, item := range comparisonQueries {
			b.Run(mode+"/"+item.query, func(b *testing.B) {
				ctx := b.Context()
				for b.Loop() {
					if _, err := search(ctx, task.ID, task.Round, protocol.SearchContextRequest{Query: item.query}); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
