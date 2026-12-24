package e2e_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/stillpluto/swarx/internal/acp"
	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/daemon"
	"github.com/stillpluto/swarx/internal/mcp"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/swarm"
	"github.com/stillpluto/swarx/internal/testutil"
	"github.com/stillpluto/swarx/internal/worktree"
	"github.com/stillpluto/swarx/tests/fakeacp"
)

// e2eWorkerHandler handles one scripted ACP worker turn using real MCP worker
// tools backed by the running swarxd server.
type e2eWorkerHandler func(ctx context.Context, tc *fakeacp.TurnContext, wmcp *mcpSession) (sdk.PromptResponse, error)

// e2eRig wires together a real daemon.Server over Unix socket, real SQLite WAL
// store, real worktree.Manager, real client.Client, real Lead and
// Worker mcp.Server instances, and deterministic acp + fakeacp runtimes.
type e2eRig struct {
	t        *testing.T
	sockPath string
	repoDir  string

	srv *daemon.Server
	cli *client.Client

	mu          sync.Mutex
	workerCreds map[string]workerCreds // workerID -> token/task
	handlers    map[string]e2eWorkerHandler
}

type workerCreds struct {
	taskID      string
	workerToken string
}

type e2eRigOptions struct {
	CopyCSVFixture  bool
	SkipGitInit     bool
	MonitorInterval time.Duration
	Handlers        map[string]e2eWorkerHandler // keyed by worker Name (or "*")
	OnSteer         func(context.Context, sdk.PromptRequest) (string, error)
}

func newE2ERig(t *testing.T, opts e2eRigOptions) *e2eRig {
	t.Helper()

	sockDir := testutil.ShortTempDir(t, "oswe2e-*")

	rootDir := t.TempDir()
	repoDir := filepath.Join(rootDir, "repo")
	stateDir := filepath.Join(rootDir, "state")
	configDir := filepath.Join(rootDir, "config")
	homeDir := filepath.Join(rootDir, "home")
	wtRoot := filepath.Join(rootDir, "worktrees")
	for _, d := range []string{repoDir, stateDir, configDir, homeDir, wtRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	if opts.CopyCSVFixture {
		testutil.NoError(t, os.CopyFS(repoDir, os.DirFS(filepath.Join("fixtures", "csv-export"))))
	} else {
		testutil.NoError(t, os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# e2e\n"), 0o644), "write README")
	}
	if !opts.SkipGitInit {
		initGitRepo(t, repoDir)
	}

	rig := &e2eRig{
		t:           t,
		sockPath:    filepath.Join(sockDir, "d.sock"),
		repoDir:     repoDir,
		workerCreds: make(map[string]workerCreds),
		handlers:    opts.Handlers,
	}

	bins := map[string]string{
		"agy": "/opt/homebrew/bin/agy", "codex": "/opt/homebrew/bin/codex",
		"codex-acp": "/opt/homebrew/bin/codex-acp",
	}
	lookPath := func(file string) (string, error) {
		if p, ok := bins[file]; ok {
			return p, nil
		}
		return "", errors.New("not found: " + file)
	}

	reg := acp.NewRegistry()
	registerFake := func(adapter acp.Adapter, dialect fakeacp.Dialect) {
		drv := acp.NewACPDriver(
			adapter,
			acp.WithLookPath(lookPath),
			acp.WithTransportFactory(func(_ context.Context, spec acp.SessionSpec) (acp.Transport, error) {
				fs := fakeacp.NewServer(fakeacp.Config{
					Dialect: dialect,
					OnSteer: opts.OnSteer,
					OnTurn: func(ctx context.Context, tc *fakeacp.TurnContext) (sdk.PromptResponse, error) {
						return rig.dispatchTurn(ctx, spec.WorkerID, tc)
					},
				})
				return fakeacp.NewPipeTransport(fs), nil
			}),
		)
		if err := reg.Register(drv); err != nil {
			t.Fatalf("register driver %s: %v", adapter.Name(), err)
		}
	}
	registerFake(acp.NewAntigravityAdapter(acp.AntigravityOptions{}), fakeacp.DialectAntigravity)
	registerFake(acp.NewCodexAdapter(acp.CodexOptions{}), fakeacp.DialectCodex)

	pool := acp.NewClientPool(reg)

	monInterval := opts.MonitorInterval
	if monInterval == 0 {
		monInterval = -1
	}

	srv, err := daemon.NewServer(daemon.Config{
		SocketPath:         rig.sockPath,
		StateDir:           stateDir,
		ConfigDir:          configDir,
		GlobalProfilesPath: filepath.Join(configDir, "profiles.yaml"),
		HomeDir:            homeDir,
		LookPath:           lookPath,
		ACPPool:            pool,
		Worktree:           daemon.NewWorktreeManager(worktree.WithWorktreeRoot(wtRoot)),
		MonitorInterval:    monInterval,
		SSEKeepalive:       250 * time.Millisecond,
		DefaultWaitTimeout: 5 * time.Second,
		WorkerMCPConfig: func(taskID, workerID, workerToken string) []swarm.MCPServerConfig {
			rig.mu.Lock()
			rig.workerCreds[workerID] = workerCreds{
				taskID:      taskID,
				workerToken: workerToken,
			}
			rig.mu.Unlock()
			return []swarm.MCPServerConfig{
				{
					Name:    "swarx",
					Command: "in-process-mcp-worker",
					Args:    []string{"--task", taskID, "--worker", workerID},
					Env: map[string]string{
						"SWARX_SOCKET":       rig.sockPath,
						"SWARX_WORKER_TOKEN": workerToken,
					},
				},
			}
		},
	})
	testutil.NoError(t, err, "daemon.NewServer")
	testutil.NoError(t, srv.Start(context.Background()), "daemon.Start")
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
	})

	cli := client.New(client.Options{
		SocketPath:       rig.sockPath,
		DisableAutoStart: true,
		RequestTimeout:   15 * time.Second,
	})
	t.Cleanup(func() { _ = cli.Close() })

	rig.srv = srv
	rig.cli = cli
	return rig
}

