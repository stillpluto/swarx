package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
)

const maxJSONBodyBytes = 8 << 20

type apiFunc func(http.ResponseWriter, *http.Request) error
type taskAPIFunc func(http.ResponseWriter, *http.Request, string) error

func (s *Server) buildHandler() http.Handler {
	mux := http.NewServeMux()

	// Health and profiles
	mux.HandleFunc("GET "+protocol.PathHealth, s.handleHealth)
	mux.HandleFunc("POST "+protocol.PathProfiles, userJSONHandler(s, http.StatusOK, true, s.coord.ListProfiles))
	mux.HandleFunc("POST "+protocol.PathProfilesSet, userJSONHandler(s, http.StatusOK, false, s.coord.SetProfile))
	mux.HandleFunc("POST "+protocol.PathProfilesAllow, userJSONHandler(s, http.StatusOK, false, s.coord.AllowProfiles))
	mux.HandleFunc("POST "+protocol.PathProfilesValidate, userJSONHandler(s, http.StatusOK, true, s.coord.ValidateProfiles))

	mux.HandleFunc("POST "+protocol.PathWorktrees, userJSONHandler(s, http.StatusOK, true, s.coord.Worktrees))

	// Task evidence has no board or event-stream side effects.
	mux.HandleFunc("POST "+protocol.PathContextIngest, s.userAPI(s.handleContextIngest))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/context", s.taskRoute(false, s.handleContext))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/context/search", s.taskRoute(true, s.handleSearchContext))

	// Tasks collection & subroutes
	mux.HandleFunc("GET "+protocol.PathTasks, s.userAPI(s.handleListTasks))
	mux.HandleFunc("POST "+protocol.PathTasks, userJSONHandler(s, http.StatusCreated, false, s.coord.CreateTask))
	mux.HandleFunc("POST "+protocol.PathTasks+"/wait", userJSONHandler(s, http.StatusOK, false, s.handleWaitMany))
	mux.HandleFunc("POST "+protocol.PathTasks+"/status", userJSONHandler(s, http.StatusOK, false, s.handleOverview))
	mux.HandleFunc("GET "+protocol.PathTasks+"/{taskID}", s.taskRoute(false, s.handleGetTask))
	mux.HandleFunc("GET "+protocol.PathTasks+"/{taskID}/debug/worker-usage", s.taskRoute(false, s.handleWorkerUsage))
	mux.HandleFunc("PATCH "+protocol.PathTasks+"/{taskID}", s.taskRoute(false, s.handleRenameTask))

	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/complete", taskJSONHandler(s, http.StatusOK, true, s.coord.CompleteTask))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/reopen", taskJSONHandler(s, http.StatusOK, true, s.coord.ReopenTask))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/archive", taskJSONHandler(s, http.StatusOK, true, s.coord.ArchiveTask))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/restore", taskJSONHandler(s, http.StatusOK, true, s.coord.RestoreTask))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/cancel", taskJSONHandler(s, http.StatusOK, false, s.coord.CancelTask))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/merge", taskJSONHandler(s, http.StatusOK, true, s.coord.MergeWorker))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/wait", s.taskRoute(false, s.handleTaskWait))
	mux.HandleFunc("GET "+protocol.PathTasks+"/{taskID}/diff", s.taskRoute(true, s.handleTaskDiff))

	mux.HandleFunc("GET "+protocol.PathTasks+"/{taskID}/board", s.taskRoute(true, s.handleListTaskBoard))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/board", s.taskRoute(true, serveWorkerTaskPost(s, http.StatusCreated, prepareBoardPost, s.coord.PostMessage)))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/submit", s.taskRoute(true, serveWorkerTaskPost(s, http.StatusOK, prepareSubmit, s.coord.Submit)))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/verdict", s.taskRoute(true, serveWorkerTaskPost(s, http.StatusOK, prepareVerdict, s.coord.Verdict)))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/ask-lead", s.taskRoute(true, serveWorkerTaskPost(s, http.StatusOK, prepareAskLead, s.coord.AskLead)))

	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/workers", taskJSONHandler(s, http.StatusCreated, false, s.coord.SpawnWorker))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/workers/{workerID}/stop", taskResourceJSONHandler(s, "workerID", true, s.coord.StopWorker))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/workers/{workerID}/retry", taskResourceJSONHandler(s, "workerID", true, s.coord.RetryWorker))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/workers/{workerID}/switch-profile", taskResourceJSONHandler(s, "workerID", false, s.coord.SwitchWorkerProfile))

	// Real-time SSE stream
	mux.HandleFunc("GET "+protocol.PathEvents, s.handleEventsSSE)

	if s.buildID == "" {
		return mux
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(client.HeaderBuildID, s.buildID)
		mux.ServeHTTP(w, r)
	})
}

