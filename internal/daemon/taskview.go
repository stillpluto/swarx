package daemon

import (
	"crypto/rand"
	"errors"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/web/taskview"
)

// taskViews is owned by one daemon and guarded by Server.mu. Only the Unix
// socket can issue a link. The browser listener has no task lookup endpoint.
type taskViews struct {
	server *http.Server
	client *client.Client
	mux    *http.ServeMux
	links  map[string]taskLink
}

type taskLink struct {
	url     string
	handler *taskview.Handler
}

func (s *Server) handleTaskView(w http.ResponseWriter, r *http.Request, taskID string) error {
	if _, err := s.store.GetTask(r.Context(), taskID); err != nil {
		return err
	}
	link, err := s.taskViewLink(taskID)
	if err != nil {
		return protocol.WrapError(protocol.ErrInternal, "start local task view", err)
	}
	target := "link"
	if link.handler.Active() {
		target = "existing"
	}
	writeJSON(w, http.StatusOK, protocol.TaskView{Target: target, URL: link.url})
	return nil
}

func (s *Server) taskViewLink(taskID string) (taskLink, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shuttingDown {
		return taskLink{}, http.ErrServerClosed
	}
	if s.views == nil {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return taskLink{}, err
		}
		mux := http.NewServeMux()
		server := &http.Server{Addr: ln.Addr().String(), Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		s.views = &taskViews{
			server: server, mux: mux, links: make(map[string]taskLink),
			client: client.New(client.Options{SocketPath: s.socketPath, DisableAutoStart: true}),
		}
		go func() {
			if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("swarx: task view listener stopped: %v", err)
			}
		}()
	}
	v := s.views
	if link, ok := v.links[taskID]; ok {
		return link, nil
	}

	// A link is only good for this task on this daemon instance. Preserve
	// the slash so all relative asset and event requests stay under it.
	path := "/" + rand.Text()
	handler := taskview.NewHandler(v.server.Addr, taskID, v.client)
	v.mux.Handle(path+"/", http.StripPrefix(path, handler))
	url := "http://" + v.server.Addr + path + "/"
	link := taskLink{url: url, handler: handler}
	v.links[taskID] = link
	return link, nil
}
