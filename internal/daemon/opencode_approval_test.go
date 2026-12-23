package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stillpluto/swarx/internal/acp"
	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/profile"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/swarm"
	"github.com/stillpluto/swarx/internal/testutil"
	"github.com/stillpluto/swarx/tests/fakeacp"
)

// The in-process ACP fixture has no stdio subprocess. Mirror the listing
// acknowledgement here. The CLI end-to-end fixture runs the actual MCP binary.
func acknowledgeWorkerTools(_ context.Context, req sdk.NewSessionRequest) error {
	for _, server := range req.McpServers {
		if server.Stdio == nil {
			continue
		}
		for _, entry := range server.Stdio.Env {
			if entry.Name == protocol.EnvWorkerToolsReady {
				return os.Mkdir(entry.Value, 0700)
			}
		}
	}
	return nil
}

func TestOpenCodeWorkerGuardAndScopedMCP(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cwd := t.TempDir()
	reg := acp.NewRegistry()
	var firstServer string
	testutil.NoError(t, reg.Register(acp.NewOpenCodeDriver(acp.WithTransportFactory(func(_ context.Context, spec acp.SessionSpec) (acp.Transport, error) {
		return fakeacp.NewPipeTransport(fakeacp.NewServer(fakeacp.Config{
			Dialect: fakeacp.DialectOpenCode, OpenCodeMode: spec.Mode, OnNewSession: acknowledgeWorkerTools,
			OnTurn: func(ctx context.Context, tc *fakeacp.TurnContext) (sdk.PromptResponse, error) {
				if len(tc.MCPServers) != 1 || tc.MCPServers[0].Stdio == nil || tc.Cwd != cwd {
					return sdk.PromptResponse{}, fmt.Errorf("worker did not receive its cwd and one stdio service")
				}
				server := tc.MCPServers[0].Stdio
				if !strings.HasPrefix(server.Name, "swarx") || server.Name == "swarx" {
					return sdk.PromptResponse{}, fmt.Errorf("worker did not receive a scoped service name")
				}
				var tokenMatches bool
				for _, entry := range server.Env {
					if entry.Name == client.EnvWorkerToken && entry.Value == "fixture-token-"+spec.WorkerID {
						tokenMatches = true
					}
				}
				if !tokenMatches {
					return sdk.PromptResponse{}, fmt.Errorf("wrong token reached the worker's stdio service")
				}
				if spec.WorkerID == "a" {
					firstServer = server.Name
				} else if firstServer == server.Name {
					return sdk.PromptResponse{}, fmt.Errorf("same-directory workers share a service name")
				}
				for _, trial := range []struct {
					title string
					kind  sdk.ToolKind
					input map[string]string
					want  string
				}{
					{server.Name + "_worker_read_board", sdk.ToolKindOther, nil, "once"},
					{server.Name + "_swarm_manage", sdk.ToolKindOther, nil, "reject"},
					{"read", sdk.ToolKindRead, nil, "once"},
					{"unknown tool", sdk.ToolKindOther, nil, "once"},
					{"command", sdk.ToolKindExecute, map[string]string{"command": "git status"}, "once"},
					{"force", sdk.ToolKindExecute, map[string]string{"command": "git push --force"}, "reject"},
				} {
					res, err := tc.RequestPermission(ctx, "call-"+trial.title, "", trial.kind, trial.title, trial.input)
					if err != nil || res.Outcome.Selected == nil || string(res.Outcome.Selected.OptionId) != trial.want {
						return sdk.PromptResponse{}, fmt.Errorf("permission for %q = %+v (%v), want %s", trial.title, res.Outcome, err, trial.want)
					}
				}

				// OpenCode may provide a native command on the tool update and
				// omit it when requesting permission. Check the same guard.
				raw, _ := json.Marshal(map[string]string{"command": "rm -rf /"})
				update := sdk.SessionUpdate{ToolCallUpdate: &sdk.SessionToolCallUpdate{
					ToolCallId: sdk.ToolCallId("pending-command"), Kind: sdk.PatchSet(sdk.ToolKindExecute), RawInput: sdk.PatchSet(json.RawMessage(raw)),
					Status: sdk.PatchSet(sdk.ToolCallStatusInProgress),
				}}
				if err := tc.Conn.SessionUpdate(ctx, sdk.SessionNotification{SessionId: tc.SessionID, Update: update}); err != nil {
					return sdk.PromptResponse{}, err
				}
				res, err := tc.RequestPermission(ctx, "pending-command", "", sdk.ToolKindExecute, "execute", map[string]any{})
				if err != nil || res.Outcome.Selected == nil || res.Outcome.Selected.OptionId != "reject" {
					return sdk.PromptResponse{}, fmt.Errorf("native command permission = %+v (%v), want rejection", res.Outcome, err)
				}
				return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
			},
		})), nil
	}))))
	rt := newACPRuntime(acp.NewClientPool(reg), "", "")
	mcp := DefaultWorkerMCPConfig(cwd+"/fixture.sock", "/fixture/swarx")
	for _, id := range []string{"a", "b"} {
		session, err := rt.OpenSession(ctx, swarm.SessionConfig{
			WorkerID: id, TaskID: "task-" + id, Cwd: cwd, Profile: profile.Profile{Agent: protocol.AgentOpenCode},
			MCPServers: mcp("task-"+id, id, "fixture-token-"+id), Env: map[string]string{"OPENCODE_CONFIG_CONTENT": "{}"},
		})
		testutil.NoError(t, err)
		t.Cleanup(func() { _ = session.Close() })
		if _, err := session.Prompt(ctx, "Read the fixture context"); err != nil {
			t.Fatal(err)
		}
	}
}
