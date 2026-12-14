package client

import (
	"context"
	"net/http"

	"github.com/stillpluto/swarx/internal/protocol"
)

func (c *Client) ControlContext(ctx context.Context, taskID string, req protocol.ContextControlRequest) (*protocol.ContextStatus, error) {
	return requestResource[protocol.ContextStatus](ctx, c, taskResource, http.MethodPost, taskID, req, "context")
}

// A Hook must not launch a daemon or driver just to hand off an observation.
func (c *Client) IngestContext(ctx context.Context, req protocol.ContextIngestRequest) (*protocol.ContextIngestResponse, error) {
	var res protocol.ContextIngestResponse
	if err := c.doJSONWithTimeout(ctx, http.MethodPost, protocol.PathContextIngest, nil, req, &res, false); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) SearchContext(ctx context.Context, taskID string, req protocol.SearchContextRequest) (*protocol.SearchContextResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	return requestResource[protocol.SearchContextResponse](ctx, c, taskResource, http.MethodPost, taskID, req, "context", "search")
}
