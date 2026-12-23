package e2e_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
	"github.com/stillpluto/swarx/tests/fakeacp"
)

type openCodeRead struct {
	PID                              int
	Cwd, Model, Mode, Server, Prompt string
	Tools                            []string
	Hit, Page                        protocol.ContextResult
	Missing                          int
	Lookups                          []contextLookup
}

// The fake ACP process launches exactly the service it received in session/new.
// Neither its report nor the fixture script contains a bearer credential.
func runOpenCodeFixture(t *testing.T, dir string) {
	var inline struct{ Agent map[string]json.RawMessage }
	if value := os.Getenv("OPENCODE_CONFIG_CONTENT"); value != "" {
		testutil.NoError(t, json.Unmarshal([]byte(value), &inline))
	}
	if len(inline.Agent) == 0 {
		testutil.NoError(t, os.WriteFile(filepath.Join(dir, "probe"), nil, 0600))
	}
	cfg := fakeacp.Config{Dialect: fakeacp.DialectOpenCode}
	for name := range inline.Agent {
		if strings.HasPrefix(name, "swarxworker") {
			cfg.OpenCodeMode = name
		}
	}
	turn := make(chan *fakeacp.TurnContext)
	release := make(chan struct{})
	open := make(chan sdk.NewSessionRequest)
	listed := make(chan struct{})
	cfg.OnNewSession = func(ctx context.Context, req sdk.NewSessionRequest) error {
		if len(req.McpServers) == 0 {
			return nil // Catalog probe.
		}
		select {
		case open <- req:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case <-listed:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	cfg.OnTurn = func(ctx context.Context, tc *fakeacp.TurnContext) (sdk.PromptResponse, error) {
		select {
		case turn <- tc:
		case <-ctx.Done():
			return sdk.PromptResponse{}, ctx.Err()
		}
		select {
		case <-release:
			return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
		case <-ctx.Done():
			return sdk.PromptResponse{}, ctx.Err()
		}
	}
	done := make(chan error, 1)
	go func() { done <- fakeacp.ServeStdio(t.Context(), os.Stdin, os.Stdout, cfg) }()
	var req sdk.NewSessionRequest
	select {
	case err := <-done:
		testutil.NoError(t, err)
		return // Catalog probe.
	case req = <-open:
	}
	if len(req.McpServers) != 1 || req.McpServers[0].Stdio == nil {
		t.Fatal("missing worker stdio service")
	}
	server := req.McpServers[0].Stdio
	cmdArgs := server.Args
	taskFlag := slices.Index(cmdArgs, "--task")
	if taskFlag < 0 || taskFlag+1 >= len(cmdArgs) {
		t.Fatal("missing task binding")
	}
	taskID := cmdArgs[taskFlag+1]
	mcp := startMCPSession(t, func(ctx context.Context, in io.Reader, out io.Writer) error {
		cmd := exec.CommandContext(ctx, server.Command, cmdArgs...)
		cmd.Dir, cmd.Stdin, cmd.Stdout = req.Cwd, in, out
		cmd.Env = os.Environ()
		for _, v := range server.Env {
			cmd.Env = append(cmd.Env, v.Name+"="+v.Value)
		}
		return cmd.Run()
	})
	if !slices.Contains(mcp.listTools(), "worker_submit") {
		t.Fatal("worker cannot submit via the injected MCP service")
	}
	close(listed)
	var tc *fakeacp.TurnContext
	select {
	case err := <-done:
		t.Fatalf("worker session ended before first prompt: %v", err)
	case tc = <-turn:
	}
	report := openCodeRead{PID: os.Getpid(), Cwd: tc.Cwd, Server: server.Name, Prompt: tc.PromptText, Model: tc.Config["model"], Mode: tc.Config["mode"], Tools: mcp.listTools()}
	waitForRelease := func(phase string) {
		path := filepath.Join(dir, taskID+"-"+phase)
		waitUntilE2E(t, 15*time.Second, "test release for OpenCode "+phase, func() bool {
			_, err := os.Stat(path)
			return err == nil
		})
	}
	var queries []string
	if data, err := os.ReadFile(filepath.Join(dir, taskID+"-lookups.json")); !os.IsNotExist(err) {
		testutil.NoError(t, err)
		testutil.NoError(t, json.Unmarshal(data, &queries))
		testutil.NoError(t, writeOpenCodeFixtureReport(t, filepath.Join(dir, taskID+"-initial.json"), report))
		waitForRelease("search")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var callID int
	call := func(args map[string]any) []protocol.ContextResult {
		const tool = "worker_search_context"
		callID++
		perm, err := tc.RequestPermission(ctx, strconv.Itoa(callID), "", sdk.ToolKindOther, server.Name+"_"+tool, args)
		testutil.NoError(t, err)
		if perm.Outcome.Selected == nil || perm.Outcome.Selected.OptionId != "once" {
			t.Fatal("scoped lookup was not authorized for one invocation")
		}
		return callMCP[protocol.SearchContextResponse](mcp, tool, args).Results
	}
	if queries == nil {
		lookup := runContextLookup(t, call, "TestStopBeforeCreate")
		report.Hit, report.Page = lookup.Hit, lookup.Page
	} else {
		for _, query := range queries {
			report.Lookups = append(report.Lookups, runContextLookup(t, call, query))
		}
	}
	report.Missing = len(call(map[string]any{"query": "MissingTestName"}))
	mcp.close()
	testutil.NoError(t, writeOpenCodeFixtureReport(t, filepath.Join(dir, taskID+".json"), report))
	if queries != nil {
		// EndTurn advances the processed cursor independently of the searches.
		waitForRelease("finish")
	}
	close(release)
	testutil.NoError(t, <-done)
}

func writeOpenCodeFixtureReport(t *testing.T, path string, report openCodeRead) error {
	t.Helper()
	writeJSONFile(t, path+".tmp", report)
	return os.Rename(path+".tmp", path)
}

func runContextLookup(t *testing.T, call func(map[string]any) []protocol.ContextResult, query string) contextLookup {
	t.Helper()
	hits := call(map[string]any{"query": query})
	if len(hits) != 1 || hits[0].ID == "" {
		t.Fatalf("expected one search hit for %q, got %d", query, len(hits))
	}
	pages := call(map[string]any{"id": hits[0].ID, "offset": hits[0].Offset})
	if len(pages) != 1 {
		t.Fatalf("expected one page for %q, got %d", query, len(pages))
	}
	return contextLookup{Hit: hits[0], Page: pages[0]}
}

func (r *contextCLI) addOpenCodeFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	testbin, err := os.Executable()
	testutil.NoError(t, err)
	script := "#!/bin/sh\n[ \"$#\" = 1 ] && [ \"$1\" = acp ] || exit 3\nexec \"$SWARX_OPENCODE_FIXTURE_BIN\" -test.run '^TestE2EContextOpenCodeWorkers$'\n"
	testutil.NoError(t, os.WriteFile(filepath.Join(r.binDir, "opencode"), []byte(script), 0700))
	r.env = append(r.env, "SWARX_OPENCODE_FIXTURE_DIR="+dir, "SWARX_OPENCODE_FIXTURE_BIN="+testbin, "GORACE=atexit_sleep_ms=0")
	return dir
}

func TestE2EContextOpenCodeWorkers(t *testing.T) {
	if dir := os.Getenv("SWARX_OPENCODE_FIXTURE_DIR"); dir != "" {
		runOpenCodeFixture(t, dir)
		return
	}
	rig := newContextCLI(t)
	dir := rig.addOpenCodeFixture(t)
	rig.startDaemon(t)
	const profile = "native-oc"
	rig.run(t, nil, nil, "profiles", "set", "--scope", "repo", "--id", profile, "--agent", "opencode", "--model", fakeacp.OpenCodeFixtureModel)
	type trial struct {
		cid, id, marker string
		worker          protocol.Worker
		read            openCodeRead
	}
	trials := make([]trial, 2)
	for i := range trials {
		v := &trials[i]
		v.cid = "agy-" + strconv.Itoa(i)
		v.id = rig.createTask(t, v.cid, profile)
		rig.enable(t, v.cid, v.id)
		v.marker = rand.Text()
		rig.ingest(t, v.cid, "same-call", "Command exited with code 1.\n\nCommand output:\n--- FAIL: TestStopBeforeCreate\n"+strings.Repeat("x", 330)+"\nstop then create: "+v.marker)
		spawn := decodeContextCLI[protocol.SpawnWorkerResponse](t, rig.run(t, contextLeadEnv(v.cid), nil, "--json", "spawn", "--task", v.id, "--name", "investigator", "--profile", profile, "--worktree", "off", "--initial-assignment", "review", "--brief", "Investigate the previous test"))
		if spawn.Worker.Driver != protocol.AgentOpenCode {
			t.Fatalf("unexpected driver %s", spawn.Worker.Driver)
		}
		v.worker = spawn.Worker
	}
	for i := range trials {
		v := &trials[i]
		path := filepath.Join(dir, v.id+".json")
		waitUntilE2E(t, 15*time.Second, "OpenCode context report", func() bool {
			if _, err := os.Stat(path); err == nil {
				return true
			}
			s := rig.status(t, v.id)
			for _, w := range s.Workers {
				if w.Status == protocol.WorkerFailed {
					t.Fatalf("OpenCode did not complete the lookup: %s %s", w.Status, w.LastError)
				}
			}
			return false
		})
		data, err := os.ReadFile(path)
		testutil.NoError(t, err)
		r := &v.read
		testutil.NoError(t, json.Unmarshal(data, r))
		if r.Cwd != rig.repoDir || r.Model != fakeacp.OpenCodeFixtureModel || r.Mode == "build" || !slices.Contains(r.Tools, "worker_search_context") {
			t.Fatalf("worker got incorrect cwd, profile or tools: %s %s %v", r.Cwd, r.Model, r.Tools)
		}
		if strings.Count(r.Prompt, "worker_search_context") != 1 || strings.Contains(r.Prompt, v.marker) || r.Missing != 0 || r.Hit.SourceConversationID != v.cid || r.Hit.ID != r.Page.ID || strings.Contains(r.Hit.Text, v.marker) || !strings.HasSuffix(r.Page.Text, "stop then create: "+v.marker) {
			t.Fatal("wrong evidence, incomplete expansion or unsolicited content in prompt")
		}
		waitUntilE2E(t, 5*time.Second, "OpenCode completed turn", func() bool {
			return rig.status(t, v.id).Workers[0].Status == protocol.WorkerIdle
		})
		board := rig.run(t, nil, nil, "--json", "board", "--task", v.id)
		posts := decodeContextCLI[protocol.ListBoardResponse](t, board).Posts
		if strings.Contains(string(board), v.marker) || len(posts) != 2 || posts[0].Kind != protocol.PostAssignment ||
			posts[1].Kind != protocol.PostMonitorPing || posts[1].MetaString("reason") != string(protocol.EventIdleWithoutDelivery) ||
			posts[1].MetaInt64("assignment_seq") != posts[0].Seq {
			t.Fatal("lookups changed the board")
		}
	}
	probe := filepath.Join(dir, "probe")
	if _, err := os.Stat(probe); !os.IsNotExist(err) {
		t.Fatal("task creation launched an unsolicited OpenCode probe")
	}
	listed := decodeContextCLI[protocol.ListProfilesResponse](t, rig.run(t, nil, nil, "--json", "models", "--allow", profile, "--refresh"))
	if _, err := os.Stat(probe); err != nil || len(listed.Catalogs) != 1 || len(listed.Catalogs[0].Models) != 1 || listed.Catalogs[0].Models[0].ID != fakeacp.OpenCodeFixtureModel {
		t.Fatal("an explicit allowed refresh did not discover the native model")
	}
	a, b := trials[0].read, trials[1].read
	if a.PID == b.PID || a.Server == b.Server || a.Mode == b.Mode || a.Page.ID == b.Page.ID {
		t.Fatal("same-directory workers shared their runtime or evidence")
	}
	for _, v := range trials {
		rig.run(t, contextLeadEnv(v.cid), nil, "stop", "--task", v.id, "--worker", v.worker.ID)
		waitUntilE2E(t, 3*time.Second, "OpenCode subprocess exit", func() bool { return errors.Is(syscall.Kill(v.read.PID, 0), syscall.ESRCH) })
	}
}
