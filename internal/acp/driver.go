package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/stillpluto/swarx/internal/protocol"
)

const (
	clientInfoName        = "swarx"
	clientInfoVersion     = "dev"
	maxStderrBytes        = 64 * 1024
	defaultCancelDrain    = 500 * time.Millisecond
	defaultGraceTimeout   = 500 * time.Millisecond
	defaultTermTimeout    = 1 * time.Second
	defaultExitReapTerm   = 100 * time.Millisecond
	defaultKillWait       = 2 * time.Second
	defaultStderrDrain    = 50 * time.Millisecond
	defaultCloseDoneLimit = 2 * time.Second
)

var acpConnectionLogger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

// ACPDriverOption customizes an ACPDriver.
type ACPDriverOption func(*ACPDriver)

// WithLookPath overrides PATH lookup for command resolution.
func WithLookPath(fn LookPathFunc) ACPDriverOption { return func(d *ACPDriver) { d.lookPath = fn } }

// WithTransportFactory replaces OS subprocess spawning with a custom Transport
// factory (used by in-process tests and custom transports).
func WithTransportFactory(fn TransportFactory) ACPDriverOption {
	return func(d *ACPDriver) { d.transportFactory = fn }
}

// ACPDriver implements Driver on top of github.com/coder/acp-go-sdk@v0.20.0.
type ACPDriver struct {
	adapter          Adapter
	lookPath         LookPathFunc
	transportFactory TransportFactory
}

// NewACPDriver creates an ACP Driver backed by adapter.
func NewACPDriver(adapter Adapter, opts ...ACPDriverOption) *ACPDriver {
	d := &ACPDriver{adapter: adapter, lookPath: exec.LookPath}
	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}
	return d
}

func (d *ACPDriver) Name() string      { return d.adapter.Name() }
func (d *ACPDriver) Aliases() []string { return d.adapter.Aliases() }
func (d *ACPDriver) Kind() DriverKind  { return DriverKindACP }

// Open launches or connects to the ACP server, performs Initialize and
// NewSession / LoadSession, and applies optional Model / Thinking config
// options via standard ACP SetSessionConfigOption.
func (d *ACPDriver) Open(ctx context.Context, spec SessionSpec) (Session, error) {
	if strings.TrimSpace(spec.Cwd) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "session cwd is required")
	}

	if d.Name() == protocol.AgentOpenCode {
		return d.openOpenCode(ctx, spec)
	}
	return d.openSession(ctx, spec)
}

