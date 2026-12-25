package swarm

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/stillpluto/swarx/internal/profile"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/store"
)

const (
	defaultMonitorInterval        = 60 * time.Second
	defaultWaitTimeout            = 30 * time.Second
	maxWorkerRecentActivities     = 30
	maxActivityChunkTextBytes     = 512
	workerActivityPersistThrottle = 2 * time.Second
)

type recordedActivity struct {
	ev  protocol.WorkerActivityEvent
	seq uint64
}

type workerActivityBuffer struct {
	events       []recordedActivity
	lastChunk    *protocol.WorkerActivityEvent
	lastEventSeq uint64
	lastChunkSeq uint64
}

// Coordinator orchestrates tasks, workers, append-only message boards,
// rework escalation, @monitor stall checks, authorized
// merges, swarm_wait, and SSE broadcasts.
type Coordinator struct {
	catalog    catalogCache
	cfg        Config
	store      *store.Store
	runtime    Runtime
	worktree   WorktreeManager
	events     *EventBus
	waitWindow time.Duration

	baseCtx    context.Context
	baseCancel context.CancelFunc

	checkoutMu          sync.RWMutex // exclude explicit removal during task lifecycle changes
	spawnMu             sync.Mutex   // serialize workspace selection through worker registration
	mergeMu             sync.Mutex   // serialize fast-forwards with delivery changes
	roundChanges        sync.Map     // task ID -> operation controlling the round
	contextMu           sync.Mutex   // serialize evidence mutations, independently of normal task operations
	mu                  sync.Mutex
	closed              bool
	runners             map[string]*workerRunner         // workerID -> active runner
	reviving            map[string]bool                  // workerID -> async revival in progress
	contextBindings     map[string]contextBinding        // foreground host session -> active task binding
	workerGrants        map[string]workerGrant           // workerID -> bearer secret
	taskActivityAt      map[string]time.Time             // taskID -> last activity timestamp
	workerActivityAt    map[string]time.Time             // workerID -> latest in-memory activity timestamp
	workerPersistedAt   map[string]time.Time             // workerID -> last SQLite persisted activity timestamp
	workerTask          map[string]string                // workerID -> taskID
	lastSubmitErr       map[string]store.SubmitRejection // workerID -> latest rejected worker_submit in current turn
	monitorPinged       map[string]bool                  // taskID -> lead ping already emitted in current idle window
	monitorSubmitPinged map[string]map[int64]bool        // taskID -> delivery sequence -> pinged
	activityMu          sync.RWMutex
	activitySeq         uint64
	workerActivities    map[string]map[string]*workerActivityBuffer // taskID -> workerKey -> bounded per-worker buffer
	monitorStop         chan struct{}
	wg                  sync.WaitGroup
}

