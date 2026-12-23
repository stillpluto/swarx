package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stillpluto/swarx/internal/acp"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
	"github.com/stillpluto/swarx/tests/fakeacp"
)

func TestWorkerUsageLiveAndPersisted(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	release := make(chan struct{})
	reg := acp.NewRegistry()
	history := fakeacp.NewSessionStore("")
	factory := func(context.Context, acp.SessionSpec) (acp.Transport, error) {
		return fakeacp.NewPipeTransport(fakeacp.NewServerWithStore(fakeacp.Config{
			Dialect: fakeacp.DialectAntigravity,
			OnTurn: func(ctx context.Context, tc *fakeacp.TurnContext) (sdk.PromptResponse, error) {
				used := int64(90)
				if tc.Turn > 1 {
					used = 30
				}
				err := tc.Conn.SessionUpdate(ctx, sdk.SessionNotification{SessionId: tc.SessionID,
					Update: sdk.SessionUpdate{UsageUpdate: &sdk.SessionUsageUpdate{Used: used, Size: 100}}})
				if err != nil {
					return sdk.PromptResponse{}, err
				}
				select {
				case <-release:
				case <-ctx.Done():
					return sdk.PromptResponse{}, ctx.Err()
				}
				return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn, Usage: &sdk.Usage{
					InputTokens: 12, OutputTokens: 3, TotalTokens: 15, CachedReadTokens: sdk.Ptr(int64(0))}}, nil
			},
		}, history)), nil
	}
	testutil.NoError(t, reg.Register(acp.NewACPDriver(acp.NewAntigravityAdapter(acp.AntigravityOptions{}), acp.WithTransportFactory(factory))))
	h := newHarness(t, func(c *Config) {
		c.Runtime = nil
		c.ACPPool = acp.NewClientPool(reg)
	})
	id := h.createTask(protocol.CreateTaskRequest{Title: "Worker stats"}).ID
	spawn, worker, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "reader", InitialAssignment: protocol.AssignmentReview})
	get := func() protocol.WorkerUsage {
		t.Helper()
		report, err := h.lead.DebugWorkerUsage(ctx, id)
		testutil.NoError(t, err)
		if report.TaskID != id || report.Round != 1 || len(report.Workers) != 1 || report.Workers[0].WorkerID != spawn.Worker.ID {
			t.Fatalf("wrong report: %+v", report)
		}
		return report.Workers[0]
	}
	for get().Context == nil {
		select {
		case <-ctx.Done():
			t.Fatal("no live context")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if live := get(); live.Context.Used != 90 || live.Tokens != nil {
		t.Fatalf("unexpected live counters: %+v", live)
	}
	if _, err := worker.DebugWorkerUsage(ctx, id); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("worker got access: %v", err)
	}
	close(release)
	h.waitIdle(id, "reader", spawn.AssignmentPost.Seq)
	original := get()
	resumed, err := h.lead.RetryWorker(ctx, id, spawn.Worker.ID, protocol.RetryWorkerRequest{})
	testutil.NoError(t, err)
	if resumed.Handoff != "session_load" || original.SessionID == "" {
		t.Fatalf("expected native session resume, got %q", resumed.Handoff)
	}
	h.waitAllIdle(id)
	check := func() {
		t.Helper()
		r := get()
		if r.SessionID != original.SessionID || r.Context == nil || *r.Context != (protocol.ContextUsage{Used: 30, Size: 100, Peak: 90}) ||
			r.Tokens == nil || *r.Tokens.Input != 24 || *r.Tokens.Total != 30 || r.Tokens.Reasoning != nil || *r.Tokens.CacheRead != 0 {
			t.Fatalf("bad protocol counters: %+v %+v", r.Context, r.Tokens)
		}
	}
	check()
	snap, err := h.lead.GetTask(ctx, id)
	testutil.NoError(t, err)
	data, err := json.Marshal(snap)
	testutil.NoError(t, err)
	if strings.Contains(string(data), "session_totals") || strings.Contains(string(data), "peak_used") || snap.Task.LeadWaitSeq != 0 {
		t.Fatal("debug usage affected task status or consumed notifications")
	}
	h.restart(nil)
	check()
}
