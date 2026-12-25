// Package client implements a thin Go stdlib Unix domain socket client for
// swarxd covering REST endpoints, SSE event streaming, and daemon lazy-start.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
)

const (
	HeaderContextSource = "X-Swarx-Context-Source"
	// EnvSocketPath overrides the default Unix socket path for swarxd.
	EnvSocketPath = "SWARX_SOCKET"
	// EnvStateDir selects the state directory and its default daemon socket.
	EnvStateDir = "SWARX_STATE_DIR"
	// EnvWorkerToken provides the worker bearer token for restricted worker calls.
	EnvWorkerToken = "SWARX_WORKER_TOKEN"

	// HeaderWorkerToken authenticates restricted worker-scoped daemon requests.
	HeaderWorkerToken = "X-Swarx-Worker-Token"
	// HeaderWorkerID identifies the worker making a scoped daemon request.
	HeaderWorkerID = "X-Swarx-Worker-ID"
	// HeaderBuildID advertises the running daemon's build fingerprint.
	HeaderBuildID = "X-Swarx-Build-ID"

	defaultDialTimeout    = 5 * time.Second
	defaultRequestTimeout = 30 * time.Second
	defaultStartTimeout   = 5 * time.Second
	defaultDaemonHost     = "swarxd"
)

// StartDaemonFunc starts swarxd for the given Unix socket path in the
// background. It is injectable for deterministic tests.
type StartDaemonFunc func(ctx context.Context, socketPath string) error

// Options configures a Client connecting to swarxd over a Unix socket.
type Options struct {
	// ContextSource identifies the foreground session for opt-in evidence sharing only.
	ContextSource string
	// SocketPath overrides DefaultSocketPath() when non-empty.
	SocketPath string
	// DisableAutoStart disables lazy-starting swarxd when the socket is
	// unreachable. By default auto-start is enabled.
	DisableAutoStart bool
	// StartTimeout bounds how long EnsureDaemon waits for /v2/health after
	// spawning swarxd. Defaults to 5s.
	StartTimeout time.Duration
	// RequestTimeout is applied to normal RPC calls when the caller's context
	// carries no deadline. Defaults to 30s.
	RequestTimeout time.Duration
	// DaemonBinary overrides os.Executable() when lazy-starting swarxd.
	DaemonBinary string
	// DaemonArgs overrides the default ["daemon", "--socket", socketPath] args.
	DaemonArgs []string
	// StartDaemon overrides process spawning during lazy-start (mainly for tests).
	StartDaemon StartDaemonFunc
	// WorkerToken attaches worker authentication headers to outgoing requests.
	WorkerToken string
	// WorkerID attaches X-Swarx-Worker-ID to outgoing requests.
	WorkerID string
	// DialContext optionally overrides Unix socket dialing (mainly for tests).
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

// Client is a thin Unix domain socket client for swarxd.
type Client struct {
	contextSource  string
	socketPath     string
	autoStart      bool
	startTimeout   time.Duration
	requestTimeout time.Duration
	daemonBinary   string
	daemonArgs     []string
	startDaemonFn  StartDaemonFunc
	workerToken    string
	workerID       string
	dialContext    func(ctx context.Context, network, addr string) (net.Conn, error)

	httpClient    *http.Client
	startMu       sync.Mutex
	daemonBuildID atomic.Value // stores string
}

// DaemonBuildID returns the build fingerprint most recently advertised by swarxd.
func (c *Client) DaemonBuildID() string {
	if c == nil {
		return ""
	}
	v, _ := c.daemonBuildID.Load().(string)
	return v
}

// DefaultStateDir returns SWARX_STATE_DIR if set, otherwise
// ~/.local/state/swarx.
func DefaultStateDir() string {
	if v := strings.TrimSpace(os.Getenv(EnvStateDir)); v != "" {
		return filepath.Clean(v)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), "swarx")
	}
	return filepath.Join(home, ".local", "state", "swarx")
}

