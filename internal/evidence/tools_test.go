package evidence

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stillpluto/swarx/internal/protocol"
)

// These shapes cover the host-specific envelopes observed in a synthetic
// workspace. Inputs are reconstructed, not serialized live events.
func TestHostToolProjections(t *testing.T) {
	for _, tc := range []struct{ host, name, input, output, want, source string }{
		{"codex", "Bash", `{"command":"./unknown --format short"}`, `"E1047"`, "E1047", "unknown"},
		{"pi", "bash", `{"command":"node -e 'private input'"}`, `"printed"`, "printed", "node"},
		{"pi", "read", `{"path":"dir/f.txt","offset":2,"limit":1}`, `"line two"`, "line two", "dir/f.txt"},
		{"opencode", "demo_get_report", `{}`, `"tool report"`, "tool report", "demo/get_report"},
		{"opencode", "read", `{"filePath":"log.txt"}`, `"<path>/private/input</path>\n<content>ok</content>"`, "<content>ok</content>", "log.txt"},
		{"claude", "Read", `{"file_path":"sample.txt"}`, `{"type":"text","file":{"filePath":"/private/path","content":"file text","numLines":1,"startLine":4,"totalLines":20}}`, "file text", "sample.txt"},
		{"claude", "Bash", `{"command":"./my-tool","description":"private input"}`, `{"stdout":"a","stderr":"b","extra":"private input"}`, "a\nb", "my-tool"},
		{"claude", "mcp__demo__get_report", `{}`, `[{"type":"image","data":"private input"},{"type":"text","text":"block"}]`, "block", "demo/get_report"},
	} {
		t.Run(tc.host+"/"+tc.name, func(t *testing.T) {
			raw := `{"hook_event_name":"PostToolUse","session_id":"client","tool_use_id":"call","cwd":"/project","transcript_path":"private history","tool_name":"` + tc.name + `","tool_input":` + tc.input + `,"tool_response":` + tc.output + `}`
			e, ok := DecodeHook(tc.host, []byte(raw))
			if !ok {
				t.Fatal("host completion not recognized")
			}
			got, skip := (HostFiles{}).Prepare(e, e.Root, ScopeTools, []string{"demo", "demo/get_report"})
			if skip != "" || got.Host != tc.host || got.Body != tc.want || got.Source != tc.source {
				t.Fatalf("wrong result: %#v, %q", got, skip)
			}
			if tc.name == "Read" && got.Range != "lines 4-4" {
				t.Fatalf("lost read range %q", got.Range)
			}
			data, _ := json.Marshal(got)
			if strings.Contains(string(data), "private") {
				t.Fatal("stored a tool argument or transcript")
			}
			for _, bad := range []string{strings.Replace(raw, `"session_id"`, `"agent_id":"child","session_id"`, 1), strings.Replace(raw, "PostToolUse", "PreToolUse", 1)} {
				if _, ok := DecodeHook(tc.host, []byte(bad)); ok {
					t.Fatal("accepted pre-call or subagent")
				}
			}
		})
	}
	const failure = `{"hook_event_name":"PostToolUseFailure","session_id":"s","tool_use_id":"c","tool_name":"Bash","cwd":"/project","tool_input":{"command":"go test"},"error":"Exit code 2\ncompilation failed"}`
	e, ok := DecodeHook("claude", []byte(failure))
	if !ok || !e.Failed || !strings.Contains(e.Result, "compilation failed") {
		t.Fatal("lost failure text")
	}
}

