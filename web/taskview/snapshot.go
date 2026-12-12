package taskview

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// NewSnapshotHandler serves immutable task data supplied in the view's JSON format.
func NewSnapshotHandler(host string, data []byte) (http.Handler, error) {
	var snapshot Detail
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return nil, fmt.Errorf("无法解析本地任务快照: %w", err)
	}
	if strings.TrimSpace(snapshot.Task.ID) == "" || strings.TrimSpace(snapshot.Task.Title) == "" {
		return nil, fmt.Errorf("本地任务快照必须包含 task.id 和 task.title")
	}
	snapshot.Snapshot = true
	snapshot.Workers = append([]workerView{}, snapshot.Workers...)
	snapshot.Posts = append([]postView{}, snapshot.Posts...)
	snapshot.PendingPermissions = append([]permissionView{}, snapshot.PendingPermissions...)
	for i := range snapshot.Posts {
		post := &snapshot.Posts[i]
		post.Recipients = append([]string{}, post.Recipients...)
		post.FailedTests = append([]string{}, post.FailedTests...)
		post.ReproSteps = append([]string{}, post.ReproSteps...)
	}
	slices.SortStableFunc(snapshot.Posts, func(a, b postView) int {
		return cmp.Compare(a.Seq, b.Seq)
	})
	return &Handler{host: host, snapshot: &snapshot}, nil
}