// New creates a Coordinator backed by cfg.Store.
func New(cfg Config) (*Coordinator, error) {
	if cfg.Store == nil {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "swarm Coordinator requires a non-nil store.Store")
	}
	wt := cfg.Worktree
	if wt == nil {
		wt = sharedOnlyWorktreeManager{}
	}
	waitTimeout := cfg.DefaultWaitTimeout
	if waitTimeout <= 0 {
		waitTimeout = defaultWaitTimeout
	}
	monitorInterval := cfg.MonitorInterval
	if monitorInterval == 0 {
		monitorInterval = defaultMonitorInterval
	}
	cfg.MonitorInterval = monitorInterval

	baseCtx, baseCancel := context.WithCancel(context.Background())

	c := &Coordinator{
		cfg:                 cfg,
		catalog:             catalogCache{entries: make(map[catalogKey]protocol.ModelCatalog), flights: make(map[catalogKey]*catalogFlight)},
		store:               cfg.Store,
		runtime:             cfg.Runtime,
		worktree:            wt,
		events:              NewEventBus(),
		waitWindow:          waitTimeout,
		baseCtx:             baseCtx,
		baseCancel:          baseCancel,
		runners:             make(map[string]*workerRunner),
		reviving:            make(map[string]bool),
		contextBindings:     make(map[string]contextBinding),
		workerGrants:        make(map[string]workerGrant),
		taskActivityAt:      make(map[string]time.Time),
		workerActivityAt:    make(map[string]time.Time),
		workerPersistedAt:   make(map[string]time.Time),
		workerTask:          make(map[string]string),
		lastSubmitErr:       make(map[string]store.SubmitRejection),
		monitorPinged:       make(map[string]bool),
		monitorSubmitPinged: make(map[string]map[int64]bool),
		workerActivities:    make(map[string]map[string]*workerActivityBuffer),
		monitorStop:         make(chan struct{}),
	}

	if err := c.store.StopOrphanedWorkers(context.Background()); err != nil {
		baseCancel()
		return nil, fmt.Errorf("restore swarm state: %w", err)
	}

	if cfg.MonitorInterval > 0 {
		poll := cfg.MonitorPollInterval
		if poll <= 0 {
			poll = cfg.MonitorInterval / 4
			if poll < 10*time.Millisecond {
				poll = 10 * time.Millisecond
			}
			if poll > 5*time.Second {
				poll = 5 * time.Second
			}
		}
		c.wg.Add(1)
		go c.monitorLoop(poll)
	}

	return c, nil
}

// Events exposes the coordinator's EventBus for SSE subscriptions.
func (c *Coordinator) Events() *EventBus { return c.events }

// Store exposes the underlying SQLite store.
func (c *Coordinator) Store() *store.Store { return c.store }

// Close stops background monitoring, cancels and closes all active worker
// sessions, unblocks waiters, and waits for all goroutines to exit cleanly.
func (c *Coordinator) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	clear(c.workerGrants)
	close(c.monitorStop)
	c.baseCancel()

	runners := make([]*workerRunner, 0, len(c.runners))
	for _, r := range c.runners {
		runners = append(runners, r)
	}
	c.runners = make(map[string]*workerRunner)
	c.mu.Unlock()

	for _, r := range runners {
		r.stop()
	}
	c.events.Close()
	c.wg.Wait()
	return nil
}

// --- Profiles (explicit authorization, self fallback, LookPath-only) ---

func (c *Coordinator) ListProfiles(ctx context.Context, req protocol.ListProfilesRequest) (protocol.ListProfilesResponse, error) {
	resolved, workspacePath, err := c.resolveProfiles(ctx, req.WorkspacePath, req.TaskID, req.LeadAgent, req.TaskAllowlist)
	if err != nil {
		return protocol.ListProfilesResponse{}, err
	}
	// Filter before catalog discovery so unrelated drivers are never launched.
	if req.Agent != "" {
		agent := profile.NormalizeAgent(req.Agent)
		resolved.Candidates = slices.DeleteFunc(resolved.Candidates, func(c protocol.DetectedCLI) bool { return c.Agent != agent })
		if len(resolved.Candidates) == 0 {
			return protocol.ListProfilesResponse{}, protocol.Errorf(protocol.ErrInvalidArgument, "unknown driver %q", req.Agent)
		}
		resolved.Profiles = slices.DeleteFunc(resolved.Profiles, func(p protocol.ProfileView) bool { return p.Agent != agent })
	}
	resp := protocol.ListProfilesResponse{
		Profiles: resolved.Profiles,
	}
	if req.IncludeModels || req.Refresh {
		resp.Catalogs, err = c.listCatalogs(ctx, workspacePath, resolved, req.Refresh)
		if err != nil {
			return protocol.ListProfilesResponse{}, err
		}
	}
	if req.IncludeDetect {
		resp.Candidates = resolved.Candidates
	}
	return resp, nil
}

