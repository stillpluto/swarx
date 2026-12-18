package swarm

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/stillpluto/swarx/internal/evidence"
	"github.com/stillpluto/swarx/internal/policy"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/store"
)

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
	if !evidence.KnownHost(task.LeadAgent) || task.Status.Closed() {
		return false, nil
	}
	if c.taskBinding(task).matches(task) {
		return true, nil
	}
	stats, err := c.store.ContextStats(ctx, task.ID, task.Round)
	return stats.Count > 0, err
}

// A binding is short lived. Only the observations survive a daemon restart.
// All operations affecting a task's collection are serialized independently of task management.
type contextBinding struct {
	taskID, root, host, scope, generation string
	round, after                          int
	servers                               []string
	lastSkip                              string
	background                            map[string]evidence.Background
	files                                 evidence.HostFiles
}

func (c *Coordinator) binding(owner string) contextBinding {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.contextBindings[owner]
}

func (c *Coordinator) taskBinding(task protocol.Task) contextBinding {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, b := range c.contextBindings {
		if b.matches(task) {
			return b
		}
	}
	return contextBinding{}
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
	return !t.Status.Closed() && t.LeadAgent == b.host && b.taskID == t.ID && b.round == t.Round
}

func (c *Coordinator) enableContext(ctx context.Context, task protocol.Task, owner string, req protocol.ContextControlRequest) error {
	host, id, _ := strings.Cut(owner, ":")
	if task.Status.Closed() || !evidence.KnownHost(host) || host != task.LeadAgent || !evidence.ValidID(id) {
		return protocol.NewError(protocol.ErrConflict, "enable sharing from a matching foreground conversation")
	}
	scope := req.Scope
	if scope == "" {
		scope = evidence.ScopeTests
	}
	if scope != evidence.ScopeTools && (scope != evidence.ScopeTests || host != protocol.AgentAntigravity || len(req.MCPServers) != 0) {
		return protocol.NewError(protocol.ErrInvalidArgument, "use --scope tools to share tool results; the legacy tests scope requires agy")
	}
	for _, server := range req.MCPServers {
		if !evidence.ValidServer(server) {
			return protocol.NewError(protocol.ErrInvalidArgument, "invalid MCP source")
		}
	}
	after := 0
	if host == protocol.AgentAntigravity {
		if req.Step == nil || *req.Step < 0 {
			return protocol.NewError(protocol.ErrConflict, "missing agy foreground step")
		}
		after = *req.Step
	}
	ws, err := c.store.GetWorkspace(ctx, task.WorkspaceID)
	if err != nil {
		return err
	}
	root, err := filepath.EvalSymlinks(ws.RootPath)
	if err != nil || !filepath.IsAbs(req.Root) || canonicalWorkspacePath(req.Root) != root || policy.ContainsCredentialPath(root) {
		return protocol.NewError(protocol.ErrForbidden, "run context enable at the task workspace root")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	prev := c.contextBindings[owner]
	if prev.taskID != "" && prev.taskID != task.ID {
		return protocol.NewError(protocol.ErrConflict, "disable sharing for the other task in this conversation first")
	}
	for source, b := range c.contextBindings {
		if b.taskID == task.ID {
			delete(c.contextBindings, source)
		}
	}
	c.contextBindings[owner] = contextBinding{
		taskID: task.ID, host: host, root: root, scope: scope, round: task.Round,
		after: max(prev.after, after), generation: rand.Text(), servers: req.MCPServers,
		background: make(map[string]evidence.Background),
		files:      evidence.HostFiles{Home: c.cfg.HomeDir, EnabledAt: time.Now()},
	}
	return nil
}

func (c *Coordinator) ControlContext(ctx context.Context, taskID, owner string, req protocol.ContextControlRequest) (protocol.ContextStatus, error) {
	c.contextMu.Lock()
	defer c.contextMu.Unlock()
	var status protocol.ContextStatus
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return status, err
	}
	switch req.Action {
	case "enable":
		if err := c.enableContext(ctx, task, owner, req); err != nil {
			return status, err
		}
	case "disable", "clear":
		c.UnbindContext(taskID)
		if req.Action == "clear" {
			if err := c.store.ClearContext(ctx, taskID); err != nil {
				return status, err
			}
		}
	case "import":
		b := c.binding(owner)
		if !b.matches(task) || b.scope != evidence.ScopeTools || !filepath.IsAbs(req.Root) || canonicalWorkspacePath(req.Root) != b.root {
			return status, protocol.NewError(protocol.ErrForbidden, "import requires an active tools binding at the task workspace root")
		}
		if err := c.importContext(ctx, b, owner, req, &status); err != nil {
			return status, err
		}
	case "status":
	default:
		return status, protocol.NewError(protocol.ErrInvalidArgument, "context action must be enable, status, import, disable or clear")
	}
	b := c.taskBinding(task)
	status.TaskID, status.Round = task.ID, task.Round
	if b.matches(task) {
		status.Enabled, status.Scope, status.LastSkip, status.MCPServers = true, b.scope, b.lastSkip, b.servers
	}
	stats, err := c.store.ContextStats(ctx, task.ID, task.Round)
	status.Observations, status.Bytes = stats.Count, stats.Bytes
	status.Previews, status.Truncated = stats.Previews, stats.Truncated
	if status.Bytes >= store.ContextRoundMaxBytes || status.Observations >= store.ContextRoundMaxCount {
		status.Quota = "full"
	} else if status.Bytes >= store.ContextRoundMaxBytes*9/10 || status.Observations >= store.ContextRoundMaxCount*9/10 {
		status.Quota = "near limit"
	}
	return status, err
}

