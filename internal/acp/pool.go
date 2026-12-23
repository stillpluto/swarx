package acp

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/stillpluto/swarx/internal/protocol"
)

// Registry maps canonical driver names and aliases (e.g., "antigravity"/"agy",
// "codex"/"codex-acp", or custom/non-ACP drivers) to Driver implementations.
type Registry struct {
	mu      sync.RWMutex
	drivers map[string]Driver
}

// NewRegistry returns an empty driver Registry.
func NewRegistry() *Registry {
	return &Registry{drivers: make(map[string]Driver)}
}

// NewDefaultRegistry creates a Registry pre-populated with the built-in
// drivers (Antigravity, Codex, OpenCode, Claude ACP and native Pi RPC). Registration
// does not authorize execution or model discovery; authorization is enforced
// separately by profile.Resolve and Coordinator.
func NewDefaultRegistry(opts ...ACPDriverOption) *Registry {
	r := NewRegistry()
	_ = r.Register(NewACPDriver(NewAntigravityAdapter(AntigravityOptions{}), opts...))
	_ = r.Register(NewACPDriver(NewCodexAdapter(CodexOptions{}), opts...))
	_ = r.Register(newPiDriverFromACPOptions(opts...))
	_ = r.Register(NewOpenCodeDriver(opts...))
	// Use the same local executable advertised by profile.DetectCandidates.
	// A local wrapper can configure a provider without exposing it to other drivers.
	_ = r.Register(NewACPDriver(NewCustomAdapter(CustomAdapterConfig{
		Name: protocol.AgentClaude, Binary: "claude-code-acp", Aliases: []string{"claude-code-acp", "claude-code"},
	}), opts...))
	return r
}

// Register adds or replaces a Driver under its canonical name and all aliases.
func (r *Registry) Register(d Driver) error {
	if d == nil {
		return protocol.NewError(protocol.ErrInvalidArgument, "driver is nil")
	}
	name := strings.ToLower(strings.TrimSpace(d.Name()))
	if name == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, "driver name is required")
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.drivers[name] = d
	for _, alias := range d.Aliases() {
		if key := strings.ToLower(strings.TrimSpace(alias)); key != "" {
			r.drivers[key] = d
		}
	}
	return nil
}

// Resolve looks up a Driver by canonical name or alias.
func (r *Registry) Resolve(nameOrAlias string) (Driver, error) {
	key := strings.ToLower(strings.TrimSpace(nameOrAlias))
	if key == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "driver name is required")
	}
	r.mu.RLock()
	d, ok := r.drivers[key]
	r.mu.RUnlock()
	if !ok {
		return nil, protocol.Errorf(protocol.ErrDriverUnavailable, "unknown driver %q", nameOrAlias)
	}
	return d, nil
}

// ClientPool manages live worker Sessions across registered drivers.
// Each worker owns an isolated Session so a blocked RequestPermission on one
// worker never blocks concurrent workers in the same pool.
type ClientPool struct {
	registry *Registry

	mu         sync.RWMutex
	sessions   map[string]*pooledSession
	opening    map[string]chan struct{}
	closing    map[*pooledSession]chan struct{}
	closingAll int
	closeGen   uint64
	closeCh    chan struct{}
	inFlight   sync.WaitGroup
}

type pooledSession struct {
	Session
	pool      *ClientPool
	workerID  string
	closeOnce sync.Once
	closeErr  error
	closedCh  chan struct{}
}

// Steer forwards a revision only to drivers that support acknowledged input
// during a prompt. A false result without an error leaves the input queued.
func Steer(ctx context.Context, session Session, text string) (bool, error) {
	if p, ok := session.(*pooledSession); ok {
		session = p.Session
	}
	if s, ok := session.(interface {
		Steer(context.Context, string) (bool, error)
	}); ok {
		return s.Steer(ctx, text)
	}
	return false, errors.ErrUnsupported
}

func (s *pooledSession) Close() error {
	s.closeOnce.Do(func() {
		done := make(chan struct{})
		s.pool.mu.Lock()
		if s.pool.sessions[s.workerID] == s {
			delete(s.pool.sessions, s.workerID)
		}
		s.pool.closing[s] = done
		s.pool.mu.Unlock()

		defer func() {
			s.pool.mu.Lock()
			delete(s.pool.closing, s)
			close(done)
			s.pool.mu.Unlock()
		}()

		s.closeErr = s.Session.Close()
		close(s.closedCh)
	})
	return s.closeErr
}

