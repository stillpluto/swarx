package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/evidence"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

const testHookJSON = `{"hookEventName":"PostToolUse","cwd":"/fixture","conversationId":"current","stepIdx":4,"toolCall":{"name":"run_command","id":"abc","args":{"CommandLine":"go test ."}},"result":"Command exited with code 0.\n\nCommand output:\nok","lastUserInput":"private-input"}`

func TestContextIngestNeverStartsDaemonOrChangesToolResult(t *testing.T) {
	t.Setenv(client.EnvWorkerToken, "")
	t.Setenv("SWARX_TASK_ID", "unrelated")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "other-shell")
	socket := filepath.Join(testutil.ShortTempDir(t, "context-*"), "missing.sock")
	for _, input := range []string{"{", testHookJSON + "{}", testHookJSON + strings.Repeat(" ", evidence.MaxHookBytes), testHookJSON} {
		var starts, opened atomic.Int32
		app, out, diag := newTestApp(socket, strings.NewReader(input))
		app.ClientFactory = func(opts client.Options) *client.Client {
			opened.Add(1)
			opts.SocketPath = socket
			opts.StartDaemon = func(context.Context, string) error { starts.Add(1); return errors.New("unexpected daemon launch") }
			return client.New(opts)
		}
		if code := app.Run(t.Context(), []string{"--json", "context", "ingest"}); code != 0 || out.String() != "{}\n" || starts.Load() != 0 || strings.Contains(diag.String(), "private-input") {
			t.Fatal("hook interfered with a tool, echoed an event or attempted lazy startup")
		}
		if (input == testHookJSON) != (opened.Load() == 1) {
			t.Fatal("invalid event reached daemon or valid event was discarded")
		}
	}
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Millisecond)
	defer cancel()
	app, out, _ := newTestApp(socket, r)
	if code := app.Run(ctx, []string{"context", "ingest"}); code != 0 || out.String() != "{}\n" {
		t.Fatal("a stalled stdin blocked the host")
	}
}

func TestContextEnableUsesForegroundCommandNotTaskEnvironment(t *testing.T) {
	for _, key := range []string{
		"SWARX_LEAD_SOURCE",
		"ANTIGRAVITY_ROOT_CONVERSATION_ID",
		"CODEX_THREAD_ID",
		"SWARX_OPENCODE_SESSION_ID",
		"PI_SESSION_ID",
		"CLAUDE_CODE_SESSION_ID",
		"CLAUDE_SESSION_ID",
		client.EnvWorkerToken,
	} {
		t.Setenv(key, "")
	}
	t.Setenv("SWARX_TASK_ID", "unrelated")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "current")
	const meta = `{"tool":{"conversationId":"current","stepIndex":7,"toolCall":{"name":"run_command"}}}`
	md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		testutil.WriteJSON(w, 200, protocol.ContextStatus{Enabled: true, TaskID: "task", Round: 1})
	})
	for _, tc := range []struct {
		metadata, token string
		args            []string
	}{
		{"", "", []string{"--task", "task"}},
		{strings.Replace(meta, "current", "stale", 1), "", []string{"--task", "task"}},
		{meta, "fixture-worker", []string{"--task", "task"}},
		{meta, "", nil},
		{meta, "", []string{"--task", "task", "other"}},
	} {
		t.Setenv("ANTIGRAVITY_SOURCE_METADATA", tc.metadata)
		t.Setenv(client.EnvWorkerToken, tc.token)
		app, _, _ := newTestApp(md.sock, nil)
		if app.Run(t.Context(), append([]string{"context", "enable"}, tc.args...)) == 0 || md.Count() != 0 {
			t.Fatal("invalid or incomplete identity reached the daemon")
		}
	}
	t.Setenv("ANTIGRAVITY_SOURCE_METADATA", meta)
	t.Setenv(client.EnvWorkerToken, "")
	runAppOK(t, md.sock, "context", "enable", "--task", "task")
	req := md.Last()
	if req.Path != "/v1/tasks/task/context" || req.Headers.Get(protocol.HeaderLeadSource) != "agy:current" || req.Body["root"] != "/repo" || req.Body["step"] != float64(7) || req.Body["action"] != "enable" {
		t.Fatal("binding was not tied to the current agy command and explicit task")
	}
}

func TestContextHostShellIdentity(t *testing.T) {
	for _, key := range []string{"SWARX_LEAD_SOURCE", "ANTIGRAVITY_CONVERSATION_ID", "ANTIGRAVITY_SOURCE_METADATA", "ANTIGRAVITY_ROOT_CONVERSATION_ID", "SWARX_OPENCODE_SESSION_ID", "PI_SESSION_ID", "CLAUDE_CODE_SESSION_ID", "CLAUDE_SESSION_ID", client.EnvWorkerToken} {
		t.Setenv(key, "")
	}
	t.Setenv("CODEX_THREAD_ID", "parent")
	for _, host := range []struct{ key, name string }{
		{"PI_SESSION_ID", "pi"}, {"SWARX_OPENCODE_SESSION_ID", "opencode"},
		{"CODEX_THREAD_ID", "codex"}, {"CLAUDE_CODE_SESSION_ID", "claude"},
	} {
		t.Run(host.name, func(t *testing.T) {
			if host.name == "claude" {
				t.Setenv("CODEX_THREAD_ID", "")
			}
			t.Setenv(host.key, "native")
			md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
				testutil.WriteJSON(w, 200, protocol.ContextStatus{Enabled: true, Scope: "tools", TaskID: "task", Round: 1})
			})
			runAppOK(t, md.sock, "context", "enable", "--task", "task", "--scope", "tools")
			req := md.Last()
			if req.Headers.Get(protocol.HeaderLeadSource) != host.name+":native" || req.Body["scope"] != "tools" || req.Body["step"] != nil {
				t.Fatal("did not use the active native session")
			}
		})
	}
}

func TestContextImportStripsURLBeforeTransport(t *testing.T) {
	t.Setenv(client.EnvWorkerToken, "")
	md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		testutil.WriteJSON(w, 200, protocol.ContextStatus{TaskID: "t", Imports: []protocol.ContextImportResult{{Source: "example.org"}}})
	})
	app, out, diag := newTestApp(md.sock, strings.NewReader("synthetic text"))
	code := app.Run(t.Context(), []string{"context", "import", "--task", "t", "--stdin", "--source", "https://user:pass@example.org/private?sig=example#ref"})
	req := md.Last()
	if code != 0 || req.Body["source"] != "example.org" || req.Body["text"] != "synthetic text" || req.Body["action"] != "import" || !strings.Contains(out.String(), "Imported 1") || strings.Contains(out.String()+diag.String(), "private") {
		t.Fatal("failed to import by hostname alone")
	}
	for _, input := range []string{"", strings.Repeat("x", 1<<20+1), string([]byte{0xff})} {
		app, _, _ := newTestApp(md.sock, strings.NewReader(input))
		if app.Run(t.Context(), []string{"context", "import", "--task", "t", "--stdin", "--source", "report"}) == 0 || md.Count() != 1 {
			t.Fatal("invalid stdin was forwarded")
		}
	}
}