func (c *Coordinator) SetProfile(ctx context.Context, req protocol.SetProfileRequest) (protocol.ProfileView, error) {
	targetPath, err := c.profileFilePath(req.Scope, req.WorkspacePath)
	if err != nil {
		return protocol.ProfileView{}, err
	}
	p := profile.Profile{
		ID:       req.ID,
		Agent:    req.Agent,
		Model:    req.Model,
		Thinking: req.Thinking,
		BestFor:  req.BestFor,
		Fallback: req.Fallback,
	}
	if err := profile.SetProfile(targetPath, p); err != nil {
		return protocol.ProfileView{}, err
	}

	resolved, _, err := c.resolveProfiles(ctx, req.WorkspacePath, "", "", nil)
	if err != nil {
		return protocol.ProfileView{}, err
	}
	for _, view := range resolved.Profiles {
		if view.ID == strings.TrimSpace(req.ID) {
			return view, nil
		}
	}
	// If narrowed out by repo allow_profiles, still return the saved view.
	return protocol.ProfileView{
		ID:       strings.TrimSpace(req.ID),
		Agent:    strings.TrimSpace(req.Agent),
		Model:    strings.TrimSpace(req.Model),
		Thinking: strings.TrimSpace(req.Thinking),
		BestFor:  strings.TrimSpace(req.BestFor),
		Fallback: strings.TrimSpace(req.Fallback),
		Source:   req.Scope,
	}, nil
}

func (c *Coordinator) AllowProfiles(ctx context.Context, req protocol.AllowProfilesRequest) (protocol.ListProfilesResponse, error) {
	if strings.TrimSpace(req.WorkspacePath) == "" {
		return protocol.ListProfilesResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "workspace_path is required for allow_profiles")
	}
	repoPath := profile.RepoConfigPath(req.WorkspacePath)
	if err := profile.SetAllowProfiles(repoPath, req.AllowProfiles); err != nil {
		return protocol.ListProfilesResponse{}, err
	}
	return c.ListProfiles(ctx, protocol.ListProfilesRequest{
		WorkspacePath: req.WorkspacePath,
		IncludeDetect: true,
	})
}

func (c *Coordinator) ValidateProfiles(ctx context.Context, req protocol.ValidateProfilesRequest) (protocol.ValidateProfilesResponse, error) {
	resolved, _, err := c.resolveProfiles(ctx, req.WorkspacePath, "", req.LeadAgent, req.TaskAllowlist)
	if err != nil {
		return protocol.ValidateProfilesResponse{}, err
	}
	if req.IncludeUnlisted {
		resolved.ByID = resolved.AllDefined
	}
	result := resolved.Validate()
	if req.IncludeUnlisted && strings.TrimSpace(req.WorkspacePath) != "" {
		allowlist := append([]string{}, resolved.RepoAllowlist...)
		result.RepoAllowlist = &allowlist
	}
	return result, nil
}

func (c *Coordinator) profileFilePath(scope, workspacePath string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "", "global":
		if c.cfg.GlobalProfilesPath != "" {
			return c.cfg.GlobalProfilesPath, nil
		}
		return profile.DefaultGlobalPath()
	case "repo":
		if strings.TrimSpace(workspacePath) == "" {
			return "", protocol.NewError(protocol.ErrInvalidArgument, "workspace_path is required when scope is 'repo'")
		}
		return profile.RepoConfigPath(workspacePath), nil
	default:
		return "", protocol.Errorf(protocol.ErrInvalidArgument, "invalid profile scope %q (expected 'global' or 'repo')", scope)
	}
}

