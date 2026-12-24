package acp_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stillpluto/swarx/internal/acp"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/tests/fakeacp"
)

func TestOpenCodeRebuildsOnlyMissingStartupBindings(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		missingMode, missingTools, permanent bool
	}{
		{name: "mode", missingMode: true},
		{name: "tools", missingTools: true},
		{name: "mode still missing", missingMode: true, permanent: true},
		{name: "tools still missing", missingTools: true, permanent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var modes, bindings []string
			turns := make(chan string, 2)
			driver := acp.NewOpenCodeDriver(acp.WithTransportFactory(func(_ context.Context, spec acp.SessionSpec) (acp.Transport, error) {
				modes = append(modes, spec.Mode)
				bindings = append(bindings, spec.ScopedMCPServer)
				drop := len(modes) == 1 || tc.permanent
				mode := spec.Mode
				if drop && tc.missingMode {
					mode = ""
				}
				if !drop || !tc.missingTools {
					if err := os.Mkdir(spec.MCPServers[0].Env[protocol.EnvWorkerToolsReady], 0700); err != nil {
						return nil, err
					}
				}
				return fakeacp.NewPipeTransport(fakeacp.NewServer(fakeacp.Config{
					Dialect: fakeacp.DialectOpenCode, OpenCodeMode: mode,
					OnTurn: func(_ context.Context, turn *fakeacp.TurnContext) (sdk.PromptResponse, error) {
						turns <- turn.Config["mode"]
						return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
					},
				})), nil
			}))
			spec := acp.SessionSpec{WorkerID: "w", Cwd: t.TempDir(), ScopedMCPServer: "swarx",
				MCPServers: []acp.MCPServerConfig{{Name: "swarx", Command: "swarx", Env: map[string]string{}}}}
			sess, err := driver.Open(t.Context(), spec)
			if len(modes) != 2 || modes[0] == modes[1] || bindings[0] == bindings[1] || len(turns) != 0 || len(spec.MCPServers[0].Env) != 0 {
				t.Fatalf("expected two private startup attempts and no prompt, got %d attempts, %d turns", len(modes), len(turns))
			}
			if tc.permanent {
				if sess != nil || !protocol.IsCode(err, protocol.ErrDriverUnavailable) {
					t.Fatalf("worker ran without its binding: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()
			if _, err := sess.Prompt(t.Context(), "Review once"); err != nil {
				t.Fatal(err)
			}
			if len(turns) != 1 || <-turns != modes[1] {
				t.Fatal("expected exactly one turn with the second protected mode")
			}
		})
	}
}

func TestOpenCodeWorkerSelectsAdvertisedConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, model, thinking, wantModel, wantThinking string
		ignoreModel, ignoreMode                        bool
		wantError                                      protocol.ErrorCode
	}{
		{name: "inherit defaults", wantModel: "opencode/fixture-default", wantThinking: "minimal"},
		{name: "effort only", thinking: "high", wantModel: "opencode/fixture-default", wantThinking: "high"},
		{name: "select model and effort", model: fakeacp.OpenCodeFixtureModel, thinking: "high", wantModel: fakeacp.OpenCodeFixtureModel, wantThinking: "high"},
		{name: "model without effort", model: "openrouter/org/fixture-no-effort", wantModel: "openrouter/org/fixture-no-effort"},
		{name: "unadvertised model", model: "opencode/not-found", wantError: protocol.ErrInvalidArgument},
		{name: "effort unavailable after changing model", model: "openrouter/org/fixture-no-effort", thinking: "high", wantError: protocol.ErrInvalidArgument},
		{name: "driver returns different model", model: fakeacp.OpenCodeFixtureModel, ignoreModel: true, wantError: protocol.ErrDriverUnavailable},
		{name: "driver keeps unprotected mode", ignoreMode: true, wantError: protocol.ErrDriverUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			turns := make(chan map[string]string, 1)
			env := map[string]string{"OPENCODE_CONFIG_CONTENT": `{"agent":{"custom":{"mode":"primary"},"compaction":{"model":"other/small","temperature":0.3}},"model":"opencode/fixture-default","small_model":"other/small"}`}
			var openedSpec acp.SessionSpec
			driver := acp.NewOpenCodeDriver(acp.WithTransportFactory(func(_ context.Context, spec acp.SessionSpec) (acp.Transport, error) {
				openedSpec = spec
				return fakeacp.NewPipeTransport(fakeacp.NewServer(fakeacp.Config{
					Dialect: fakeacp.DialectOpenCode, OpenCodeMode: spec.Mode,
					IgnoreModelChanges: tc.ignoreModel, IgnoreModeChanges: tc.ignoreMode,
					OnTurn: func(_ context.Context, turn *fakeacp.TurnContext) (sdk.PromptResponse, error) {
						turns <- turn.Config
						return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
					},
				})), nil
			}))
			sess, err := driver.Open(ctx, acp.SessionSpec{
				WorkerID: "worker", Cwd: t.TempDir(), Model: tc.model, Thinking: tc.thinking,
				VerifySelection: true, Env: env,
			})
			if tc.wantError != "" {
				if !protocol.IsCode(err, tc.wantError) || sess != nil || len(turns) != 0 {
					t.Fatalf("expected %s before prompting, got session %t with error %v", tc.wantError, sess != nil, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()
			var config struct {
				Model      string
				SmallModel string `json:"small_model"`
				Agent      map[string]struct {
					Model, Mode string
					Temperature float64
					Permission  map[string]string
				}
			}
			if err := json.Unmarshal([]byte(openedSpec.Env["OPENCODE_CONFIG_CONTENT"]), &config); err != nil {
				t.Fatal("cannot parse injected OpenCode configuration")
			}
			if config.Model != "opencode/fixture-default" || config.Agent["custom"].Mode != "primary" || config.Agent["compaction"].Temperature != 0.3 || config.Agent[openedSpec.Mode].Permission["*"] != "" || config.Agent[openedSpec.Mode].Permission["task"] != "deny" {
				t.Fatal("worker permission mode or caller configuration was lost")
			}
			if tc.model == "" {
				if config.SmallModel != "other/small" || config.Agent["compaction"].Model != "other/small" || config.Agent["title"].Model != "" {
					t.Fatal("a worker without an explicit model lost the provider defaults")
				}
			} else if config.SmallModel != tc.model || config.Agent["title"].Model != tc.model || config.Agent["compaction"].Model != tc.model || config.Agent["summary"].Model != tc.model {
				t.Fatal("an auxiliary request could use a different provider")
			}
			if _, err := sess.Prompt(ctx, "Inspect the fixture"); err != nil {
				t.Fatal(err)
			}
			turn := <-turns
			if turn["mode"] != openedSpec.Mode || turn["model"] != tc.wantModel {
				t.Fatalf("prompt ran with different mode or model: mode=%s, model=%s", turn["mode"], turn["model"])
			}
			var effort, selectedGroup string
			for _, opt := range sess.ConfigOptions() {
				if opt.ID == "effort" {
					effort = opt.CurrentValue
				}
				if opt.ID == "model" {
					for _, ch := range opt.Choices {
						if ch.Value == tc.wantModel {
							selectedGroup = ch.Group
						}
					}
				}
			}
			if effort != tc.wantThinking || selectedGroup == "" {
				t.Fatalf("effort=%q (want %q) for model group %q", effort, tc.wantThinking, selectedGroup)
			}
		})
	}
}

func TestOpenCodeCancelReleasesPendingPermissionAndTransport(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	permissionStarted := make(chan struct{})
	permissionCancelled := make(chan struct{})
	turnDone := make(chan struct{})
	var server *fakeacp.Server
	driver := acp.NewOpenCodeDriver(acp.WithTransportFactory(func(_ context.Context, spec acp.SessionSpec) (acp.Transport, error) {
		server = fakeacp.NewServer(fakeacp.Config{
			Dialect: fakeacp.DialectOpenCode, OpenCodeMode: spec.Mode,
			OnSteer: func(context.Context, sdk.PromptRequest) (string, error) {
				return "injected", nil
			},
			OnTurn: func(ctx context.Context, turn *fakeacp.TurnContext) (sdk.PromptResponse, error) {
				defer close(turnDone)
				_, _ = turn.RequestPermission(ctx, "pending", "", sdk.ToolKindOther, "external_tool", map[string]string{})
				<-ctx.Done()
				return sdk.PromptResponse{StopReason: sdk.StopReasonCancelled}, nil
			},
		})
		return fakeacp.NewPipeTransport(server), nil
	}))
	sess, err := driver.Open(ctx, acp.SessionSpec{
		WorkerID: "worker", Cwd: t.TempDir(), Env: map[string]string{"OPENCODE_CONFIG_CONTENT": "{}"},
		OnPermission: func(ctx context.Context, _ acp.PermissionPrompt) (acp.PermissionResolution, error) {
			close(permissionStarted)
			<-ctx.Done()
			close(permissionCancelled)
			return acp.PermissionResolution{}, ctx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	type turnResult struct {
		stop string
		err  error
	}
	promptResult := make(chan turnResult, 1)
	go func() {
		res, err := sess.Prompt(ctx, "Inspect the fixture")
		promptResult <- turnResult{res.StopReason, err}
	}()
	select {
	case <-permissionStarted:
	case <-ctx.Done():
		t.Fatal("worker did not reach pending permission")
	}
	if _, err := acp.Steer(ctx, sess, " /reset"); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("steering bypassed the OpenCode prompt guard: %v", err)
	}
	if ok, err := acp.Steer(ctx, sess, "Check empty input too"); err != nil || !ok {
		t.Fatalf("steering during permission request: %v, %v", ok, err)
	}
	if err := sess.Cancel(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-promptResult:
		if result.stop != "cancelled" || result.err != nil {
			t.Fatalf("prompt cancel: %+v", result)
		}
	case <-ctx.Done():
		t.Fatal("worker prompt did not terminate")
	}
	for name, done := range map[string]<-chan struct{}{"permission": permissionCancelled, "fake turn": turnDone} {
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatalf("%s did not terminate", name)
		}
	}
	if !server.HasActiveSession(sess.NativeSessionID()) {
		t.Fatal("cancel ended the session before close")
	}
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}
	if server.HasActiveSession(sess.NativeSessionID()) {
		t.Fatal("transport closed with an active MCP binding")
	}
	select {
	case <-sess.Done():
	case <-ctx.Done():
		t.Fatal("worker transport did not close")
	}
}

func TestOpenCodeFailureKeepsCategoryWithoutDriverOutput(t *testing.T) {
	const marker = "fixture-private-value"
	for _, tc := range []struct {
		name      string
		msg       string
		wantCode  protocol.ErrorCode
		wantRetry bool
		wantText  string
	}{
		{"quota", "rate limit " + marker, protocol.ErrQuotaExhausted, true, "quota exhausted"},
		{"quota_429", "HTTP error 429 " + marker, protocol.ErrQuotaExhausted, true, "quota exhausted"},
		{"region", "AI.Error.Authentication: RegionError: This model is not available in your country " + marker, protocol.ErrForbidden, false, "unavailable in current region"},
		{"context", "context_length_exceeded " + marker, protocol.ErrDriverUnavailable, false, "context window exceeded"},
		{"model", "model_not_found " + marker, protocol.ErrInvalidArgument, false, "model unavailable"},
		{"auth", "401 unauthorized " + marker, protocol.ErrUnauthorized, false, "authentication required"},
		{"transient", "502 Bad Gateway " + marker, protocol.ErrDriverUnavailable, true, "upstream request failed or timed out"},
		{"rpc_hint", "unexpected ECONNREFUSED " + marker, protocol.ErrDriverUnavailable, true, "upstream request failed or timed out"},
		{"rpc_code_hint", "APIError " + marker, protocol.ErrDriverUnavailable, true, "APIError"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := acp.ClassifyError(protocol.AgentOpenCode, &sdk.RequestError{
				Code: -32603, Message: tc.msg, Data: json.RawMessage(`{"value":"` + marker + `"}`),
			}, marker)
			wire, marshalErr := json.Marshal(err)
			if marshalErr != nil || err.Code != tc.wantCode || err.Retryable != tc.wantRetry || err.Details["rpc_code"] != -32603 {
				t.Fatalf("unexpected classification: %+v (%v)", err, marshalErr)
			}
			if !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("expected %q in %q", tc.wantText, err.Error())
			}
			if strings.Contains(string(wire), marker) || strings.Contains(err.Error(), marker) {
				t.Fatal("OpenCode error exposed raw driver diagnostics")
			}
		})
	}
}