func (c *Coordinator) noteContextSkip(owner string, b contextBinding, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	current := c.contextBindings[owner]
	if current.generation == b.generation {
		current.lastSkip = reason
		c.contextBindings[owner] = current
	}
}

// Resolve the active binding before waiting for the task lock. A queued
// completion must not survive clear followed by enable in the same round.
func (c *Coordinator) ContextTask(event protocol.ContextIngestRequest) (id, generation string) {
	if !evidence.Normalize(&event) {
		return "", ""
	}
	b := c.binding(event.Host + ":" + event.ConversationID)
	return b.taskID, b.generation
}

func (c *Coordinator) IngestContext(ctx context.Context, taskID, generation string, event protocol.ContextIngestRequest) (protocol.ContextIngestResponse, error) {
	c.contextMu.Lock()
	defer c.contextMu.Unlock()
	var res protocol.ContextIngestResponse
	if taskID == "" || !evidence.Normalize(&event) || evidence.Feedback(event) {
		return res, nil
	}
	owner := event.Host + ":" + event.ConversationID
	b := c.binding(owner)
	if b.taskID != taskID || b.generation != generation || event.Host != b.host || (b.host == protocol.AgentAntigravity && event.Step <= b.after) || canonicalWorkspacePath(event.Root) != b.root {
		return res, nil
	}
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return res, err
	}
	if !b.matches(task) {
		return res, nil
	}
	if b.host == protocol.AgentAntigravity && b.scope == evidence.ScopeTools {
		if skip := evidence.Correlate(&event, b.background); skip != "" {
			c.noteContextSkip(owner, b, skip)
			res.Reason = skip
			return res, nil
		}
	}
	o, skip := b.files.Prepare(event, b.root, b.scope, b.servers)
	if skip == "" {
		o.TaskID, o.Round, o.SourceConversationID, o.ToolCallID = b.taskID, b.round, event.ConversationID, event.ToolCallID
		o.ObservedAt = time.Now().UTC()
		o.Revision, o.VersionStatus = observationRevision(ctx, b.root)
		res.Stored, err = c.store.AppendObservation(ctx, o)
		// A larger copy may not fit in the remaining round budget. Preserve
		// the original preview when possible, without opening the file again.
		if protocol.IsCode(err, protocol.ErrQuotaExhausted) && o.RecoveredFrom != "" {
			event.Output = nil
			preview, reason := b.files.Prepare(event, b.root, b.scope, b.servers)
			if reason == "" && preview.Truncated {
				o.Body, o.Completeness, o.Missing, o.Truncated, o.RecoveredFrom = preview.Body, preview.Completeness, preview.Missing, true, ""
				res.Stored, err = c.store.AppendObservation(ctx, o)
			}
		}
		if protocol.IsCode(err, protocol.ErrQuotaExhausted) {
			skip, err = "round quota reached", nil
		}
	}
	if skip != "" {
		res.Reason = skip
		c.noteContextSkip(owner, b, skip)
	}
	return res, err
}

func (c *Coordinator) importContext(ctx context.Context, b contextBinding, owner string, req protocol.ContextControlRequest, status *protocol.ContextStatus) error {
	_, conversation, _ := strings.Cut(owner, ":")
	revision, version := observationRevision(ctx, b.root)
	var writeErr error
	visit := func(source, body, skip string) error {
		if skip == "" {
			o, reason := evidence.Import(source, body)
			skip = reason
			if skip == "" {
				// Content and project-relative source make a retry idempotent, including
				// directories with several identically named leaves.
				o.ToolCallID = fmt.Sprintf("import:%x", sha256.Sum256([]byte(source+"\x00"+body)))
				o.TaskID, o.Round, o.SourceConversationID, o.Host = b.taskID, b.round, conversation, b.host
				o.Revision, o.VersionStatus, o.ObservedAt = revision, version, time.Now().UTC()
				stored, err := c.store.AppendObservation(ctx, o)
				switch {
				case protocol.IsCode(err, protocol.ErrQuotaExhausted):
					skip = "round quota reached"
				case err != nil:
					writeErr = err
					return err
				case !stored:
					skip = "already stored"
				}
			} else {
				source = ""
			}
		}
		if skip != "" {
			c.noteContextSkip(owner, b, skip)
		}
		status.Imports = append(status.Imports, protocol.ContextImportResult{Source: source, Skipped: skip})
		return nil
	}
	if req.Path != "" && req.Source == "" && req.Text == "" {
		if err := evidence.WalkImport(ctx, b.root, req.Path, visit); err != nil {
			if ctx.Err() != nil || writeErr != nil {
				return err
			}
			return protocol.NewError(protocol.ErrInvalidArgument, "cannot import the specified project path")
		}
		return nil
	}
	if label := evidence.ImportSource(req.Source); label != "" && req.Path == "" && req.Text != "" {
		return visit(label, req.Text, "")
	}
	return protocol.NewError(protocol.ErrInvalidArgument, "provide one project path or non-empty stdin with a safe source")
}
func canonicalWorkspacePath(path string) string {
	clean := filepath.Clean(strings.TrimSpace(path))
	if clean == "" || clean == "." {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	return clean
}
