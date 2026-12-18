package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/stillpluto/swarx/internal/acp"
	"github.com/stillpluto/swarx/internal/profile"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/swarm"
	"github.com/stillpluto/swarx/internal/testutil"
	"github.com/stillpluto/swarx/tests/fakeacp"
)

type mcpApprovalCase struct {
	server, tool, want string
}

var codexPermOptions = []sdk.PermissionOption{
	{OptionId: "allow_once", Kind: sdk.PermissionOptionKindAllowOnce, Name: "Allow once"},
	{OptionId: "reject_once", Kind: sdk.PermissionOptionKindRejectOnce, Name: "Reject once"},
}

func requestCodexMCPApprovals(ctx context.Context, turn *fakeacp.TurnContext, cases []mcpApprovalCase) error {
	for _, tc := range cases {
		id := sdk.ToolCallId(tc.server + "." + tc.tool)
		raw, err := json.Marshal(map[string]any{"server": tc.server, "tool": tc.tool, "arguments": map[string]any{}})
		if err != nil {
			return err
		}
		if err := turn.Conn.SessionUpdate(ctx, sdk.SessionNotification{
			SessionId: turn.SessionID,
			Update: sdk.SessionUpdate{ToolCall: &sdk.SessionUpdateToolCall{
				ToolCallId: id, Title: "mcp." + tc.server + "." + tc.tool, Kind: sdk.ToolKindExecute,
				Status: sdk.ToolCallStatusInProgress, RawInput: raw,
			}},
		}); err != nil {
			return err
		}
		res, err := turn.Conn.RequestPermission(ctx, sdk.RequestPermissionRequest{
			SessionId: turn.SessionID, Options: codexPermOptions, Meta: sdk.Meta{"is_mcp_tool_approval": json.RawMessage("true")},
			ToolCall: sdk.ToolCallUpdate{ToolCallId: id, Kind: sdk.PatchSet(sdk.ToolKindExecute)},
		})
		if err != nil || res.Outcome.Selected == nil || string(res.Outcome.Selected.OptionId) != tc.want {
			return fmt.Errorf("%s.%s permission = %+v (%v), want %s", tc.server, tc.tool, res.Outcome, err, tc.want)
		}
	}
	return nil
}

func requestCodexSandboxPermission(ctx context.Context, turn *fakeacp.TurnContext, want string) error {
	res, err := turn.Conn.RequestPermission(ctx, sdk.RequestPermissionRequest{
		SessionId: turn.SessionID, Options: codexPermOptions,
		ToolCall: sdk.ToolCallUpdate{
			ToolCallId: "additional", Name: sdk.PatchSet("request_permissions"), Kind: sdk.PatchSet(sdk.ToolKindOther),
			RawInput: sdk.PatchSet(json.RawMessage(`{"permissions":{"network":{"enabled":true}}}`)),
		},
	})
	if err != nil || res.Outcome.Selected == nil || string(res.Outcome.Selected.OptionId) != want {
		return fmt.Errorf("sandbox permission = %+v (%v), want %s", res.Outcome, err, want)
	}
	return nil
}

func TestCodexApprovalPreservesReadOnlyMode(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	driver := acp.NewACPDriver(acp.NewCodexAdapter(acp.CodexOptions{}),
		acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
			return fakeacp.NewPipeTransport(fakeacp.NewServer(fakeacp.Config{
				Dialect: fakeacp.DialectCodex, InitialMode: "read-only",
				OnTurn: func(_ context.Context, turn *fakeacp.TurnContext) (sdk.PromptResponse, error) {
					if mode := turn.Config["mode"]; mode != "read-only" {
						return sdk.PromptResponse{}, fmt.Errorf("worker prompt mode = %q, want read-only", mode)
					}
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
				},
			})), nil
		}),
	)
	sess, err := driver.Open(ctx, acp.SessionSpec{
		Cwd: t.TempDir(),
		OnPermission: func(context.Context, acp.PermissionPrompt) (acp.PermissionResolution, error) {
			return acp.PermissionResolution{Outcome: acp.PermissionCancelled}, nil
		},
	})
	testutil.NoError(t, err)
	defer sess.Close()
	_, err = sess.Prompt(ctx, "Verify active session mode")
	testutil.NoError(t, err)
}

