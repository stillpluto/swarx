package daemon

import (
	"net/http"
	"strings"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/evidence"
	"github.com/stillpluto/swarx/internal/protocol"
)

func (s *Server) handleContext(w http.ResponseWriter, r *http.Request, id string) error {
	var req protocol.ContextControlRequest
	if err := decodeJSONBody(r, &req, false); err != nil {
		return err
	}
	status, err := s.coord.ControlContext(r.Context(), id, strings.TrimSpace(r.Header.Get(client.HeaderContextSource)), req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, status)
	return nil
}

func (s *Server) handleContextIngest(w http.ResponseWriter, r *http.Request) error {
	var req protocol.ContextIngestRequest
	r.Body = http.MaxBytesReader(w, r.Body, evidence.MaxHookBytes)
	if err := decodeJSONBody(r, &req, false); err != nil {
		return err
	}
	taskID, generation := s.coord.ContextTask(req)
	if taskID == "" {
		writeJSON(w, http.StatusOK, protocol.ContextIngestResponse{})
		return nil
	}
	result, err := s.coord.IngestContext(r.Context(), taskID, generation, req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, result)
	return nil
}

func (s *Server) handleSearchContext(w http.ResponseWriter, r *http.Request, taskID string) error {
	var req protocol.SearchContextRequest
	if err := decodeJSONBody(r, &req, false); err != nil {
		return err
	}
	scope, isWorker, err := s.workerScope(r, taskID)
	if err != nil {
		return err
	}
	_, token, _ := extractWorkerAuth(r)
	worker := scope.worker
	if !isWorker || !s.coord.WorkerCanReadContext(worker.ID, token) {
		return protocol.NewError(protocol.ErrForbidden, "only a worker launched with task evidence can read it")
	}
	if scope.task.Status.Closed() || (!worker.Status.Active() && !worker.Status.Blocked() && worker.Status != protocol.WorkerIdle) {
		return protocol.NewError(protocol.ErrForbidden, "task evidence is restricted to current workers in an open round")
	}
	result, err := s.store.SearchContext(r.Context(), worker.TaskID, worker.Round, req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, result)
	return nil
}
