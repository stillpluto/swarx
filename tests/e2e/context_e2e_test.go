package e2e_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

type contextCLI struct {
	repoDir string
	binDir  string
	binary  string
	socket  string
	env     []string
}

func newContextCLI(t *testing.T) *contextCLI {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.NoError(t, err)
	rig := &contextCLI{
		repoDir: filepath.Join(root, "workspace"),
		binDir:  filepath.Join(root, "bin"),
		socket:  filepath.Join(testutil.ShortTempDir(t, "swarx-context-*"), "d.sock"),
	}
	rig.binary = filepath.Join(rig.binDir, "swarx")
	home := filepath.Join(root, "home")
	for _, dir := range []string{rig.repoDir, rig.binDir, home} {
		testutil.NoError(t, os.Mkdir(dir, 0o700))
	}
	rig.env = []string{
		"HOME=" + home, "PATH=" + rig.binDir,
		"GIT_CONFIG_NOSYSTEM=1", "SWARX_VIEW=off",
		"SWARX_STATE_DIR=" + filepath.Join(root, "state"),
		"SWARX_CONFIG_DIR=" + filepath.Join(root, "config"),
	}

	goRoot := runtime.GOROOT()
	build := exec.CommandContext(t.Context(), filepath.Join(goRoot, "bin", "go"), "build", "-mod=readonly", "-buildvcs=false", "-o", rig.binary, "./cmd/swarx")
	build.Dir = filepath.Join("..", "..")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOTOOLCHAIN=local", "GOROOT="+goRoot, "GOPROXY=off", "GOSUMDB=off", "GOFLAGS=")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build temporary swarx: %v\n%s", err, output)
	}
	return rig
}

func (r *contextCLI) startDaemon(t *testing.T) {
	t.Helper()
	log, err := os.CreateTemp(t.TempDir(), "daemon-*.log")
	testutil.NoError(t, err)
	t.Cleanup(func() { _ = log.Close() })
	cmd := exec.Command(r.binary, "--socket", r.socket, "daemon")
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = r.repoDir, r.env, log, log
	testutil.NoError(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	})
	cli := client.New(client.Options{SocketPath: r.socket, DisableAutoStart: true, RequestTimeout: time.Second})
	t.Cleanup(func() { _ = cli.Close() })
	waitUntilE2E(t, 10*time.Second, "temporary swarxd health", func() bool {
		health, err := cli.Health(t.Context())
		return err == nil && health.Status == "ok"
	})
}

func (r *contextCLI) command(ctx context.Context, additionalEnv []string, stdin io.Reader, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, r.binary, append([]string{"--socket", r.socket, "--no-auto-start"}, args...)...)
	cmd.Dir, cmd.Env, cmd.Stdin = r.repoDir, append(slices.Clone(r.env), additionalEnv...), stdin
	return cmd
}

func (r *contextCLI) run(t *testing.T, additionalEnv []string, stdin io.Reader, args ...string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := r.command(ctx, additionalEnv, stdin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		var output struct{ Error *protocol.Error }
		_ = json.Unmarshal(out, &output)
		t.Fatalf("swarx %s failed: %v, %v\n%s", strings.Join(args, " "), err, output.Error, stderr.String())
	}
	return out
}

func decodeContextCLI[T any](t *testing.T, out []byte) T {
	t.Helper()
	var reply struct {
		OK   bool
		Data T
	}
	testutil.NoError(t, json.Unmarshal(out, &reply), "decode CLI JSON response")
	if !reply.OK {
		t.Fatal("expected successful swarx CLI response")
	}
	return reply.Data
}

func contextLeadEnv(conversationID string) []string {
	return []string{
		"ANTIGRAVITY_CONVERSATION_ID=" + conversationID,
		"ANTIGRAVITY_SOURCE_METADATA={\"tool\":{\"conversationId\":" + strconv.Quote(conversationID) + `,"stepIndex":2,"toolCall":{"name":"run_command"}}}`,
	}
}

func (r *contextCLI) createTask(t *testing.T, conversationID, profileID string) string {
	t.Helper()
	out := r.run(t, contextLeadEnv(conversationID), nil, "--json", "create", "--lead-agent", "agy", "--allow-profile", profileID,
		"--title", "Share synthetic test evidence", "--goal", "Investigate the test failure", "--worktree", "off", "--view", "off")
	task := decodeContextCLI[protocol.CreateTaskResponse](t, out).Task
	if task.ID == "" || task.LeadOwner != "agy:"+conversationID {
		t.Fatalf("expected agy task owner for the synthetic conversation, got %q", task.LeadOwner)
	}
	return task.ID
}

func (r *contextCLI) enable(t *testing.T, conversationID, taskID string) {
	t.Helper()
	r.run(t, contextLeadEnv(conversationID), nil, "context", "enable", "--task", taskID)
}

