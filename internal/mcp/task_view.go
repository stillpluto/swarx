package mcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"reflect"
	"slices"
	"strings"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/web/taskview"
)

const (
	taskViewExtension = "io.modelcontextprotocol/ui"
	antigravityUI     = "com.google.antigravity/ui"
	taskViewURI       = "ui://swarx/task.html"
	taskViewMIME      = "text/html;profile=mcp-app"
	taskViewReadTool  = "swarm_view_read"

	taskViewDescription = " If this client has its own task preview tool, pass view=panel and use that tool immediately when view.target is panel."
)

type appHost uint8

const (
	appUnavailable appHost = iota
	appAntigravity
	appClaudeDesktop
)

type taskViewArgs struct {
	View string `json:"view,omitempty" mcp:"Request the host's own preview tool when available." enum:"panel"`
}

func (a taskViewArgs) validate() error {
	if a.View != "" && a.View != "panel" {
		return protocol.Errorf(protocol.ErrInvalidArgument, "invalid view %q (want panel)", a.View)
	}
	return nil
}

func (s *Server) negotiateAppHost(params InitializeParams) appHost {
	if s.cfg.Mode != ModeLead || s.cfg.ViewMode == "off" || s.cfg.ViewMode == "browser" {
		return appUnavailable
	}
	extensions, _ := params.Capabilities["extensions"].(map[string]any)
	ui, ok := extensions[taskViewExtension].(map[string]any)
	if !ok {
		return appUnavailable
	}
	if declared, ok := ui["mimeTypes"]; ok {
		mimeTypes, _ := declared.([]any)
		if !slices.Contains(mimeTypes, any(taskViewMIME)) {
			return appUnavailable
		}
	}
	agy, _ := extensions[antigravityUI].(map[string]any)
	entrypoints, _ := agy["entrypoints"].([]any)
	if slices.Contains(entrypoints, any("aux_pane")) {
		return appAntigravity
	}
	switch strings.ToLower(strings.TrimSpace(params.ClientInfo.Name)) {
	case "claude-desktop", "claude desktop", "claude-ai", "claude.ai":
		return appClaudeDesktop
	default:
		// Generic inline rendering does not guarantee a task sidebar.
		return appUnavailable
	}
}

func (s *Server) initializeTaskView(params InitializeParams) *ResourcesCapability {
	host := s.negotiateAppHost(params)
	s.taskViewMu.Lock()
	s.appHost = host
	s.taskViews = nil
	s.taskViewMu.Unlock()
	if host == appUnavailable {
		return nil
	}
	return &ResourcesCapability{}
}

func (s *Server) taskViewHost() appHost {
	s.taskViewMu.Lock()
	defer s.taskViewMu.Unlock()
	return s.appHost
}

func (s *Server) taskView(ctx context.Context, taskID, preferred string) (*protocol.TaskView, map[string]any) {
	mode := s.cfg.ViewMode
	if taskID == "" || mode == "off" {
		return nil, nil
	}
	if mode != "browser" {
		if preferred == "panel" {
			mode = preferred
		}
		if viewID := s.bindTaskView(taskID); viewID != "" {
			return &protocol.TaskView{Target: "app"}, map[string]any{"swarxView": viewID}
		}
	}
	if s.cfg.OpenView == nil {
		return nil, nil
	}
	if mode == "" {
		mode = "auto"
	}
	return s.cfg.OpenView(ctx, taskID, mode), nil
}

func (s *Server) bindTaskView(taskID string) string {
	s.taskViewMu.Lock()
	defer s.taskViewMu.Unlock()
	if s.appHost == appUnavailable {
		return ""
	}
	if s.taskViews == nil {
		s.taskViews = make(map[string]string)
	}
	viewID := rand.Text()
	s.taskViews[viewID] = taskID
	return viewID
}

func taskViewToolMeta(host appHost) map[string]any {
	meta := map[string]any{"ui": map[string]any{"resourceUri": taskViewURI}}
	if host == appAntigravity {
		meta[antigravityUI] = map[string]any{
			"entrypoints": []map[string]string{{"type": "aux_pane", "title": "Swarx"}},
		}
	}
	return meta
}

func (s *Server) taskViewResource(id json.RawMessage, method string, raw json.RawMessage) Response {
	host := s.taskViewHost()
	if host == appUnavailable {
		return errorResponse(id, CodeMethodNotFound, "method not found: "+method, nil)
	}
	resource := Resource{URI: taskViewURI, Name: "Swarx task view", MIMEType: taskViewMIME}
	if method == "resources/list" {
		return okResponse(id, ResourcesListResult{Resources: []Resource{resource}})
	}
	var params struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(raw, &params); err != nil || params.URI != taskViewURI {
		return errorResponse(id, CodeInvalidParams, "unknown task view resource", nil)
	}
	contents := TextResource{URI: resource.URI, MIMEType: resource.MIMEType, Text: taskview.AppHTML()}
	if host == appClaudeDesktop {
		contents.Meta = map[string]any{"ui": map[string]string{"preferredDisplayMode": "fullscreen"}}
	}
	return okResponse(id, ReadResourceResult{Contents: []TextResource{contents}})
}

func (s *Server) registerTaskViewReadTool() {
	type readArgs struct {
		SinceSeq int64  `json:"since_seq,omitempty" mcp:"Only include new posts after this sequence."`
		ViewID   string `json:"view_id" mcp:"The task view credential issued to this app." required:"nonblank"`
	}
	schema, _ := toolSchema(reflect.TypeFor[readArgs](), ModeLead, false)
	schema["additionalProperties"] = false
	s.tools = append(s.tools, registeredTool{
		Tool: Tool{
			Name:        taskViewReadTool,
			Description: "Read the single task bound to this Swarx app view.",
			InputSchema: schema,
			Annotations: map[string]bool{"readOnlyHint": true, "openWorldHint": false},
			Meta:        map[string]any{"ui": map[string]any{"visibility": []string{"app"}}},
		},
		call: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var args readArgs
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&args); err != nil {
				return nil, protocol.WrapError(protocol.ErrInvalidArgument, "invalid task view arguments", err)
			}
			s.taskViewMu.Lock()
			taskID := s.taskViews[args.ViewID]
			s.taskViewMu.Unlock()
			if taskID == "" {
				return nil, &forbiddenError{msg: "invalid task view credential"}
			}
			detail, err := taskview.Read(ctx, s.backend, taskID, args.SinceSeq)
			if err != nil {
				return nil, err
			}
			return CallToolResult{
				Content:           []TextContent{{Type: "text", Text: "Swarx task view data"}},
				StructuredContent: detail,
			}, nil
		},
	})
}