// DefaultSocketPath is shared by the CLI, MCP and daemon. An explicit
// socket takes precedence over the socket in the selected state directory.
func DefaultSocketPath() string {
	if v := strings.TrimSpace(os.Getenv(EnvSocketPath)); v != "" {
		return filepath.Clean(v)
	}
	return filepath.Join(DefaultStateDir(), "swarxd.sock")
}

// New constructs a Client with the given options.
func New(opts Options) *Client {
	socketPath := strings.TrimSpace(opts.SocketPath)
	if socketPath == "" {
		socketPath = DefaultSocketPath()
	}
	startTimeout := opts.StartTimeout
	if startTimeout <= 0 {
		startTimeout = defaultStartTimeout
	}
	requestTimeout := opts.RequestTimeout
	if requestTimeout <= 0 {
		requestTimeout = defaultRequestTimeout
	}

	dialFn := opts.DialContext
	if dialFn == nil {
		dialer := &net.Dialer{Timeout: defaultDialTimeout}
		dialFn = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		}
	}

	transport := &http.Transport{
		DialContext:           dialFn,
		DisableCompression:    true,
		IdleConnTimeout:       60 * time.Second,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   16,
		ResponseHeaderTimeout: 0, // Allow long-polling Wait and SSE streams.
	}

	return &Client{
		contextSource:  opts.ContextSource,
		socketPath:     socketPath,
		autoStart:      !opts.DisableAutoStart,
		startTimeout:   startTimeout,
		requestTimeout: requestTimeout,
		daemonBinary:   opts.DaemonBinary,
		daemonArgs:     append([]string(nil), opts.DaemonArgs...),
		startDaemonFn:  opts.StartDaemon,
		workerToken:    opts.WorkerToken,
		workerID:       opts.WorkerID,
		dialContext:    dialFn,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   0, // Controlled per-request via context deadlines.
		},
	}
}

// SocketPath returns the configured Unix socket path.
func (c *Client) SocketPath() string {
	return c.socketPath
}

// Close releases idle HTTP connections held by the client.
func (c *Client) Close() error {
	if tr, ok := c.httpClient.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
	return nil
}

// --- Health ---

// Health checks swarxd health without triggering daemon lazy-start.
func (c *Client) Health(ctx context.Context) (*protocol.HealthResponse, error) {
	var resp protocol.HealthResponse
	if err := c.doJSONWithTimeout(ctx, http.MethodGet, protocol.PathHealth, nil, nil, &resp, false); err != nil {
		return nil, err
	}
	if resp.APIVersion != protocol.APIVersion {
		return nil, incompatibleDaemon()
	}
	return &resp, nil
}

func incompatibleDaemon() error {
	return protocol.Errorf(protocol.ErrConflict, "swarxd protocol mismatch: need API v%d. Restart the updated daemon after active sessions finish", protocol.APIVersion)
}

// Worktrees inspects managed checkouts, optionally removing eligible ones.
func (c *Client) Worktrees(ctx context.Context, req protocol.WorktreesRequest) (*protocol.WorktreesResponse, error) {
	return requestJSON[protocol.WorktreesResponse](ctx, c, http.MethodPost, protocol.PathWorktrees, nil, req)
}

// --- Profiles ---

// ListProfiles returns authorized profiles (and optionally detected local CLI
// candidates) for a workspace or task context.
func (c *Client) ListProfiles(ctx context.Context, req protocol.ListProfilesRequest) (*protocol.ListProfilesResponse, error) {
	return requestJSON[protocol.ListProfilesResponse](ctx, c, http.MethodPost, protocol.PathProfiles, nil, req)
}

// SetProfile adds or updates a profile entry in global or repo profiles.yaml.
func (c *Client) SetProfile(ctx context.Context, req protocol.SetProfileRequest) (*protocol.ProfileView, error) {
	return requestJSON[protocol.ProfileView](ctx, c, http.MethodPost, protocol.PathProfilesSet, nil, req)
}

