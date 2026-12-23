package protocol

// Usage is only exposed by the debug endpoint. Token counts are additive,
// while context occupancy is a gauge. Missing measurements stay absent.
type Usage struct {
	Tokens  *TokenUsage   `json:"session_totals,omitempty"`
	Context *ContextUsage `json:"context,omitempty"`
}

type TokenUsage struct {
	Input      *int64 `json:"input,omitempty"`
	Output     *int64 `json:"output,omitempty"`
	Total      *int64 `json:"total,omitempty"`
	Reasoning  *int64 `json:"reasoning,omitempty"`
	CacheRead  *int64 `json:"cache_read,omitempty"`
	CacheWrite *int64 `json:"cache_write,omitempty"`
}

type ContextUsage struct {
	Used int64 `json:"used"`
	Size int64 `json:"size,omitempty"`
	Peak int64 `json:"peak_used"`
}

type WorkerUsage struct {
	WorkerID    string `json:"worker_id"`
	Name        string `json:"name"`
	Driver      string `json:"driver"`
	SessionID   string `json:"native_session_id,omitempty"`
	Unavailable string `json:"unavailable,omitempty"`
	Usage
}

type WorkerUsageReport struct {
	TaskID  string        `json:"task_id"`
	Round   int           `json:"round"`
	Workers []WorkerUsage `json:"workers"`
}
