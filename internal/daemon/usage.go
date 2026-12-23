package daemon

import (
	"context"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/swarm"
)

// Debug metrics never enter the activity stream or a prompt. Keep updates
// in memory and checkpoint at most once per turn, even on cancellation.
type sessionUsage struct {
	server *Server
	mu     sync.Mutex
	worker protocol.WorkerUsage
	dirty  bool
}

func (u *sessionUsage) start(ctx context.Context, cfg swarm.SessionConfig, sessionID string) {
	u.worker = protocol.WorkerUsage{WorkerID: cfg.WorkerID, Name: cfg.WorkerName, Driver: cfg.Profile.Agent, SessionID: sessionID}
	if sessionID != "" && sessionID == cfg.ResumeSessionID {
		if err := u.server.store.LoadWorkerUsage(ctx, &u.worker); err != nil {
			log.Printf("load debug usage for %s: %v", cfg.WorkerID, err)
		}
	}
	u.server.usage.Store(cfg.WorkerID, u)
}

// Replace snapshots instead of mutating counters held by concurrent readers.
func sumTokens(prev, delta *int64) *int64 {
	if delta == nil {
		return prev
	}
	n := *delta
	if prev != nil {
		n += *prev
	}
	return &n
}

func (u *sessionUsage) record(sample protocol.Usage) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if t := sample.Tokens; t != nil {
		prev := u.worker.Tokens
		if prev == nil {
			prev = &protocol.TokenUsage{}
		}
		u.worker.Tokens = &protocol.TokenUsage{
			Input: sumTokens(prev.Input, t.Input), Output: sumTokens(prev.Output, t.Output),
			Total: sumTokens(prev.Total, t.Total), Reasoning: sumTokens(prev.Reasoning, t.Reasoning),
			CacheRead: sumTokens(prev.CacheRead, t.CacheRead), CacheWrite: sumTokens(prev.CacheWrite, t.CacheWrite),
		}
	}
	if c := sample.Context; c != nil {
		next := *c
		next.Peak = c.Used
		if prev := u.worker.Context; prev != nil {
			next.Peak = max(next.Peak, prev.Peak)
		}
		u.worker.Context = &next
	}
	u.dirty = true
}

func (u *sessionUsage) flush() {
	u.mu.Lock()
	dirty, snapshot := u.dirty, u.worker
	u.dirty = false
	u.mu.Unlock()
	if !dirty {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := u.server.store.SaveWorkerUsage(ctx, snapshot); err != nil {
		log.Printf("save debug usage for %s: %v", snapshot.WorkerID, err)
	}
}

func (s *Server) handleWorkerUsage(w http.ResponseWriter, r *http.Request, id string) error {
	ctx := r.Context()
	task, err := s.store.GetTask(ctx, id)
	if err != nil {
		return err
	}
	workers, err := s.store.ListWorkers(ctx, id)
	if err != nil {
		return err
	}
	report := protocol.WorkerUsageReport{TaskID: id, Round: task.Round, Workers: []protocol.WorkerUsage{}}
	for _, worker := range workers {
		if worker.Round != task.Round {
			continue
		}
		row := protocol.WorkerUsage{WorkerID: worker.ID, Name: worker.Name, Driver: worker.Driver, SessionID: worker.NativeSessionID}
		if live, ok := s.usage.Load(worker.ID); ok {
			u := live.(*sessionUsage)
			u.mu.Lock()
			if u.worker.SessionID == row.SessionID && u.worker.Driver == row.Driver {
				row.Usage = u.worker.Usage
			}
			u.mu.Unlock()
		} else if err := s.store.LoadWorkerUsage(ctx, &row); err != nil {
			return err
		}
		if row.Tokens == nil && row.Context == nil {
			row.Unavailable = "no usage reported"
		}
		report.Workers = append(report.Workers, row)
	}
	writeJSON(w, http.StatusOK, report)
	return nil
}