// --- Route Middleware ---

func handleAPI(fn apiFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := fn(w, r); err != nil {
			writeError(w, err)
		}
	}
}

func (s *Server) userAPI(fn apiFunc) http.HandlerFunc {
	return handleAPI(func(w http.ResponseWriter, r *http.Request) error {
		if err := s.rejectIfWorkerRequest(r); err != nil {
			return err
		}
		return fn(w, r)
	})
}

func (s *Server) taskRoute(allowWorker bool, fn taskAPIFunc) http.HandlerFunc {
	return handleAPI(func(w http.ResponseWriter, r *http.Request) error {
		taskID := strings.TrimSpace(r.PathValue("taskID"))
		if taskID == "" {
			return protocol.NewError(protocol.ErrInvalidArgument, "task_id is required")
		}
		if !allowWorker {
			if err := s.rejectIfWorkerRequest(r); err != nil {
				return err
			}
		}
		return fn(w, r, taskID)
	})
}

// --- Health ---

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, protocol.HealthResponse{
		Status:     "ok",
		Version:    s.version,
		BuildID:    s.buildID,
		PID:        os.Getpid(),
		StartedAt:  s.startedAt,
		SocketPath: s.socketPath,
		DBPath:     s.dbPath,
		APIVersion: protocol.APIVersion,
	})
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	wsID := strings.TrimSpace(q.Get("workspace_id"))
	wsPath := strings.TrimSpace(q.Get("workspace_path"))
	status := protocol.TaskStatus(strings.TrimSpace(q.Get("status")))
	if status != "" && !status.Valid() {
		return protocol.Errorf(protocol.ErrInvalidArgument, "invalid status filter %q", status)
	}
	resp, err := s.coord.ListTasks(r.Context(), wsID, wsPath, status)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, resp)
	return nil
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request, taskID string) error {
	snap, err := s.coord.GetTaskSnapshot(r.Context(), taskID)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, snap)
	return nil
}

func (s *Server) handleRenameTask(w http.ResponseWriter, r *http.Request, taskID string) error {
	var req protocol.UpdateTaskRequest
	if err := decodeJSONBody(r, &req, false); err != nil {
		return err
	}
	task, err := s.coord.RenameTask(r.Context(), taskID, req.Title)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, task)
	return nil
}

func (s *Server) handleOverview(ctx context.Context, req protocol.OverviewRequest) (protocol.OverviewResponse, error) {
	ctx, cancel := s.withShutdownCancel(ctx)
	defer cancel()
	return s.coord.Overview(ctx, req)
}

func (s *Server) handleWaitMany(ctx context.Context, req protocol.WaitManyRequest) (protocol.WaitManyResponse, error) {
	ctx, cancel := s.withShutdownCancel(ctx)
	defer cancel()
	events, err := s.coord.WaitMany(ctx, req.TaskIDs, time.Duration(req.TimeoutSeconds)*time.Second)
	return protocol.WaitManyResponse{Events: events}, err
}

func (s *Server) handleTaskWait(w http.ResponseWriter, r *http.Request, taskID string) error {
	var req protocol.WaitRequest
	if err := decodeJSONBody(r, &req, true); err != nil {
		return err
	}
	var timeout time.Duration
	if req.TimeoutSeconds > 0 {
		timeout = time.Duration(req.TimeoutSeconds) * time.Second
	}
	waitCtx, cancel := s.withShutdownCancel(r.Context())
	defer cancel()
	ev, err := s.coord.Wait(waitCtx, taskID, req.SinceSeq, timeout)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, protocol.WaitResponse{Event: ev})
	return nil
}