// AllowProfiles narrows the repo-level allow_profiles list.
func (c *Client) AllowProfiles(ctx context.Context, req protocol.AllowProfilesRequest) (*protocol.ListProfilesResponse, error) {
	return requestJSON[protocol.ListProfilesResponse](ctx, c, http.MethodPost, protocol.PathProfilesAllow, nil, req)
}

// ValidateProfiles validates profiles.yaml schema, driver availability, and
// thinking-level compatibility.
func (c *Client) ValidateProfiles(ctx context.Context, req protocol.ValidateProfilesRequest) (*protocol.ValidateProfilesResponse, error) {
	return requestJSON[protocol.ValidateProfilesResponse](ctx, c, http.MethodPost, protocol.PathProfilesValidate, nil, req)
}

// --- Tasks ---

// ListTasksFilter filters tasks returned by ListTasks.
type ListTasksFilter struct {
	WorkspaceID   string
	WorkspacePath string
	Status        protocol.TaskStatus
}

// ListTasks returns tasks matching the optional filter.
func (c *Client) ListTasks(ctx context.Context, filter ListTasksFilter) (*protocol.ListTasksResponse, error) {
	q := queryValues(
		"workspace_id", filter.WorkspaceID,
		"workspace_path", filter.WorkspacePath,
		"status", string(filter.Status),
	)
	return requestJSON[protocol.ListTasksResponse](ctx, c, http.MethodGet, protocol.PathTasks, q, nil)
}

// CreateTask creates a new swarm task in a workspace.
func (c *Client) CreateTask(ctx context.Context, req protocol.CreateTaskRequest) (*protocol.CreateTaskResponse, error) {
	return requestJSON[protocol.CreateTaskResponse](ctx, c, http.MethodPost, protocol.PathTasks, nil, req)
}

// GetTask fetches the aggregated TaskSnapshot for a task.
func (c *Client) GetTask(ctx context.Context, taskID string) (*protocol.TaskSnapshot, error) {
	return requestResource[protocol.TaskSnapshot](ctx, c, taskResource, http.MethodGet, taskID, nil)
}

// DebugWorkerUsage returns only the usage reported by worker protocols.
func (c *Client) DebugWorkerUsage(ctx context.Context, taskID string) (*protocol.WorkerUsageReport, error) {
	return requestResource[protocol.WorkerUsageReport](ctx, c, taskResource, http.MethodGet, taskID, nil, "debug", "worker-usage")
}

// RenameTask updates a task's display title.
func (c *Client) RenameTask(ctx context.Context, taskID, title string) (*protocol.Task, error) {
	return requestResource[protocol.Task](ctx, c, taskResource, http.MethodPatch, taskID, protocol.UpdateTaskRequest{Title: title})
}

// ReopenTask transitions a completed task back into active state for a new
// collaboration round and returns the updated snapshot.
func (c *Client) ReopenTask(ctx context.Context, taskID string, req protocol.ReopenTaskRequest) (*protocol.TaskSnapshot, error) {
	return requestResource[protocol.TaskSnapshot](ctx, c, taskResource, http.MethodPost, taskID, req, "reopen")
}

// CompleteTask marks a task completed after lead final review.
func (c *Client) CompleteTask(ctx context.Context, taskID string, req protocol.CompleteTaskRequest) (*protocol.Task, error) {
	return requestResource[protocol.Task](ctx, c, taskResource, http.MethodPost, taskID, req, "complete")
}

func (c *Client) ArchiveTask(ctx context.Context, taskID string) (*protocol.TaskSnapshot, error) {
	return requestResource[protocol.TaskSnapshot](ctx, c, taskResource, http.MethodPost, taskID, struct{}{}, "archive")
}

