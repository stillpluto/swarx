package acp

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stillpluto/swarx/internal/protocol"
)

const openCodeConfigContent = "OPENCODE_CONFIG_CONTENT"

// NewOpenCodeDriver uses OpenCode's native stdio ACP entry point.
func NewOpenCodeDriver(opts ...ACPDriverOption) *ACPDriver {
	return NewACPDriver(NewCustomAdapter(CustomAdapterConfig{
		Name: protocol.AgentOpenCode, Binary: "opencode", Args: []string{"acp"},
		ModelConfigID: "model", ThoughtConfigID: "effort",
	}), opts...)
}

func prepareOpenCodeSession(spec SessionSpec) (SessionSpec, error) {
	if !filepath.IsAbs(spec.Cwd) {
		return spec, protocol.NewError(protocol.ErrInvalidArgument, "OpenCode requires an absolute session cwd")
	}
	// OpenCode 1.19's stdio adapter uses HTTP to reach its own ephemeral
	// directory service. Sending that traffic to a configured proxy can
	// fail session/new before the adapter even advertises its models.
	env := make(map[string]string, len(spec.Env)+2)
	maps.Copy(env, spec.Env)
	spec.Env = env
	for _, key := range []string{"no_proxy", "NO_PROXY"} {
		value, overridden := env[key]
		if !overridden {
			value = os.Getenv(key)
		}
		// Bun falls back to NO_PROXY when no_proxy is empty.
		if value == "" && key == "no_proxy" {
			continue
		}
		parts := strings.Split(value, ",")
		if !slices.Contains(parts, "*") && !slices.Contains(parts, "127.0.0.1") {
			env[key] = strings.TrimPrefix(value+",127.0.0.1", ",")
		}
	}
	if spec.WorkerID == "" {
		return spec, nil // Model catalog probes do not send prompts.
	}

	// In OpenCode 1.19, agent rules follow the global permission rules. A
	// process-local primary agent ensures the worker's tool calls reach ACP
	// even when the default primary agent has allow rules in its config.
	nonce := strings.ToLower(rand.Text())
	spec.Mode = "swarxworker" + nonce
	inline, overridden := spec.Env[openCodeConfigContent]
	if !overridden {
		inline = os.Getenv(openCodeConfigContent)
	}
	config := make(map[string]json.RawMessage)
	if strings.TrimSpace(inline) != "" {
		if err := json.Unmarshal([]byte(inline), &config); err != nil || config == nil {
			return spec, protocol.NewError(protocol.ErrInvalidArgument, "OpenCode worker requires OPENCODE_CONFIG_CONTENT to be a JSON object")
		}
	}
	agents := make(map[string]json.RawMessage)
	if raw := config["agent"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &agents); err != nil || agents == nil {
			return spec, protocol.NewError(protocol.ErrInvalidArgument, "OpenCode worker requires inline agent configuration to be a JSON object")
		}
	}
	// ACP set_config_option selects the prompt model only. OpenCode can
	// otherwise send the brief or a compaction to a different provider.
	if model := cmp.Or(strings.TrimSpace(spec.ForegroundModel), strings.TrimSpace(spec.Model)); model != "" {
		encoded, err := json.Marshal(model)
		if err != nil {
			return spec, protocol.NewError(protocol.ErrInternal, "encode OpenCode worker model")
		}
		config["small_model"] = encoded
		for _, name := range []string{"title", "summary", "compaction"} {
			options := make(map[string]json.RawMessage)
			if raw := agents[name]; len(raw) != 0 {
				if err := json.Unmarshal(raw, &options); err != nil || options == nil {
					return spec, protocol.Errorf(protocol.ErrInvalidArgument, "invalid OpenCode %s agent settings", name)
				}
			}
			options["model"] = encoded
			raw, err := json.Marshal(options)
			if err != nil {
				return spec, protocol.NewError(protocol.ErrInternal, "encode OpenCode auxiliary model")
			}
			agents[name] = raw
		}
	}
	// Disable the native tools that could switch to another primary agent or
	// start a child under a different permission profile.
	agents[spec.Mode] = json.RawMessage(`{"mode":"primary","permission":{"*":"ask","task":"deny","plan_enter":"deny","plan_exit":"deny","question":"deny"}}`)
	agentJSON, err := json.Marshal(agents)
	if err != nil {
		return spec, protocol.NewError(protocol.ErrInternal, "encode OpenCode worker agent configuration")
	}
	config["agent"] = agentJSON
	content, err := json.Marshal(config)
	if err != nil {
		return spec, protocol.NewError(protocol.ErrInternal, "encode OpenCode worker configuration")
	}
	env[openCodeConfigContent] = string(content)

	if spec.ScopedMCPServer != "" {
		spec.MCPServers = slices.Clone(spec.MCPServers)
		if len(spec.MCPServers) != 1 || spec.MCPServers[0].Name != spec.ScopedMCPServer {
			return spec, protocol.NewError(protocol.ErrInvalidArgument, "OpenCode scoped MCP requires one verified worker server")
		}
		spec.ScopedMCPServer = "swarx" + nonce
		spec.MCPServers[0].Name = spec.ScopedMCPServer
	}
	return spec, nil
}