func (s *Server) handleTaskDiff(w http.ResponseWriter, r *http.Request, taskID string) error {
	actor, _, err := s.authenticateWorkerRequest(r, taskID)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	resp, err := s.coord.DiffForMember(r.Context(), taskID, actor, strings.TrimSpace(q.Get("worker_id")), strings.TrimSpace(q.Get("worker_name")))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, resp)
	return nil
}

func (s *Server) handleListTaskBoard(w http.ResponseWriter, r *http.Request, taskID string) error {
	workerID, isWorker, err := s.authenticateWorkerRequest(r, taskID)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	if q.Has("thread") {
		return protocol.NewError(protocol.ErrInvalidArgument, "unknown board filter")
	}
	memberID := strings.TrimSpace(q.Get("member_id"))
	if isWorker {
		memberID = workerID
	}
	if q.Has("seqs") {
		if strings.TrimSpace(q.Get("since_seq")) != "" || strings.TrimSpace(q.Get("limit")) != "" {
			return protocol.NewError(protocol.ErrInvalidArgument, "seqs cannot be combined with since_seq or limit")
		}
		seqs, err := parsePositiveSeqs(q.Get("seqs"))
		if err != nil {
			return err
		}
		resp, err := s.coord.ReadBoard(r.Context(), taskID, memberID, 0, 0, seqs)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, resp)
		return nil
	}
	sinceSeq, err := parseNonNegInt64(q.Get("since_seq"), "since_seq")
	if err != nil {
		return err
	}
	limit, err := parseNonNegInt64(q.Get("limit"), "limit")
	if err != nil {
		return err
	}
	resp, err := s.coord.ReadBoard(r.Context(), taskID, memberID, sinceSeq, int(limit), nil)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, resp)
	return nil
}

func parsePositiveSeqs(raw string) ([]int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "seqs must not be empty")
	}
	parts := strings.Split(raw, ",")
	seqs := make([]int64, 0, len(parts))
	for _, part := range parts {
		p := strings.TrimSpace(part)
		if p == "" {
			return nil, protocol.Errorf(protocol.ErrInvalidArgument, "invalid seqs %q", raw)
		}
		v, err := strconv.ParseInt(p, 10, 64)
		if err != nil || v <= 0 {
			return nil, protocol.Errorf(protocol.ErrInvalidArgument, "invalid seq %q in seqs", p)
		}
		seqs = append(seqs, v)
	}
	return seqs, nil
}

func parseNonNegInt64(raw, name string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return 0, protocol.Errorf(protocol.ErrInvalidArgument, "invalid %s %q", name, raw)
	}
	return v, nil
}

func prepareBoardPost(req *protocol.PostMessageRequest, workerID string, isWorker bool) error {
	if isWorker {
		req.AuthorID = workerID
		if req.Kind != "" && req.Kind != protocol.PostProgress {
			return protocol.NewError(protocol.ErrForbidden, "worker posts only allow progress")
		}
	} else {
		req.AuthorID = protocol.MemberLead
	}
	return nil
}

func prepareSubmit(req *protocol.SubmitRequest, workerID string, isWorker bool) error {
	if !isWorker {
		return protocol.NewError(protocol.ErrForbidden, "submissions require worker credentials")
	}
	req.WorkerID = workerID
	return nil
}

func prepareVerdict(req *protocol.VerdictRequest, workerID string, isWorker bool) error {
	req.ActorID = protocol.MemberLead
	if isWorker {
		req.ActorID = workerID
	}
	return nil
}

func prepareAskLead(req *protocol.AskLeadRequest, workerID string, isWorker bool) error {
	if !isWorker {
		return protocol.NewError(protocol.ErrForbidden, "questions require worker credentials")
	}
	req.WorkerID = workerID
	return nil
}

// --- Real-Time SSE Stream (GET /v2/events) ---

