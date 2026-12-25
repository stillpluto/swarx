package taskview

import (
	"embed"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
)

//go:embed index.html style.css page.js mark.svg lib/*.min.js
var assets embed.FS

// Handler serves read-only views for the connected daemon.
type Handler struct {
	host   string
	taskID string
	client *client.Client
}

// NewHandler uses taskID as the initial selection.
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
	path, taskID := r.URL.Path, h.taskID
	if rest, ok := strings.CutPrefix(path, "/api/tasks/"); ok {
		id, resource, nested := strings.Cut(rest, "/")
		if id == "" || id == "." || id == ".." || (nested && resource != "messages") {
			http.NotFound(w, r)
			return
		}
		taskID, path = id, "/api/task"
		if nested {
			path = "/api/messages"
		}
	}
	switch path {
	case "/":
		http.ServeFileFS(w, r, assets, "index.html")
	case "/style.css", "/page.js", "/mark.svg", "/lib/markdown-it.min.js", "/lib/temml.min.js":
		http.ServeFileFS(w, r, assets, strings.TrimPrefix(r.URL.Path, "/"))
	case "/api/tasks":
		h.serveTasks(w, r)
	case "/api/task":
		if r.URL.RawQuery != "" || r.URL.ForceQuery {
			writeError(w, http.StatusBadRequest, "任务接口不接受查询参数")
			return
		}
		h.serveTask(w, r, taskID)
	case "/api/messages":
		h.serveMessages(w, r, taskID)
	default:
		http.NotFound(w, r)
	}
}

func (h *Handler) serveTasks(w http.ResponseWriter, r *http.Request) {
	list, err := h.client.ListTasks(r.Context(), client.ListTasksFilter{})
	if err != nil {
		writeError(w, http.StatusBadGateway, "无法从 Swarx 读取任务列表")
		return
	}
	type summary struct {
		protocol.TaskLifecycle
		ID        string              `json:"id"`
		Title     string              `json:"title"`
		Status    protocol.TaskStatus `json:"status"`
		Closed    bool                `json:"closed"`
		UpdatedAt time.Time           `json:"updated_at"`
	}
	tasks := make([]summary, 0, len(list.Tasks))
	for _, t := range list.Tasks {
		tasks = append(tasks, summary{t.TaskLifecycle, t.ID, t.Title, t.Status, t.Status.Closed(), t.UpdatedAt})
	}
	writeJSON(w, http.StatusOK, tasks)
}

func (h *Handler) serveTask(w http.ResponseWriter, r *http.Request, taskID string) {
	snapshot, err := h.client.GetTask(r.Context(), taskID)
	if protocol.IsCode(err, protocol.ErrNotFound) || protocol.IsCode(err, protocol.ErrInvalidArgument) {
		writeError(w, http.StatusNotFound, "未找到该任务")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, "无法从 Swarx 读取任务详情")
		return
	}
	if snapshot.Task.ID != taskID {
		writeError(w, http.StatusBadGateway, "任务标识不匹配")
		return
	}
	writeJSON(w, http.StatusOK, snapshot)
}

type message struct {
	Seq        int64             `json:"seq"`
	Round      int               `json:"round"`
	AuthorID   string            `json:"author_id"`
	Kind       protocol.PostKind `json:"kind"`
	Body       string            `json:"body"`
	Recipients []string          `json:"recipients"`
	CreatedAt  time.Time         `json:"created_at"`
	Metadata   map[string]any    `json:"metadata"`
}

func (h *Handler) serveMessages(w http.ResponseWriter, r *http.Request, taskID string) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	var since int64
	if err != nil || len(query) > 1 || (len(query) == 1 && len(query["since"]) != 1) {
		writeError(w, http.StatusBadRequest, "消息接口只接受一个 since 参数")
		return
	}
	if query.Has("since") {
		since, err = strconv.ParseInt(query.Get("since"), 10, 64)
		if err != nil || since < 0 {
			writeError(w, http.StatusBadRequest, "since 必须是非负整数")
			return
		}
	}
	// The board's incremental read selects the current round without advancing
	// any event or notification cursor.
	board, err := h.client.ListBoard(r.Context(), taskID, client.ListBoardOptions{SinceSeq: since})
	if protocol.IsCode(err, protocol.ErrNotFound) || protocol.IsCode(err, protocol.ErrInvalidArgument) {
		writeError(w, http.StatusNotFound, "未找到该任务")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, "无法从 Swarx 读取任务消息")
		return
	}
	if board.TaskID != taskID {
		writeError(w, http.StatusBadGateway, "任务标识不匹配")
		return
	}
	posts := make([]message, 0, len(board.Posts))
	for _, p := range board.Posts {
		if p.TaskID != taskID || p.Seq <= since {
			writeError(w, http.StatusBadGateway, "任务消息不匹配")
			return
		}
		since = p.Seq
		metadata := make(map[string]any)
		for _, key := range []string{"reason", "interrupted", "reply_to_seq", "assignment_seq", "assignment_type", "covered_submits",
			"delivery_seq", "delivery_seqs", "review_assignment_seq", "result"} {
			if value, ok := p.Metadata[key]; ok {
				metadata[key] = value
			}
		}
		recipients := p.Recipients
		if recipients == nil {
			recipients = []string{}
		}
		posts = append(posts, message{Seq: p.Seq, Round: p.Round, AuthorID: p.AuthorID, Kind: p.Kind, Body: p.Body,
			Recipients: recipients, CreatedAt: p.CreatedAt, Metadata: metadata})
	}
	writeJSON(w, http.StatusOK, struct {
		Posts []message `json:"posts"`
	}{Posts: posts})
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
