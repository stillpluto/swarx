package evidence

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stillpluto/swarx/internal/protocol"
)

func TestLegacyScopeOnlyAcceptsForegroundTests(t *testing.T) {
	decode := func(b []byte) (protocol.ContextIngestRequest, bool) {
		e, ok := DecodeHook("agy", b)
		if !ok {
			return e, false
		}
		_, skip := (HostFiles{}).Prepare(e, e.Root, ScopeTests, nil)
		return e, skip == ""
	}
	const raw = `{"hookEventName":"PostToolUse","stepIdx":5,"conversationId":"a","rootConversationId":"a","cwd":"/tmp/a","workspacePaths":["/tmp/a"],"result":"Command exited with code 1.\n\nCommand output:\nFAIL","toolCall":{"id":"call_1","name":"run_command","args":{"CommandLine":"go test ./...","toolSummary":"private description"}},"lastUserInput":"private message","error":"private error","environment":{"example":"private data"}}`
	req, ok := decode([]byte(raw))
	data, _ := json.Marshal(req)
	if !ok || req.Step != 5 || req.Root != "/tmp/a" || strings.Contains(string(data), "private") {
		t.Fatal("unexpected foreground event projection")
	}
	for _, tc := range [][2]string{
		{"PostToolUse", "PreToolUse"}, {"run_command", "read_file"}, {"call_1", ""}, {"stepIdx", "other"}, {"rootConversationId\":\"a", "rootConversationId\":\"b"},
		{`"workspacePaths":["/tmp/a"]`, `"workspacePaths":["/tmp/b"]`},
		{`"CommandLine":`, `"Cwd":"/elsewhere","CommandLine":`},
		{"go test ./...", "go test ./... && cat .env"}, {"go test ./...", "go test .; env"}, {"go test ./...", "go test -exec echo ."},
		{"go test ./...", `go test .\nwhoami`}, {"go test ./...", "go test ./... | swarx context status"},
		{"go test ./...", "go test $(pwd)"}, {"go test ./...", "swarx context ingest"},
	} {
		if _, ok := decode([]byte(strings.Replace(raw, tc[0], tc[1], 1))); ok {
			t.Errorf("accepted mutation %q", tc)
		}
	}
	for _, cmd := range []string{"go test", "go test .", "go test -count=1 ./...", "go test -run TestStopBeforeCreate ."} {
		if _, ok := decode([]byte(strings.Replace(raw, "go test ./...", cmd, 1))); !ok {
			t.Errorf("rejected %q", cmd)
		}
	}
}

func TestHookOnlyCompletedOutputAndBoundedPreview(t *testing.T) {
	testOutput := func(s string) (string, bool, string) {
		e := protocol.ContextIngestRequest{Root: "/project", ConversationID: "c", ToolCallID: "tool", Command: "go test", Result: s}
		o, skip := (HostFiles{}).Prepare(e, e.Root, ScopeTests, nil)
		return o.Body, o.Truncated, skip
	}
	const failed = "Command exited with code 1.\n\nThere were sandbox errors.\n\nCommand output:\n"
	const success = "Command exited with code 0.\n\nCommand output:\n"
	const trial = "--- FAIL: TestStopBeforeCreate\r\n  Stop -> Create 中文!\r\n"
	for _, header := range []string{failed, success, "Duration: 24s\n" + failed} {
		if text, truncated, why := testOutput(header + trial); text != trial || truncated || why != "" {
			t.Fatalf("incomplete result (%t, %q)", truncated, why)
		}
	}
	preview := "The tool's output was truncated due to being too long. You can find the full output in a file at file:///Users/example/.gemini/private.\n\nHere is a preview with the middle of the output truncated:\n"
	if text, truncated, why := testOutput(preview + failed + trial); text != trial || !truncated || why != "" {
		t.Fatal("preview did not strip its local file reference or lost truncation state")
	}
	long := "首部" + strings.Repeat("界", 36000) + "末尾"
	if text, truncated, why := testOutput(failed + long); why != "" || !truncated || !utf8.ValidString(text) || len(text) > 32768 || !strings.HasPrefix(text, "首部") || !strings.HasSuffix(text, "末尾") {
		t.Fatal("expected bounded UTF-8 head and tail")
	}
	for _, bad := range []string{"", "Command ID: 123\nThe command is running.", failed, success + "~/.aws/config", failed + "./.env.local", failed + "Authorization: Bearer synthetic", success + "PASSWORD=fixture", failed + `{"api_key":"canary"}`, failed + "worker_search_context",
		failed + "/Users/example/.config/gcloud/application_default_credentials.json", failed + "/etc/shadow: blocked",
		failed + "unsafe xoxb-" + "123-synthetic", failed + "eyJexample.eyJpayload.signature",
		failed + `C:\profiles\test\.git-credentials`, failed + strings.Repeat("x", 24000) + "\nTOKEN=omit\n" + strings.Repeat("x", 24000)} {
		if text, _, why := testOutput(bad); text != "" || why == "" {
			t.Fatal("incomplete or sensitive result was accepted")
		}
	}
}
