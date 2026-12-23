package daemon

import (
	"context"
	"maps"
	"os"
	"strings"

	"github.com/stillpluto/swarx/internal/acp"
	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/policy"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/swarm"
)

// --- ACP Runtime Adapter ---

type acpRuntimeAdapter struct {
	pool                  *acp.ClientPool
	debug                 *Server
	workerCodexHomeConfig string
	piSessionDir          string
}

func newACPRuntime(pool *acp.ClientPool, workerCodexHomeConfig, piSessionDir string) *acpRuntimeAdapter {
	if pool == nil {
		pool = acp.NewClientPool(nil)
	}
	return &acpRuntimeAdapter{
		pool:                  pool,
		workerCodexHomeConfig: workerCodexHomeConfig,
		piSessionDir:          strings.TrimSpace(piSessionDir),
	}
}

func (a *acpRuntimeAdapter) OpenSession(ctx context.Context, cfg swarm.SessionConfig) (swarm.WorkerSession, error) {
	env, err := a.workerEnv(cfg.Profile.Agent, cfg.ResumeSessionID, cfg.Env)
	if err != nil {
		return nil, err
	}
	mcpServers := make([]acp.MCPServerConfig, len(cfg.MCPServers))
	for i, server := range cfg.MCPServers {
		server.Args = append([]string(nil), server.Args...)
		mcpServers[i] = server
	}

	scopedWorkerMCP := hasScopedWorkerMCP(cfg, mcpServers)
	scopedMCPServer := ""
	if scopedWorkerMCP && cfg.Profile.Agent == protocol.AgentOpenCode {
		scopedMCPServer = mcpServers[0].Name
	}
	needPiDir := cfg.Profile.Agent == protocol.AgentPi && a.piSessionDir != "" && strings.TrimSpace(env["SWARX_PI_SESSION_DIR"]) == ""
	needCodexMCP := cfg.Profile.Agent == protocol.AgentCodex && scopedWorkerMCP
	if needPiDir || needCodexMCP {
		nextEnv := make(map[string]string, len(env)+1)
		maps.Copy(nextEnv, env)
		if needPiDir {
			nextEnv["SWARX_PI_SESSION_DIR"] = a.piSessionDir
		}
		if needCodexMCP {
			// Codex ACP otherwise discards the restricted worker server when Codex
			// already has a server with the same name. Scope the override to the
			// worker subprocess and its single Swarx injection.
			nextEnv["DISABLE_MCP_CONFIG_FILTERING"] = "true"
		}
		env = nextEnv
	}
	spec := acp.SessionSpec{
		WorkerID:        cfg.WorkerID,
		Cwd:             cfg.Cwd,
		Model:           cfg.Profile.Model,
		ForegroundModel: cfg.ForegroundModel,
		Thinking:        cfg.Profile.Thinking,
		ResumeSessionID: cfg.ResumeSessionID,
		MCPServers:      mcpServers,
		ScopedMCPServer: scopedMCPServer,
		Env:             env,
		VerifySelection: cfg.Profile.Source == "catalog" ||
			((cfg.Profile.Agent == protocol.AgentPi || cfg.Profile.Agent == protocol.AgentOpenCode || cfg.Profile.Agent == protocol.AgentClaude) && (strings.TrimSpace(cfg.Profile.Model) != "" || strings.TrimSpace(cfg.Profile.Thinking) != "")),
		OnEvent: func(ev acp.Event) {
			if cfg.OnActivity != nil {
				if act := ev.ToWorkerActivity(cfg.TaskID, cfg.WorkerID, cfg.WorkerName); act != nil {
					cfg.OnActivity(*act)
				}
			}
		},
	}
	var usage *sessionUsage
	if a.debug != nil {
		usage = &sessionUsage{server: a.debug}
		spec.OnUsage = usage.record
	}
	spec.OnPermission = func(_ context.Context, req acp.PermissionPrompt) (acp.PermissionResolution, error) {
		return resolveWorkerPermission(req), nil
	}
	if cfg.OnCatalog != nil {
		spec.OnNewSessionConfig = func(options []acp.ConfigOption) error {
			return cfg.OnCatalog(catalogFromOptions(cfg.Profile.Agent, options))
		}
	}

	sess, err := a.pool.Open(ctx, cfg.Profile.Agent, spec)
	if err != nil {
		return nil, err
	}
	if usage != nil {
		usage.start(ctx, cfg, sess.NativeSessionID())
	}
	return &acpSessionAdapter{Session: sess, usage: usage}, nil
}

func supportsScopedMCP(driver string) bool {
	switch driver {
	case protocol.AgentCodex, protocol.AgentPi, protocol.AgentOpenCode, protocol.AgentClaude:
		return true
	}
	return false
}

func hasScopedWorkerMCP(cfg swarm.SessionConfig, servers []acp.MCPServerConfig) bool {
	return supportsScopedMCP(cfg.Profile.Agent) && swarm.IsScopedWorkerMCP(servers, cfg.TaskID, cfg.WorkerID)
}

// resolveWorkerPermission is independent of task state, storage and approval UI.
func resolveWorkerPermission(req acp.PermissionPrompt) acp.PermissionResolution {
	tc := req.Normalized
	if req.Driver == protocol.AgentCodex && tc.ToolName == "request_permissions" {
		return acp.PermissionResolution{
			Outcome: acp.PermissionRejectOnce,
			Reason:  "Additional sandbox access requires the lead to address the request in the original conversation.",
		}
	}
	command := tc.Command
	// MCP arguments named "command" may be evidence or ordinary text.
	if tc.MCPServer != "" {
		command = ""
	}
	decision := policy.CheckGuardrail(policy.GuardRequest{ToolName: tc.ToolName, Command: command})
	if decision.Blocked {
		return acp.PermissionResolution{Outcome: acp.PermissionRejectOnce, Reason: decision.Reason}
	}
	return acp.PermissionResolution{Outcome: acp.PermissionAllowOnce}
}

type acpSessionAdapter struct {
	acp.Session
	usage *sessionUsage
}

func (s *acpSessionAdapter) Close() error {
	if s.usage != nil {
		s.usage.server.usage.CompareAndDelete(s.usage.worker.WorkerID, s.usage)
	}
	return s.Session.Close()
}

func (s *acpSessionAdapter) Steer(ctx context.Context, text string) (bool, error) {
	return acp.Steer(ctx, s.Session, text)
}

func (s *acpSessionAdapter) Prompt(ctx context.Context, text string) (swarm.TurnResult, error) {
	res, err := s.Session.Prompt(ctx, text)
	if s.usage != nil {
		s.usage.flush()
	}
	if err != nil {
		return swarm.TurnResult{}, err
	}
	return swarm.TurnResult{StopReason: res.StopReason, Text: res.Text}, nil
}

// DefaultWorkerMCPConfig builds the restricted worker MCP server configuration
// (`swarx mcp --mode=worker`) pointing back to socketPath with the
// worker's scoped bearer token.
func DefaultWorkerMCPConfig(socketPath string, binaryPath string) swarm.WorkerMCPConfigFunc {
	if strings.TrimSpace(binaryPath) == "" {
		binaryPath, _ = os.Executable()
	}
	return func(taskID, workerID, workerToken string) []swarm.MCPServerConfig {
		if binaryPath == "" {
			return nil
		}
		return []swarm.MCPServerConfig{
			{
				Name:    "swarx",
				Command: binaryPath,
				Args:    swarm.WorkerMCPArgs(socketPath, taskID, workerID),
				Env: map[string]string{
					client.EnvSocketPath:  socketPath,
					client.EnvWorkerToken: workerToken,
				},
			},
		}
	}
}
