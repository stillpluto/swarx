package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stillpluto/swarx/internal/acp"
	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/policy"
	"github.com/stillpluto/swarx/internal/profile"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/swarm"
	"github.com/stillpluto/swarx/tests/fakeacp"
)

func TestOpenCodeRequiresExplicitProfileAuthorization(t *testing.T) {
	testOptInDriverAuthorization(t, protocol.AgentOpenCode, "opencode")
}

func TestClaudeRequiresExplicitProfileAuthorization(t *testing.T) {
	testOptInDriverAuthorization(t, protocol.AgentClaude, "claude-code-acp")
}

func testOptInDriverAuthorization(t *testing.T, agent, binary string) {
	t.Helper()
	var opens atomic.Int32
	reg := acp.NewDefaultRegistry(acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
		opens.Add(1)
		return nil, fmt.Errorf("unexpected ACP process start")
	}))
	_, cli, cwd := startTestDaemon(t, func(cfg *Config) {
		cfg.Runtime = nil
		cfg.ACPPool = acp.NewClientPool(reg)
		cfg.LookPath = fakeLookPath(map[string]string{binary: "/fixture/" + binary, agent: "/fixture/" + agent})
	})
	ctx := t.Context()
	resp, err := cli.ListProfiles(ctx, protocol.ListProfilesRequest{
		WorkspacePath: cwd, LeadAgent: protocol.AgentAntigravity, IncludeDetect: true, IncludeModels: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, candidate := range resp.Candidates {
		if candidate.Agent == agent {
			found = candidate.Installed && candidate.ACPAvailable && !candidate.Authorized && !candidate.ViaFallback
		}
	}
	if !found {
		t.Fatal("installed opt-in driver should be discoverable as an unauthorized candidate")
	}
	for _, entry := range resp.Catalogs {
		if entry.Agent == agent {
			t.Fatal("opt-in driver should have no catalog without an authorized profile")
		}
	}
	task, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: cwd, Title: "Worker authorization", LeadAgent: protocol.AgentAntigravity,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = cli.SpawnWorker(ctx, task.Task.ID, protocol.SpawnWorkerRequest{
		Name: "worker", Agent: agent, Model: fakeacp.OpenCodeFixtureModel,
	})
	if !protocol.IsCode(err, protocol.ErrProfileNotAllowed) || opens.Load() != 0 {
		t.Fatalf("opt-in enforcement: %v, %d process starts", err, opens.Load())
	}
}

func TestOpenCodeWorkerApprovalBindsMCPToSession(t *testing.T) {
	const tool = "worker_read_board"
	const canonical = "mcp__swarx__" + tool
	ctx := t.Context()
	cwd := t.TempDir()
	home := t.TempDir()
	credential := filepath.Join(home, ".ssh", "id_rsa")
	engine, err := policy.Load(policy.LoadOptions{RepoRoot: cwd, HomeDir: home, DisableGlobal: true})
	if err != nil {
		t.Fatal(err)
	}
	reg := acp.NewRegistry()
	var firstServer string
	var checked []swarm.PermissionPrompt
	err = reg.Register(acp.NewOpenCodeDriver(acp.WithTransportFactory(func(_ context.Context, spec acp.SessionSpec) (acp.Transport, error) {
		return fakeacp.NewPipeTransport(fakeacp.NewServer(fakeacp.Config{
			Dialect: fakeacp.DialectOpenCode, OpenCodeMode: spec.Mode,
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
				type permissionCase struct {
					name, title, option string
					kind                sdk.ToolKind
					input               map[string]string
				}
				cases := []permissionCase{
					{title: server.Name + "_" + tool, option: "once"},
					{title: "swarx_" + tool, option: "reject"},
					{title: canonical, option: "reject"},
					{name: server.Name + "_" + tool, title: server.Name + "_" + tool, option: "reject"},
					{title: server.Name + "_swarm_spawn", option: "reject"},
					{title: credential, kind: sdk.ToolKindRead, input: map[string]string{"filePath": credential}, option: "reject"},
					{title: server.Name + "_" + tool, input: map[string]string{"path": credential}, option: "reject"},
				}
				if spec.WorkerID == "a" {
					firstServer = server.Name
				} else {
					if firstServer == server.Name {
						return sdk.PromptResponse{}, fmt.Errorf("same-directory workers share a service name")
					}
					cases = append(cases, permissionCase{title: firstServer + "_" + tool, option: "reject"})
				}
				for _, c := range cases {
					if c.kind == "" {
						c.kind = sdk.ToolKindOther
					}
					res, err := tc.RequestPermission(ctx, "call-"+c.title, c.name, c.kind, c.title, c.input)
					if err != nil {
						return sdk.PromptResponse{}, err
					}
					if res.Outcome.Selected == nil || string(res.Outcome.Selected.OptionId) != c.option {
						return sdk.PromptResponse{}, fmt.Errorf("permission for %q did not select %s", c.title, c.option)
					}
				}
				return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
			},
		})), nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	rt := newACPRuntime(acp.NewClientPool(reg), "", "")
	mcp := DefaultWorkerMCPConfig(cwd+"/fixture.sock", "/fixture/swarx")
	for _, id := range []string{"a", "b"} {
		session, err := rt.OpenSession(ctx, swarm.SessionConfig{
			WorkerID: id, TaskID: "task-" + id, Cwd: cwd, Profile: profile.Profile{Agent: protocol.AgentOpenCode},
			MCPServers: mcp("task-"+id, id, "fixture-token-"+id), Env: map[string]string{"OPENCODE_CONFIG_CONTENT": "{}"},
			OnPermission: func(_ context.Context, req swarm.PermissionPrompt) (bool, error) {
				checked = append(checked, req)
				verdict := engine.EvaluateWithMode(policy.Request{
					Action: req.Action, ToolName: req.ToolName, Command: req.Command, Path: req.Path, Paths: req.Paths,
					Cwd: cwd, WorkspaceRoot: cwd, DefaultUserApprovalReason: req.DefaultUserApprovalReason,
				}, protocol.ApprovalAlwaysAllow)
				return verdict.Decision == protocol.DecisionAllow, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = session.Close() })
		if _, err := session.Prompt(ctx, "Read the fixture context"); err != nil {
			t.Fatal(err)
		}
	}
	if len(checked) != 15 || checked[0].ToolName != canonical || checked[0].Action != policy.ActionMCPTool || checked[0].DefaultUserApprovalReason != "" || checked[2].DefaultUserApprovalReason == "" {
		t.Fatalf("unexpected policy routing for scoped and unscoped tools, got %d calls", len(checked))
	}
}

func TestOpenCodeNativeReadPermissionUsesOriginalTarget(t *testing.T) {
	// Real OpenCode 1.19.6 sends filePath on session/update and {} on
	// session/request_permission. A blanket MCP rule must not decide a read.
	ctx := t.Context()
	home := t.TempDir()
	credential := filepath.Join(home, ".ssh", "config")
	const localFile = "timeline_test.go"
	reg := acp.NewRegistry()
	turn := make(chan error, 1)
	err := reg.Register(acp.NewOpenCodeDriver(acp.WithTransportFactory(func(_ context.Context, spec acp.SessionSpec) (acp.Transport, error) {
		return fakeacp.NewPipeTransport(fakeacp.NewServer(fakeacp.Config{
			Dialect: fakeacp.DialectOpenCode, OpenCodeMode: spec.Mode,
			OnTurn: func(ctx context.Context, tc *fakeacp.TurnContext) (sdk.PromptResponse, error) {
				for _, trial := range []struct{ id, path, want string }{
					{"workspace", filepath.Join(tc.Cwd, localFile), "once"},
					{"credentials", credential, "reject"},
					{"unknown", "", "reject"},
				} {
					if trial.path != "" {
						tc.SendToolCall(ctx, trial.id, "", sdk.ToolKindRead, "read", map[string]string{})
						raw, _ := json.Marshal(map[string]string{"filePath": trial.path})
						update := sdk.SessionUpdate{ToolCallUpdate: &sdk.SessionToolCallUpdate{
							ToolCallId: sdk.ToolCallId(trial.id), Kind: sdk.PatchSet(sdk.ToolKindRead), RawInput: sdk.PatchSet(json.RawMessage(raw)),
							Status: sdk.PatchSet(sdk.ToolCallStatusInProgress),
						}}
						if err := tc.Conn.SessionUpdate(ctx, sdk.SessionNotification{SessionId: tc.SessionID, Update: update}); err != nil {
							turn <- err
							return sdk.PromptResponse{}, err
						}
					}
					res, err := tc.RequestPermission(ctx, trial.id, "", sdk.ToolKindRead, "read", map[string]any{})
					if err != nil || res.Outcome.Selected == nil || string(res.Outcome.Selected.OptionId) != trial.want {
						turn <- fmt.Errorf("native read %s expected %s, error %v", trial.id, trial.want, err)
						return sdk.PromptResponse{}, fmt.Errorf("fixture failed")
					}
				}
				res, err := tc.RequestPermission(ctx, "glob", "", sdk.ToolKindSearch, "*.go", map[string]string{"pattern": "*.go"})
				if err != nil || res.Outcome.Selected == nil || res.Outcome.Selected.OptionId != "once" {
					turn <- fmt.Errorf("glob without path should use the session cwd: %v", err)
					return sdk.PromptResponse{}, fmt.Errorf("fixture failed")
				}
				turn <- nil
				return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
			},
		})), nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, func(cfg *Config) {
		cfg.HomeDir = home
		cfg.Runtime = nil
		cfg.ACPPool = acp.NewClientPool(reg)
		cfg.LookPath = fakeLookPath(map[string]string{"opencode": "/fixture/opencode"})
	})
	h.writeFile(filepath.Join(h.srv.cfg.ConfigDir, "policy.yaml"), "rules:\n  - id: external-tools\n    action: mcp_tool\n    verdict: allow\n")
	h.writeFile(".swarx/profiles.yaml", "profiles:\n  oc:\n    agent: opencode\n")
	task := h.createTask(protocol.CreateTaskRequest{Title: "Read only", LeadApprovalMode: protocol.ApprovalAlwaysAllow, AllowedProfiles: []string{"oc"}})
	file := filepath.Join(h.repo, localFile)
	_, err = h.lead.SpawnWorker(ctx, task.ID, protocol.SpawnWorkerRequest{Name: "reader", ProfileID: "oc", Worktree: protocol.WorktreeOff, Brief: "Read test output"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-turn:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("no permission result")
	}
	audit, err := h.lead.ListPermissions(ctx, task.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, p := range audit.Permissions {
		if p.DecidedBy != protocol.DecidedByPolicyAuto {
			t.Errorf("unexpected decision source %s", p.DecidedBy)
		}
		got[p.CommandOrPath] = p.MatchedRule
	}
	if got["."] != "baseline:workspace-file-rw" || got[file] != "baseline:workspace-file-rw" || got[credential] != "baseline:credential-dir" || got["read"] != "baseline:unresolved-target" {
		t.Fatalf("native permission audit lost the file identity: %v", got)
	}
}