func (c *Client) RestoreTask(ctx context.Context, taskID string) (*protocol.TaskSnapshot, error) {
	return requestResource[protocol.TaskSnapshot](ctx, c, taskResource, http.MethodPost, taskID, struct{}{}, "restore")
}

// CancelTask cancels the task and preserves its worktrees.
func (c *Client) CancelTask(ctx context.Context, taskID string, req protocol.CancelTaskRequest) (*protocol.Task, error) {
	return requestResource[protocol.Task](ctx, c, taskResource, http.MethodPost, taskID, req, "cancel")
}

// --- Workers ---

// SpawnWorker spawns a background worker on a task using an allowlisted profile.
func (c *Client) SpawnWorker(ctx context.Context, taskID string, req protocol.SpawnWorkerRequest) (*protocol.SpawnWorkerResponse, error) {
	return requestResource[protocol.SpawnWorkerResponse](ctx, c, taskResource, http.MethodPost, taskID, req, "workers")
}

// StopWorker stops a running or waiting worker.
func (c *Client) StopWorker(ctx context.Context, taskID, workerID string, req protocol.StopWorkerRequest) (*protocol.WorkerActionResponse, error) {
	return c.workerAction(ctx, taskID, workerID, "stop", req)
}

// RetryWorker retries a failed, stopped, or quota-exhausted worker.
func (c *Client) RetryWorker(ctx context.Context, taskID, workerID string, req protocol.RetryWorkerRequest) (*protocol.WorkerActionResponse, error) {
	return c.workerAction(ctx, taskID, workerID, "retry", req)
}

// SwitchProfile switches a worker to a new profile while preserving task context.
func (c *Client) SwitchProfile(ctx context.Context, taskID, workerID string, req protocol.SwitchProfileRequest) (*protocol.WorkerActionResponse, error) {
	return c.workerAction(ctx, taskID, workerID, "switch-profile", req)
}

func (c *Client) workerAction(ctx context.Context, taskID, workerID, action string, req any) (*protocol.WorkerActionResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	if err := requireID("worker_id", workerID); err != nil {
		return nil, err
	}
	return requestJSON[protocol.WorkerActionResponse](ctx, c, http.MethodPost, taskResource.path(taskID, "workers", workerID, action), nil, req)
}

// --- Board, Verification, Clarifications & Wait ---

// ListBoardOptions filters board posts returned by ListBoard.
type ListBoardOptions struct {
	SinceSeq int64
	Limit    int
	MemberID string
	Seqs     []int64
}

// ListBoard returns ordered append-only board posts for a task.
func (c *Client) ListBoard(ctx context.Context, taskID string, opts ListBoardOptions) (*protocol.ListBoardResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	if opts.SinceSeq < 0 || opts.Limit < 0 {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "since_seq and limit must be non-negative")
	}
	var seqs string
	if len(opts.Seqs) > 0 {
		if opts.SinceSeq != 0 || opts.Limit != 0 {
			return nil, protocol.NewError(protocol.ErrInvalidArgument, "seqs cannot be combined with since_seq or limit")
		}
		parts := make([]string, len(opts.Seqs))
		for i, seq := range opts.Seqs {
			if seq <= 0 {
				return nil, protocol.NewError(protocol.ErrInvalidArgument, "seqs must contain positive integers")
			}
			parts[i] = strconv.FormatInt(seq, 10)
		}
		seqs = strings.Join(parts, ",")
	}
	q := queryValues(
		"since_seq", posInt64(opts.SinceSeq),
		"limit", posInt64(int64(opts.Limit)),
		"member_id", opts.MemberID,
		"seqs", seqs,
	)
	return requestJSON[protocol.ListBoardResponse](ctx, c, http.MethodGet, taskResource.path(taskID, "board"), q, nil)
}

// PostMessage appends a new message to a task's board.
func (c *Client) PostMessage(ctx context.Context, taskID string, req protocol.PostMessageRequest) (*protocol.PostMessageResponse, error) {
	return requestResource[protocol.PostMessageResponse](ctx, c, taskResource, http.MethodPost, taskID, req, "board")
}