func (c *Coordinator) resolveProfiles(
	ctx context.Context,
	workspacePath string,
	taskID string,
	leadAgent string,
	taskAllowlist []string,
) (*profile.ResolvedSet, string, error) {
	if taskID != "" {
		task, err := c.store.GetTask(ctx, taskID)
		if err != nil {
			return nil, "", err
		}
		ws, err := c.store.GetWorkspace(ctx, task.WorkspaceID)
		if err != nil {
			return nil, "", err
		}
		workspacePath = ws.RootPath
		leadAgent = task.LeadAgent
		if len(task.AllowedProfiles) > 0 {
			for _, id := range taskAllowlist {
				if !slices.Contains(task.AllowedProfiles, strings.TrimSpace(id)) {
					return nil, "", protocol.Errorf(protocol.ErrProfileNotAllowed, "profile %q is outside this task's allowlist", id)
				}
			}
		}
		if len(taskAllowlist) == 0 && len(task.AllowedProfiles) > 0 {
			taskAllowlist = task.AllowedProfiles
		}
	}
	resolved, err := profile.Resolve(profile.ResolveOptions{
		GlobalPath:    c.cfg.GlobalProfilesPath,
		DisableGlobal: c.cfg.DisableGlobalConfig,
		RepoRoot:      workspacePath,
		LeadAgent:     leadAgent,
		TaskAllowlist: taskAllowlist,
		LookPath:      c.cfg.LookPath,
	})
	return resolved, workspacePath, err
}

// --- Tasks ---

func (c *Coordinator) CreateTask(ctx context.Context, req protocol.CreateTaskRequest) (protocol.CreateTaskResponse, error) {
	c.checkoutMu.RLock()
	defer c.checkoutMu.RUnlock()
	if strings.TrimSpace(req.WorkspacePath) == "" {
		return protocol.CreateTaskResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "workspace_path is required")
	}
	if strings.TrimSpace(req.Title) == "" {
		return protocol.CreateTaskResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "title is required")
	}

	reuseID := strings.TrimSpace(req.ReuseTaskID)
	leadAgent := strings.TrimSpace(req.LeadAgent)
	var existing protocol.Task
	if req.Reopen && reuseID == "" {
		return protocol.CreateTaskResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "reopen requires reuse_task_id")
	}
	reusing := reuseID != ""
	if reusing {
		t, err := c.store.GetTask(ctx, reuseID)
		if err != nil {
			return protocol.CreateTaskResponse{}, err
		}
		if t.Status == protocol.TaskArchived {
			return protocol.CreateTaskResponse{}, protocol.NewError(protocol.ErrConflict, "restore the archived task to resume its current round")
		}
		if t.Status.Terminal() {
			return protocol.CreateTaskResponse{}, protocol.Errorf(protocol.ErrConflict, "cannot reuse %s: task is %s; open a new conversation to start an independent task", reuseID, t.Status)
		}
		if (t.Status == protocol.TaskCompleted) != req.Reopen {
			return protocol.CreateTaskResponse{}, protocol.NewError(protocol.ErrConflict, "use reopen=true for a completed task only")
		}
		existing = t
		if leadAgent == "" {
			leadAgent = t.LeadAgent
		}

	}

	if leadAgent == "" {
		return protocol.CreateTaskResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "lead_agent is required")
	}

	ws, err := c.store.EnsureWorkspace(ctx, req.WorkspacePath)
	if err != nil {
		return protocol.CreateTaskResponse{}, err
	}
	if req.CheckWriterSlot {
		if _, err := c.checkSharedWriter(ctx, reuseID, ws.RootPath); err != nil {
			return protocol.CreateTaskResponse{}, err
		}
	}

	conventions := cleanStringList(req.Conventions)
	allowedProfiles := cleanStringList(req.AllowedProfiles)
	if reusing && len(existing.AllowedProfiles) > 0 {
		if len(allowedProfiles) == 0 {
			allowedProfiles = existing.AllowedProfiles
		}
		for _, id := range allowedProfiles {
			if !slices.Contains(existing.AllowedProfiles, id) {
				return protocol.CreateTaskResponse{}, protocol.Errorf(protocol.ErrProfileNotAllowed, "profile %q is outside the existing task allowlist", id)
			}
		}
	}

	// Validate requested task allowlist against configured + synthesized profiles
	// without ever auto-authorizing other local CLIs.
	if len(allowedProfiles) > 0 {
		resolved, _, err := c.resolveProfiles(ctx, ws.RootPath, "", leadAgent, nil)
		if err != nil {
			return protocol.CreateTaskResponse{}, err
		}
		for _, pid := range allowedProfiles {
			if _, err := resolved.Get(pid); err != nil {
				return protocol.CreateTaskResponse{}, err
			}
		}
	}

	task := existing
	if reusing && existing.WorkspaceID != ws.ID {
		return protocol.CreateTaskResponse{}, protocol.NewError(protocol.ErrConflict, "reuse must keep the same workspace")
	}
	task.WorkspaceID, task.LeadAgent = ws.ID, leadAgent
	task.LeadProfile = cmp.Or(strings.TrimSpace(req.LeadProfile), existing.LeadProfile)
	task.Title, task.Goal = strings.TrimSpace(req.Title), strings.TrimSpace(req.Goal)
	task.Conventions, task.AllowedProfiles = conventions, allowedProfiles
	task.Isolated = req.Isolated
	task.Status = protocol.TaskActive
	task.ActiveWorktreeMode = cmp.Or(req.WorktreeMode, existing.ActiveWorktreeMode)
	task.ReworkLimit = cmp.Or(req.ReworkLimit, existing.ReworkLimit)
	if reusing {
		task.UpdatedAt = time.Now().UTC()
		if req.Reopen {
			if err := c.beginRoundChange(reuseID, "reopen"); err != nil {
				return protocol.CreateTaskResponse{}, err
			}
			defer c.roundChanges.Delete(reuseID)
		}
		task, err = c.store.UpdateTaskOnReuse(ctx, task, req.Reopen)
	} else {
		task.LeadCompletion = true
		task, err = c.store.CreateTask(ctx, task)
	}
	if err != nil {
		return protocol.CreateTaskResponse{}, err
	}
	task.Phase = "not_started"
	c.touchTaskActivity(task.ID)
	c.events.PublishStream(protocol.StreamTaskUpdated, task.ID, task)
	return protocol.CreateTaskResponse{Task: task}, nil
}