func (s *Server) handleEventsSSE(w http.ResponseWriter, r *http.Request) {
	if err := s.rejectIfWorkerRequest(r); err != nil {
		writeError(w, err)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, protocol.NewError(protocol.ErrInternal, "response writer does not support SSE flushing"))
		return
	}

	q := r.URL.Query()
	taskID := strings.TrimSpace(q.Get("task_id"))
	lastEventID := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if lastEventID == "" {
		lastEventID = strings.TrimSpace(q.Get("last_event_id"))
	}

	ch, replay, unsub := s.coord.Events().Subscribe(taskID, lastEventID, 64)
	defer unsub()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, ": connected\n\n")
	flusher.Flush()

	for _, ev := range replay {
		if err := writeSSEEvent(w, flusher, ev); err != nil {
			return
		}
	}

	ticker := time.NewTicker(s.sseKeepalive)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.shutdownCh:
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if err := writeSSEEvent(w, flusher, ev); err != nil {
				return
			}
		case <-ticker.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func writeSSEEvent(w io.Writer, flusher http.Flusher, ev protocol.StreamEvent) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	var sb strings.Builder
	if ev.ID != "" {
		sb.WriteString("id: ")
		sb.WriteString(ev.ID)
		sb.WriteByte('\n')
	}
	if ev.Type != "" {
		sb.WriteString("event: ")
		sb.WriteString(string(ev.Type))
		sb.WriteByte('\n')
	}
	sb.WriteString("data: ")
	sb.Write(b)
	sb.WriteString("\n\n")
	if _, err := io.WriteString(w, sb.String()); err != nil {
		return err
	}
	flusher.Flush()
	return nil
}

// --- Worker Isolation & Auth Helpers ---

func extractWorkerAuth(r *http.Request) (workerID string, token string, isWorkerReq bool) {
	workerID = strings.TrimSpace(r.Header.Get(client.HeaderWorkerID))
	token = strings.TrimSpace(r.Header.Get(client.HeaderWorkerToken))
	if token == "" {
		if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(auth, "Bearer ") {
			token = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		}
	}
	return workerID, token, workerID != "" || token != ""
}

func (s *Server) rejectIfWorkerRequest(r *http.Request) error {
	if _, _, isWorker := extractWorkerAuth(r); isWorker {
		return protocol.NewError(protocol.ErrForbidden, "background workers are forbidden from calling privileged lead/admin endpoints")
	}
	return nil
}

// Task posts decode the payload before checking the optional worker credentials.
func (s *Server) readTaskPost(r *http.Request, taskID string, req any) (string, bool, error) {
	if err := decodeJSONBody(r, req, false); err != nil {
		return "", false, err
	}
	return s.authenticateWorkerRequest(r, taskID)
}

func (s *Server) authenticateWorkerRequest(r *http.Request, taskID string) (string, bool, error) {
	scope, isWorker, err := s.workerScope(r, taskID)
	return scope.worker.ID, isWorker, err
}

type workerScope struct {
	worker protocol.Worker
	task   protocol.Task
}

func (s *Server) workerScope(r *http.Request, taskID string) (workerScope, bool, error) {
	workerID, token, isWorker := extractWorkerAuth(r)
	if !isWorker {
		return workerScope{}, false, nil
	}
	if workerID == "" {
		return workerScope{}, true, protocol.NewError(protocol.ErrUnauthorized, "missing X-Swarx-Worker-ID header")
	}
	w, err := s.store.GetWorker(r.Context(), workerID)
	if protocol.IsCode(err, protocol.ErrNotFound) {
		return workerScope{}, true, protocol.Errorf(protocol.ErrUnauthorized, "unknown worker %q", workerID)
	}
	if err != nil {
		return workerScope{}, true, err
	}
	if !s.coord.ValidateWorkerToken(w.ID, token) {
		return workerScope{}, true, protocol.NewError(protocol.ErrUnauthorized, "invalid or missing worker bearer token")
	}
	if taskID != "" && w.TaskID != taskID {
		return workerScope{}, true, protocol.Errorf(protocol.ErrForbidden, "worker %q is not authorized for task %q", w.ID, taskID)
	}
	task, err := s.store.GetTask(r.Context(), w.TaskID)
	if err != nil {
		return workerScope{}, true, err
	}
	if task.Status.Closed() || task.Round != w.Round {
		return workerScope{}, true, protocol.NewError(protocol.ErrForbidden, "worker credentials belong to a previous round")
	}
	return workerScope{worker: w, task: task}, true, nil
}

