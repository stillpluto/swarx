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
	"github.com/stillpluto/swarx/tests/fakeacp"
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
	git, err := exec.LookPath("git")
	testutil.NoError(t, err)
	testutil.NoError(t, os.Symlink(git, filepath.Join(rig.binDir, "git")))
	rig.env = []string{
		"HOME=" + home, "PATH=" + rig.binDir,
		"GIT_CONFIG_NOSYSTEM=1",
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
	return contextLeadEnvAt(conversationID, 2)
}

func contextLeadEnvAt(conversationID string, step int) []string {
	return []string{
		"ANTIGRAVITY_CONVERSATION_ID=" + conversationID,
		"ANTIGRAVITY_SOURCE_METADATA={\"tool\":{\"conversationId\":" + strconv.Quote(conversationID) + `,"stepIndex":` + strconv.Itoa(step) + `,"toolCall":{"name":"run_command"}}}`,
	}
}

func (r *contextCLI) createTask(t *testing.T, conversationID string, profileIDs ...string) string {
	t.Helper()
	args := []string{"--json", "create", "--lead-agent", "agy", "--title", "Share synthetic evidence", "--goal", "Investigate prior results", "--worktree", "off"}
	for _, profileID := range profileIDs {
		args = append(args, "--allow-profile", profileID)
	}
	out := r.run(t, contextLeadEnv(conversationID), nil, args...)
	task := decodeContextCLI[protocol.CreateTaskResponse](t, out).Task
	if task.ID == "" || task.LeadAgent != protocol.AgentAntigravity {
		t.Fatalf("expected a task from the agy foreground session, got %+v", task)
	}
	return task.ID
}

func (r *contextCLI) enable(t *testing.T, conversationID, taskID string) {
	t.Helper()
	r.run(t, contextLeadEnv(conversationID), nil, "context", "enable", "--task", taskID)
}

func (r *contextCLI) ingest(t *testing.T, conversationID, toolCallID, result string) {
	t.Helper()
	r.ingestTool(t, conversationID, 3, toolCallID, "run_command", map[string]string{"CommandLine": "go test ./..."}, result)
}