func (r *e2eRig) dispatchTurn(ctx context.Context, workerID string, tc *fakeacp.TurnContext) (sdk.PromptResponse, error) {
	w, err := r.srv.Coordinator().Store().GetWorker(context.Background(), workerID)
	if err != nil {
		return sdk.PromptResponse{}, err
	}

	r.mu.Lock()
	creds := r.workerCreds[workerID]
	handler := r.handlers[w.Name]
	if handler == nil {
		handler = r.handlers["*"]
	}
	r.mu.Unlock()

	if creds.workerToken == "" {
		if tok, ok := r.srv.Coordinator().WorkerToken(workerID); ok {
			creds = workerCreds{taskID: w.TaskID, workerToken: tok}
		}
	}

	wmcp := startWorkerMCP(r.t, r.sockPath, creds.taskID, workerID, creds.workerToken)
	defer wmcp.close()

	if handler == nil {
		return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
	}
	return handler(ctx, tc, wmcp)
}

func (r *e2eRig) newLeadMCP() *mcpSession {
	r.t.Helper()
	srv, err := mcp.NewServer(r.cli, mcp.Config{
		Mode:                 mcp.ModeLead,
		DefaultWorkspacePath: r.repoDir,
		DefaultLeadAgent:     protocol.AgentAntigravity,
	})
	if err != nil {
		r.t.Fatalf("mcp.NewServer(lead): %v", err)
	}
	return startMCPSession(r.t, srv.Serve)
}

func (r *e2eRig) createTask(lead *mcpSession, title, goal string, options map[string]any) string {
	r.t.Helper()
	args := map[string]any{"workspace_path": r.repoDir, "lead_agent": "agy", "title": title, "goal": goal}
	maps.Copy(args, options)
	var created protocol.CreateTaskResponse
	lead.callTool("swarm_create", args, &created)
	return created.Task.ID
}

func (r *e2eRig) waitForIdle(ctx context.Context, taskID, desc string, workerIDs ...string) {
	r.t.Helper()
	waitUntilE2E(r.t, 5*time.Second, desc, func() bool {
		snap, err := r.cli.GetTask(ctx, taskID)
		if err != nil {
			return false
		}
		for _, id := range workerIDs {
			if workerStatusByID(snap.Workers, id) != protocol.WorkerIdle {
				return false
			}
		}
		return true
	})
}

// --- Real JSON-RPC 2.0 stdio MCP client harness ---

type mcpSession struct {
	*testutil.RPCPeer[map[string]any]
	mu     sync.Mutex
	nextID int
}