func (d *ACPDriver) openSession(ctx context.Context, spec SessionSpec) (Session, error) {
	isOpenCode := d.Name() == protocol.AgentOpenCode
	transport, err := openTransport(ctx, d.Name(), d.transportFactory, spec, func() (CommandSpec, error) {
		return d.adapter.ResolveCommand(d.lookPath)
	}, nil)
	if err != nil {
		return nil, err
	}

	s := &ACPSession{
		sessionState: newSessionState(d.Name(), transport, spec),
		adapter:      d.adapter,
	}
	if isOpenCode {
		s.openCodeMCPServer = spec.ScopedMCPServer
		s.openCodeWorkerMode = spec.Mode
	}
	conn := sdk.NewClientSideConnection(&clientBridge{session: s}, transport.Stdin(), transport.Stdout())
	conn.SetLogger(acpConnectionLogger)
	s.conn = conn

	// Close s.done when the underlying ACP connection terminates.
	go func() {
		<-conn.Done()
		s.cancelAllPermissions()
		close(s.done)
	}()

	fail := func(cause error) (Session, error) {
		if closeErr := s.Close(); closeErr != nil && cause == missingOpenCodeMode {
			// Do not automatically rebuild if the previous binding could not close.
			return nil, errors.Join(cause, closeErr)
		}
		return nil, s.classifyErr(cause)
	}

	initResp, err := conn.Initialize(ctx, sdk.InitializeRequest{
		ProtocolVersion: sdk.ProtocolVersionNumber,
		ClientInfo:      &sdk.Implementation{Name: clientInfoName, Version: clientInfoVersion},
	})
	if err != nil {
		return fail(err)
	}

	var steering struct {
		Supported bool `json:"supported"`
	}
	s.steering = initResp.Meta.Get("steering", &steering) == nil && steering.Supported
	caps := SessionCapabilities{
		LoadSession:   initResp.AgentCapabilities.LoadSession,
		ResumeSession: initResp.AgentCapabilities.SessionCapabilities.Resume != nil,
	}
	if initResp.AgentInfo != nil {
		caps.AgentName = initResp.AgentInfo.Name
		caps.AgentVersion = initResp.AgentInfo.Version
	}
	s.caps = caps
	if isOpenCode && initResp.AgentCapabilities.SessionCapabilities.Close != nil {
		s.closeRemote = s.closeOpenCodeSession
	}

	mcpServers := buildMCPServers(spec.MCPServers)
	if resumeID := strings.TrimSpace(spec.ResumeSessionID); resumeID != "" {
		var rawOpts []sdk.SessionConfigOption
		switch {
		case caps.LoadSession:
			resp, loadErr := conn.LoadSession(ctx, sdk.LoadSessionRequest{
				SessionId: sdk.SessionId(resumeID), Cwd: spec.Cwd, McpServers: mcpServers,
			})
			if loadErr != nil {
				return fail(loadErr)
			}
			rawOpts = resp.ConfigOptions
		case caps.ResumeSession:
			resp, resErr := conn.ResumeSession(ctx, sdk.ResumeSessionRequest{
				SessionId: sdk.SessionId(resumeID), Cwd: spec.Cwd, McpServers: mcpServers,
			})
			if resErr != nil {
				return fail(resErr)
			}
			rawOpts = resp.ConfigOptions
		default:
			_ = s.Close()
			return nil, protocol.Errorf(protocol.ErrDriverUnavailable, "driver %q does not support session/load or session/resume", d.Name()).
				WithDetails(map[string]any{"driver": d.Name(), "resume_unsupported": true})
		}
		s.sessionID = sdk.SessionId(resumeID)
		s.setConfigOptions(convertConfigOptions(rawOpts))
	} else {
		resp, newErr := conn.NewSession(ctx, sdk.NewSessionRequest{Cwd: spec.Cwd, McpServers: mcpServers})
		if newErr != nil {
			return fail(newErr)
		}
		s.sessionID = resp.SessionId
		s.setConfigOptions(convertConfigOptions(resp.ConfigOptions))
		if spec.OnNewSessionConfig != nil {
			if err := spec.OnNewSessionConfig(s.ConfigOptions()); err != nil {
				return fail(err)
			}
		}
	}

	if isOpenCode && spec.WorkerID != "" {
		if err := s.setOpenCodeOption(ctx, "mode", "mode", spec.Mode); err != nil {
			return fail(err)
		}
	} else if mode := strings.TrimSpace(spec.Mode); mode != "" {
		if _, err := conn.SetSessionMode(ctx, sdk.SetSessionModeRequest{
			SessionId: s.sessionID,
			ModeId:    sdk.SessionModeId(mode),
		}); err != nil {
			return fail(err)
		}
	} else if _, isCodex := d.adapter.(*CodexAdapter); isCodex && spec.OnPermission != nil {
		if err := s.routeCodexApprovals(ctx); err != nil {
			return fail(err)
		}
	}

	// Empty model/thinking intentionally stays unset to inherit official CLI defaults.
	foregroundModel := strings.TrimSpace(spec.ForegroundModel)
	if model := strings.TrimSpace(spec.Model); model != "" && foregroundModel == "" {
		if err := s.SetModel(ctx, model); err != nil {
			return fail(err)
		}
	}
	if foregroundModel != "" {
		if err := s.selectForegroundModel(ctx, foregroundModel); err != nil {
			return fail(err)
		}
	}
	if thinking := strings.TrimSpace(spec.Thinking); thinking != "" {
		if err := s.SetThinking(ctx, thinking); err != nil {
			return fail(err)
		}
	}
	if spec.VerifySelection {
		if model := strings.TrimSpace(spec.Model); model != "" {
			if selected, _ := s.findConfigOption("model", s.adapter.ModelConfigID()); selected.CurrentValue != model {
				return fail(protocol.Errorf(protocol.ErrDriverUnavailable, "driver reported model %q after selecting %q", selected.CurrentValue, model))
			}
		}
		if thinking := strings.TrimSpace(spec.Thinking); thinking != "" {
			if selected, _ := s.findConfigOption("thought_level", s.adapter.ThoughtConfigID()); selected.CurrentValue != thinking {
				return fail(protocol.Errorf(protocol.ErrDriverUnavailable, "driver reported thinking %q after selecting %q", selected.CurrentValue, thinking))
			}
		}
	}
	if foregroundModel != "" {
		if err := s.verifyForegroundModel(foregroundModel); err != nil {
			return fail(err)
		}
	}

	if (isOpenCode || d.Name() == protocol.AgentClaude) && spec.WorkerID != "" {
		s.workerReady.Store(true)
	}
	return s, nil
}

// ACPSession is a live Session connected to an ACP server.
type ACPSession struct {
	sessionState
	adapter   Adapter
	conn      *sdk.ClientSideConnection
	sessionID sdk.SessionId
	steering  bool

	promptMu        sync.Mutex
	turnBuf         *strings.Builder
	permissionCalls map[string]NormalizedToolCall
	permSeq         atomic.Uint64
	turnDesynced    atomic.Bool

	workerReady        atomic.Bool
	openCodeMCPServer  string
	openCodeWorkerMode string
}

func (s *ACPSession) NativeSessionID() string { return string(s.sessionID) }

func (s *ACPSession) checkPrompt(text string) error {
	if s.driverName == protocol.AgentOpenCode {
		mode, _ := s.findConfigOption("mode", "mode")
		if !s.workerReady.Load() || mode.CurrentValue != s.openCodeWorkerMode {
			return protocol.NewError(protocol.ErrForbidden, "OpenCode prompts require a protected worker session")
		}
		if strings.HasPrefix(strings.TrimSpace(text), "/") {
			return protocol.NewError(protocol.ErrInvalidArgument, "OpenCode worker prompts cannot begin with a slash command")
		}
	}
	return nil
}

