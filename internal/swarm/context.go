package swarm

import (
	"context"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/stillpluto/swarx/internal/agysession"
	"github.com/stillpluto/swarx/internal/policy"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/store"
)

// Only observations are durable. A process restart, handoff or new round
// requires a fresh foreground command before more output can be collected.
type contextBinding struct {
	taskID, root string
	round, after int
	lastSkip     string
}

func (c *Coordinator) binding(owner string) contextBinding {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.contextBindings[owner]
}

func (c *Coordinator) UnbindContext(taskID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for owner, b := range c.contextBindings {
		if b.taskID == taskID {
			delete(c.contextBindings, owner)
		}
	}
}

func (b contextBinding) matches(t protocol.Task) bool {
	return !t.Status.Closed() && t.LeadAgent == protocol.AgentAntigravity && b.taskID == t.ID && b.round == t.Round
}

// ControlContext is called under the daemon's task ownership lock.
func (c *Coordinator) ControlContext(ctx context.Context, taskID, owner string, req protocol.ContextControlRequest) (protocol.ContextStatus, error) {
	var status protocol.ContextStatus
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return status, err
	}
	if req.Action != "status" && (owner == "" || owner != task.LeadOwner) {
		return status, protocol.NewError(protocol.ErrForbidden, "only the current lead can change context sharing")
	}
	switch req.Action {
	case "enable":
		if task.Status.Closed() || task.LeadAgent != protocol.AgentAntigravity || !strings.HasPrefix(owner, "agy:") || len(owner) == len("agy:") || req.Step <= 0 {
			return status, protocol.NewError(protocol.ErrConflict, "enable sharing from the active task's foreground agy command")
		}
		ws, err := c.store.GetWorkspace(ctx, task.WorkspaceID)
		if err != nil {
			return status, err
		}
		root, err := filepath.EvalSymlinks(ws.RootPath)
		if err != nil || !filepath.IsAbs(req.Root) || canonicalWorkspacePath(req.Root) != root || policy.ContainsCredentialPath(root) {
			return status, protocol.NewError(protocol.ErrForbidden, "run context enable at the task workspace root")
		}
		c.mu.Lock()
		prev := c.contextBindings[owner]
		if prev.taskID != "" && prev.taskID != taskID {
			c.mu.Unlock()
			return status, protocol.NewError(protocol.ErrConflict, "disable sharing for the other task in this conversation first")
		}
		c.contextBindings[owner] = contextBinding{taskID: taskID, root: root, round: task.Round, after: max(prev.after, req.Step)}
		c.mu.Unlock()
	case "disable", "clear":
		c.UnbindContext(taskID)
		if req.Action == "clear" {
			if err := c.store.ClearContext(ctx, taskID); err != nil {
				return status, err
			}
		}
	case "status":
	default:
		return status, protocol.NewError(protocol.ErrInvalidArgument, "context action must be enable, status, disable or clear")
	}
	b := c.binding(task.LeadOwner)
	status.TaskID, status.Round = task.ID, task.Round
	if b.matches(task) {
		status.Enabled, status.LastSkip = true, b.lastSkip
	}
	status.Observations, status.Bytes, err = c.store.ContextStats(ctx, task.ID, task.Round)
	return status, err
}

// ContextTask only locates the ownership lock. IngestContext rechecks the
// binding after acquiring it so a concurrent handoff cannot admit a late event.
func (c *Coordinator) ContextTask(conversationID string) string {
	return c.binding("agy:" + conversationID).taskID
}

func (c *Coordinator) IngestContext(ctx context.Context, taskID string, event protocol.ContextIngestRequest) (protocol.ContextIngestResponse, error) {
	var res protocol.ContextIngestResponse
	owner := "agy:" + event.ConversationID
	b := c.binding(owner)
	if !agysession.ValidEvent(event) || taskID == "" || b.taskID != taskID || event.Step <= b.after || canonicalWorkspacePath(event.Root) != b.root {
		return res, nil
	}
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return res, err
	}
	if task.LeadOwner != owner || !b.matches(task) {
		return res, nil
	}

	body, truncated, skip := agysession.TestOutput(event.Result)
	if skip == "" {
		o := store.ContextObservation{
			TaskID: taskID, Round: b.round, SourceConversationID: event.ConversationID,
			ToolCallID: event.ToolCallID, ToolName: "run_command", ObservedAt: time.Now().UTC(),
			Body: body, Truncated: truncated,
		}
		o.Revision, o.VersionStatus = observationRevision(ctx, b.root)
		res.Stored, err = c.store.AppendObservation(ctx, o)
		if protocol.IsCode(err, protocol.ErrQuotaExhausted) {
			skip, err = "round quota reached", nil
		}
	}
	if skip != "" {
		res.Reason = skip
		c.mu.Lock()
		if current := c.contextBindings[owner]; current == b {
			b.lastSkip = skip
			c.contextBindings[owner] = b
		}
		c.mu.Unlock()
	}
	return res, err
}

// HEAD is a hint, not a snapshot of the tested files. Never run a repository
// diff or imply a clean worktree from this post-command observation.
func observationRevision(ctx context.Context, root string) (string, string) {
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		return "", "unknown"
	}
	ctx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	raw, err := exec.CommandContext(ctx, "git", "-C", root, "rev-parse", "--verify", "HEAD").Output()
	head := strings.TrimSpace(string(raw))
	if err == nil && (len(head) == 40 || len(head) == 64) {
		if _, err := hex.DecodeString(head); err == nil {
			return head, "head_only"
		}
	}
	return "", "unknown"
}

// A new worker can read this round's retained observations after a daemon
// restart, even though collection itself stays off until explicitly rebound.
func (c *Coordinator) hasWorkerContext(ctx context.Context, task protocol.Task) (bool, error) {
	if task.LeadAgent != protocol.AgentAntigravity || task.Status.Closed() {
		return false, nil
	}
	if c.binding(task.LeadOwner).matches(task) {
		return true, nil
	}
	count, _, err := c.store.ContextStats(ctx, task.ID, task.Round)
	return count > 0, err
}