func cleanStringList(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// RenameTask updates a task's display title and broadcasts a task_updated event.
func (c *Coordinator) RenameTask(ctx context.Context, taskID, title string) (protocol.Task, error) {
	trimmed := strings.TrimSpace(title)
	if trimmed == "" {
		return protocol.Task{}, protocol.NewError(protocol.ErrInvalidArgument, "task title is required")
	}
	if err := c.store.UpdateTaskTitle(ctx, taskID, trimmed); err != nil {
		return protocol.Task{}, err
	}
	return c.publishTaskUpdated(ctx, taskID)
}

func (c *Coordinator) ReopenTask(ctx context.Context, taskID string, req protocol.ReopenTaskRequest) (protocol.TaskSnapshot, error) {
	c.checkoutMu.RLock()
	defer c.checkoutMu.RUnlock()
	if err := c.beginRoundChange(taskID, "reopen"); err != nil {
		return protocol.TaskSnapshot{}, err
	}
	defer c.roundChanges.Delete(taskID)
	updated, err := c.store.ReopenTask(ctx, taskID, req)
	if err != nil {
		return protocol.TaskSnapshot{}, err
	}
	c.touchTaskActivity(taskID)
	c.events.PublishStream(protocol.StreamTaskUpdated, taskID, updated)
	return c.GetTaskSnapshot(ctx, taskID)
}

func (c *Coordinator) ListTasks(ctx context.Context, workspaceID, workspacePath string, status protocol.TaskStatus) (protocol.ListTasksResponse, error) {
	if workspaceID == "" && strings.TrimSpace(workspacePath) != "" {
		ws, err := c.store.GetWorkspaceByPath(ctx, workspacePath)
		if err != nil {
			if protocol.IsCode(err, protocol.ErrNotFound) {
				return protocol.ListTasksResponse{Tasks: []protocol.Task{}}, nil
			}
			return protocol.ListTasksResponse{}, err
		}
		workspaceID = ws.ID
	}
	tasks, err := c.store.ListTasks(ctx, store.TaskFilter{
		WorkspaceID: workspaceID,
		Status:      status,
	})
	if err != nil {
		return protocol.ListTasksResponse{}, err
	}
	rounds, err := c.store.OpenRounds(ctx, tasks)
	if err != nil {
		return protocol.ListTasksResponse{}, err
	}
	now := time.Now()
	for i, t := range tasks {
		if s := rounds[t.ID]; s != nil {
			describeRound(s, nil, now)
			tasks[i].TaskLifecycle = s.Task.TaskLifecycle
		} else {
			tasks[i].Phase = string(t.Status)
		}
	}
	if tasks == nil {
		tasks = []protocol.Task{}
	}
	return protocol.ListTasksResponse{Tasks: tasks}, nil
}

func (c *Coordinator) loadTaskWorkspace(ctx context.Context, taskID string) (protocol.Task, protocol.Workspace, error) {
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.Task{}, protocol.Workspace{}, err
	}
	ws, err := c.store.GetWorkspace(ctx, task.WorkspaceID)
	if err != nil {
		return protocol.Task{}, protocol.Workspace{}, err
	}
	return task, ws, nil
}