func (r *contextCLI) ingest(t *testing.T, conversationID, toolCallID, result string) {
	t.Helper()
	event := map[string]any{
		"hookEventName": "PostToolUse", "conversationId": conversationID, "rootConversationId": conversationID,
		"cwd": r.repoDir, "workspacePaths": []string{r.repoDir}, "stepIdx": 3, "result": result,
		"toolCall": map[string]any{"id": toolCallID, "name": "run_command", "args": map[string]string{"CommandLine": "go test ./..."}},
	}
	payload, err := json.Marshal(event)
	testutil.NoError(t, err)
	out := r.run(t, nil, bytes.NewReader(payload), "context", "ingest")
	if strings.TrimSpace(string(out)) != "{}" {
		t.Fatalf("expected an empty Hook reply, got %q", out)
	}
}

func (r *contextCLI) status(t *testing.T, taskID string) protocol.TaskSnapshot {
	t.Helper()
	return decodeContextCLI[protocol.TaskSnapshot](t, r.run(t, nil, nil, "--json", "status", "--task", taskID))
}

func readPiContextFixture[T any](t *testing.T, r *contextCLI, taskID, path string) T {
	t.Helper()
	var data []byte
	waitUntilE2E(t, 15*time.Second, filepath.Base(path), func() bool {
		var err error
		data, err = os.ReadFile(path)
		if os.IsNotExist(err) {
			for _, w := range r.status(t, taskID).Workers {
				if w.Status == protocol.WorkerFailed {
					t.Fatalf("Pi fixture failed before writing %s: %s", filepath.Base(path), w.LastError)
				}
			}
			return false
		}
		testutil.NoError(t, err)
		return true
	})
	var result T
	testutil.NoError(t, json.Unmarshal(data, &result), "decode synthetic Pi observation")
	return result
}

func assertContextBoardUnchanged(t *testing.T, before, after protocol.TaskSnapshot) {
	t.Helper()
	if before.LatestBoardSeq != after.LatestBoardSeq || before.UnreadLeadCount != after.UnreadLeadCount ||
		!slices.EqualFunc(before.MemberCursors, after.MemberCursors, func(a, b protocol.MemberCursor) bool {
			return a.MemberID == b.MemberID && a.LastReadSeq == b.LastReadSeq && a.LastProcessedSeq == b.LastProcessedSeq
		}) {
		t.Fatalf("evidence operation changed Board sequence or member cursors from %d/%v to %d/%v",
			before.LatestBoardSeq, before.MemberCursors, after.LatestBoardSeq, after.MemberCursors)
	}
}