func startWorkerMCP(t *testing.T, sockPath, taskID, workerID, workerToken string) *mcpSession {
	t.Helper()
	wcli := client.New(client.Options{
		SocketPath:       sockPath,
		DisableAutoStart: true,
		WorkerID:         workerID,
		WorkerToken:      workerToken,
		RequestTimeout:   10 * time.Second,
	})
	srv, err := mcp.NewServer(wcli, mcp.Config{
		Mode:        mcp.ModeWorker,
		TaskID:      taskID,
		WorkerID:    workerID,
		WorkerToken: workerToken,
	})
	if err != nil {
		_ = wcli.Close()
		t.Fatalf("mcp.NewServer(worker): %v", err)
	}
	return startMCPSession(t, func(ctx context.Context, in io.Reader, out io.Writer) error {
		defer wcli.Close()
		return srv.Serve(ctx, in, out)
	})
}

func startMCPSession(t *testing.T, serve testutil.StdioServer) *mcpSession {
	t.Helper()
	s := &mcpSession{RPCPeer: testutil.StartRPC[map[string]any](t, serve, 3*time.Second)}
	s.initialize()
	return s
}

func (m *mcpSession) close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Close()
}

func (m *mcpSession) initialize() {
	m.T.Helper()
	resp := m.rpc("initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"clientInfo":      map[string]any{"name": "e2e-harness", "version": "1.0.0"},
	})
	if resp["error"] != nil {
		m.T.Fatalf("mcp initialize error: %v", resp["error"])
	}
}

func (m *mcpSession) rpc(method string, params any) map[string]any {
	m.T.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	m.Send(map[string]any{"jsonrpc": "2.0", "id": m.nextID, "method": method, "params": params})
	return m.Receive()
}

func (m *mcpSession) listTools() []string {
	m.T.Helper()
	resp := m.rpc("tools/list", map[string]any{})
	if resp["error"] != nil {
		m.T.Fatalf("tools/list error: %v", resp["error"])
	}
	res := resp["result"].(map[string]any)
	tools := res["tools"].([]any)
	names := make([]string, 0, len(tools))
	for _, raw := range tools {
		names = append(names, raw.(map[string]any)["name"].(string))
	}
	return names
}

