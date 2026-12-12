package taskview

import (
	"embed"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
)

//go:embed index.html style.css page.js mark.svg
var assets embed.FS

//go:embed bridge.js
var bridge string

var appHTML = inlineApp()

// AppHTML returns a self-contained MCP app, using the same view as the HTTP handler.
func AppHTML() string { return appHTML }

func inlineApp() string {
	read := func(name string) string {
		data, err := assets.ReadFile(name)
		if err != nil {
			panic(err) // Each file is required by go:embed.
		}
		return string(data)
	}
	mark := strings.Replace(read("mark.svg"), `<svg `, `<svg aria-hidden="true" `, 1)
	return strings.NewReplacer(
		`<html lang="zh-CN">`, `<html lang="zh-CN" data-swarx-app>`,
		`<link rel="icon" href="./mark.svg" type="image/svg+xml">`, "",
		`<link rel="stylesheet" href="./style.css">`, "<style>\n"+read("style.css")+"\n</style>",
		`<script src="./page.js" defer></script>`, "",
		`<img src="./mark.svg" alt="" width="26" height="25">`, mark,
		`</body>`, "<script>\n"+bridge+"\n</script>\n<script>\n"+read("page.js")+"\n</script>\n</body>",
	).Replace(read("index.html"))
}

// Handler presents one live task or immutable snapshot.
type Handler struct {
	streams  atomic.Int32
	host     string
	taskID   string
	client   *client.Client
	snapshot *Detail
}

// NewHandler serves one live task on the supplied HTTP host, including its port.
func NewHandler(host, taskID string, c *client.Client) *Handler {
	return &Handler{host: host, taskID: taskID, client: c}
}

// Active reports whether a browser is currently following this task.
func (h *Handler) Active() bool { return h.streams.Load() > 0 }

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
	w.Header().Set("Referrer-Policy", "no-referrer")
	switch r.URL.Path {
	case "/":
		http.ServeFileFS(w, r, assets, "index.html")
	case "/style.css", "/page.js", "/mark.svg":
		http.ServeFileFS(w, r, assets, strings.TrimPrefix(r.URL.Path, "/"))
	case "/api/task", "/api/events":
		if r.URL.RawQuery != "" || r.URL.ForceQuery {
			writeError(w, http.StatusBadRequest, "任务接口不接受查询参数")
			return
		}
		if r.URL.Path == "/api/task" {
			h.serveTask(w, r)
		} else if h.snapshot == nil && validTaskID(h.taskID) {
			h.serveEvents(w, r)
		} else {
			http.NotFound(w, r)
		}
	default:
		http.NotFound(w, r)
	}
}

func (h *Handler) serveTask(w http.ResponseWriter, r *http.Request) {
	if h.snapshot != nil {
		writeJSON(w, http.StatusOK, h.snapshot)
		return
	}
	var since int64
	if raw := r.Header.Get("X-Swarx-Since-Seq"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "消息序号无效")
			return
		}
		since = n
	}
	detail, err := Read(r.Context(), h.client, h.taskID, since)
	if protocol.IsCode(err, protocol.ErrNotFound) || protocol.IsCode(err, protocol.ErrInvalidArgument) {
		writeError(w, http.StatusNotFound, "未找到该任务")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, "无法从 Swarx 读取任务详情")
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (h *Handler) serveEvents(w http.ResponseWriter, r *http.Request) {
	stream, err := h.client.SubscribeEvents(r.Context(), client.SubscribeOptions{TaskID: h.taskID})
	if err != nil {
		writeError(w, http.StatusBadGateway, "无法连接 Swarx 任务事件")
		return
	}
	defer stream.Close()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)
	writeFrame := func(frame string) bool {
		_, err := io.WriteString(w, frame)
		return err == nil && controller.Flush() == nil
	}
	if !writeFrame(": connected\n\n") {
		return
	}
	h.streams.Add(1)
	defer h.streams.Add(-1)
	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()
	var batch *time.Timer
	var notify <-chan time.Time
	defer func() {
		if batch != nil {
			batch.Stop()
		}
	}()
	for {
		select {
		case <-r.Context().Done():
			return
		case event, ok := <-stream.Events():
			if !ok {
				return
			}
			if event.TaskID != h.taskID || event.Type == protocol.StreamKeepalive || notify != nil {
				continue
			}
			if batch == nil {
				batch = time.NewTimer(250 * time.Millisecond)
			} else {
				batch.Reset(250 * time.Millisecond)
			}
			notify = batch.C
		case <-notify:
			notify = nil
			if !writeFrame("event: change\ndata: {}\n\n") {
				return
			}
		case <-keepalive.C:
			if !writeFrame(": keepalive\n\n") {
				return
			}
		}
	}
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