// Submit delivers work against an assignment without staging or committing files.
func (c *Client) Submit(ctx context.Context, taskID string, req protocol.SubmitRequest) (*protocol.SubmitResponse, error) {
	return requestResource[protocol.SubmitResponse](ctx, c, taskResource, http.MethodPost, taskID, req, "submit")
}

// Verdict judges one delivery or a named group of deliveries.
func (c *Client) Verdict(ctx context.Context, taskID string, req protocol.VerdictRequest) (*protocol.VerdictResponse, error) {
	if req.AssignmentSeq != 0 {
		if req.AssignmentSeq < 0 || req.DeliverySeq != 0 || len(req.DeliverySeqs) > 0 || req.Result != protocol.VerdictDiscard {
			return nil, protocol.NewError(protocol.ErrInvalidArgument, "assignment_seq is only for discarding an unsubmitted assignment")
		}
	} else if (req.DeliverySeq == 0) == (len(req.DeliverySeqs) == 0) || req.DeliverySeq < 0 {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "provide delivery_seq or delivery_seqs")
	}
	for _, seq := range req.DeliverySeqs {
		if seq <= 0 {
			return nil, protocol.NewError(protocol.ErrInvalidArgument, "delivery_seqs must be positive")
		}
	}
	return requestResource[protocol.VerdictResponse](ctx, c, taskResource, http.MethodPost, taskID, req, "verdict")
}

// AskLead raises a design/requirements clarification question from a worker.
func (c *Client) AskLead(ctx context.Context, taskID string, req protocol.AskLeadRequest) (*protocol.PostMessageResponse, error) {
	return requestResource[protocol.PostMessageResponse](ctx, c, taskResource, http.MethodPost, taskID, req, "ask-lead")
}

// Wait blocks until the next actionable WaitEvent or timeout heartbeat.
func (c *Client) Wait(ctx context.Context, taskID string, req protocol.WaitRequest) (*protocol.WaitResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	return waitFor[protocol.WaitResponse](ctx, c, taskResource.path(taskID, "wait"), req, req.TimeoutSeconds)
}

func (c *Client) Overview(ctx context.Context, req protocol.OverviewRequest) (*protocol.OverviewResponse, error) {
	if _, err := req.IDs(); err != nil {
		return nil, err
	}
	return waitFor[protocol.OverviewResponse](ctx, c, protocol.PathTasks+"/status", req, req.TimeoutSeconds)
}

func (c *Client) WaitMany(ctx context.Context, req protocol.WaitManyRequest) (*protocol.WaitManyResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	return waitFor[protocol.WaitManyResponse](ctx, c, protocol.PathTasks+"/wait", req, req.TimeoutSeconds)
}

func waitFor[T any](ctx context.Context, c *Client, path string, req any, seconds int) (*T, error) {
	waitCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		timeout := 75 * time.Second
		if seconds > 0 {
			timeout = time.Duration(seconds)*time.Second + 15*time.Second
		}
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	var resp T
	if err := c.doJSONWithContext(waitCtx, http.MethodPost, path, nil, req, &resp, c.autoStart); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Merge merges a verified worktree branch into the main branch/workspace.
func (c *Client) Merge(ctx context.Context, taskID string, req protocol.MergeRequest) (*protocol.MergeResponse, error) {
	if !req.UserAuthorized {
		return nil, protocol.NewError(protocol.ErrMergeNotAuthorized, "merge requires explicit user authorization")
	}
	if strings.TrimSpace(req.ExpectedSHA) == "" || strings.TrimSpace(req.TargetBranch) == "" || (strings.TrimSpace(req.WorkerID) == "" && strings.TrimSpace(req.WorkerName) == "") {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "merge requires a worker, expected_sha and target_branch")
	}
	return requestResource[protocol.MergeResponse](ctx, c, taskResource, http.MethodPost, taskID, req, "merge")
}