func (m *mcpSession) callRaw(name string, args map[string]any) map[string]any {
	m.T.Helper()
	return m.rpc("tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
}

func (m *mcpSession) callTool(name string, args map[string]any, dst any) {
	m.T.Helper()
	resp := m.callRaw(name, args)
	if resp["error"] != nil {
		m.T.Fatalf("mcp %s rpc error: %v", name, resp["error"])
	}
	res, ok := resp["result"].(map[string]any)
	if !ok {
		m.T.Fatalf("mcp %s invalid result: %#v", name, resp["result"])
	}
	if isErr, _ := res["isError"].(bool); isErr {
		m.T.Fatalf("mcp %s returned tool error: %v", name, res["content"])
	}
	content := res["content"].([]any)
	text := content[0].(map[string]any)["text"].(string)
	if dst != nil {
		if err := json.Unmarshal([]byte(text), dst); err != nil {
			m.T.Fatalf("unmarshal mcp %s payload: %v\npayload: %s", name, err, text)
		}
	}
}

func callMCP[T any](session *mcpSession, tool string, args map[string]any) T {
	session.T.Helper()
	var result T
	session.callTool(tool, args, &result)
	return result
}

func (m *mcpSession) postToBoard(taskID, body string, recipients ...string) protocol.PostMessageResponse {
	m.T.Helper()
	args := map[string]any{"task_id": taskID, "body": body}
	if len(recipients) > 0 {
		args["to"] = recipients
	}
	return callMCP[protocol.PostMessageResponse](m, "swarm_post", args)
}

func (m *mcpSession) completeTask(taskID, summary string) protocol.Task {
	m.T.Helper()
	return callMCP[protocol.Task](m, "swarm_manage", map[string]any{"task_id": taskID, "action": "complete", "summary": summary})
}

func (m *mcpSession) readWorkerBoard(seqs ...int64) []protocol.BoardPost {
	m.T.Helper()
	args := make(map[string]any)
	if len(seqs) > 0 {
		args["seqs"] = seqs
	}
	return callMCP[protocol.ListBoardResponse](m, "worker_read_board", args).Posts
}

func (m *mcpSession) submit(summary string, assignmentSeq int64) protocol.SubmitResponse {
	m.T.Helper()
	args := map[string]any{"summary": summary}
	if assignmentSeq != 0 {
		args["assignment_seq"] = assignmentSeq
	}
	return callMCP[protocol.SubmitResponse](m, "worker_submit", args)
}

func (m *mcpSession) verdict(submit protocol.SubmitResponse, result protocol.VerdictResult, summary string) protocol.VerdictResponse {
	return callMCP[protocol.VerdictResponse](m, "worker_verdict", map[string]any{
		"delivery_seq": submit.Delivery.Seq, "result": result, "summary": summary,
	})
}

func (m *mcpSession) manageVerdict(taskID string, submit protocol.SubmitResponse, action string) protocol.VerdictResponse {
	return callMCP[protocol.VerdictResponse](m, "swarm_manage", map[string]any{
		"task_id": taskID, "action": action, "delivery_seq": submit.Delivery.Seq, "summary": action + " reviewed candidate",
	})
}

func (r *e2eRig) workerMCP(worker protocol.Worker) *mcpSession {
	r.t.Helper()
	r.mu.Lock()
	creds := r.workerCreds[worker.ID]
	r.mu.Unlock()
	if creds.workerToken == "" {
		r.t.Fatal("expected credential for fixture worker")
	}
	return startWorkerMCP(r.t, r.sockPath, worker.TaskID, worker.ID, creds.workerToken)
}

func (r *e2eRig) snapshot(taskID string) *protocol.TaskSnapshot {
	r.t.Helper()
	snap, err := r.cli.GetTask(r.t.Context(), taskID)
	testutil.NoError(r.t, err, "get task snapshot")
	return snap
}

type e2eAssignment struct {
	name, brief string
	role        protocol.WorkerRole
	profile     string
	worktree    protocol.WorktreeMode
	initial     protocol.AssignmentType
	verifier    string
}

func spawnArgs(taskID string, assignment e2eAssignment) map[string]any {
	profile := assignment.profile
	if profile == "" {
		profile = "self"
	}
	args := map[string]any{
		"task_id": taskID, "name": assignment.name, "role": assignment.role,
		"profile_id": profile, "brief": assignment.brief,
	}
	if assignment.worktree != "" {
		args["worktree"] = assignment.worktree
	}
	if assignment.initial != "" {
		args["initial_assignment"] = assignment.initial
	}
	if assignment.verifier != "" {
		args["verifier"] = assignment.verifier
	}
	return args
}

func (m *mcpSession) spawn(taskID string, assignment e2eAssignment) protocol.SpawnWorkerResponse {
	m.T.Helper()
	return callMCP[protocol.SpawnWorkerResponse](m, "swarm_spawn", spawnArgs(taskID, assignment))
}

func (m *mcpSession) expectToolError(tool string, args map[string]any, wantSubstrings ...string) {
	m.T.Helper()
	raw := m.callRaw(tool, args)
	res, ok := raw["result"].(map[string]any)
	if !ok || res["isError"] != true {
		m.T.Fatalf("expected MCP tool error for %s, got %+v", tool, raw)
	}
	content := fmt.Sprint(res["content"])
	for _, sub := range wantSubstrings {
		if !strings.Contains(content, sub) {
			m.T.Fatalf("%s error missing %q: %+v", tool, sub, raw)
		}
	}
}

// --- E2E Tests ---

// The first revision fixes the extra empty line; the second also fixes RFC 4180 quoting.
const partialCSVFix = `package csvexport

import (
	"fmt"
	"io"
	"strings"
)

func Export(w io.Writer, orders []Order) error {
	var b strings.Builder
	b.WriteString(Header)
	b.WriteString("\n")
	for _, o := range orders {
		fmt.Fprintf(&b, "%d,%s,%s\n", o.ID, o.Customer, FormatAmount(o.AmountCents))
	}
	_, err := io.WriteString(w, b.String())
	return err
}

`

const completeCSVFix = `package csvexport

import (
	"encoding/csv"
	"io"
	"strconv"
	"strings"
)

func Export(w io.Writer, orders []Order) error {
	cw := csv.NewWriter(w)
	if err := cw.Write(strings.Split(Header, ",")); err != nil {
		return err
	}
	for _, o := range orders {
		if err := cw.Write([]string{strconv.Itoa(o.ID), o.Customer, FormatAmount(o.AmountCents)}); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

`

func workerStatusByID(workers []protocol.Worker, id string) protocol.WorkerStatus {
	for _, w := range workers {
		if w.ID == id {
			return w.Status
		}
	}
	return ""
}

func waitUntilE2E(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for: %s", timeout, desc)
}

func runCommandInDir(dir, cmdLine string) (string, bool) {
	fields := strings.Fields(cmdLine)
	if len(fields) == 0 {
		return "empty command", false
	}
	cmd := exec.Command(fields[0], fields[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	return string(out), err == nil
}

func runGoTest(dir string) (string, bool) {
	return runCommandInDir(dir, "go test -v ./...")
}

func fixtureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=E2E", "GIT_AUTHOR_EMAIL=e2e@local",
		"GIT_COMMITTER_NAME=E2E", "GIT_COMMITTER_EMAIL=e2e@local",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	fixtureGit(t, dir, "init", "-b", "main")
	fixtureGit(t, dir, "add", "-A")
	fixtureGit(t, dir, "commit", "-m", "initial commit")
}

func fixtureCommit(t *testing.T, dir, message string) string {
	t.Helper()
	fixtureGit(t, dir, "add", "-A")
	fixtureGit(t, dir, "commit", "-m", message)
	return fixtureGit(t, dir, "rev-parse", "HEAD")
}

// A shared writer and a concurrent isolated writer independently deliver their
// modules. The shared module advances main, so the second candidate cannot be
// fast-forwarded and must remain recoverable.
func TestE2EFanOutPreservesNonFastForwardDelivery(t *testing.T) {
	rig := newE2ERig(t, e2eRigOptions{})
	lead := rig.newLeadMCP()
	defer lead.close()
	id := rig.createTask(lead, "Parallel modules", "Implement CSV and JSON modules independently", nil)
	csv := lead.spawn(id, e2eAssignment{name: "csv", role: protocol.RoleFixer, brief: "Add csv.go"})
	jsonWorker := lead.spawn(id, e2eAssignment{name: "json", role: protocol.RoleFixer, brief: "Add json.go"})
	if csv.Worker.WorkspaceScope() != protocol.WorktreeShared || jsonWorker.Worker.WorkspaceScope() != protocol.WorktreeIsolated {
		t.Fatalf("auto should allocate the first writer a shared directory and the second an isolated one: %+v %+v", csv.Worker, jsonWorker.Worker)
	}
	rig.waitForIdle(t.Context(), id, "initial worker turns", csv.Worker.ID, jsonWorker.Worker.ID)
	csvMCP, jsonMCP := rig.workerMCP(csv.Worker), rig.workerMCP(jsonWorker.Worker)
	defer csvMCP.close()
	defer jsonMCP.close()

	testutil.NoError(t, os.WriteFile(filepath.Join(csv.Worker.WorktreePath, "csv.go"), []byte("package sample\n// CSV module\n"), 0o600))
	csvSubmit := csvMCP.submit("CSV module complete", csv.AssignmentPost.Seq)
	lead.manageVerdict(id, csvSubmit, "accept")
	snapshot := rig.snapshot(id)
	if len(snapshot.Deliveries) != 1 || len(snapshot.Assignments) != 2 || snapshot.Deliveries[0].Status != protocol.DeliveryPass {
		t.Fatalf("snapshot should identify the completed module and incomplete second assignment: %+v", snapshot)
	}
	// Simulate the user's explicit commit of the accepted shared module.
	mainSHA := fixtureCommit(t, rig.repoDir, "accepted CSV module")
	testutil.NoError(t, os.WriteFile(filepath.Join(jsonWorker.Worker.WorktreePath, "json.go"), []byte("package sample\n// JSON module\n"), 0o600))
	jsonSHA := fixtureCommit(t, jsonWorker.Worker.WorktreePath, "JSON module")
	jsonSubmit := jsonMCP.submit("JSON module complete", jsonWorker.AssignmentPost.Seq)
	if jsonSubmit.RefSHA != jsonSHA {
		t.Fatalf("delivery should bind committed JSON candidate, got %+v", jsonSubmit)
	}
	lead.manageVerdict(id, jsonSubmit, "accept")

	merge := callMCP[protocol.MergeResponse](lead, "swarm_manage", map[string]any{
		"task_id": id, "action": "merge", "worker_id": jsonWorker.Worker.ID,
		"expected_sha": jsonSHA, "target_branch": "main", "user_authorized": true,
	})
	if merge.Merged || merge.WaitingReason != worktree.ReasonNonFastForward {
		t.Fatalf("non-fast-forward merge did not pause: %+v", merge)
	}
	snapshot = rig.snapshot(id)
	if len(snapshot.WaitingMerge) != 1 || snapshot.WaitingMerge[0].WorkerID != jsonWorker.Worker.ID {
		t.Fatalf("merge pause missing from server snapshot: %+v", snapshot.WaitingMerge)
	}
	if fixtureGit(t, rig.repoDir, "rev-parse", "HEAD") != mainSHA || fixtureGit(t, jsonWorker.Worker.WorktreePath, "rev-parse", "HEAD") != jsonSHA {
		t.Fatal("failed merge moved the main branch or candidate branch")
	}
	if _, err := os.Stat(filepath.Join(rig.repoDir, "json.go")); !os.IsNotExist(err) {
		t.Fatalf("failed merge modified main: %v", err)
	}
}

func TestE2EBestOfThreePreservationAndExplicitMerge(t *testing.T) {
	for _, mergeWinner := range []bool{false, true} {
		name := "preserve"
		if mergeWinner {
			name = "merge"
		}
		t.Run(name, func(t *testing.T) {
			rig := newE2ERig(t, e2eRigOptions{})
			lead := rig.newLeadMCP()
			defer lead.close()
			base := fixtureGit(t, rig.repoDir, "rev-parse", "HEAD")
			expectedMain := base
			id := rig.createTask(lead, "Compare three candidates", "Each worker independently implements the same interface", map[string]any{
				"isolated": true, "worktree_mode": protocol.WorktreeOn,
			})
			workers := make([]protocol.Worker, 3)
			deliveries := make([]protocol.SubmitResponse, 3)
			for i, workerName := range []string{"a", "b", "c"} {
				args := spawnArgs(id, e2eAssignment{name: workerName, role: protocol.RoleFixer, brief: "Implement candidate " + workerName})
				if workerName == "b" {
					args["branch_name"] = "pluto/feat/export"
				}
				spawned := callMCP[protocol.SpawnWorkerResponse](lead, "swarm_spawn", args)
				worker := spawned.Worker
				if workerName == "b" && (worker.BranchName != "pluto/feat/export" || fixtureGit(t, worker.WorktreePath, "branch", "--show-current") != worker.BranchName) {
					t.Fatalf("wrong named branch: %+v", worker)
				}
				if worker.BaseSHA != base || worker.WorkspaceScope() != protocol.WorktreeIsolated {
					t.Fatalf("candidate did not start from common isolated baseline: %+v", worker)
				}
				rig.waitForIdle(t.Context(), id, "candidate ready", worker.ID)
				member := rig.workerMCP(worker)
				t.Cleanup(member.close)
				testutil.NoError(t, os.WriteFile(filepath.Join(worker.WorktreePath, "candidate.txt"), []byte(workerName), 0o600))
				if workerName == "b" && !mergeWinner {
					// A different branch at the same SHA must still fail submission.
					fixtureGit(t, worker.WorktreePath, "switch", "-c", "wrong-branch")
					member.expectToolError("worker_submit", map[string]any{"summary": "wrong branch", "assignment_seq": spawned.AssignmentPost.Seq}, "sha_drift")
					fixtureGit(t, worker.WorktreePath, "switch", worker.BranchName)
				}
				// Submission itself must not stage or commit an uncommitted candidate.
				draft := member.submit("draft", spawned.AssignmentPost.Seq)
				if draft.Delivery.VersionKind != protocol.VersionTree || fixtureGit(t, worker.WorktreePath, "show", draft.RefSHA+":candidate.txt") != workerName {
					t.Fatalf("wrong candidate snapshot: %+v", draft)
				}
				if fixtureGit(t, worker.WorktreePath, "rev-parse", "HEAD") != base {
					t.Fatal("worker_submit implicitly committed work")
				}
				commit := fixtureCommit(t, worker.WorktreePath, "candidate "+workerName)
				submit := member.submit("candidate "+workerName+" delivered", spawned.AssignmentPost.Seq)
				if submit.RefSHA != commit || submit.Delivery.VersionKind != protocol.VersionCommit {
					t.Fatalf("candidate delivery has wrong version: %+v", submit)
				}
				workers[i], deliveries[i] = worker, submit
				if i == 0 && !mergeWinner {
					// A foreground commit after the first dispatch must not
					// move the baseline for the remaining race candidates.
					testutil.NoError(t, os.WriteFile(filepath.Join(rig.repoDir, "foreground.txt"), []byte("independent foreground change"), 0o600))
					expectedMain = fixtureCommit(t, rig.repoDir, "foreground change")
				}
				if i > 0 && len(member.readWorkerBoard(deliveries[0].Post.Seq)) != 0 {
					t.Fatal("isolated candidate saw the first candidate's delivery")
				}
			}
			lead.manageVerdict(id, deliveries[0], "discard")
			lead.manageVerdict(id, deliveries[2], "discard")
			lead.manageVerdict(id, deliveries[1], "accept")
			if fixtureGit(t, rig.repoDir, "rev-parse", "HEAD") != expectedMain {
				t.Fatal("accept/discard automatically merged a candidate")
			}
			// Reject an otherwise complete merge request without user authorization.
			mergeArgs := map[string]any{
				"task_id": id, "action": "merge", "worker_id": workers[1].ID,
				"expected_sha": deliveries[1].RefSHA, "target_branch": "main",
			}
			lead.expectToolError("swarm_manage", mergeArgs)
			if fixtureGit(t, rig.repoDir, "rev-parse", "HEAD") != expectedMain {
				t.Fatal("unauthorized merge changed main")
			}
			if mergeWinner {
				mergeArgs["user_authorized"] = true
				merge := callMCP[protocol.MergeResponse](lead, "swarm_manage", mergeArgs)
				if !merge.Merged || merge.MergedSHA != deliveries[1].RefSHA {
					t.Fatalf("explicit authorized fast-forward merge failed: %+v", merge)
				}
				expectedMain = deliveries[1].RefSHA
			}
			completed := lead.completeTask(id, "Candidate B selected")
			if completed.Status != protocol.TaskCompleted {
				t.Fatalf("winner plus discarded candidates should permit closure: %+v", completed)
			}
			if fixtureGit(t, rig.repoDir, "rev-parse", "HEAD") != expectedMain {
				t.Fatal("task completion changed main beyond the explicit merge choice")
			}
			for i, w := range workers {
				contents, err := os.ReadFile(filepath.Join(w.WorktreePath, "candidate.txt"))
				testutil.NoError(t, err, "candidate was not preserved")
				if string(contents) != w.Name || fixtureGit(t, w.WorktreePath, "rev-parse", "HEAD") != deliveries[i].RefSHA {
					t.Fatalf("candidate %s changed after selection or completion", w.Name)
				}
			}
		})
	}
}

func TestE2ECSVRepairVerificationRetryAndStaleVerdict(t *testing.T) {
	prompts := make(chan string, 20)
	rig := newE2ERig(t, e2eRigOptions{CopyCSVFixture: true, Handlers: map[string]e2eWorkerHandler{
		"verifier": func(_ context.Context, tc *fakeacp.TurnContext, _ *mcpSession) (sdk.PromptResponse, error) {
			prompts <- tc.PromptText
			return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
		},
	}})
	lead := rig.newLeadMCP()
	defer lead.close()
	base := fixtureGit(t, rig.repoDir, "rev-parse", "HEAD")
	id := rig.createTask(lead, "Repair CSV", "Fix RFC 4180 quoting and verify independently", map[string]any{"worktree_mode": protocol.WorktreeOff})
	verifier := lead.spawn(id, e2eAssignment{name: "verifier", role: protocol.RoleVerifier, brief: "Run CSV tests after fixer submits"})
	fixer := lead.spawn(id, e2eAssignment{name: "fixer", role: protocol.RoleFixer, brief: "Repair CSV exporter", verifier: verifier.Worker.Name})
	rig.waitForIdle(t.Context(), id, "initial pair ready", fixer.Worker.ID, verifier.Worker.ID)
	fixerMCP, verifierMCP := rig.workerMCP(fixer.Worker), rig.workerMCP(verifier.Worker)
	defer fixerMCP.close()

	exporter := filepath.Join(fixer.Worker.WorktreePath, "exporter.go")
	testutil.NoError(t, os.WriteFile(exporter, []byte(partialCSVFix), 0o600))
	first := fixerMCP.submit("First CSV attempt", fixer.AssignmentPost.Seq)
	failure, passed := runGoTest(verifier.Worker.WorktreePath)
	if passed {
		t.Fatalf("initial CSV fix unexpectedly passed the real fixture tests:\n%s", failure)
	}
	failed := verifierMCP.verdict(first, protocol.VerdictFail, failure)
	if len(failed.Deliveries) != 1 || failed.Deliveries[0].Status != protocol.DeliveryFail {
		t.Fatalf("verification failure not reflected in delivery: %+v", failed)
	}
	rig.waitForIdle(t.Context(), id, "first failure delivered", fixer.Worker.ID, verifier.Worker.ID)
	verifierMCP.close()
	if _, err := rig.cli.StopWorker(t.Context(), id, verifier.Worker.ID, protocol.StopWorkerRequest{Reason: "Simulate verifier leaving"}); err != nil {
		t.Fatal(err)
	}

	testutil.NoError(t, os.WriteFile(exporter, []byte(completeCSVFix), 0o600))
	second := fixerMCP.submit("Corrected CSV quoting", fixer.AssignmentPost.Seq)
	if second.Delivery.Seq <= first.Delivery.Seq || second.RefSHA == first.RefSHA || second.Delivery.VerifierID != verifier.Worker.ID {
		t.Fatalf("resubmission did not create a new version or preserve the original verifier: first=%+v second=%+v", first, second)
	}
	// The retry must receive the same waiting submission through its worker
	// prompt, not depend on the lead forwarding context again.
	if _, err := rig.cli.RetryWorker(t.Context(), id, verifier.Worker.ID, protocol.RetryWorkerRequest{}); err != nil {
		t.Fatal(err)
	}
	waitUntilE2E(t, 10*time.Second, "retry receives pending corrected delivery", func() bool {
		select {
		case prompt := <-prompts:
			return strings.Contains(prompt, "Corrected CSV quoting")
		default:
			return false
		}
	})
	rig.waitForIdle(t.Context(), id, "retried verifier ready", verifier.Worker.ID)
	verifierMCP = rig.workerMCP(verifier.Worker)
	defer verifierMCP.close()
	verifierMCP.expectToolError("worker_verdict", map[string]any{
		"delivery_seq": first.Delivery.Seq, "result": protocol.VerdictPass, "summary": "Stale first version",
	})
	success, passed := runGoTest(verifier.Worker.WorktreePath)
	if !passed {
		t.Fatalf("corrected CSV fixture tests failed:\n%s", success)
	}
	final := verifierMCP.verdict(second, protocol.VerdictPass, success)
	if len(final.Deliveries) != 1 || final.Deliveries[0].Status != protocol.DeliveryPass || final.Deliveries[0].Seq != second.Delivery.Seq {
		t.Fatalf("passing verdict did not bind the latest submission: %+v", final)
	}
	completed := lead.completeTask(id, "Independent CSV checks passed")
	if completed.Status != protocol.TaskCompleted {
		t.Fatalf("verification cycle should permit closure: %+v", completed)
	}
	if fixtureGit(t, rig.repoDir, "rev-parse", "HEAD") != base {
		t.Fatal("shared-workspace submission unexpectedly committed user changes")
	}
}

func TestE2ENonGitDirectoryDoesNotPromiseVersionVerification(t *testing.T) {
	rig := newE2ERig(t, e2eRigOptions{SkipGitInit: true})
	lead := rig.newLeadMCP()
	defer lead.close()
	id := rig.createTask(lead, "Non-Git directory", "Inspect local files", map[string]any{"worktree_mode": protocol.WorktreeOff})
	_, err := rig.cli.SpawnWorker(t.Context(), id, protocol.SpawnWorkerRequest{
		Name: "isolated", Role: protocol.RoleFixer, ProfileID: "self", Worktree: protocol.WorktreeOn, Brief: "Cannot branch without Git",
	})
	if err == nil {
		t.Fatal("explicitly requested isolation should fail in a non-Git directory")
	}
	if workers := rig.snapshot(id).Workers; len(workers) != 0 {
		t.Fatalf("preflight failure left an unexpected worker in the task: %+v", workers)
	}
	worker := lead.spawn(id, e2eAssignment{name: "writer", role: protocol.RoleFixer, brief: "Add result"})
	rig.waitForIdle(t.Context(), id, "non-Git worker ready", worker.Worker.ID)
	member := rig.workerMCP(worker.Worker)
	defer member.close()
	testutil.NoError(t, os.WriteFile(filepath.Join(rig.repoDir, "result.txt"), []byte("manual checks passed"), 0o600))
	submit := member.submit("Manual checks passed", worker.AssignmentPost.Seq)
	if submit.Delivery.VersionKind != protocol.VersionUnversioned || submit.RefSHA != "" {
		t.Fatalf("non-Git delivery falsely claimed a Git version: %+v", submit)
	}
	lead.manageVerdict(id, submit, "accept")
}
