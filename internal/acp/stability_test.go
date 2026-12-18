package acp

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"
)

func TestProcessTransportCloseKillsGrandchildHoldingPipe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process-group test")
	}
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	script := `sleep 60 &
child=$!
printf '%s\n' "$child" > "$1"
printf 'ready\n'
printf 'err-ready\n' >&2
while IFS= read -r _; do :; done
`
	pt, err := startProcessTransport(CommandSpec{
		Binary: "/bin/sh",
		Args:   []string{"-c", script, "sh", pidFile},
	}, t.TempDir(), nil)
	if err != nil {
		t.Fatalf("startProcessTransport: %v", err)
	}
	pt.graceTimeout = 50 * time.Millisecond
	pt.termTimeout = 200 * time.Millisecond
	pt.killWait = 1 * time.Second
	pt.stderrDrain = 50 * time.Millisecond

	line, err := bufio.NewReader(pt.Stdout()).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "ready" {
		_ = pt.Close()
		t.Fatalf("expected ready signal, got %q (err=%v)", line, err)
	}
	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		_ = pt.Close()
		t.Fatalf("read grandchild pid: %v", err)
	}
	gcPID, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || gcPID <= 0 {
		_ = pt.Close()
		t.Fatalf("invalid grandchild pid %q: %v", string(rawPID), err)
	}

	closeDone := make(chan struct{})
	go func() {
		_ = pt.Close()
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(3 * time.Second):
		_ = syscall.Kill(gcPID, syscall.SIGKILL)
		t.Fatal("processTransport.Close deadlocked while grandchild held pipes")
	}

	// Verify both background goroutines exited and the grandchild in the process group was terminated.
	select {
	case <-pt.waitDone:
	default:
		t.Fatal("waitDone was not closed after Close")
	}
	select {
	case <-pt.stderrDone:
	default:
		t.Fatal("stderrDone was not closed after Close")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(gcPID, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = syscall.Kill(gcPID, syscall.SIGKILL)
	t.Fatalf("grandchild pid %d survived processTransport.Close", gcPID)
}

type stubPoolSession struct {
	id        string
	done      chan struct{}
	closeCnt  atomic.Int32
	onClose   func()
	closeOnce sync.Once
}

func newStubPoolSession(id string) *stubPoolSession {
	return &stubPoolSession{id: id, done: make(chan struct{})}
}

func (s *stubPoolSession) DriverName() string               { return "stub" }
func (s *stubPoolSession) NativeSessionID() string          { return s.id }
func (s *stubPoolSession) Capabilities() SessionCapabilities { return SessionCapabilities{} }
func (s *stubPoolSession) ConfigOptions() []ConfigOption    { return nil }
func (s *stubPoolSession) Warnings() []string               { return nil }
func (s *stubPoolSession) Prompt(context.Context, string) (PromptResult, error) {
	return PromptResult{StopReason: "end_turn"}, nil
}
func (s *stubPoolSession) SetModel(context.Context, string) error    { return nil }
func (s *stubPoolSession) SetThinking(context.Context, string) error { return nil }
func (s *stubPoolSession) Cancel(context.Context) error              { return nil }
func (s *stubPoolSession) Done() <-chan struct{}                     { return s.done }
func (s *stubPoolSession) Close() error {
	s.closeCnt.Add(1)
	s.closeOnce.Do(func() {
		close(s.done)
		if s.onClose != nil {
			s.onClose()
		}
	})
	return nil
}

type stubPoolDriver struct {
	name string
	open func(context.Context, SessionSpec) (Session, error)
}

func (d *stubPoolDriver) Name() string      { return d.name }
func (d *stubPoolDriver) Aliases() []string { return nil }
func (d *stubPoolDriver) Kind() DriverKind  { return DriverKindACP }
func (d *stubPoolDriver) Open(ctx context.Context, spec SessionSpec) (Session, error) {
	return d.open(ctx, spec)
}

func TestClientPoolReleaseDoesNotEvictReplacementAndTracksClose(t *testing.T) {
	reg := NewRegistry()
	var seq atomic.Int32
	_ = reg.Register(&stubPoolDriver{
		name: "stub",
		open: func(_ context.Context, _ SessionSpec) (Session, error) {
			return newStubPoolSession("s-" + strconv.Itoa(int(seq.Add(1)))), nil
		},
	})
	pool := NewClientPool(reg)

	s1, err := pool.Open(t.Context(), "stub", SessionSpec{WorkerID: "w1"})
	if err != nil {
		t.Fatalf("open s1: %v", err)
	}
	s2, err := pool.Open(t.Context(), "stub", SessionSpec{WorkerID: "w1"})
	if err != nil {
		t.Fatalf("open s2: %v", err)
	}
	// Closing the superseded s1 again must not evict s2.
	_ = s1.Close()

	pool.mu.RLock()
	cur := pool.sessions["w1"]
	pool.mu.RUnlock()
	if cur == nil || cur.NativeSessionID() != s2.NativeSessionID() {
		t.Fatalf("expected active session %q to remain after closing old session, got %v", s2.NativeSessionID(), cur)
	}

	if err := s2.Close(); err != nil {
		t.Fatalf("close s2: %v", err)
	}
	pool.mu.RLock()
	remaining := len(pool.sessions)
	pool.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("expected closed session to be removed from pool, got %d remaining", remaining)
	}
}