// DiffOptions filters diffs returned by Diff.
type DiffOptions struct {
	WorkerID   string
	WorkerName string
}

// Diff fetches branch/workspace diffs for a task.
func (c *Client) Diff(ctx context.Context, taskID string, opts DiffOptions) (*protocol.DiffResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	q := queryValues("worker_id", opts.WorkerID, "worker_name", opts.WorkerName)
	return requestJSON[protocol.DiffResponse](ctx, c, http.MethodGet, taskResource.path(taskID, "diff"), q, nil)
}

// --- Internal HTTP Helpers ---

func requestJSON[T any](ctx context.Context, c *Client, method, path string, query url.Values, reqBody any) (*T, error) {
	var resp T
	if err := c.doJSON(ctx, method, path, query, reqBody, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, query url.Values, reqBody, out any) error {
	return c.doJSONWithTimeout(ctx, method, path, query, reqBody, out, c.autoStart)
}

func (c *Client) doJSONWithTimeout(ctx context.Context, method, path string, query url.Values, reqBody, out any, allowAutoStart bool) error {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.requestTimeout)
		defer cancel()
	}
	return c.doJSONWithContext(ctx, method, path, query, reqBody, out, allowAutoStart)
}

func (c *Client) doJSONWithContext(ctx context.Context, method, path string, query url.Values, reqBody, out any, allowAutoStart bool) error {
	var payload []byte
	if reqBody != nil {
		var err error
		payload, err = json.Marshal(reqBody)
		if err != nil {
			return protocol.WrapError(protocol.ErrInvalidArgument, "encode request body", err)
		}
	}

	_, contextControl := reqBody.(protocol.ContextControlRequest)
	resp, err := c.sendRequest(ctx, method, path, query, payload, allowAutoStart, contextControl)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return protocol.WrapError(protocol.ErrInternal, "read daemon response", err)
	}

	if resp.StatusCode >= 400 {
		return decodeHTTPError(resp.StatusCode, body)
	}

	if out == nil || len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return protocol.WrapError(protocol.ErrInternal, fmt.Sprintf("decode %s %s response", method, path), err)
	}
	return nil
}

func (c *Client) sendRequest(ctx context.Context, method, path string, query url.Values, payload []byte, allowAutoStart, contextControl bool) (*http.Response, error) {
	return withAutoStart(ctx, c, allowAutoStart, func() (*http.Response, error) {
		var bodyReader io.Reader
		if payload != nil {
			bodyReader = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, buildURL(path, query), bodyReader)
		if err != nil {
			return nil, protocol.WrapError(protocol.ErrInvalidArgument, "build daemon request", err)
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Accept", "application/json")
		c.applyAuthHeaders(req)
		if contextControl && c.contextSource != "" {
			req.Header.Set(HeaderContextSource, c.contextSource)
		}
		resp, err := c.httpClient.Do(req)
		if err == nil && resp != nil {
			if bid := strings.TrimSpace(resp.Header.Get(HeaderBuildID)); bid != "" {
				c.daemonBuildID.Store(bid)
			}
		}
		return resp, err
	})
}

func withAutoStart[T any](ctx context.Context, c *Client, allowAutoStart bool, attempt func() (T, error)) (T, error) {
	res, err := attempt()
	if err != nil && allowAutoStart && isDaemonUnreachable(err) && ctx.Err() == nil {
		if startErr := c.EnsureDaemon(ctx); startErr != nil {
			var zero T
			return zero, startErr
		}
		res, err = attempt()
	}
	if err != nil {
		var zero T
		var pe *protocol.Error
		if errors.As(err, &pe) {
			return zero, err
		}
		return zero, classifyTransportError(ctx, err, c.socketPath)
	}
	return res, nil
}

func (c *Client) applyAuthHeaders(req *http.Request) {
	h := req.Header
	if c.workerToken != "" {
		h.Set(HeaderWorkerToken, c.workerToken)
		h.Set("Authorization", "Bearer "+c.workerToken)
	}
	if c.workerID != "" {
		h.Set(HeaderWorkerID, c.workerID)
	}
}

func queryValues(kv ...string) url.Values {
	var q url.Values
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] == "" {
			continue
		}
		if q == nil {
			q = url.Values{}
		}
		q.Set(kv[i], kv[i+1])
	}
	return q
}