// NewClientPool creates a ClientPool backed by registry (or NewDefaultRegistry
// if nil).
func NewClientPool(registry *Registry) *ClientPool {
	if registry == nil {
		registry = NewDefaultRegistry()
	}
	return &ClientPool{
		registry: registry,
		sessions: make(map[string]*pooledSession),
		opening:  make(map[string]chan struct{}),
		closing:  make(map[*pooledSession]chan struct{}),
		closeCh:  make(chan struct{}),
	}
}

// Registry returns the pool's driver Registry.
func (p *ClientPool) Registry() *Registry { return p.registry }

// Open starts (or resumes via spec.ResumeSessionID) a Session for spec.WorkerID
// using the named driver. Concurrent opens for the same WorkerID are
// serialized, opens during CloseAll are rejected, and if a prior session exists
// it is closed cleanly before returning the new one.
func (p *ClientPool) Open(ctx context.Context, driverName string, spec SessionSpec) (Session, error) {
	workerID := strings.TrimSpace(spec.WorkerID)
	if workerID == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "worker_id is required")
	}
	driver, err := p.registry.Resolve(driverName)
	if err != nil {
		return nil, err
	}

	// Serialize concurrent opens for the same workerID and capture the pool
	// generation so CloseAll cancels/reaps any in-flight open cleanly.
	var (
		gen      uint64
		closeCh  chan struct{}
		openGate chan struct{}
	)
	for {
		p.mu.Lock()
		if p.closingAll > 0 {
			p.mu.Unlock()
			return nil, protocol.WrapError(protocol.ErrConflict, "client pool is closing", context.Canceled)
		}
		if wait, busy := p.opening[workerID]; busy {
			curClose := p.closeCh
			p.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-curClose:
				return nil, protocol.WrapError(protocol.ErrConflict, "client pool closed while opening session", context.Canceled)
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		openGate = make(chan struct{})
		p.opening[workerID] = openGate
		gen = p.closeGen
		closeCh = p.closeCh
		p.inFlight.Add(1)
		p.mu.Unlock()
		break
	}
	defer func() {
		p.mu.Lock()
		delete(p.opening, workerID)
		close(openGate)
		p.mu.Unlock()
		p.inFlight.Done()
	}()

	openCtx, cancelOpen := context.WithCancel(ctx)
	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-closeCh:
			cancelOpen()
		case <-stopWatch:
		}
	}()
	sess, err := driver.Open(openCtx, spec)
	close(stopWatch)
	cancelOpen()
	if err != nil {
		return nil, err
	}

	ps := &pooledSession{
		Session:  sess,
		pool:     p,
		workerID: workerID,
		closedCh: make(chan struct{}),
	}

	p.mu.Lock()
	if p.closingAll > 0 || p.closeGen != gen {
		p.mu.Unlock()
		_ = sess.Close()
		return nil, protocol.WrapError(protocol.ErrConflict, "client pool closed during session open", context.Canceled)
	}
	prev := p.sessions[workerID]
	p.sessions[workerID] = ps
	p.mu.Unlock()

	if done := sess.Done(); done != nil {
		go func() {
			select {
			case <-done:
				// The underlying transport ended (e.g. peer closed stdout while
				// keeping the process alive). Close the session to reap its
				// subprocess before removing it from pool ownership.
				_ = ps.Close()
			case <-ps.closedCh:
			}
		}()
	}

	if prev != nil {
		_ = prev.Close()
	}
	return ps, nil
}

// CloseAll closes all active Sessions in the pool, rejects new Open calls until
// shutdown finishes, and waits for all in-flight opens and background closes so
// no subprocesses survive shutdown.
func (p *ClientPool) CloseAll() error {
	p.mu.Lock()
	p.closingAll++
	p.closeGen++
	if p.closingAll == 1 {
		close(p.closeCh)
	}
	all := make([]*pooledSession, 0, len(p.sessions))
	for _, s := range p.sessions {
		all = append(all, s)
	}
	clear(p.sessions)
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		p.closingAll--
		if p.closingAll == 0 {
			p.closeCh = make(chan struct{})
		}
		p.mu.Unlock()
	}()

	var errs []error
	for _, s := range all {
		if err := s.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	p.inFlight.Wait()

	// Wait for any background closes (e.g. triggered by <-sess.Done()) so
	// CloseAll never returns while a subprocess is still being terminated.
	for {
		p.mu.RLock()
		if len(p.closing) == 0 {
			p.mu.RUnlock()
			break
		}
		waits := make([]chan struct{}, 0, len(p.closing))
		for _, ch := range p.closing {
			waits = append(waits, ch)
		}
		p.mu.RUnlock()
		for _, ch := range waits {
			<-ch
		}
	}
	return errors.Join(errs...)
}