func TestClientPoolOpenRacesWithCloseAll(t *testing.T) {
	reg := NewRegistry()
	entered := make(chan struct{})
	releaseOpen := make(chan struct{})
	lateSession := newStubPoolSession("late")

	_ = reg.Register(&stubPoolDriver{
		name: "stub",
		open: func(ctx context.Context, _ SessionSpec) (Session, error) {
			close(entered)
			<-ctx.Done()
			<-releaseOpen
			// Simulate a driver that returned a live session right as CloseAll fired.
			return lateSession, nil
		},
	})
	pool := NewClientPool(reg)

	openErrCh := make(chan error, 1)
	go func() {
		_, err := pool.Open(t.Context(), "stub", SessionSpec{WorkerID: "w-race"})
		openErrCh <- err
	}()
	<-entered

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- pool.CloseAll()
	}()

	// Let the in-flight driver.Open return while CloseAll is waiting on inFlight.
	close(releaseOpen)

	select {
	case err := <-openErrCh:
		if err == nil {
			t.Fatal("expected Open to fail when CloseAll happened mid-open")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Open did not finish")
	}
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("CloseAll returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CloseAll did not finish")
	}
	if lateSession.closeCnt.Load() == 0 {
		t.Fatal("expected late session opened during CloseAll to be closed immediately")
	}
	pool.mu.RLock()
	remaining := len(pool.sessions)
	pool.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("expected pool to be empty after CloseAll, got %d", remaining)
	}
}

func TestClientPoolConcurrentOpenSameWorkerSerialized(t *testing.T) {
	reg := NewRegistry()
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var active atomic.Int32
	var maxConcurrent atomic.Int32
	var calls atomic.Int32

	_ = reg.Register(&stubPoolDriver{
		name: "stub",
		open: func(_ context.Context, _ SessionSpec) (Session, error) {
			n := active.Add(1)
			defer active.Add(-1)
			for {
				cur := maxConcurrent.Load()
				if n <= cur || maxConcurrent.CompareAndSwap(cur, n) {
					break
				}
			}
			callNum := calls.Add(1)
			if callNum == 1 {
				close(firstEntered)
				<-releaseFirst
			}
			return newStubPoolSession("s-" + strconv.Itoa(int(callNum))), nil
		},
	})
	pool := NewClientPool(reg)
	defer pool.CloseAll()

	done1 := make(chan error, 1)
	go func() {
		_, err := pool.Open(t.Context(), "stub", SessionSpec{WorkerID: "same"})
		done1 <- err
	}()
	<-firstEntered

	done2 := make(chan error, 1)
	go func() {
		_, err := pool.Open(t.Context(), "stub", SessionSpec{WorkerID: "same"})
		done2 <- err
	}()

	// Wait briefly to confirm the second caller is queued behind the first, not overlapping.
	select {
	case err := <-done2:
		t.Fatalf("second Open finished before first was released (err=%v)", err)
	case <-time.After(30 * time.Millisecond):
	}
	close(releaseFirst)

	if err := <-done1; err != nil {
		t.Fatalf("first Open failed: %v", err)
	}
	if err := <-done2; err != nil {
		t.Fatalf("second Open failed: %v", err)
	}
	if maxConcurrent.Load() != 1 {
		t.Fatalf("expected same-worker Open calls to be serialized, observed max concurrency %d", maxConcurrent.Load())
	}
}

type cancelDrainFakeAgent struct {
	mu           sync.Mutex
	conn         *sdk.AgentSideConnection
	promptCount  int
	firstStarted chan struct{}
	cancelSeen   chan struct{}
}

func (a *cancelDrainFakeAgent) Initialize(_ context.Context, _ sdk.InitializeRequest) (sdk.InitializeResponse, error) {
	return sdk.InitializeResponse{ProtocolVersion: sdk.ProtocolVersionNumber}, nil
}

func (a *cancelDrainFakeAgent) Authenticate(_ context.Context, _ sdk.AuthenticateRequest) (sdk.AuthenticateResponse, error) {
	return sdk.AuthenticateResponse{}, nil
}

func (a *cancelDrainFakeAgent) NewSession(_ context.Context, _ sdk.NewSessionRequest) (sdk.NewSessionResponse, error) {
	return sdk.NewSessionResponse{SessionId: "sess-drain"}, nil
}

func (a *cancelDrainFakeAgent) SetSessionMode(_ context.Context, _ sdk.SetSessionModeRequest) (sdk.SetSessionModeResponse, error) {
	return sdk.SetSessionModeResponse{}, nil
}

func (a *cancelDrainFakeAgent) SetSessionConfigOption(_ context.Context, _ sdk.SetSessionConfigOptionRequest) (sdk.SetSessionConfigOptionResponse, error) {
	return sdk.SetSessionConfigOptionResponse{}, nil
}