func posInt64(v int64) string {
	if v > 0 {
		return strconv.FormatInt(v, 10)
	}
	return ""
}

func buildURL(path string, query url.Values) string {
	u := "http://" + defaultDaemonHost + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	return u
}

type resource struct {
	basePath string
	idName   string
}

var taskResource = resource{protocol.PathTasks, "task_id"}

func requestResource[T any](ctx context.Context, c *Client, res resource, method, id string, body any, parts ...string) (*T, error) {
	if err := requireID(res.idName, id); err != nil {
		return nil, err
	}
	return requestJSON[T](ctx, c, method, res.path(id, parts...), nil, body)
}

func (res resource) path(id string, parts ...string) string {
	segs := make([]string, 0, 2+len(parts))
	segs = append(segs, res.basePath, url.PathEscape(id))
	for _, p := range parts {
		segs = append(segs, url.PathEscape(p))
	}
	return strings.Join(segs, "/")
}

func requireID(name, value string) error {
	if strings.TrimSpace(value) == "" {
		return protocol.Errorf(protocol.ErrInvalidArgument, "%s is required", name)
	}
	return nil
}

func decodeHTTPError(status int, body []byte) error {
	var env protocol.ErrorEnvelope
	if len(body) > 0 && json.Unmarshal(body, &env) == nil && env.Error != nil && (env.Error.Code != "" || env.Error.Message != "") {
		if env.Error.Code == "" {
			env.Error.Code = errorCodeForHTTPStatus(status)
		}
		return env.Error
	}
	var direct protocol.Error
	if len(body) > 0 && json.Unmarshal(body, &direct) == nil && direct.Code != "" {
		return &direct
	}
	if status == http.StatusNotFound && (len(body) == 0 || strings.TrimSpace(string(body)) == "404 page not found") {
		return incompatibleDaemon()
	}
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		msg = http.StatusText(status)
	}
	return protocol.NewError(errorCodeForHTTPStatus(status), msg)
}

func errorCodeForHTTPStatus(status int) protocol.ErrorCode {
	switch status {
	case http.StatusBadRequest:
		return protocol.ErrInvalidArgument
	case http.StatusUnauthorized:
		return protocol.ErrUnauthorized
	case http.StatusForbidden:
		return protocol.ErrForbidden
	case http.StatusNotFound:
		return protocol.ErrNotFound
	case http.StatusConflict:
		return protocol.ErrConflict
	case http.StatusTooManyRequests:
		return protocol.ErrQuotaExhausted
	case http.StatusGatewayTimeout:
		return protocol.ErrTimeout
	case http.StatusServiceUnavailable:
		return protocol.ErrDaemonUnavailable
	default:
		return protocol.ErrInternal
	}
}

func classifyTransportError(ctx context.Context, err error, socketPath string) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return protocol.WrapError(protocol.ErrTimeout, "daemon request timed out", err)
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return protocol.WrapError(protocol.ErrTimeout, "daemon request cancelled", err)
	}
	if isDaemonUnreachable(err) {
		return protocol.WrapError(protocol.ErrDaemonUnavailable, fmt.Sprintf("swarxd unavailable at %s", socketPath), err).WithRetryable(true)
	}
	return protocol.WrapError(protocol.ErrDaemonUnavailable, "daemon transport error", err).WithRetryable(true)
}
