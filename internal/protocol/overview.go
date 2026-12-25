package protocol

import (
	"maps"
	"slices"
	"strings"
)

// OverviewRequest uses caller-owned board positions. It never acknowledges
// wait events. A continuation can pass the previous Next map on its own.
type OverviewRequest struct {
	WorkspacePath  string           `json:"workspace_path,omitempty" mcp:"Absolute registered workspace root. Show open tasks, checkout reservations and recovery actions. Use alone."`
	TaskIDs        []string         `json:"task_ids,omitempty" mcp:"Task IDs for a compact overview. Omit when continuing with since_seqs alone."`
	SinceSeqs      map[string]int64 `json:"since_seqs,omitempty" mcp:"Task ID to last board number. Reuse next from a previous overview. Zero starts at the beginning of this round."`
	TimeoutSeconds int              `json:"timeout_seconds,omitempty" mcp:"With since_seqs, wait up to this many seconds for a board or worker state change. Default 0."`
}

func (r OverviewRequest) IDs() ([]string, error) {
	if r.WorkspacePath != "" {
		if strings.TrimSpace(r.WorkspacePath) == "" || r.TaskIDs != nil || r.SinceSeqs != nil || r.TimeoutSeconds != 0 {
			return nil, NewError(ErrInvalidArgument, "use workspace_path alone to inspect open tasks")
		}
		return nil, nil // The daemon resolves the workspace to current open task IDs.
	}
	ids := r.TaskIDs
	if ids == nil {
		ids = slices.Sorted(maps.Keys(r.SinceSeqs))
	}
	if err := (WaitManyRequest{TaskIDs: ids}).Validate(); err != nil {
		return nil, err
	}
	for id, seq := range r.SinceSeqs {
		if seq < 0 || !slices.Contains(ids, id) {
			return nil, NewError(ErrInvalidArgument, "since_seqs must contain nonnegative positions for selected tasks")
		}
	}
	if r.TimeoutSeconds < 0 || r.TimeoutSeconds > 0 && len(r.SinceSeqs) == 0 {
		return nil, NewError(ErrInvalidArgument, "overview timeout requires since_seqs and must be nonnegative")
	}
	return ids, nil
}

// CheckoutReservation identifies one implementation holding the requested
// directory. A zero latest_submit_seq means no current submission.
type CheckoutReservation struct {
	TaskID        string         `json:"task_id"`
	WorkerName    string         `json:"worker_name"`
	WorkerStatus  WorkerStatus   `json:"worker_status"`
	AssignmentSeq int64          `json:"assignment_seq"`
	LatestSubmit  int64          `json:"latest_submit_seq"`
	Status        DeliveryStatus `json:"assignment_status"`
}

type ArchivedTask struct {
	TaskID string `json:"task_id"`
	Title  string `json:"title"`
}

type OverviewResponse struct {
	Archived      []ArchivedTask        `json:"archived,omitempty"`
	DaemonWarning string                `json:"daemon_warning,omitempty"`
	Reservations  []CheckoutReservation `json:"checkout_reservations,omitempty"`
	Tasks         []TaskOverview        `json:"tasks"`
	Next          map[string]int64      `json:"next"`
	TimedOut      bool                  `json:"timed_out,omitempty"`
}

type TaskOverview struct {
	TaskLifecycle
	TaskID          string           `json:"task_id"`
	Title           string           `json:"title"`
	Round           int              `json:"round"`
	Status          TaskStatus       `json:"status"`
	Verification    string           `json:"verification"`
	ReadyToComplete bool             `json:"ready_to_complete,omitempty"`
	NextAction      string           `json:"next_action,omitempty"`
	Workers         []OverviewWorker `json:"workers,omitempty"`
	Updates         []WaitEvent      `json:"updates,omitempty"`
	More            bool             `json:"more,omitempty"`
	Earlier         bool             `json:"earlier,omitempty"`
}

type OverviewWorker struct {
	ID                   string       `json:"id"`
	Name                 string       `json:"name"`
	Status               WorkerStatus `json:"status"`
	Missing              []int64      `json:"missing_assignments,omitempty"`
	Checking             []int64      `json:"checking_deliveries,omitempty"`
	LastError            string       `json:"last_error,omitempty"`
	Activity             string       `json:"activity,omitempty"`
	SecondsSinceActivity int64        `json:"seconds_since_activity"`
}