func (a *cancelDrainFakeAgent) CloseSession(_ context.Context, _ sdk.CloseSessionRequest) (sdk.CloseSessionResponse, error) {
	return sdk.CloseSessionResponse{}, nil
}

func (a *cancelDrainFakeAgent) DeleteSession(_ context.Context, _ sdk.DeleteSessionRequest) (sdk.DeleteSessionResponse, error) {
	return sdk.DeleteSessionResponse{}, nil
}

func (a *cancelDrainFakeAgent) ListSessions(_ context.Context, _ sdk.ListSessionsRequest) (sdk.ListSessionsResponse, error) {
	return sdk.ListSessionsResponse{}, nil
}

func (a *cancelDrainFakeAgent) Logout(_ context.Context, _ sdk.LogoutRequest) (sdk.LogoutResponse, error) {
	return sdk.LogoutResponse{}, nil
}

func (a *cancelDrainFakeAgent) ResumeSession(_ context.Context, _ sdk.ResumeSessionRequest) (sdk.ResumeSessionResponse, error) {
	return sdk.ResumeSessionResponse{}, nil
}

func (a *cancelDrainFakeAgent) Cancel(_ context.Context, _ sdk.CancelNotification) error {
	select {
	case <-a.cancelSeen:
	default:
		close(a.cancelSeen)
	}
	return nil
}

func (a *cancelDrainFakeAgent) Prompt(ctx context.Context, params sdk.PromptRequest) (sdk.PromptResponse, error) {
	a.mu.Lock()
	a.promptCount++
	turn := a.promptCount
	conn := a.conn
	a.mu.Unlock()

	if turn == 1 {
		close(a.firstStarted)
		<-a.cancelSeen
		_ = conn.SessionUpdate(ctx, sdk.SessionNotification{
			SessionId: params.SessionId,
			Update:    sdk.UpdateAgentMessageText("STALE-CHUNK"),
		})
		return sdk.PromptResponse{StopReason: sdk.StopReasonCancelled}, nil
	}
	_ = conn.SessionUpdate(ctx, sdk.SessionNotification{
		SessionId: params.SessionId,
		Update:    sdk.UpdateAgentMessageText("FRESH-TURN"),
	})
	return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
}

type pipeTransport struct {
	stdin  *io.PipeWriter
	stdout *io.PipeReader
	close  func()
}

func (p *pipeTransport) Stdin() io.WriteCloser { return p.stdin }
func (p *pipeTransport) Stdout() io.ReadCloser { return p.stdout }
func (p *pipeTransport) Stderr() string        { return "" }
func (p *pipeTransport) Close() error {
	p.close()
	return nil
}

func TestACPSessionPromptCancelDrainsLateChunks(t *testing.T) {
	agent := &cancelDrainFakeAgent{
		firstStarted: make(chan struct{}),
		cancelSeen:   make(chan struct{}),
	}
	driver := NewACPDriver(NewAntigravityAdapter(AntigravityOptions{}), WithTransportFactory(func(_ context.Context, _ SessionSpec) (Transport, error) {
		c2aR, c2aW := io.Pipe()
		a2cR, a2cW := io.Pipe()
		agent.conn = sdk.NewAgentSideConnection(agent, a2cW, c2aR)
		var once sync.Once
		return &pipeTransport{
			stdin:  c2aW,
			stdout: a2cR,
			close: func() {
				once.Do(func() {
					_ = c2aW.Close()
					_ = a2cW.Close()
					_ = a2cR.Close()
					_ = c2aR.Close()
				})
			},
		}, nil
	}))

	sess, err := driver.Open(t.Context(), SessionSpec{WorkerID: "w-drain", Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("open session: %v", err)
	}
	defer sess.Close()

	turn1Ctx, cancelTurn1 := context.WithCancel(t.Context())
	turn1Done := make(chan error, 1)
	go func() {
		_, err := sess.Prompt(turn1Ctx, "first")
		turn1Done <- err
	}()
	<-agent.firstStarted
	cancelTurn1()

	if err := <-turn1Done; err == nil {
		t.Fatal("expected cancelled first prompt to return error")
	}

	res, err := sess.Prompt(t.Context(), "second")
	if err != nil {
		t.Fatalf("second prompt failed: %v", err)
	}
	if res.Text != "FRESH-TURN" {
		t.Fatalf("expected clean second turn output %q, got %q", "FRESH-TURN", res.Text)
	}
}

func TestNewDefaultRegistryForwardsTransportFactoryToPi(t *testing.T) {
	called := atomic.Bool{}
	sentinel := errors.New("custom transport factory invoked")
	reg := NewDefaultRegistry(WithTransportFactory(func(_ context.Context, _ SessionSpec) (Transport, error) {
		called.Store(true)
		return nil, sentinel
	}))
	drv, err := reg.Resolve("pi")
	if err != nil {
		t.Fatalf("resolve pi: %v", err)
	}
	_, err = drv.Open(t.Context(), SessionSpec{Cwd: t.TempDir()})
	if err == nil || !called.Load() {
		t.Fatalf("expected PiDriver from NewDefaultRegistry to use WithTransportFactory (called=%v, err=%v)", called.Load(), err)
	}
}