func (c *Coordinator) publishTaskUpdated(ctx context.Context, taskID string) (protocol.Task, error) {
	updated, err := c.store.GetTask(ctx, taskID)
	if err == nil {
		c.events.PublishStream(protocol.StreamTaskUpdated, taskID, updated)
	}
	return updated, err
}

func (c *Coordinator) clearTaskMemory(taskID string) {
	c.UnbindContext(taskID)
	c.mu.Lock()
	delete(c.taskActivityAt, taskID)
	delete(c.monitorPinged, taskID)
	delete(c.monitorSubmitPinged, taskID)
	for wid, tid := range c.workerTask {
		if tid == taskID {
			delete(c.workerTask, wid)
			delete(c.workerActivityAt, wid)
			delete(c.workerPersistedAt, wid)
			delete(c.lastSubmitErr, wid)
		}
	}
	c.mu.Unlock()

	c.activityMu.Lock()
	delete(c.workerActivities, taskID)
	c.activityMu.Unlock()
}

func (c *Coordinator) setWorkerStatus(ctx context.Context, taskID, workerID string, status protocol.WorkerStatus, lastErr string) error {
	if err := c.store.UpdateWorkerStatus(ctx, workerID, status, lastErr); err != nil {
		return err
	}
	if status == protocol.WorkerRunning || status == protocol.WorkerIdle ||
		status == protocol.WorkerWaitingClarification {
		c.touchWorkerActivity(taskID, workerID, time.Now().UTC(), true)
	}
	updated, err := c.store.GetWorker(ctx, workerID)
	if err == nil {
		c.events.PublishStream(protocol.StreamWorkerUpdated, taskID, updated)
	}
	return err
}

func (c *Coordinator) resolveTargetWorker(ctx context.Context, taskID, id, name string) (protocol.Worker, error) {
	ref := cmp.Or(strings.TrimSpace(id), strings.TrimSpace(name))
	if ref == "" {
		return protocol.Worker{}, protocol.NewError(protocol.ErrInvalidArgument, "worker_id or worker_name is required")
	}
	workers, err := c.store.ListWorkers(ctx, taskID)
	if err != nil {
		return protocol.Worker{}, err
	}
	worker := indexWorkers(workers).lookup(ref)
	if worker == nil || name != "" && name != worker.Name {
		return protocol.Worker{}, protocol.Errorf(protocol.ErrNotFound, "worker %q not found in this round", ref)
	}
	return *worker, nil
}

// A worker name can also match another worker's ID. Keep both indexes so each
// operation can apply its existing resolution order.
type workerIndex struct {
	byID, byName map[string]*protocol.Worker
}