func (s *Server) withShutdownCancel(ctx context.Context) (context.Context, context.CancelFunc) {
	cctx, cancel := context.WithCancel(ctx)
	go func() {
		select {
		case <-s.shutdownCh:
			cancel()
		case <-cctx.Done():
		}
	}()
	return cctx, cancel
}

// --- JSON Helpers ---

func userJSONHandler[Req, Resp any](s *Server, status int, allowEmpty bool, action func(context.Context, Req) (Resp, error)) http.HandlerFunc {
	return s.userAPI(func(w http.ResponseWriter, r *http.Request) error {
		return serveJSON(w, r, status, allowEmpty, action)
	})
}

func taskJSONHandler[Req, Resp any](s *Server, status int, allowEmpty bool, action func(context.Context, string, Req) (Resp, error)) http.HandlerFunc {
	return s.taskRoute(false, func(w http.ResponseWriter, r *http.Request, taskID string) error {
		return serveJSON(w, r, status, allowEmpty, func(ctx context.Context, req Req) (Resp, error) {
			return action(ctx, taskID, req)
		})
	})
}

func taskResourceJSONHandler[Req, Resp any](s *Server, param string, allowEmpty bool, action func(context.Context, string, string, Req) (Resp, error)) http.HandlerFunc {
	return s.taskRoute(false, func(w http.ResponseWriter, r *http.Request, taskID string) error {
		resourceID := strings.TrimSpace(r.PathValue(param))
		return serveJSON(w, r, http.StatusOK, allowEmpty, func(ctx context.Context, req Req) (Resp, error) {
			return action(ctx, taskID, resourceID, req)
		})
	})
}

func serveWorkerTaskPost[Req, Resp any](
	s *Server,
	status int,
	prepare func(*Req, string, bool) error,
	action func(context.Context, string, Req) (Resp, error),
) taskAPIFunc {
	return func(w http.ResponseWriter, r *http.Request, taskID string) error {
		var req Req
		workerID, isWorker, err := s.readTaskPost(r, taskID, &req)
		if err != nil {
			return err
		}
		if err := prepare(&req, workerID, isWorker); err != nil {
			return err
		}
		resp, err := action(r.Context(), taskID, req)
		if err != nil {
			return err
		}
		writeJSON(w, status, resp)
		return nil
	}
}

func serveJSON[Req, Resp any](w http.ResponseWriter, r *http.Request, status int, allowEmpty bool, action func(context.Context, Req) (Resp, error)) error {
	var req Req
	if err := decodeJSONBody(r, &req, allowEmpty); err != nil {
		return err
	}
	resp, err := action(r.Context(), req)
	if err != nil {
		return err
	}
	writeJSON(w, status, resp)
	return nil
}

func decodeJSONBody(r *http.Request, dst any, allowEmpty bool) error {
	if r.Body == nil {
		if allowEmpty {
			return nil
		}
		return protocol.NewError(protocol.ErrInvalidArgument, "request body is required")
	}
	defer r.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(r.Body, maxJSONBodyBytes))
	if err != nil {
		return protocol.WrapError(protocol.ErrInvalidArgument, "read request body", err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		if allowEmpty {
			return nil
		}
		return protocol.NewError(protocol.ErrInvalidArgument, "request body must not be empty")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil || !json.Valid(raw) {
		return protocol.WrapError(protocol.ErrInvalidArgument, "invalid JSON request body", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	if err == nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	var pe *protocol.Error
	if !errors.As(err, &pe) {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			pe = protocol.WrapError(protocol.ErrTimeout, "request timed out or cancelled", err)
		} else {
			pe = protocol.WrapError(protocol.ErrInternal, err.Error(), err)
		}
	}
	writeJSON(w, pe.HTTPStatus(), protocol.ErrorEnvelope{Error: pe})
}
