package protocol

// Apply is opt-in and limited to a single, explicitly named task.
type WorktreesRequest struct {
	TaskID   string `json:"task_id,omitempty"`
	WorkerID string `json:"worker_id,omitempty"`
	Apply    bool   `json:"apply,omitempty"`
}

type WorktreeInfo struct {
	TaskID     string     `json:"task_id"`
	TaskTitle  string     `json:"task_title"`
	Status     TaskStatus `json:"status"`
	Round      int        `json:"round"`
	WorkerID   string     `json:"worker_id"`
	WorkerName string     `json:"worker_name"`
	Path       string     `json:"path"`
	Branch     string     `json:"branch"`
	Bytes      int64      `json:"bytes"`
	Removable  bool       `json:"removable"`
	Removed    bool       `json:"removed,omitempty"`
	Reason     string     `json:"reason,omitempty"`
}

type WorktreesResponse struct {
	Items       []WorktreeInfo `json:"items"`
	OrphanCount int            `json:"orphan_count"`
	OrphanBytes int64          `json:"orphan_bytes"`
}