func indexWorkers(workers []protocol.Worker) workerIndex {
	idx := workerIndex{make(map[string]*protocol.Worker, len(workers)), make(map[string]*protocol.Worker, len(workers))}
	for i := range workers {
		w := &workers[i]
		idx.byID[w.ID], idx.byName[w.Name] = w, w
	}
	return idx
}

func (idx workerIndex) lookup(ref string) *protocol.Worker {
	return cmp.Or(idx.byID[ref], idx.byName[ref])
}

func canonicalizeRecipients(workers []protocol.Worker, author string, recipients []string) ([]string, error) {
	idx := indexWorkers(workers)
	authorIsWorker := idx.lookup(author) != nil

	seen := make(map[string]bool, len(recipients))
	out := make([]string, 0, len(recipients))
	add := func(name string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		out = append(out, name)
	}

	var invalid []string
	for _, r := range recipients {
		raw := strings.TrimSpace(r)
		if raw == "" {
			continue
		}
		trimmed := strings.TrimPrefix(raw, "@")
		if w, ok := idx.byID[trimmed]; ok {
			add(w.Name)
			continue
		}
		if _, ok := idx.byName[trimmed]; ok {
			add(trimmed)
			continue
		}
		var groupRole protocol.WorkerRole
		switch strings.ToLower(trimmed) {
		case "verifiers":
			groupRole = protocol.RoleVerifier
		case "fixers":
			groupRole = protocol.RoleFixer
		case "generals":
			groupRole = protocol.RoleGeneral
		}
		if groupRole != "" {
			for _, w := range workers {
				if w.Role == groupRole && workerStatusRoutable(w.Status) && w.Name != author && w.ID != author {
					add(w.Name)
				}
			}
			continue
		}
		switch trimmed {
		case protocol.MemberUser:
			if authorIsWorker {
				return nil, protocol.NewError(protocol.ErrForbidden, "workers must route user-facing messages through lead; use worker_ask_lead if a user decision is needed")
			}
			add(trimmed)
		case protocol.MemberLead, protocol.MemberAll:
			add(trimmed)
		default:
			invalid = append(invalid, raw)
		}
	}
	if len(invalid) > 0 {
		targets := []string{protocol.MemberLead, protocol.MemberAll}
		if !authorIsWorker {
			targets = append(targets, protocol.MemberUser)
		}
		targets = append(targets, "verifiers", "fixers", "generals")
		for _, w := range workers {
			targets = append(targets, w.Name)
		}
		return nil, protocol.Errorf(protocol.ErrInvalidArgument, "invalid recipients %q; available recipients: %s", invalid, strings.Join(targets, ", "))
	}
	return out, nil
}

func workerStatusRoutable(status protocol.WorkerStatus) bool {
	return status != protocol.WorkerStopped &&
		status != protocol.WorkerFailed &&
		status != protocol.WorkerQuotaExhausted
}

func worktreeHandleFromWorker(w protocol.Worker, repoRoot string) WorktreeHandle {
	p := strings.TrimSpace(w.WorktreePath)
	if p == "" {
		p = filepath.Clean(repoRoot)
	} else {
		p = filepath.Clean(p)
	}
	shared := w.WorkspaceScope() != protocol.WorktreeIsolated
	mode := protocol.WorktreeOff
	if !shared {
		mode = protocol.WorktreeOn
	}
	return WorktreeHandle{
		TaskID:          w.TaskID,
		WorkerID:        w.ID,
		WorkerName:      w.Name,
		Mode:            mode,
		Shared:          shared,
		Path:            p,
		BranchName:      w.BranchName,
		TaskRootGitKind: w.TaskRootGitKind,
		TaskRootBranch:  w.TaskRootBranch,
		BaseSHA:         w.BaseSHA,
		HeadSHA:         w.HeadSHA,
	}
}