// Steer never starts a turn. When the agent has no running turn it must
// leave the input to the runner, which owns the next session/prompt.
func (s *ACPSession) Steer(ctx context.Context, text string) (bool, error) {
	s.mu.RLock()
	supported, active := s.steering, s.turnBuf != nil
	s.mu.RUnlock()
	if !supported {
		return false, errors.ErrUnsupported
	}
	if !active {
		return false, nil
	}
	if err := s.checkPrompt(text); err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	raw, err := s.conn.CallExtension(ctx, "_session/steering", sdk.PromptRequest{
		SessionId: s.sessionID,
		Prompt:    []sdk.ContentBlock{sdk.TextBlock(text)},
		Meta:      sdk.Meta{"steering": json.RawMessage(`{"idleBehavior":"promptRequired"}`)},
	})
	if err != nil {
		var rpcErr *sdk.RequestError
		if errors.As(err, &rpcErr) && rpcErr.Code == -32601 { // Method not found.
			s.mu.Lock()
			s.steering = false
			s.mu.Unlock()
			return false, errors.ErrUnsupported
		}
		return false, s.classifyErr(err)
	}
	var result struct {
		Outcome string `json:"outcome"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return false, fmt.Errorf("invalid ACP steering response: %w", err)
	}
	switch result.Outcome {
	case "injected":
		return true, nil
	case "promptRequired":
		return false, nil
	default:
		// Even a legacy startedNewTurn may already have consumed the input.
		return false, errors.New("ACP steering delivery unconfirmed, message left pending")
	}
}

// Prompt sends one user turn to the ACP session and returns the stop reason
// plus accumulated streamed agent text.
func (s *ACPSession) Prompt(ctx context.Context, text string) (PromptResult, error) {
	if err := s.checkPrompt(text); err != nil {
		return PromptResult{}, err
	}

	s.promptMu.Lock()
	defer s.promptMu.Unlock()

	if s.turnDesynced.Load() {
		return PromptResult{}, protocol.NewError(protocol.ErrConflict, "ACP session lost turn synchronization after an unsettled cancel; reopen session before sending another prompt")
	}
	if err := ctx.Err(); err != nil {
		return PromptResult{}, s.classifyErr(err)
	}

	var buf strings.Builder
	s.mu.Lock()
	s.turnBuf = &buf
	s.mu.Unlock()

	detachTurn := func() string {
		s.mu.Lock()
		if s.turnBuf == &buf {
			s.turnBuf = nil
			clear(s.permissionCalls)
		}
		out := buf.String()
		s.mu.Unlock()
		return out
	}

	type promptOutcome struct {
		resp sdk.PromptResponse
		err  error
	}
	rpcCtx, rpcCancel := context.WithCancel(s.sessionCtx)
	defer rpcCancel()

	resCh := make(chan promptOutcome, 1)
	go func() {
		resp, err := s.conn.Prompt(rpcCtx, sdk.PromptRequest{
			SessionId: s.sessionID,
			Prompt:    []sdk.ContentBlock{sdk.TextBlock(text)},
		})
		resCh <- promptOutcome{resp: resp, err: err}
	}()

	select {
	case out := <-resCh:
		outText := detachTurn()
		if out.err != nil {
			return PromptResult{Text: outText}, s.classifyErr(out.err)
		}
		s.reportPromptUsage(out.resp.Usage)
		if _, agy := s.adapter.(*AntigravityAdapter); agy && out.resp.StopReason == sdk.StopReasonEndTurn {
			if err := antigravityQuota(outText); err != nil {
				return PromptResult{}, err
			}
		}
		return PromptResult{StopReason: string(out.resp.StopReason), Text: outText}, nil
	case <-ctx.Done():
		outText := detachTurn()
		cancelCtx, cancel := context.WithTimeout(s.sessionCtx, defaultCancelDrain)
		_ = s.Cancel(cancelCtx)
		cancel()

		drainTimer := time.NewTimer(defaultCancelDrain)
		defer drainTimer.Stop()
		select {
		case out := <-resCh:
			if out.err == nil {
				s.reportPromptUsage(out.resp.Usage)
			}
		case <-drainTimer.C:
			// The peer did not settle the cancelled prompt in time. Because ACP
			// session/update notifications carry no turn ID, continuing on the
			// same session risks mixing late chunks into the next turn. Fail
			// closed and tear down the desynchronized session.
			s.turnDesynced.Store(true)
			rpcCancel()
			_ = s.Close()
		case <-s.done:
			rpcCancel()
		}
		return PromptResult{Text: outText}, s.classifyErr(ctx.Err())
	}
}

func (s *ACPSession) reportPromptUsage(usage *sdk.Usage) {
	if s.onUsage == nil || usage == nil {
		return
	}
	s.onUsage(protocol.Usage{Tokens: &protocol.TokenUsage{
		Input: &usage.InputTokens, Output: &usage.OutputTokens, Total: &usage.TotalTokens,
		Reasoning: usage.ThoughtTokens, CacheRead: usage.CachedReadTokens, CacheWrite: usage.CachedWriteTokens,
	}})
}

func (s *ACPSession) setConfigOption(ctx context.Context, configID, value string) ([]ConfigOption, error) {
	resp, err := s.conn.SetSessionConfigOption(ctx, sdk.SetSessionConfigOptionRequest{
		ValueId: &sdk.SetSessionConfigOptionValueId{
			SessionId: s.sessionID,
			ConfigId:  sdk.SessionConfigId(configID),
			Value:     sdk.SessionConfigValueId(value),
		},
	})
	if err != nil {
		return nil, err
	}
	if len(resp.ConfigOptions) == 0 {
		return nil, nil
	}
	return convertConfigOptions(resp.ConfigOptions), nil
}

// SetModel updates the session's active model via ACP SetSessionConfigOption
// matching category "model" or the adapter's ModelConfigID.
func (s *ACPSession) SetModel(ctx context.Context, model string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return nil
	}
	if s.driverName == protocol.AgentOpenCode {
		return s.setOpenCodeOption(ctx, "model", s.adapter.ModelConfigID(), model)
	}
	configID := s.adapter.ModelConfigID()
	if opt, found := s.findConfigOption(string(sdk.SessionConfigOptionCategoryModel), configID); found {
		configID = opt.ID
	}
	opts, err := s.setConfigOption(ctx, configID, model)
	if err != nil {
		return s.classifyErr(err)
	}
	if len(opts) > 0 {
		s.setConfigOptions(opts)
	}
	return nil
}

func (s *ACPSession) selectForegroundModel(ctx context.Context, model string) error {
	if _, _, matches := s.foregroundModelReadback(model); matches {
		return nil
	}
	if err := s.SetModel(ctx, model); err != nil {
		classified := s.classifyErr(err)
		classified.Message = fmt.Sprintf("could not select foreground model %q: %s", model, classified.Message)
		return classified
	}
	return nil
}

func (s *ACPSession) verifyForegroundModel(model string) error {
	selected, effort, matches := s.foregroundModelReadback(model)
	if matches {
		return nil
	}
	if selected == "" {
		return protocol.Errorf(protocol.ErrDriverUnavailable, "driver %q did not report the selected model for requested foreground model %q", s.driverName, model)
	}
	if effort != "" {
		return protocol.Errorf(protocol.ErrDriverUnavailable, "driver %q reported model %q with thinking %q after selecting foreground model %q", s.driverName, selected, effort, model)
	}
	return protocol.Errorf(protocol.ErrDriverUnavailable, "driver %q reported model %q after selecting foreground model %q", s.driverName, selected, model)
}

func (s *ACPSession) foregroundModelReadback(requested string) (model, effort string, matches bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	selected, _ := findConfigOption(s.configOptions, string(sdk.SessionConfigOptionCategoryModel), s.adapter.ModelConfigID())
	if selected.CurrentValue == requested {
		return selected.CurrentValue, "", true
	}
	if _, ok := s.adapter.(*AntigravityAdapter); ok && selected.CurrentValue != "" {
		// Antigravity's CLI can include the reasoning effort in the model ID,
		// while ACP reports the selected model and effort as distinct options.
		thinking, _ := findConfigOption(s.configOptions, string(sdk.SessionConfigOptionCategoryThoughtLevel), s.adapter.ThoughtConfigID())
		return selected.CurrentValue, thinking.CurrentValue,
			thinking.CurrentValue != "" && selected.CurrentValue+"-"+thinking.CurrentValue == requested
	}
	return selected.CurrentValue, "", false
}

// SetThinking updates the session's thought/reasoning level via ACP
// SetSessionConfigOption matching category "thought_level" or the adapter's
// ThoughtConfigID (e.g., `thought_level` for agy, `reasoning_effort` for codex).
//
// If the driver does not advertise a thinking config option, SetThinking emits
// a clear warning (accessible via Warnings() and EventWarning) instead of
// silently ignoring or crashing the session.
func (s *ACPSession) SetThinking(ctx context.Context, level string) error {
	level = strings.TrimSpace(level)
	if level == "" {
		return nil
	}
	if s.driverName == protocol.AgentOpenCode {
		return s.setOpenCodeOption(ctx, "thought_level", s.adapter.ThoughtConfigID(), level)
	}
	opt, found := s.findConfigOption(string(sdk.SessionConfigOptionCategoryThoughtLevel), s.adapter.ThoughtConfigID())
	if !found {
		s.recordWarning(string(s.sessionID), fmt.Sprintf(
			"driver %q does not advertise a thinking config option (expected category %q or id %q); requested thinking=%q will use driver default",
			s.driverName, sdk.SessionConfigOptionCategoryThoughtLevel, s.adapter.ThoughtConfigID(), level,
		))
		return nil
	}

	if len(opt.Choices) > 0 && !choiceSupported(opt.Choices, level) {
		supported := make([]string, len(opt.Choices))
		for i, ch := range opt.Choices {
			supported[i] = ch.Value
		}
		s.recordWarning(string(s.sessionID), fmt.Sprintf(
			"driver %q option %q does not list thinking=%q (supported: %s)",
			s.driverName, opt.ID, level, strings.Join(supported, ", "),
		))
	}

	opts, err := s.setConfigOption(ctx, opt.ID, level)
	if err != nil {
		s.recordWarning(string(s.sessionID), fmt.Sprintf("driver %q rejected thinking=%q on config %q: %v", s.driverName, level, opt.ID, err))
		return s.classifyErr(err)
	}
	if len(opts) > 0 {
		s.setConfigOptions(opts)
	}
	return nil
}

// Cancel cancels any pending permission waits (causing them to respond
// `cancelled` per ACP v1) and sends `session/cancel` to the agent.
func (s *ACPSession) Cancel(ctx context.Context) error {
	s.cancelAllPermissions()
	if s.conn == nil || s.sessionID == "" {
		return nil
	}
	return s.conn.Cancel(ctx, sdk.CancelNotification{SessionId: s.sessionID})
}

// Close shuts down the transport, cancels any pending permission waits, and
// waits briefly for the connection reader goroutine to exit.
func (s *ACPSession) Close() error {
	return s.close(func() {
		timer := time.NewTimer(defaultCloseDoneLimit)
		defer timer.Stop()
		select {
		case <-s.done:
		case <-timer.C:
		}
	})
}

func (s *ACPSession) findConfigOption(category, preferredID string) (ConfigOption, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return findConfigOption(s.configOptions, category, preferredID)
}

func findConfigOption(options []ConfigOption, category, preferredID string) (ConfigOption, bool) {
	for _, opt := range options {
		if category != "" && strings.EqualFold(opt.Category, category) {
			return opt, true
		}
	}
	for _, opt := range options {
		if preferredID != "" && strings.EqualFold(opt.ID, preferredID) {
			return opt, true
		}
	}
	return ConfigOption{}, false
}

func (s *ACPSession) rememberPermissionCall(call NormalizedToolCall) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.permissionCalls == nil {
		s.permissionCalls = make(map[string]NormalizedToolCall)
	}
	s.permissionCalls[call.ToolCallID] = call
}

func (s *ACPSession) lookupPermissionCall(callID string) (NormalizedToolCall, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	call, ok := s.permissionCalls[callID]
	return call, ok
}

// clientBridge implements sdk.Client for a single ACPSession.
type clientBridge struct {
	session *ACPSession
}

func (b *clientBridge) RequestPermission(ctx context.Context, params sdk.RequestPermissionRequest) (sdk.RequestPermissionResponse, error) {
	s := b.session
	norm := s.adapter.NormalizeToolCall(params.ToolCall)
	if s.driverName == protocol.AgentOpenCode || s.driverName == protocol.AgentClaude {
		if !s.workerReady.Load() || s.sessionCtx.Err() != nil || params.SessionId != s.sessionID {
			return selectPermissionResponse(params.Options, PermissionResolution{Outcome: PermissionRejectOnce}), nil
		}
		if s.driverName == protocol.AgentOpenCode {
			norm = s.normalizeOpenCodePermission(params.ToolCall, norm)
		}
	}
	if _, isCodex := s.adapter.(*CodexAdapter); isCodex && string(params.Meta[codexMCPApprovalMarker]) == "true" {
		call, ok := normalizeCodexMCPCall(norm)
		if !ok {
			call, ok = s.lookupPermissionCall(string(params.ToolCall.ToolCallId))
		}
		if !ok || params.SessionId != s.sessionID {
			go s.recordWarning(string(s.sessionID), "Codex ACP approval cancelled because the request lacks a matching MCP tool identity.")
			return selectPermissionResponse(params.Options, PermissionResolution{Outcome: PermissionCancelled}), nil
		}
		norm = call
	}

	opts := make([]PermissionOptionView, len(params.Options))
	for i, o := range params.Options {
		opts[i] = PermissionOptionView{OptionID: string(o.OptionId), Kind: string(o.Kind), Name: o.Name}
	}

	prompt := PermissionPrompt{
		SessionID:  string(params.SessionId),
		ToolCallID: string(params.ToolCall.ToolCallId),
		Driver:     s.driverName,
		Normalized: norm,
		Options:    opts,
		Raw:        params,
	}

	if s.onPermission == nil {
		// Safe fail-closed default when no permission handler is wired.
		return selectPermissionResponse(params.Options, PermissionResolution{Outcome: PermissionRejectOnce}), nil
	}

	permCtx, release := s.withPermCancel(ctx, fmt.Sprintf("%s:%d", prompt.ToolCallID, s.permSeq.Add(1)))
	defer release()

	res, err := s.onPermission(permCtx, prompt)
	if err != nil {
		if errors.Is(err, context.Canceled) || permCtx.Err() != nil {
			return sdk.RequestPermissionResponse{Outcome: sdk.NewRequestPermissionOutcomeCancelled()}, nil
		}
		// Non-cancellation error fails closed (reject once).
		return selectPermissionResponse(params.Options, PermissionResolution{Outcome: PermissionRejectOnce}), nil
	}
	response := selectPermissionResponse(params.Options, res)
	reason := res.Reason
	if response.Outcome.Cancelled != nil && reason == "" && res.Outcome == PermissionAllowOnce {
		reason = "Permission cancelled because the driver did not offer a one-time allow option."
	}
	if reason != "" {
		// Reporting may touch persistent activity state; the wire response must not wait on it.
		go s.recordWarning(string(s.sessionID), reason)
	}
	return response, nil
}

func (b *clientBridge) SessionUpdate(_ context.Context, params sdk.SessionNotification) error {
	s := b.session
	u := params.Update
	event := Event{SessionID: string(params.SessionId), Timestamp: time.Now().UTC()}

	switch {
	case u.AgentMessageChunk != nil:
		text := contentBlockText(u.AgentMessageChunk.Content)
		if text != "" {
			s.mu.Lock()
			if s.turnBuf != nil {
				s.turnBuf.WriteString(text)
			}
			s.mu.Unlock()
		}
		event.Type, event.Text = EventMessageChunk, text

	case u.AgentThoughtChunk != nil:
		event.Type, event.Text = EventThoughtChunk, contentBlockText(u.AgentThoughtChunk.Content)

	case u.ToolCall != nil:
		norm := s.adapter.NormalizeToolCall(sdk.ToolCallUpdate{
			ToolCallId: u.ToolCall.ToolCallId,
			Name:       sdk.PatchFromPtr(u.ToolCall.Name),
			Kind:       sdk.PatchSet(u.ToolCall.Kind),
			Title:      sdk.PatchSet(u.ToolCall.Title),
			RawInput:   sdk.PatchSet(u.ToolCall.RawInput),
			Locations:  sdk.PatchSet(u.ToolCall.Locations),
		})
		if _, isCodex := s.adapter.(*CodexAdapter); isCodex && params.SessionId == s.sessionID {
			if call, ok := normalizeCodexMCPCall(norm); ok {
				norm = call
				s.rememberPermissionCall(call)
			}
		}
		event.Type, event.ToolCall, event.ToolStatus, event.RawOutput = EventToolCall, &norm, string(u.ToolCall.Status), u.ToolCall.RawOutput

	case u.ToolCallUpdate != nil:
		norm := s.adapter.NormalizeToolCall(sdk.ToolCallUpdate{
			ToolCallId: u.ToolCallUpdate.ToolCallId,
			Name:       u.ToolCallUpdate.Name,
			Kind:       u.ToolCallUpdate.Kind,
			Title:      u.ToolCallUpdate.Title,
			RawInput:   u.ToolCallUpdate.RawInput,
			Locations:  u.ToolCallUpdate.Locations,
		})
		st, _ := u.ToolCallUpdate.Status.Value()
		status := string(st)
		if st == sdk.ToolCallStatusCompleted || st == sdk.ToolCallStatusFailed {
			s.mu.Lock()
			delete(s.permissionCalls, string(u.ToolCallUpdate.ToolCallId))
			s.mu.Unlock()
		}
		rawOut, _ := u.ToolCallUpdate.RawOutput.Value()
		event.Type, event.ToolCall, event.ToolStatus, event.RawOutput = EventToolCallUpdate, &norm, status, rawOut

	case u.ConfigOptionUpdate != nil:
		opts := convertConfigOptions(u.ConfigOptionUpdate.ConfigOptions)
		s.setConfigOptions(opts)
		event.Type, event.ConfigOptions = EventConfigUpdate, opts

	case u.CurrentModeUpdate != nil:
		event.Type, event.ModeID = EventModeUpdate, string(u.CurrentModeUpdate.CurrentModeId)
	case u.UsageUpdate != nil:
		s.mu.RLock()
		active := s.turnBuf != nil && params.SessionId == s.sessionID
		s.mu.RUnlock()
		if active && s.onUsage != nil {
			s.onUsage(protocol.Usage{Context: &protocol.ContextUsage{Used: u.UsageUpdate.Used, Size: u.UsageUpdate.Size}})
		}
		return nil
	default:
		return nil
	}
	if s.driverName == protocol.AgentOpenCode && event.ToolCall != nil && s.workerReady.Load() && params.SessionId == s.sessionID {
		s.rememberOpenCodeTarget(*event.ToolCall, event.ToolStatus)
	}
	s.emit(event)
	return nil
}

func (b *clientBridge) CompleteElicitation(context.Context, sdk.CompleteElicitationNotification) error {
	return nil
}
func (b *clientBridge) CreateElicitation(context.Context, sdk.CreateElicitationRequest) (sdk.CreateElicitationResponse, error) {
	return sdk.CreateElicitationResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodElicitationCreate)
}
func (b *clientBridge) ReadTextFile(context.Context, sdk.ReadTextFileRequest) (sdk.ReadTextFileResponse, error) {
	return sdk.ReadTextFileResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodFsReadTextFile)
}
func (b *clientBridge) WriteTextFile(context.Context, sdk.WriteTextFileRequest) (sdk.WriteTextFileResponse, error) {
	return sdk.WriteTextFileResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodFsWriteTextFile)
}
func (b *clientBridge) CreateTerminal(context.Context, sdk.CreateTerminalRequest) (sdk.CreateTerminalResponse, error) {
	return sdk.CreateTerminalResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodTerminalCreate)
}
func (b *clientBridge) KillTerminal(context.Context, sdk.KillTerminalRequest) (sdk.KillTerminalResponse, error) {
	return sdk.KillTerminalResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodTerminalKill)
}
func (b *clientBridge) TerminalOutput(context.Context, sdk.TerminalOutputRequest) (sdk.TerminalOutputResponse, error) {
	return sdk.TerminalOutputResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodTerminalOutput)
}
func (b *clientBridge) ReleaseTerminal(context.Context, sdk.ReleaseTerminalRequest) (sdk.ReleaseTerminalResponse, error) {
	return sdk.ReleaseTerminalResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodTerminalRelease)
}
func (b *clientBridge) WaitForTerminalExit(context.Context, sdk.WaitForTerminalExitRequest) (sdk.WaitForTerminalExitResponse, error) {
	return sdk.WaitForTerminalExitResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodTerminalWaitForExit)
}

func selectPermissionResponse(options []sdk.PermissionOption, res PermissionResolution) sdk.RequestPermissionResponse {
	if res.Outcome == PermissionCancelled {
		return sdk.RequestPermissionResponse{Outcome: sdk.NewRequestPermissionOutcomeCancelled()}
	}
	if strings.TrimSpace(res.OptionID) != "" {
		return sdk.RequestPermissionResponse{Outcome: sdk.NewRequestPermissionOutcomeSelected(sdk.PermissionOptionId(res.OptionID))}
	}

	var preferredKinds []sdk.PermissionOptionKind
	switch res.Outcome {
	case PermissionAllowOnce:
		preferredKinds = []sdk.PermissionOptionKind{sdk.PermissionOptionKindAllowOnce}
	case PermissionAllowAlways:
		preferredKinds = []sdk.PermissionOptionKind{sdk.PermissionOptionKindAllowAlways, sdk.PermissionOptionKindAllowOnce}
	case PermissionRejectAlways:
		preferredKinds = []sdk.PermissionOptionKind{sdk.PermissionOptionKindRejectAlways, sdk.PermissionOptionKindRejectOnce}
	case PermissionRejectOnce, "":
		preferredKinds = []sdk.PermissionOptionKind{sdk.PermissionOptionKindRejectOnce, sdk.PermissionOptionKindRejectAlways}
	}

	for _, want := range preferredKinds {
		for _, o := range options {
			if o.Kind == want {
				return sdk.RequestPermissionResponse{Outcome: sdk.NewRequestPermissionOutcomeSelected(o.OptionId)}
			}
		}
	}
	// If the server offered no matching option, cancel rather than guessing allow.
	return sdk.RequestPermissionResponse{Outcome: sdk.NewRequestPermissionOutcomeCancelled()}
}

func buildMCPServers(configs []MCPServerConfig) []sdk.McpServer {
	out := make([]sdk.McpServer, 0, len(configs))
	for _, cfg := range configs {
		args := cfg.Args
		if args == nil {
			args = []string{}
		}
		env := make([]sdk.EnvVariable, 0, len(cfg.Env))
		for k, v := range cfg.Env {
			env = append(env, sdk.EnvVariable{Name: k, Value: v})
		}
		out = append(out, sdk.McpServer{
			Stdio: &sdk.McpServerStdio{Name: cfg.Name, Command: cfg.Command, Args: args, Env: env},
		})
	}
	return out
}

func convertConfigOptions(raw []sdk.SessionConfigOption) []ConfigOption {
	out := make([]ConfigOption, 0, len(raw))
	for _, item := range raw {
		switch {
		case item.Select != nil:
			sel := item.Select
			opt := ConfigOption{ID: string(sel.Id), Name: sel.Name, CurrentValue: string(sel.CurrentValue)}
			if sel.Category != nil {
				opt.Category = string(*sel.Category)
			}
			appendChoices := func(group string, list []sdk.SessionConfigSelectOption) {
				for _, ch := range list {
					c := ConfigChoice{Value: string(ch.Value), Name: ch.Name, Group: group}
					if ch.Description != nil {
						c.Description = *ch.Description
					}
					opt.Choices = append(opt.Choices, c)
				}
			}
			if sel.Options.Ungrouped != nil {
				appendChoices("", *sel.Options.Ungrouped)
			}
			if sel.Options.Grouped != nil {
				for _, grp := range *sel.Options.Grouped {
					appendChoices(grp.Name, grp.Options)
				}
			}
			out = append(out, opt)
		case item.Boolean != nil:
			b := item.Boolean
			opt := ConfigOption{ID: string(b.Id), Name: b.Name, CurrentValue: strconv.FormatBool(b.CurrentValue)}
			if b.Category != nil {
				opt.Category = string(*b.Category)
			}
			out = append(out, opt)
		}
	}
	return out
}

func choiceSupported(choices []ConfigChoice, value string) bool {
	return slices.ContainsFunc(choices, func(ch ConfigChoice) bool { return ch.Value == value })
}

func contentBlockText(cb sdk.ContentBlock) string {
	if cb.Text != nil {
		return cb.Text.Text
	}
	return ""
}

// processTransport spawns an ACP or RPC server binary in its own process group
// over dedicated OS pipes with bounded stderr capture and deadlock-free cleanup.
type processTransport struct {
	cmd          *exec.Cmd
	stdin        *os.File
	stdout       *os.File
	stderr       *os.File
	stderrBuf    *boundedBuffer
	waitDone     chan struct{}
	stderrDone   chan struct{}
	closeOnce    sync.Once
	graceTimeout time.Duration
	termTimeout  time.Duration
	exitReapTerm time.Duration
	killWait     time.Duration
	stderrDrain  time.Duration
}

func startProcessTransport(cmdSpec CommandSpec, cwd string, extraEnv map[string]string) (*processTransport, error) {
	cmd := exec.Command(cmdSpec.Binary, cmdSpec.Args...)
	cmd.Dir = cwd
	configureProcessGroup(cmd)
	env := os.Environ()
	for _, m := range []map[string]string{cmdSpec.Env, extraEnv} {
		for k, v := range m {
			env = append(env, k+"="+v)
		}
	}
	cmd.Env = env

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		return nil, err
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return nil, err
	}

	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW

	if err := cmd.Start(); err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
		return nil, err
	}

	// Close child-side pipe descriptors immediately in the parent so EOF is
	// controlled exclusively by child/process-group lifetime.
	_ = stdinR.Close()
	_ = stdoutW.Close()
	_ = stderrW.Close()

	stderrBuf := &boundedBuffer{max: maxStderrBytes}
	pt := &processTransport{
		cmd:          cmd,
		stdin:        stdinW,
		stdout:       stdoutR,
		stderr:       stderrR,
		stderrBuf:    stderrBuf,
		waitDone:     make(chan struct{}),
		stderrDone:   make(chan struct{}),
		graceTimeout: defaultGraceTimeout,
		termTimeout:  defaultTermTimeout,
		exitReapTerm: defaultExitReapTerm,
		killWait:     defaultKillWait,
		stderrDrain:  defaultStderrDrain,
	}
	go func() {
		defer close(pt.stderrDone)
		_, _ = io.Copy(stderrBuf, stderrR)
		_ = stderrR.Close()
	}()
	exitReapTerm := pt.exitReapTerm
	killWait := pt.killWait
	go func() {
		_ = cmd.Wait()
		close(pt.waitDone)
		// If the direct child exited while leaving descendants in its process
		// group (which may still hold inherited stdout/stderr pipe write FDs),
		// reap the process group so readers receive EOF promptly without
		// truncating buffered output from the exited child.
		if cmd.Process != nil && processGroupAlive(cmd.Process.Pid) {
			reapProcessGroup(cmd.Process, exitReapTerm, killWait)
		}
	}()
	return pt, nil
}

func (p *processTransport) Stdin() io.WriteCloser { return p.stdin }
func (p *processTransport) Stdout() io.ReadCloser { return p.stdout }
func (p *processTransport) Stderr() string        { return p.stderrBuf.String() }

func waitSignal(done <-chan struct{}, limit time.Duration) bool {
	if limit <= 0 {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

func waitProcessGroupGone(pid int, limit time.Duration) bool {
	if !processGroupAlive(pid) {
		return true
	}
	if limit <= 0 {
		return false
	}
	deadline := time.Now().Add(limit)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if !processGroupAlive(pid) {
			return true
		}
		if !time.Now().Before(deadline) {
			return !processGroupAlive(pid)
		}
		<-ticker.C
	}
}

func reapProcessGroup(proc *os.Process, termLimit, killLimit time.Duration) {
	if proc == nil || proc.Pid <= 0 || !processGroupAlive(proc.Pid) {
		return
	}
	_ = signalProcessGroup(proc, syscall.SIGTERM)
	if waitProcessGroupGone(proc.Pid, termLimit) {
		return
	}
	_ = killProcessGroup(proc)
	_ = waitProcessGroupGone(proc.Pid, killLimit)
}

func (p *processTransport) Close() error {
	p.closeOnce.Do(func() {
		_ = p.stdin.Close()
		var termSentAt time.Time
		if !waitSignal(p.waitDone, p.graceTimeout) && p.cmd.Process != nil {
			termSentAt = time.Now()
			_ = signalProcessGroup(p.cmd.Process, syscall.SIGTERM)
			if !waitSignal(p.waitDone, p.termTimeout) {
				_ = killProcessGroup(p.cmd.Process)
				_ = waitSignal(p.waitDone, p.killWait)
			}
		}

		// waitDone only proves the direct child exited; grandchildren in the
		// same process group (including those ignoring SIGTERM) may still be
		// alive. Verify the entire process group is gone before returning.
		if p.cmd.Process != nil && processGroupAlive(p.cmd.Process.Pid) {
			rem := p.termTimeout
			if !termSentAt.IsZero() {
				rem -= time.Since(termSentAt)
				if rem < 0 {
					rem = 0
				}
			}
			reapProcessGroup(p.cmd.Process, rem, p.killWait)
		}

		// Always close local read ends so stderr/stdout reader goroutines
		// unblock promptly even if a detached descendant inherited the FDs.
		if !waitSignal(p.stderrDone, p.stderrDrain) {
			_ = p.stderr.Close()
			_ = waitSignal(p.stderrDone, p.killWait)
		}
		_ = p.stdout.Close()
	})
	return nil
}

type boundedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if excess := b.buf.Len() + len(p) - b.max; excess > 0 {
		if excess >= b.buf.Len() {
			b.buf.Reset()
		} else {
			b.buf.Next(excess)
		}
		if len(p) > b.max {
			p = p[len(p)-b.max:]
		}
	}
	_, _ = b.buf.Write(p)
	return n, nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