func TestToolsCoverage(t *testing.T) {
	root := importTestRoot(t)
	if err := os.Mkdir(filepath.Join(root, "dir"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "dir/a b.txt"), []byte("private unrelated contents"), 0600); err != nil {
		t.Fatal(err)
	}
	const command = "Command exited with code 1.\n\nCommand output:\n"
	for _, tc := range []struct {
		group, name, args, output, source string
		reject                            bool
	}{
		{"C01", "run_command", `{"CommandLine":"\"/opt/tools/unknown 78\" -b -a | head && printf ok > out.log","Cwd":"dir"}`, command + "E49", "unknown 78", false},
		{"C01", "run_command", `{"CommandLine":"custom && env"}`, command + "dump", "", true},
		{"C01", "run_command", `{"CommandLine":"custom","Cwd":"../"}`, command + "elsewhere", "", true},
		{"C02", "run_command", `{"CommandLine":"go test -race -v ./internal/im"}`, command + "build failed", "./internal/im", false},
		{"C02", "run_command", `{"CommandLine":"go test ./internal/im -run TestStopBeforeCreate"}`, command + "ok example/im", "TestStopBeforeCreate", false},
		{"C02", "run_command", `{"CommandLine":"go test -run TestStopBeforeCreate ./internal/im"}`, command + "ok example/im", "TestStopBeforeCreate", false},
		{"C02", "run_command", `{"CommandLine":"make build"}`, command + "SECRET=canary", "", true},
		{"C03", "read_file", `{"Path":"dir/a b.txt","ByteOffset":0}`, "one fragment", "dir/a b.txt", false},
		{"C03", "run_command", `{"CommandLine":"head -5 'a b.txt'","Cwd":"dir"}`, command + "one fragment", "dir/a b.txt", false},
		{"C03", "read_file", `{"Path":"../other.txt"}`, "not shared", "", true},
		{"C04", "run_command", `{"CommandLine":"git show HEAD"}`, command + "a change", "git show", false},
		{"C04", "run_command", `{"CommandLine":"./diagnose"}`, command + `{"code":400}`, "diagnose", false},
		{"C04", "run_command", `{"CommandLine":"docker inspect foo"}`, command + `{"access_token":"hidden"}`, "", true},
		{"C05", "run_command", `{"CommandLine":"python -u -c 'print(1)'"}`, command + "1", "python", false},
		{"C05", "run_command", `{"CommandLine":"node -e 'console.log(process.env)'"}`, command + "dump", "", true},
		{"C06", "run_command", `{"CommandLine":"curl https://public.example.org/article?x=1"}`, command + "content", "public.example.org", false},
		{"C06", "search_web", `{"Query":"private input"}`, "short abstract", "search summary", false},
		{"C06", "read_url_content", `{"URL":"https://example.org/path?q=1"}`, "page", "web content example.org", false},
		{"C06", "run_command", `{"CommandLine":"curl -v https://example.org"}`, command + "> X-Private-Header: fixture", "", true},
		{"C06", "search_web", `{}`, "https://example.org/path?sig=fixture", "", true},
		{"C07", "run_command", `{"CommandLine":"one; two"}`, command + "first\nsecond", "one", false},
		{"C07", "run_command", `{"CommandLine":"job"}`, "Command ID: job1\nThe command is running.", "", true},
		{"C08", "read_file", `{"Path":"dir/note.md","StartLine":3,"EndLine":6}`, "notes", "dir/note.md", false},
		{"C08", "read_file", `{"Path":".env.local"}`, "hidden", "", true},
		{"C09", "call_mcp_tool", `{"ServerName":"demo","ToolName":"echo","Arguments":{"text":"private input"}}`, "ok", "demo/echo", false},
		{"C09", "mcp_demo_echo", `{}`, "ok", "demo/echo", false},
		{"C09", "mcp_demo_get_report", `{}`, "ok", "demo/get_report", false},
		{"C09", "list_resources", `{"ServerName":"demo"}`, "a resource", "demo/list_resources", false},
		{"C09", "read_resource", `{"ServerName":"demo","Uri":"lab://example"}`, "some text", "demo/read_resource", false},
		{"C09", "mcp_demo_private_read", `{}`, "unapproved server", "", true},
		{"C09", "call_mcp_tool", `{"ServerName":"swarx","ToolName":"worker_post"}`, "feedback", "", true},
		{"C09", "mcp_swarx_worker_read_board", `{}`, "feedback", "", true},
		{"C09", "unknown_tool", `{}`, "unknown", "", true},
		{"C09", "edit_file", `{"Path":"dir/a b.txt","Content":"private input"}`, "error: conflict", "dir/a b.txt", false},
		{"C09", "write_file", `{"Path":"f.txt","Content":"private input"}`, "wrote file", "", true},
		{"C10", "read_file", `{"Path":"log"}`, strings.Repeat("界", 110000) + "中段 E01", "log", false},
		{"C10", "read_file", `{"Path":"log"}`, strings.Repeat("a", 530000) + "\nTOKEN=synthetic\n" + strings.Repeat("b", 530000), "", true},
	} {
		t.Run(tc.group+"/"+tc.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{"hookEventName": "PostToolUse", "stepIdx": 0, "conversationId": "lead", "cwd": root, "result": tc.output, "toolCall": map[string]any{"name": tc.name, "id": "call", "args": json.RawMessage(tc.args)}})
			if err != nil {
				t.Fatal(err)
			}
			e, ok := DecodeHook("agy", raw)
			o, skip := (HostFiles{}).Prepare(e, root, ScopeTools, []string{"demo", "demo/get_report"})
			if tc.reject {
				if ok && skip == "" {
					t.Fatal("accepted excluded event")
				}
				return
			}
			if !ok || skip != "" || !strings.Contains(o.Source, tc.source) || o.Body != strings.TrimPrefix(tc.output, command) || o.Truncated {
				t.Fatalf("lost evidence: decoded=%t, reason=%q, source=%q, bytes=%d", ok, skip, o.Source, len(o.Body))
			}
			if tc.name == "run_command" && (o.ExitCode == nil || *o.ExitCode != 1) {
				t.Fatal("lost exit status")
			}
			if tc.name == "read_file" && tc.group == "C03" && (o.Range != "byte 0" || o.Completeness != "range") {
				t.Fatal("zero offset treated as missing")
			}
			if _, why := (HostFiles{}).Prepare(e, root, ScopeTests, nil); why == "" {
				t.Fatal("tools-only event accepted by legacy scope")
			}
		})
	}
}

func TestGenericProgramsAndFeedback(t *testing.T) {
	root := importTestRoot(t)
	e := protocol.ContextIngestRequest{Host: "agy", ToolName: "run_command", ConversationID: "c", ToolCallID: "a", Root: root, Result: "Command exited with code 0.\n\nCommand output:\nok"}
	for _, program := range strings.Fields("pytest cargo npm make gradlew gradle mvnw mvn sbt cat head tail sed less jq bat more ls tree find rg grep git docker sqlite3 sh pwsh node tsx python custom-command") {
		e.Command = program + " --flag input"
		if o, why := (HostFiles{}).Prepare(e, root, ScopeTools, nil); why != "" || o.Source != program {
			t.Errorf("program %s missing (%s)", program, why)
		}
	}
	for _, line := range []string{"swarx board", "cd dir && /tmp/swarx --json context status", "sh -c 'swarx post'", "command swarx context import --path .", "go run ./cmd/swarx context enable", "cat .env", "curl -u user:pass https://example.org", "python -c 'print(os.environ)'"} {
		e.Command = line
		if _, why := (HostFiles{}).Prepare(e, root, ScopeTools, nil); why == "" {
			t.Errorf("should have excluded %s", line)
		}
	}
}
