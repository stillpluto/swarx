package protocol

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"
)

// SearchContextRequest deliberately has no task, round or member selector.
// Offsets count Unicode code points, not bytes.
type SearchContextRequest struct {
	Query  string `json:"query,omitempty" mcp:"Literal text to find in this round's context, including tool names and sources."`
	ID     string `json:"id,omitempty" mcp:"Observation ID to read instead of searching."`
	Offset *int   `json:"offset,omitempty" mcp:"Character offset for an id read, starting at zero."`
	Recent *int   `json:"recent,omitempty" mcp:"Number of recent observations to preview, from 1 to 5. Omit query and id."`
	Skip   *int   `json:"skip,omitempty" mcp:"Number of matching observations to skip for query or recent. Use next_skip to continue."`
}

// UnmarshalJSON rejects scope overrides at both the MCP and HTTP entry points.
func (q *SearchContextRequest) UnmarshalJSON(data []byte) error {
	type args SearchContextRequest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode((*args)(q)); err != nil {
		return NewError(ErrInvalidArgument, "expected query, id with optional offset, or recent")
	}
	return q.Validate()
}

func (q SearchContextRequest) Validate() error {
	if q.Skip != nil && *q.Skip < 0 {
		return NewError(ErrInvalidArgument, "skip must be non-negative")
	}
	switch {
	case q.ID != "":
		if strings.TrimSpace(q.ID) == "" || len(q.ID) > 128 || q.Query != "" || q.Recent != nil ||
			q.Skip != nil || (q.Offset != nil && *q.Offset < 0) {
			return NewError(ErrInvalidArgument, "provide an id with only an optional non-negative offset")
		}
	case q.Recent != nil:
		if *q.Recent < 1 || *q.Recent > 5 || q.Query != "" || q.Offset != nil {
			return NewError(ErrInvalidArgument, "provide recent from 1 to 5 with only an optional skip")
		}
	default:
		if strings.TrimSpace(q.Query) == "" || q.Offset != nil || strings.ContainsRune(q.Query, 0) || utf8.RuneCountInString(q.Query) > 300 {
			return NewError(ErrInvalidArgument, "provide a non-empty query of up to 300 characters, an id with optional offset, or recent from 1 to 5")
		}
	}
	return nil
}

type SearchContextResponse struct {
	Results  []ContextResult `json:"results"`
	NextSkip *int            `json:"next_skip,omitempty"`
}

type ContextResult struct {
	ID                   string    `json:"id"`
	ToolName             string    `json:"tool_name"`
	Source               string    `json:"source,omitempty"`
	ExitCode             *int      `json:"exit_code,omitempty"`
	Completeness         string    `json:"completeness,omitempty"`
	Missing              string    `json:"missing,omitempty"`
	RecoveredFrom        string    `json:"recovered_from,omitempty"`
	Range                string    `json:"range,omitempty"`
	Host                 string    `json:"host,omitempty"`
	SourceConversationID string    `json:"source_conversation_id"`
	ToolCallID           string    `json:"tool_call_id"`
	ObservedAt           time.Time `json:"observed_at"`
	Revision             string    `json:"revision,omitempty"`
	VersionStatus        string    `json:"version_status"`
	Truncated            bool      `json:"truncated"`
	Text                 string    `json:"text"`
	Offset               int       `json:"offset"`
	NextOffset           *int      `json:"next_offset,omitempty"`
}

const (
	PathContextIngest = "/v1/context/ingest"
	EnvContextEnabled = "SWARX_CONTEXT_ENABLED"
)

// The foreground CLI supplies no task owner. The daemon checks the current
// lead and, for imports, the active tools binding before reading anything.
type ContextControlRequest struct {
	Action     string   `json:"action"`
	Root       string   `json:"root,omitempty"`
	Step       *int     `json:"step,omitempty"`
	Scope      string   `json:"scope,omitempty"`
	MCPServers []string `json:"mcp_servers,omitempty"`
	Path       string   `json:"path,omitempty"`
	Source     string   `json:"source,omitempty"`
	Text       string   `json:"text,omitempty"`
}

type ContextImportResult struct {
	Source  string `json:"source,omitempty"`
	Skipped string `json:"skipped,omitempty"`
}

type ContextStatus struct {
	TaskID       string                `json:"task_id"`
	Round        int                   `json:"round"`
	Enabled      bool                  `json:"enabled"`
	Scope        string                `json:"scope,omitempty"`
	MCPServers   []string              `json:"mcp_servers,omitempty"`
	Observations int                   `json:"observations"`
	Bytes        int                   `json:"bytes"`
	Previews     int                   `json:"previews,omitempty"`
	Truncated    int                   `json:"truncated,omitempty"`
	Quota        string                `json:"quota,omitempty"`
	LastSkip     string                `json:"last_skip,omitempty"`
	Imports      []ContextImportResult `json:"imports,omitempty"`
}

// HostOutput contains only host-specific candidates for a truncated shell
// result. It is ephemeral, never returned to workers or written to SQLite.
// The daemon independently validates each field after checking the binding.
type HostOutput struct {
	ArtifactDir   string `json:"artifact_dir,omitempty"`
	PersistedPath string `json:"persisted_path,omitempty"`
	Bytes         int64  `json:"bytes,omitempty"`
	Text          string `json:"text,omitempty"`
}

// ContextIngestRequest is a projection of one tool completion. Host and tool
// default to agy/run_command only for older Hook clients. Argument objects,
// transcripts and caller-selected task IDs are never forwarded.
type ContextIngestRequest struct {
	Host               string      `json:"host,omitempty"`
	ConversationID     string      `json:"conversation_id"`
	RootConversationID string      `json:"root_conversation_id,omitempty"`
	Root               string      `json:"root"`
	Cwd                string      `json:"cwd,omitempty"`
	Step               int         `json:"step"`
	ToolCallID         string      `json:"tool_call_id"`
	ToolName           string      `json:"tool_name,omitempty"`
	Command            string      `json:"command,omitempty"`
	Path               string      `json:"path,omitempty"`
	Start              *int        `json:"start,omitempty"`
	End                *int        `json:"end,omitempty"`
	ByteOffset         *int        `json:"byte_offset,omitempty"`
	Server             string      `json:"server,omitempty"`
	Tool               string      `json:"tool,omitempty"`
	Action             string      `json:"action,omitempty"`
	BackgroundID       string      `json:"background_id,omitempty"`
	ExitCode           *int        `json:"exit_code,omitempty"`
	Preview            bool        `json:"preview,omitempty"`
	Output             *HostOutput `json:"host_output,omitempty"`
	Result             string      `json:"result"`
	Failed             bool        `json:"failed,omitempty"`
}

type ContextIngestResponse struct {
	Stored bool   `json:"stored"`
	Reason string `json:"reason,omitempty"`
}