func (s *ACPSession) setOpenCodeOption(ctx context.Context, category, id, value string) error {
	option, found := s.findConfigOption(category, id)
	if !found || !choiceSupported(option.Choices, value) {
		return protocol.Errorf(protocol.ErrInvalidArgument, "OpenCode does not advertise %s option value %q", id, value)
	}
	opts, err := s.setConfigOption(ctx, option.ID, value)
	if err != nil {
		return s.classifyErr(err)
	}
	selected, _ := findConfigOption(opts, category, id)
	if selected.CurrentValue != value {
		return protocol.Errorf(protocol.ErrDriverUnavailable, "OpenCode reported %s %q after selecting %q", id, selected.CurrentValue, value)
	}
	s.setConfigOptions(opts)
	return nil
}

// Native file and command operations can arrive in two messages. For
// example, OpenCode 1.19 sends the filePath in session/update and an
// empty object in session/request_permission. Keep only the policy inputs.
func (s *ACPSession) rememberOpenCodeTarget(call NormalizedToolCall, status string) {
	if call.ToolCallID == "" || status == string(sdk.ToolCallStatusCompleted) || status == string(sdk.ToolCallStatusFailed) {
		return
	}
	switch call.ToolKind {
	case "read", "edit", "search", "execute":
		if len(call.Paths) > 0 || call.Command != "" {
			s.rememberPermissionCall(NormalizedToolCall{ToolCallID: call.ToolCallID, ToolKind: call.ToolKind, Command: call.Command, Cwd: call.Cwd, Paths: call.Paths})
		}
	}
}

// OpenCode 1.19 sends its MCP permission action as the title of an `other`
// tool call without an ACP name. Only the server name assigned to this
// injection can map to the restricted Swarx MCP policy names.
func (s *ACPSession) normalizeOpenCodePermission(call sdk.ToolCallUpdate, norm NormalizedToolCall) NormalizedToolCall {
	switch norm.ToolKind {
	case "read", "edit", "search", "execute":
		// A pathless read is still a file operation. In particular it cannot
		// be authorized by an allow rule for unrelated MCP servers.
		norm.MCPServer = ""
		norm.ToolName = norm.ToolKind
		if target, ok := s.lookupPermissionCall(norm.ToolCallID); ok && target.ToolKind == norm.ToolKind {
			for _, path := range target.Paths {
				if !slices.Contains(norm.Paths, path) {
					norm.Paths = append(norm.Paths, path)
				}
			}
			if norm.Command == "" {
				norm.Command = target.Command
			}
			if norm.Cwd == "" {
				norm.Cwd = target.Cwd
			}
		}
		// OpenCode's glob and grep requests default to the session directory.
		if norm.ToolKind == "search" && len(norm.Paths) == 0 {
			var search struct {
				Pattern string  `json:"pattern"`
				Path    *string `json:"path"`
			}
			if json.Unmarshal(norm.RawParams, &search) == nil && search.Pattern != "" && search.Path == nil {
				norm.Paths = []string{"."}
			}
		}
		norm.CommandOrPath = resolveCommandOrPath(&norm, false)
		return norm
	}
	scopedServer := s.openCodeMCPServer
	name, _ := call.Name.Value()
	status, _ := call.Status.Value()
	if scopedServer != "" && status == sdk.ToolCallStatusPending && norm.ToolKind == "other" && name == "" && len(norm.Paths) == 0 && norm.Command == "" {
		if tool, ok := strings.CutPrefix(norm.Title, scopedServer+"_"); ok && tool != "" && strings.IndexFunc(tool, invalidMCPToolNameRune) == -1 {
			norm.MCPServer = "swarx"
			norm.ToolName = "mcp__swarx__" + tool
			norm.CommandOrPath = norm.ToolName
			return norm
		}
	}
	if norm.MCPServer == "swarx" {
		norm.MCPServer = "unscoped"
	}
	if norm.MCPServer == "" && len(norm.Paths) == 0 && norm.Command == "" {
		norm.MCPServer = "unscoped"
	}
	return norm
}

func invalidMCPToolNameRune(r rune) bool {
	return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_')
}

// End the live service binding before closing the transport. The native
// session history remains available for an explicit same-worker retry.
func (s *ACPSession) closeOpenCodeSession() error {
	if s.sessionID == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := s.conn.CloseSession(ctx, sdk.CloseSessionRequest{SessionId: s.sessionID})
	if err != nil {
		return s.classifyErr(err)
	}
	return nil
}