func TestE2EContextPiHookToWorker(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is required to run the embedded Pi extension")
	}
	node, err = filepath.Abs(node)
	testutil.NoError(t, err)
	fixture, err := filepath.Abs("../../internal/acp/testdata/pi_mcp_fixture.mjs")
	testutil.NoError(t, err)
	rig := newContextCLI(t)
	controls, err := filepath.EvalSymlinks(t.TempDir())
	testutil.NoError(t, err)
	testutil.NoError(t, os.Symlink(node, filepath.Join(rig.binDir, "node")))
	testutil.NoError(t, os.WriteFile(filepath.Join(rig.binDir, "pi"), []byte("#!/bin/sh\nexec node \"$SWARX_PI_FIXTURE\" \"$@\"\n"), 0o700))
	if git, err := exec.LookPath("git"); err == nil {
		testutil.NoError(t, os.Symlink(git, filepath.Join(rig.binDir, "git")))
	}
	rig.env = append(rig.env, "SWARX_PI_FIXTURE="+fixture, "SWARX_PI_E2E_DIR="+controls)
	readme := filepath.Join(rig.repoDir, "README.md")
	const original = "# Synthetic test workspace\n"
	testutil.NoError(t, os.WriteFile(readme, []byte(original), 0o600))
	rig.startDaemon(t)
	const profile = "pi-context-fixture"
	const model = "openrouter/meta/muse-ember-1.1:free"
	rig.run(t, nil, nil, "profiles", "set", "--scope", "repo", "--id", profile, "--agent", "pi", "--model", model)
	const conversation = "agy-synthetic-context-pi"
	const toolCall = "fixture-go-test"
	taskID := rig.createTask(t, conversation, profile)
	rig.enable(t, conversation, taskID)
	beforeHook := rig.status(t, taskID)
	marker := "observation_" + strings.ToLower(rand.Text())
	const timeline = "01 stop requested\n02 create observed after stop"
	collectedAfter := time.Now()
	rig.ingest(t, conversation, toolCall, "Command exited with code 1.\n\nCommand output:\n--- FAIL: TestStopBeforeCreate (0.01s)\n"+timeline+"\n"+marker)
	collectedBefore := time.Now()
	assertContextBoardUnchanged(t, beforeHook, rig.status(t, taskID))

	lead := contextLeadEnv(conversation)
	spawned := decodeContextCLI[protocol.SpawnWorkerResponse](t, rig.run(t, lead, nil, "--json", "spawn", "--task", taskID,
		"--name", "pi-worker", "--profile", profile, "--worktree", "off", "--verify-path", "README.md",
		"--brief", "Check the previous test and report whether its ordering is correct."))
	if spawned.Worker.Driver != protocol.AgentPi || spawned.Worker.ProfileID != profile {
		t.Fatalf("unexpected Worker driver/profile: %s/%s", spawned.Worker.Driver, spawned.Worker.ProfileID)
	}
	initial := readPiContextFixture[struct {
		Prompt string
		Tools  []string
		Model  string
	}](t, rig, taskID, filepath.Join(controls, "initial.json"))
	if initial.Model != model || !slices.Contains(initial.Tools, "worker_search_context") {
		t.Fatalf("Pi RPC model or MCP tools/list was wrong: model=%q, tools=%v", initial.Model, initial.Tools)
	}
	if strings.Count(initial.Prompt, "worker_search_context") != 1 {
		t.Fatal("expected one optional evidence lookup hint in the first Pi prompt")
	}
	if strings.Contains(initial.Prompt, marker) || strings.Contains(initial.Prompt, timeline) || strings.Contains(initial.Prompt, "TestStopBeforeCreate") {
		t.Fatal("the evidence was inserted into the initial Pi prompt")
	}
	beforeSearch := rig.status(t, taskID)
	testutil.NoError(t, os.WriteFile(filepath.Join(controls, "search"), nil, 0o600))
	read := readPiContextFixture[struct {
		Search, Expanded, Miss protocol.SearchContextResponse
	}](t, rig, taskID, filepath.Join(controls, "context.json"))
	if len(read.Search.Results) != 1 || len(read.Expanded.Results) != 1 || len(read.Miss.Results) != 0 {
		t.Fatalf("expected a search hit, its expanded evidence, and an empty miss, got %d/%d/%d results",
			len(read.Search.Results), len(read.Expanded.Results), len(read.Miss.Results))
	}
	hit, expanded := read.Search.Results[0], read.Expanded.Results[0]
	if hit.ID == "" || hit.ID != expanded.ID || hit.SourceConversationID != conversation || hit.ToolCallID != toolCall ||
		hit.ToolName != "run_command" || hit.ObservedAt.Before(collectedAfter) || hit.ObservedAt.After(collectedBefore) ||
		hit.Truncated || hit.VersionStatus != "unknown" || hit.Revision != "" {
		t.Fatalf("unexpected search provenance: %+v", hit)
	}
	if !strings.Contains(hit.Text, marker) || !strings.Contains(expanded.Text, timeline+"\n"+marker) {
		t.Fatal("Pi did not receive the original synthetic marker and ordered events from the Hook")
	}
	assertContextBoardUnchanged(t, beforeSearch, rig.status(t, taskID))

	testutil.NoError(t, os.WriteFile(filepath.Join(controls, "deliver"), nil, 0o600))
	submission := readPiContextFixture[protocol.SubmitVerifyResponse](t, rig, taskID, filepath.Join(controls, "submission.json"))
	if submission.Post.Kind != protocol.PostSubmitVerify || !slices.Contains(submission.Post.Recipients, protocol.MemberLead) {
		t.Fatalf("expected worker_submit_verify routed to lead, got %s %v", submission.Post.Kind, submission.Post.Recipients)
	}
	sequence := strconv.FormatInt(submission.Post.Seq, 10)
	rig.run(t, lead, nil, "board", "--task", taskID, "--seqs", sequence)
	completeArgs := []string{"--json", "complete", "--task", taskID, "--accept-submit", sequence,
		"--reason", "Reviewed the fixture delivery", "--summary", "Checked the test ordering"}
	testutil.NoError(t, os.WriteFile(readme, []byte(original+"Change after submission\n"), 0o600))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	out, err := rig.command(ctx, lead, nil, completeArgs...).Output()
	if err == nil {
		t.Fatal("Lead accepted a submission after its verification input drifted")
	}
	var failed protocol.CLIResponse
	testutil.NoError(t, json.Unmarshal(out, &failed), "decode Lead acceptance conflict")
	if failed.Error == nil || failed.Error.Code != protocol.ErrSHADrift {
		t.Fatalf("expected revision drift at acceptance, got %v", failed.Error)
	}
	testutil.NoError(t, os.WriteFile(readme, []byte(original), 0o600))
	completed := decodeContextCLI[protocol.Task](t, rig.run(t, lead, nil, completeArgs...))
	if completed.Status != protocol.TaskCompleted {
		t.Fatalf("expected completed task after Lead acceptance, got %s", completed.Status)
	}
	board := rig.run(t, lead, nil, "--json", "board", "--task", taskID)
	if bytes.Contains(board, []byte(marker)) || bytes.Contains(board, []byte("TestStopBeforeCreate")) {
		t.Fatal("the synthetic Hook evidence leaked into the Board")
	}
}
