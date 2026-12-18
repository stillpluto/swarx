package taskview

import (
	"embed"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
)

//go:embed index.html style.css page.js mark.svg
var assets embed.FS

// Handler is bound to a single task for the lifetime of the listener.
type Handler struct {
	host   string
	taskID string
	client *client.Client
}

// NewHandler serves one live task on the supplied HTTP host, including its port.
func NewHandler(host, taskID string, c *client.Client) *Handler {
	return &Handler{host: host, taskID: taskID, client: c}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if origin := r.Header.Get("Origin"); r.Host != h.host || (origin != "" && origin != "http://"+h.host) {
		http.Error(w, "只允许从本地预览地址访问", http.StatusForbidden)
		return
	}
	site := r.Header.Get("Sec-Fetch-Site")
	// A link from another site may open the page but cannot read task data.
	if strings.HasPrefix(r.URL.Path, "/api/") && site != "" && site != "none" && site != "same-origin" {
		http.Error(w, "只允许同源访问", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "只允许 GET 请求", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	w.Header().Set("Referrer-Policy", "no-referrer")
	switch r.URL.Path {
	case "/":
		http.ServeFileFS(w, r, assets, "index.html")
	case "/style.css", "/page.js", "/mark.svg":
		http.ServeFileFS(w, r, assets, strings.TrimPrefix(r.URL.Path, "/"))
	case "/api/task":
		if r.URL.RawQuery != "" || r.URL.ForceQuery {
			writeError(w, http.StatusBadRequest, "任务接口不接受查询参数")
			return
		}
		h.serveTask(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (h *Handler) serveTask(w http.ResponseWriter, r *http.Request) {
	snapshot, err := h.client.GetTask(r.Context(), h.taskID)
	if protocol.IsCode(err, protocol.ErrNotFound) || protocol.IsCode(err, protocol.ErrInvalidArgument) {
		writeError(w, http.StatusNotFound, "未找到该任务")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, "无法从 Swarx 读取任务详情")
		return
	}
	if snapshot.Task.ID != h.taskID {
		writeError(w, http.StatusBadGateway, "任务标识不匹配")
		return
	}
	writeJSON(w, http.StatusOK, snapshot)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
