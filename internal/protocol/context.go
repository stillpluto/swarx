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
	Query  string `json:"query,omitempty" mcp:"Literal text to find in this round's test output. Omit when reading by id."`
	ID     string `json:"id,omitempty" mcp:"Observation ID to read instead of searching."`
	Offset *int   `json:"offset,omitempty" mcp:"Character offset for an id read, starting at zero."`
}

// UnmarshalJSON rejects scope overrides at both the MCP and HTTP entry points.
func (q *SearchContextRequest) UnmarshalJSON(data []byte) error {
	type args SearchContextRequest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode((*args)(q)); err != nil {
		return NewError(ErrInvalidArgument, "expected query or id with optional offset")
	}
	return q.Validate()
}

func (q SearchContextRequest) Validate() error {
	if q.ID != "" {
		if strings.TrimSpace(q.ID) == "" || len(q.ID) > 128 || q.Query != "" || (q.Offset != nil && *q.Offset < 0) {
			return NewError(ErrInvalidArgument, "provide an id with an optional non-negative offset, without a query")
		}
	} else if strings.TrimSpace(q.Query) == "" || q.Offset != nil || strings.ContainsRune(q.Query, 0) || utf8.RuneCountInString(q.Query) > 300 {
		return NewError(ErrInvalidArgument, "provide a non-empty query of up to 300 characters, or an id with an optional offset")
	}
	return nil
}

type SearchContextResponse struct {
	Results []ContextResult `json:"results"`
}

type ContextResult struct {
	ID                   string    `json:"id"`
	ToolName             string    `json:"tool_name"`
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

// ContextControlRequest is sent by the foreground CLI. The daemon derives
// the conversation from the task owner, never from a client-supplied task hint.
type ContextControlRequest struct {
	Action string `json:"action"`
	Root   string `json:"root,omitempty"`
	Step   int    `json:"step,omitempty"`
}

type ContextStatus struct {
	TaskID       string `json:"task_id"`
	Round        int    `json:"round"`
	Enabled      bool   `json:"enabled"`
	Observations int    `json:"observations"`
	Bytes        int    `json:"bytes"`
	LastSkip     string `json:"last_skip,omitempty"`
}

// ContextIngestRequest is the narrow projection of a run_command result.
// It carries neither the full Hook JSON nor a caller-selected task or round.
type ContextIngestRequest struct {
	ConversationID string `json:"conversation_id"`
	Root           string `json:"root"`
	Step           int    `json:"step"`
	ToolCallID     string `json:"tool_call_id"`
	Command        string `json:"command"`
	Result         string `json:"result"`
}

type ContextIngestResponse struct {
	Stored bool   `json:"stored"`
	Reason string `json:"reason,omitempty"`
}