func TestOpenCodeDirectoryServiceKeepsProxyExceptions(t *testing.T) {
	t.Setenv("NO_PROXY", "corp.example")
	t.Setenv("no_proxy", "")
	for _, worker := range []string{"", "worker"} {
		t.Run("worker="+worker, func(t *testing.T) {
			input := map[string]string{"no_proxy": "docs.example", "HTTP_PROXY": "http://proxy.invalid:9876"}
			if worker == "" {
				delete(input, "no_proxy")
			}
			var got map[string]string
			driver := acp.NewOpenCodeDriver(acp.WithTransportFactory(func(_ context.Context, s acp.SessionSpec) (acp.Transport, error) {
				got = s.Env
				return fakeacp.NewPipeTransport(fakeacp.NewServer(fakeacp.Config{Dialect: fakeacp.DialectOpenCode, OpenCodeMode: s.Mode})), nil
			}))
			sess, err := driver.Open(t.Context(), acp.SessionSpec{Cwd: t.TempDir(), WorkerID: worker, Env: input})
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()
			if got["NO_PROXY"] != "corp.example,127.0.0.1" || got["HTTP_PROXY"] != input["HTTP_PROXY"] || input["NO_PROXY"] != "" {
				t.Fatal("lost proxy or modified caller environment")
			}
			if (worker == "" && got["no_proxy"] != "") || (worker != "" && got["no_proxy"] != "docs.example,127.0.0.1") {
				t.Fatal("lowercase exclusions displaced inherited settings")
			}
		})
	}
}