func (r *contextCLI) ingestTool(t *testing.T, conversationID string, step int, toolCallID, toolName string, args map[string]string, result string) {
	t.Helper()
	event := map[string]any{
		"hookEventName": "PostToolUse", "conversationId": conversationID, "rootConversationId": conversationID,
		"cwd": r.repoDir, "workspacePaths": []string{r.repoDir}, "stepIdx": step, "result": result,
		"toolCall": map[string]any{"id": toolCallID, "name": toolName, "args": args},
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

func readContextFixture[T any](t *testing.T, r *contextCLI, taskID, path string) T {
	t.Helper()
	var data []byte
	waitUntilE2E(t, 15*time.Second, filepath.Base(path), func() bool {
		var err error
		data, err = os.ReadFile(path)
		if os.IsNotExist(err) {
			for _, w := range r.status(t, taskID).Workers {
				if w.Status == protocol.WorkerFailed {
					t.Fatalf("%s fixture did not write %s: %s %s", w.Driver, filepath.Base(path), w.Status, w.LastError)
				}
			}
			return false
		}
		testutil.NoError(t, err)
		return true
	})
	var result T
	testutil.NoError(t, json.Unmarshal(data, &result), "decode context fixture report")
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

func (r *contextCLI) addPiFixture(t *testing.T) string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is required to run the embedded Pi extension")
	}
	node, err = filepath.Abs(node)
	testutil.NoError(t, err)
	fixture, err := filepath.Abs("../../internal/acp/testdata/pi_mcp_fixture.mjs")
	testutil.NoError(t, err)
	controls, err := filepath.EvalSymlinks(t.TempDir())
	testutil.NoError(t, err)
	testutil.NoError(t, os.Symlink(node, filepath.Join(r.binDir, "node")))
	testutil.NoError(t, os.WriteFile(filepath.Join(r.binDir, "pi"), []byte("#!/bin/sh\nexec node \"$SWARX_PI_FIXTURE\" \"$@\"\n"), 0o700))
	r.env = append(r.env, "SWARX_PI_FIXTURE="+fixture, "SWARX_PI_E2E_DIR="+controls)
	return controls
}

func TestE2EContextPiHookToWorker(t *testing.T) {
	rig := newContextCLI(t)
	controls := rig.addPiFixture(t)
	readme := filepath.Join(rig.repoDir, "README.md")
	const original = "# Synthetic test workspace\n"
	testutil.NoError(t, os.WriteFile(readme, []byte(original), 0o600))
	rig.startDaemon(t)
	const profile = "pi-context-fixture"
	const model = "catalog/vendor/example-1.1:free"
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
		"--name", "pi-worker", "--profile", profile, "--worktree", "off", "--initial-assignment", "review",
		"--brief", "Check the previous test and report whether its ordering is correct."))
	if spawned.Worker.Driver != protocol.AgentPi || spawned.Worker.ProfileID != profile {
		t.Fatalf("unexpected Worker driver/profile: %s/%s", spawned.Worker.Driver, spawned.Worker.ProfileID)
	}
	initial := readContextFixture[struct {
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
	read := readContextFixture[struct {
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
	submission := readContextFixture[protocol.SubmitResponse](t, rig, taskID, filepath.Join(controls, "submission.json"))
	if submission.Post.Kind != protocol.PostSubmit || !slices.Contains(submission.Post.Recipients, protocol.MemberLead) {
		t.Fatalf("expected worker_submit routed to lead, got %s %v", submission.Post.Kind, submission.Post.Recipients)
	}
	sequence := strconv.FormatInt(submission.Post.Seq, 10)
	rig.run(t, lead, nil, "board", "--task", taskID, "--seqs", sequence)
	// This workspace is intentionally non-Git: a review report has no
	// automatic file-version guarantee. Its explicit lead verdict controls
	// completion independently of the evidence collection.
	if submission.RefSHA != "" || submission.Delivery.VersionKind != protocol.VersionReport {
		t.Fatalf("expected an unversioned investigation report, got %+v", submission.Delivery)
	}
	front := client.New(client.Options{SocketPath: rig.socket, DisableAutoStart: true})
	defer front.Close()
	_, err := front.Verdict(t.Context(), taskID, protocol.VerdictRequest{
		DeliverySeq: submission.Delivery.Seq, Result: protocol.VerdictPass, Summary: "Reviewed the fixture delivery",
	})
	testutil.NoError(t, err)
	completed := decodeContextCLI[protocol.Task](t, rig.run(t, lead, nil, "--json", "complete", "--task", taskID, "--summary", "Checked the test ordering"))
	if completed.Status != protocol.TaskCompleted {
		t.Fatalf("expected completed task after Lead acceptance, got %s", completed.Status)
	}
	board := rig.run(t, lead, nil, "--json", "board", "--task", taskID)
	if bytes.Contains(board, []byte(marker)) || bytes.Contains(board, []byte("TestStopBeforeCreate")) {
		t.Fatal("the synthetic Hook evidence leaked into the Board")
	}
}

type contextLookup struct {
	Hit, Page protocol.ContextResult
}

const (
	syntheticDiagnosticPrefix = "one-time diagnostic:"
	syntheticLogLine          = "Checking synthetic workspace inputs and collecting diagnostic evidence."
)

func runOneTimeContextCLI(t *testing.T, rig *contextCLI) (program, body, diagnostic string) {
	t.Helper()
	od, err := exec.LookPath("od")
	if err != nil {
		t.Skip("od is required to generate a one-time diagnostic in the synthetic CLI")
	}
	od, err = filepath.Abs(od)
	testutil.NoError(t, err)
	testutil.NoError(t, os.Symlink(od, filepath.Join(rig.binDir, "od")))
	program = "fixture-" + strings.ToLower(rand.Text())
	const script = `#!/bin/sh
set -eu
emit_log() {
  i=0
  while [ "$i" -lt 2000 ]; do
    printf '%s\n' '` + syntheticLogLine + `'
    i=$((i + 1))
  done
}
emit_log
printf '%s%s\n' '` + syntheticDiagnosticPrefix + `' "$(od -An -N16 -tx1 /dev/urandom)"
emit_log
`
	programPath := filepath.Join(rig.repoDir, program)
	testutil.NoError(t, os.WriteFile(programPath, []byte(script), 0o700))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "./"+program)
	cmd.Dir, cmd.Env = rig.repoDir, rig.env
	output, err := cmd.Output()
	testutil.NoError(t, err, "execute the previously unknown program once")
	body = string(output)
	before, after, found := strings.Cut(body, syntheticDiagnosticPrefix)
	marker, tail, _ := strings.Cut(after, "\n")
	if !found || len(strings.Fields(marker)) != 16 || strings.Contains(tail, syntheticDiagnosticPrefix) ||
		len(body) <= 256<<10 || len(before) <= 32<<10 || len(tail) <= 32<<10 || strings.Contains(body, program) {
		t.Fatal("expected one fresh diagnostic in the middle of a long output without its source name")
	}
	return program, body, syntheticDiagnosticPrefix + marker
}

func TestE2EContextToolsToPiAndOpenCode(t *testing.T) {
	rig := newContextCLI(t)
	piDir := rig.addPiFixture(t)
	openCodeDir := rig.addOpenCodeFixture(t)
	rig.startDaemon(t)
	const piProfile, piModel = "pi-context-fixture", "catalog/vendor/example-1.1:free"
	const openCodeProfile = "opencode-context-fixture"
	rig.run(t, nil, nil, "profiles", "set", "--scope", "repo", "--id", piProfile, "--agent", "pi", "--model", piModel)
	rig.run(t, nil, nil, "profiles", "set", "--scope", "repo", "--id", openCodeProfile, "--agent", "opencode", "--model", fakeacp.OpenCodeFixtureModel)
	const conversation = "agy-synthetic-context-tools"
	taskID := rig.createTask(t, conversation, piProfile, openCodeProfile)
	beforeCapture := rig.status(t, taskID)
	readStatus := func() protocol.ContextStatus {
		return decodeContextCLI[protocol.ContextStatus](t, rig.run(t, nil, nil, "--json", "context", "status", "--task", taskID))
	}
	const fileSource = "notes/previous-observation.txt"
	filePath := filepath.Join(rig.repoDir, filepath.FromSlash(fileSource))
	testutil.NoError(t, os.Mkdir(filepath.Dir(filePath), 0o700))
	fileMarker := "Temporary file observation " + rand.Text()
	testutil.NoError(t, os.WriteFile(filePath, []byte(fileMarker), 0o600))
	fileResult, err := os.ReadFile(filePath)
	testutil.NoError(t, err)
	fileArgs := map[string]string{"Path": filePath}
	rig.enable(t, conversation, taskID)
	rig.ingestTool(t, conversation, 3, "test-scope-file", "read_file", fileArgs, string(fileResult))
	if status := readStatus(); !status.Enabled || status.Observations != 0 {
		t.Fatalf("the compatibility default must still exclude native reads, got %+v", status)
	}
	lead := contextLeadEnvAt(conversation, 4)
	rig.run(t, lead, nil, "context", "enable", "--task", taskID, "--scope", "tools")
	program, body, diagnostic := runOneTimeContextCLI(t, rig)
	const commandID, fileID = "one-time-command", "native-file-read"
	rig.ingestTool(t, conversation, 5, commandID, "run_command", map[string]string{"CommandLine": "./" + program, "Cwd": rig.repoDir},
		"Command exited with code 0.\n\nCommand output:\n"+body)
	rig.ingestTool(t, conversation, 6, fileID, "read_file", fileArgs, string(fileResult))
	testutil.NoError(t, os.Remove(filepath.Join(rig.repoDir, program)))
	if status := readStatus(); !status.Enabled || status.Observations != 2 || status.Bytes <= 256<<10 {
		t.Fatalf("expected a file result and the long command output, got %+v", status)
	}
	rig.run(t, contextLeadEnvAt(conversation, 7), nil, "context", "disable", "--task", taskID)
	rig.ingestTool(t, conversation, 8, "late-file-read", "read_file", fileArgs, "A late observation after disable")
	testutil.NoError(t, os.Remove(filePath))
	if status := readStatus(); status.Enabled || status.Observations != 2 {
		t.Fatalf("expected collection disabled with both observations retained, got %+v", status)
	}
	assertContextBoardUnchanged(t, beforeCapture, rig.status(t, taskID))
	queries := []string{program, fileSource, syntheticDiagnosticPrefix}
	writeJSONFile(t, filepath.Join(piDir, "lookups.json"), queries)
	writeJSONFile(t, filepath.Join(openCodeDir, taskID+"-lookups.json"), queries)
	for _, worker := range []struct {
		name, profile, agent string
	}{{"pi-reader", piProfile, protocol.AgentPi}, {"opencode-reader", openCodeProfile, protocol.AgentOpenCode}} {
		resp := decodeContextCLI[protocol.SpawnWorkerResponse](t, rig.run(t, contextLeadEnvAt(conversation, 9), nil, "--json", "spawn",
			"--task", taskID, "--name", worker.name, "--profile", worker.profile, "--worktree", "off", "--initial-assignment", "review", "--brief", "Review the prior diagnostic evidence"))
		if resp.Worker.Driver != worker.agent || resp.Worker.ProfileID != worker.profile {
			t.Fatalf("unexpected Worker driver/profile: %s %s", resp.Worker.Driver, resp.Worker.ProfileID)
		}
	}
	type initialReport struct {
		Model, Prompt string
		Tools         []string
	}
	piInitial := readContextFixture[initialReport](t, rig, taskID, filepath.Join(piDir, "initial.json"))
	openCodeInitial := readContextFixture[initialReport](t, rig, taskID, filepath.Join(openCodeDir, taskID+"-initial.json"))
	if piInitial.Model != piModel || openCodeInitial.Model != fakeacp.OpenCodeFixtureModel {
		t.Fatal("fixture workers did not keep their configured models")
	}
	for _, initial := range []initialReport{piInitial, openCodeInitial} {
		if !slices.Contains(initial.Tools, "worker_search_context") || strings.Count(initial.Prompt, "worker_search_context") != 1 ||
			strings.Contains(initial.Prompt, diagnostic) || strings.Contains(initial.Prompt, fileMarker) {
			t.Fatal("each worker should discover the search tool without receiving evidence in the prompt")
		}
	}
	beforeSearch := rig.status(t, taskID)
	testutil.NoError(t, os.WriteFile(filepath.Join(piDir, "search"), nil, 0o600))
	testutil.NoError(t, os.WriteFile(filepath.Join(openCodeDir, taskID+"-search"), nil, 0o600))
	piLookups := readContextFixture[[]contextLookup](t, rig, taskID, filepath.Join(piDir, "context.json"))
	openCodeReport := readContextFixture[openCodeRead](t, rig, taskID, filepath.Join(openCodeDir, taskID+".json"))
	if openCodeReport.Missing != 0 {
		t.Fatal("an unrelated OpenCode query returned evidence")
	}
	for _, result := range [][]contextLookup{piLookups, openCodeReport.Lookups} {
		if len(result) != len(queries) {
			t.Fatalf("each worker should find the retained evidence by its sources and diagnostic text, got %d lookups", len(result))
		}
		for i, want := range []struct{ id, tool string }{{commandID, "run_command"}, {fileID, "read_file"}, {commandID, "run_command"}} {
			hit, page := result[i].Hit, result[i].Page
			if hit.ID == "" || page.ID != hit.ID || hit.ToolCallID != want.id || hit.ToolName != want.tool || hit.SourceConversationID != conversation ||
				page.Offset != hit.Offset || hit.Truncated || page.Truncated {
				t.Fatalf("worker did not find and expand the complete %s observation for %q", want.tool, queries[i])
			}
		}
		command, file, middle := result[0], result[1], result[2]
		if !strings.Contains(command.Hit.Source, program) || strings.Contains(command.Hit.Text, program) || command.Hit.Offset != 0 ||
			!strings.HasPrefix(command.Page.Text, syntheticLogLine+"\n") || strings.Contains(command.Page.Text, diagnostic) || command.Page.NextOffset == nil ||
			!strings.Contains(file.Hit.Source, fileSource) || strings.Contains(file.Hit.Text, fileSource) || file.Hit.Offset != 0 || file.Page.Text != fileMarker ||
			command.Hit.ID == file.Hit.ID {
			t.Fatal("source-only lookups should expose distinct observations from the beginning of their original text")
		}
		if middle.Hit.ID != command.Hit.ID || middle.Hit.Offset <= 32<<10 || middle.Hit.Offset >= len(body) ||
			!strings.Contains(middle.Hit.Text, diagnostic) || middle.Page.NextOffset == nil ||
			!strings.Contains(middle.Page.Text, syntheticLogLine+"\n"+diagnostic+"\n"+syntheticLogLine) ||
			!strings.HasPrefix(body[middle.Hit.Offset:], middle.Page.Text) {
			t.Fatal("the diagnostic prefix should locate an ordered middle page of the original command output")
		}
	}
	for i, lookup := range piLookups {
		if lookup.Hit.ID != openCodeReport.Lookups[i].Hit.ID {
			t.Fatal("the two drivers did not retrieve the same observation")
		}
	}
	assertContextBoardUnchanged(t, beforeSearch, rig.status(t, taskID))
	board := rig.run(t, nil, nil, "--json", "board", "--task", taskID)
	if bytes.Contains(board, []byte(diagnostic)) || bytes.Contains(board, []byte(fileMarker)) {
		t.Fatal("the synthetic evidence leaked into the Board")
	}
	testutil.NoError(t, os.WriteFile(filepath.Join(piDir, "finish"), nil, 0o600))
	testutil.NoError(t, os.WriteFile(filepath.Join(openCodeDir, taskID+"-finish"), nil, 0o600))
}
func writeJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatalf("MarshalIndent %s: %v", path, err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatalf("WriteFile %s: %v", path, err)
	}
}