func TestACPCodexPermissionsRespondImmediately(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reg := acp.NewRegistry()
	testutil.NoError(t, reg.Register(acp.NewACPDriver(acp.NewCodexAdapter(acp.CodexOptions{}),
		acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
			return fakeacp.NewPipeTransport(fakeacp.NewServer(fakeacp.Config{
				Dialect: fakeacp.DialectCodex, InitialMode: "agent",
				OnTurn: func(ctx context.Context, turn *fakeacp.TurnContext) (sdk.PromptResponse, error) {
					if mode := turn.Config["mode"]; mode != "workspace-write" {
						return sdk.PromptResponse{}, fmt.Errorf("worker prompt mode = %q, want workspace-write", mode)
					}
					if err := requestCodexMCPApprovals(ctx, turn, []mcpApprovalCase{
						{"swarx", "worker_read_board", "allow_once"},
						{"swarx", "worker_submit", "allow_once"},
						{"swarx", "worker_verdict", "allow_once"},
						{"swarx", "worker_diff", "allow_once"},
						{"other", "read_snapshot", "allow_once"},
						{"swarx", "swarm_manage", "reject_once"},
					}); err != nil {
						return sdk.PromptResponse{}, err
					}
					if err := requestCodexSandboxPermission(ctx, turn, "reject_once"); err != nil {
						return sdk.PromptResponse{}, err
					}
					for _, item := range []struct {
						command []string
						want    string
					}{
						{[]string{"git", "status"}, "allow_once"},
						{[]string{"git", "push", "--force"}, "reject_once"},
						{[]string{"rm", "-rf", "/"}, "reject_once"},
					} {
						res, err := turn.RequestPermission(ctx, "cmd:"+item.want, "shell", sdk.ToolKindExecute, "", map[string]any{"command": item.command})
						if err != nil || res.Outcome.Selected == nil || string(res.Outcome.Selected.OptionId) != item.want {
							return sdk.PromptResponse{}, fmt.Errorf("command permission = %+v (%v), want %s", res.Outcome, err, item.want)
						}
					}
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
				},
			})), nil
		}),
	)))
	rt := newACPRuntime(acp.NewClientPool(reg), "", "")
	session, err := rt.OpenSession(ctx, swarm.SessionConfig{
		WorkerID: "codex", TaskID: "task", Cwd: t.TempDir(), Profile: profile.Profile{Agent: protocol.AgentCodex},
	})
	testutil.NoError(t, err)
	defer session.Close()
	_, err = session.Prompt(ctx, "Exercise permission requests without an approval service")
	testutil.NoError(t, err)
}

func TestACPStandardWorkerPermissionOnceOnly(t *testing.T) {
	for _, agent := range []string{protocol.AgentAntigravity, protocol.AgentClaude} {
		t.Run(agent, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			reg := acp.NewDefaultRegistry(acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
				return fakeacp.NewPipeTransport(fakeacp.NewServer(fakeacp.Config{
					Dialect: fakeacp.DialectAntigravity,
					OnTurn: func(ctx context.Context, turn *fakeacp.TurnContext) (sdk.PromptResponse, error) {
						for _, trial := range []struct{ cmd, want string }{
							{"git status", "allow_once"},
							{"git push --force", "reject_once"},
						} {
							res, err := turn.RequestPermission(ctx, "cmd:"+trial.want, "shell", sdk.ToolKindExecute, "", map[string]any{"CommandLine": trial.cmd})
							if err != nil || res.Outcome.Selected == nil || string(res.Outcome.Selected.OptionId) != trial.want {
								return sdk.PromptResponse{}, fmt.Errorf("command permission=%+v (%v), want %s", res.Outcome, err, trial.want)
							}
						}
						res, err := turn.Conn.RequestPermission(ctx, sdk.RequestPermissionRequest{
							SessionId: turn.SessionID,
							Options:   []sdk.PermissionOption{{OptionId: "always", Kind: sdk.PermissionOptionKindAllowAlways, Name: "Always allow"}},
							ToolCall:  sdk.ToolCallUpdate{ToolCallId: "always-only", Kind: sdk.PatchSet(sdk.ToolKindExecute), RawInput: sdk.PatchSet(json.RawMessage(`{"CommandLine":"git status"}`))},
						})
						if err != nil || res.Outcome.Cancelled == nil {
							return sdk.PromptResponse{}, fmt.Errorf("persistent permission was not cancelled: %+v (%v)", res.Outcome, err)
						}
						return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
					},
				})), nil
			}))
			rt := newACPRuntime(acp.NewClientPool(reg), "", "")
			warnings := make(chan string, 4)
			release := make(chan struct{})
			defer close(release)
			session, err := rt.OpenSession(ctx, swarm.SessionConfig{
				WorkerID: agent, TaskID: "task", Cwd: t.TempDir(), Profile: profile.Profile{Agent: agent},
				OnActivity: func(ev protocol.WorkerActivityEvent) {
					if ev.Kind == string(acp.EventWarning) {
						warnings <- ev.Text
						<-release
					}
				},
			})
			testutil.NoError(t, err)
			defer session.Close()
			_, err = session.Prompt(ctx, "Exercise permissions")
			testutil.NoError(t, err)
			// Even an activity consumer holding both warnings must not block the wire decisions.
			got := map[string]bool{}
			for range 2 {
				select {
				case warning := <-warnings:
					got[warning] = true
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			if !got["blocked git force push; push manually if intended"] || !got["Permission cancelled because the driver did not offer a one-time allow option."] {
				t.Fatalf("missing actionable warning: %v", got)
			}
		})
	}
}
