// Package evidence projects host tool events onto the small set of fields
// needed by the task evidence store. It never invokes the observed tools.
package evidence

import (
	"bytes"
	"cmp"
	"encoding/json"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/stillpluto/swarx/internal/protocol"
)

// Leave room for a 1 MiB body even when JSON escapes every byte.
const MaxHookBytes = 8 << 20

var idPattern = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,256}$`)

func ValidID(s string) bool {
	return s != "." && s != ".." && idPattern.MatchString(s)
}

func KnownHost(s string) bool {
	switch s {
	case protocol.AgentAntigravity, protocol.AgentCodex, protocol.AgentClaude, protocol.AgentPi, protocol.AgentOpenCode:
		return true
	}
	return false
}

// Normalize also runs at the daemon boundary. A projection never carries
// authority to select a task or to bypass the binding's sharing policy.
func Normalize(e *protocol.ContextIngestRequest) bool {
	if e.Host == "" && e.ToolName == "" {
		e.Host, e.ToolName = protocol.AgentAntigravity, "run_command" // v3 CLI
	}
	return KnownHost(e.Host) && ValidID(e.ConversationID) && ValidID(e.ToolCallID) &&
		(e.RootConversationID == "" || e.RootConversationID == e.ConversationID) &&
		filepath.IsAbs(e.Root) && e.Step >= 0 && ValidID(e.ToolName) && kind(*e) != "" &&
		len(e.Result) <= MaxHookBytes && utf8.ValidString(e.Result)
}

func DecodeHook(host string, raw []byte) (protocol.ContextIngestRequest, bool) {
	var e protocol.ContextIngestRequest
	if !KnownHost(host) || len(raw) > MaxHookBytes || !utf8.Valid(raw) {
		return e, false
	}
	e.Host = host
	if host == protocol.AgentAntigravity {
		if !decodeAgy(raw, &e) {
			return e, false
		}
	} else if !decodeNative(raw, &e) {
		return e, false
	}
	return e, Normalize(&e) && !Feedback(e)
}

// Only selected scalar arguments may leave the hook. In particular, never
// forward lastUserInput, transcript paths, write contents or MCP arguments.
func decodeAgy(raw []byte, e *protocol.ContextIngestRequest) bool {
	var h struct {
		Event                                   string `json:"hookEventName"`
		ConversationID, RootConversationID, Cwd string
		WorkspacePaths                          []string
		ArtifactDirectoryPath                   string
		Step                                    *int `json:"stepIdx"`
		Result, Error                           string
		ToolCall                                struct {
			ID, Name string
			Args     struct {
				CommandLine, Cwd, Path, ServerName, ToolName, Action, TaskID, URL string
				StartLine, EndLine, ByteOffset                                    *int
				Arguments                                                         json.RawMessage
			}
		}
	}
	if json.Unmarshal(raw, &h) != nil || h.Event != "PostToolUse" || h.Step == nil ||
		(len(h.WorkspacePaths) > 0 && !slices.Contains(h.WorkspacePaths, h.Cwd)) {
		return false
	}
	a := h.ToolCall.Args
	e.ConversationID, e.RootConversationID, e.Root, e.Step = h.ConversationID, h.RootConversationID, h.Cwd, *h.Step
	e.ToolCallID, e.ToolName = h.ToolCall.ID, h.ToolCall.Name
	e.Result, e.Failed = h.Result, h.Error != ""
	if e.Result == "" && e.Failed {
		e.Result = h.Error
	}
	if excluded(h.Error) {
		return false
	}
	switch kind(*e) {
	case "shell":
		e.Command, e.Cwd = a.CommandLine, a.Cwd
		if h.ArtifactDirectoryPath != "" && len(h.WorkspacePaths) > 0 && strings.HasPrefix(h.Result, agyNotice) {
			e.Output = &protocol.HostOutput{ArtifactDir: h.ArtifactDirectoryPath}
		}
	case "background":
		e.Action, e.BackgroundID = a.Action, a.TaskID
	case "file", "find", "diagnostic":
		e.Path = a.Path
		e.Start, e.End, e.ByteOffset = a.StartLine, a.EndLine, a.ByteOffset
	case "mcp":
		if excluded(string(a.Arguments)) {
			return false
		}
		if !strings.HasPrefix(e.ToolName, "mcp_") {
			e.Server, e.Tool = a.ServerName, a.ToolName
		}
	case "web":
		if excluded(a.URL) {
			return false
		}
		e.Path = publicHost(a.URL)
	default:
		return false
	}
	return true
}

// Codex and Claude use the same envelope. The Pi and OpenCode project
// extensions send this shape too, extracting only text from the native result.
func decodeNative(raw []byte, e *protocol.ContextIngestRequest) bool {
	var h struct {
		Event      string          `json:"hook_event_name"`
		Session    string          `json:"session_id"`
		AgentID    string          `json:"agent_id"`
		Parent     string          `json:"parent_session_id"`
		ToolName   string          `json:"tool_name"`
		ID         string          `json:"tool_use_id"`
		Input      json.RawMessage `json:"tool_input"`
		Response   json.RawMessage `json:"tool_response"`
		Cwd, Error string
		IsError    bool            `json:"is_error"`
		Structured json.RawMessage `json:"structured_output"`
		Truncated  bool
		ExitCode   *int `json:"exit_code"`
	}
	if json.Unmarshal(raw, &h) != nil || h.AgentID != "" || h.Parent != "" ||
		(h.Event != "PostToolUse" && !(h.Event == "PostToolUseFailure" && (e.Host == protocol.AgentClaude || e.Host == protocol.AgentPi))) {
		return false
	}
	e.ConversationID, e.Root, e.ToolCallID, e.ToolName = h.Session, h.Cwd, h.ID, h.ToolName
	e.Preview, e.ExitCode, e.Failed = h.Truncated, h.ExitCode, h.IsError || h.Event == "PostToolUseFailure"
	var a struct {
		Command, Cmd, Path, FilePath, Workdir, URL string
		File                                       string `json:"file_path"`
		Offset, Limit                              *int
	}
	k := kind(*e)
	if k == "" || (len(h.Input) > 0 && json.Unmarshal(h.Input, &a) != nil) {
		return false
	}
	switch k {
	case "shell":
		e.Command, e.Cwd = cmp.Or(a.Command, a.Cmd), a.Workdir
		if e.Host == protocol.AgentPi && piShell(e.ToolName) && e.Preview && len(h.Structured) != 0 {
			var output protocol.HostOutput
			if json.Unmarshal(h.Structured, &output) == nil {
				e.Output = &protocol.HostOutput{Bytes: output.Bytes, Text: output.Text}
			}
		}
	case "file", "diagnostic", "find":
		e.Path = cmp.Or(a.File, a.FilePath, a.Path)
		e.Start = a.Offset
		if a.Limit != nil {
			e.End = new(max(1, value(a.Offset)) + *a.Limit - 1)
		}
	case "web":
		if excluded(a.URL) {
			return false
		}
		e.Path = publicHost(a.URL)
	case "mcp":
		if excluded(string(h.Input)) {
			return false
		}
	}
	if e.Failed && h.Error != "" {
		e.Result = h.Error
		if e.Host == protocol.AgentClaude && e.ToolName == "Bash" {
			if m := claudeExit.FindStringSubmatch(e.Result); m != nil {
				if code, err := strconv.Atoi(m[1]); err == nil {
					e.ExitCode = &code
				}
			}
		}
		return true
	}
	return decodeResult(h.Response, e)
}

func value(i *int) int {
	if i == nil {
		return 0
	}
	return *i
}

// Never stringify an unfamiliar result. Some clients include internal
// metadata, input files and tool parameters beside the visible output.
func decodeResult(raw json.RawMessage, e *protocol.ContextIngestRequest) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return false
	}
	if raw[0] == '"' {
		return json.Unmarshal(raw, &e.Result) == nil
	}
	if raw[0] == '[' {
		return textBlocks(raw, e)
	}
	var r struct {
		Stdout, Stderr, Result, Output, Text string
		Interrupted, IsImage, Truncated      bool
		File                                 struct {
			Content                         string
			StartLine, NumLines, TotalLines int
		}
		PersistedOutputPath, PersistedOutputSize json.RawMessage
		TruncatedByTokenCap                      bool
		Content                                  json.RawMessage
		Filenames                                []string
		Results                                  []struct{ Title string }
		ExitCode                                 *int `json:"exit_code"`
	}
	if json.Unmarshal(raw, &r) != nil || r.IsImage || r.Interrupted {
		return false
	}
	e.Preview = e.Preview || r.Truncated || r.TruncatedByTokenCap
	if r.ExitCode != nil {
		e.ExitCode = r.ExitCode
	}
	switch kind(*e) {
	case "shell":
		e.Result = r.Stdout
		if e.Host == protocol.AgentClaude && e.ToolName == "Bash" && (len(r.PersistedOutputPath) != 0 || len(r.PersistedOutputSize) != 0) {
			e.Preview = true
			var output protocol.HostOutput
			// Do not lose an independent stderr stream by replacing it with stdout.
			if r.Stdout != "" && r.Stderr == "" && json.Unmarshal(r.PersistedOutputPath, &output.PersistedPath) == nil && json.Unmarshal(r.PersistedOutputSize, &output.Bytes) == nil {
				e.Output = &output
			}
		}
		if r.Stderr != "" {
			if e.Result != "" && !strings.HasSuffix(e.Result, "\n") {
				e.Result += "\n"
			}
			e.Result += r.Stderr
		}
		if e.Result == "" {
			e.Result = r.Output
		}
	case "file":
		e.Result = r.File.Content
		if r.File.NumLines > 0 && (r.File.StartLine > 1 || r.File.NumLines < r.File.TotalLines) {
			e.Start, e.End = &r.File.StartLine, new(r.File.StartLine+r.File.NumLines-1)
		}
	case "find":
		if json.Unmarshal(r.Content, &e.Result) != nil {
			e.Result = strings.Join(r.Filenames, "\n")
		}
	case "mcp":
		return textBlocks(r.Content, e)
	case "web":
		e.Result = cmp.Or(r.Result, r.Text)
		for _, item := range r.Results {
			if item.Title != "" {
				e.Result += item.Title + "\n"
			}
		}
	default:
		return false
	}
	return e.Result != ""
}

func textBlocks(raw []byte, e *protocol.ContextIngestRequest) bool {
	var parts []struct{ Type, Text string }
	if json.Unmarshal(raw, &parts) != nil {
		return false
	}
	var texts []string
	for _, p := range parts {
		if p.Type == "text" && p.Text != "" {
			texts = append(texts, p.Text)
		}
	}
	e.Result = strings.Join(texts, "\n")
	return e.Result != ""
}
