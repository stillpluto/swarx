package evidence

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/store"
	"github.com/stillpluto/swarx/internal/testutil"
)

const outputSession = "b9dd4987-019e-4c54-903e-2b044aff183f"

func decodeOutput(t *testing.T, host string, event map[string]any) protocol.ContextIngestRequest {
	t.Helper()
	raw, err := json.Marshal(event)
	testutil.NoError(t, err)
	e, ok := DecodeHook(host, raw)
	if !ok {
		t.Fatal("valid host envelope rejected")
	}
	return e
}

func shellEvent(body any) map[string]any {
	return map[string]any{"hook_event_name": "PostToolUse", "session_id": outputSession, "tool_use_id": "call-101", "tool_name": "Bash", "cwd": "/demo/project", "tool_input": map[string]any{"command": "./check-order"}, "tool_response": body}
}

func requirePreview(t *testing.T, files HostFiles, e protocol.ContextIngestRequest, missing, want string) {
	t.Helper()
	o, skip := files.Prepare(e, e.Root, ScopeTools, nil)
	if skip != "" || o.Completeness != "preview" || !o.Truncated || o.Missing != missing || o.RecoveredFrom != "" || o.Body != want {
		t.Fatalf("want %s absent, got completeness=%s missing=%s recovery=%s bytes=%d skip=%q", missing, o.Completeness, o.Missing, o.RecoveredFrom, len(o.Body), skip)
	}
}

func TestAgyRecoversOnlyCurrentStepWithMatchingPreview(t *testing.T) {
	f := HostFiles{Home: importTestRoot(t), EnabledAt: time.Now().Add(-time.Minute)}
	dir := filepath.Join(f.Home, ".gemini", "antigravity-cli", "brain", outputSession)
	file := filepath.Join(dir, ".system_generated", "steps", "12", "output.txt")
	testutil.NoError(t, os.MkdirAll(filepath.Dir(file), 0700))
	const status = "Command exited with code 3.\n\nCommand output:\n"
	head, tail := strings.Repeat("head ", 980), strings.Repeat("tail ", 980)
	hidden := "中间故障 417\n" + strings.Repeat("x", 70000)
	full := status + head + hidden + tail
	testutil.NoError(t, os.WriteFile(file, []byte(full), 0600))
	notice := fmt.Sprintf("\n<truncated %d of %d bytes from the middle of the output>\n", len(hidden), len(full))
	preview := head + notice + tail
	link := (&url.URL{Scheme: "file", Path: file}).String()
	raw := map[string]any{"hookEventName": "PostToolUse", "conversationId": outputSession, "rootConversationId": outputSession, "stepIdx": 12, "artifactDirectoryPath": dir, "workspacePaths": []string{"/project"}, "cwd": "/project",
		"toolCall": map[string]any{"id": "call_1", "name": "run_command", "args": map[string]any{"CommandLine": "go test ./..."}},
		"result":   agyNotice + link + ".\n\n" + agyPreview + status + preview}
	e := decodeOutput(t, "agy", raw)
	got, why := f.Prepare(e, e.Root, ScopeTools, nil)
	if why != "" || got.Body != head+hidden+tail || got.ExitCode == nil || *got.ExitCode != 3 || got.Truncated || got.Completeness != "full" || got.Missing != "" || got.RecoveredFrom != "host_file" {
		t.Fatalf("did not recover the agy command body and exit code (%s)", why)
	}
	legacy, why := f.Prepare(e, e.Root, ScopeTests, nil)
	if why != "" || legacy.Body != preview || legacy.Missing != "middle" {
		t.Fatal("legacy activation followed a reference")
	}
	for _, mutate := range []func(*protocol.ContextIngestRequest){
		func(r *protocol.ContextIngestRequest) { r.Output = nil },
		func(r *protocol.ContextIngestRequest) { r.RootConversationID = "" },
		func(r *protocol.ContextIngestRequest) { r.Step++ },
		func(r *protocol.ContextIngestRequest) { r.Output.ArtifactDir = filepath.Dir(dir) },
		func(r *protocol.ContextIngestRequest) {
			r.Result = strings.Replace(r.Result, link, "file:///tmp/forged.txt", 1)
		},
	} {
		r := decodeOutput(t, "agy", raw)
		mutate(&r)
		requirePreview(t, f, r, "middle", preview)
	}
	badGap := strings.Replace(e.Result, fmt.Sprint(len(hidden)), fmt.Sprint(len(hidden)+1), 1)
	bad := e
	bad.Result = badGap
	requirePreview(t, f, bad, "middle", strings.Replace(preview, fmt.Sprint(len(hidden)), fmt.Sprint(len(hidden)+1), 1))
	testutil.NoError(t, os.WriteFile(file, []byte(full[:len(full)-1]+"?"), 0600))
	requirePreview(t, f, e, "middle", preview)
	testutil.NoError(t, os.WriteFile(file, []byte(strings.Replace(full, strings.Repeat("x", 16), "\nTOKEN=fixture\n\n", 1)), 0600))
	if got, why := f.Prepare(e, e.Root, ScopeTools, nil); why != "excluded output" || got.Body != "" {
		t.Fatal("hidden credential must exclude the whole result")
	}
}

func TestClaudeOutputRejectsUntrustedFiles(t *testing.T) {
	prefix := strings.Repeat("a", 30000)
	text := prefix + "MIDDLE\nrecovered text"
	for _, tc := range []string{"current", "wrong-session", "wrong-root", "different-call", "symlink", "linked-parent", "linked-home", "hardlink", "fifo", "directory", "writable", "old", "too-large", "wrong-size", "sensitive", "binary", "absent", "wrong-type"} {
		t.Run(tc, func(t *testing.T) {
			f := HostFiles{Home: importTestRoot(t), EnabledAt: time.Now().Add(-time.Minute)}
			if tc == "linked-home" {
				f.Home = filepath.Join(f.Home, "link")
				testutil.NoError(t, os.Symlink(t.TempDir(), f.Home))
			}
			dir := filepath.Join(f.Home, ".claude", "projects", "-demo-project", outputSession, "tool-results")
			switch tc {
			case "wrong-session":
				dir = strings.Replace(dir, outputSession, strings.Repeat("d", 36), 1)
			case "wrong-root":
				dir = filepath.Join(f.Home, "demo", "tool-results")
			case "linked-parent":
				testutil.NoError(t, os.MkdirAll(filepath.Dir(dir), 0700))
				testutil.NoError(t, os.Symlink(t.TempDir(), dir))
			}
			testutil.NoError(t, os.MkdirAll(dir, 0700))
			file := filepath.Join(dir, "b0123abcd.txt")
			data := text
			switch tc {
			case "different-call":
				data = "b" + text[1:]
			case "sensitive":
				data = prefix + "\npassword=synthetic\n"
			case "binary":
				data = prefix + "\x00"
			case "too-large":
				data = prefix + strings.Repeat("x", store.ContextObservationMaxBytes)
			}
			switch tc {
			case "absent":
			case "directory":
				testutil.NoError(t, os.Mkdir(file, 0700))
			case "fifo":
				testutil.NoError(t, syscall.Mkfifo(file, 0600))
			case "symlink", "hardlink":
				other := filepath.Join(f.Home, "other")
				testutil.NoError(t, os.WriteFile(other, []byte(data), 0600))
				if tc == "symlink" {
					testutil.NoError(t, os.Symlink(other, file))
				} else {
					testutil.NoError(t, os.Link(other, file))
				}
			default:
				testutil.NoError(t, os.WriteFile(file, []byte(data), 0600))
			}
			if tc == "writable" {
				testutil.NoError(t, os.Chmod(file, 0666))
			}
			if tc == "old" {
				then := time.Now().Add(-time.Hour)
				testutil.NoError(t, os.Chtimes(file, then, then))
			}
			result := map[string]any{"stdout": prefix, "persistedOutputSize": len(data), "persistedOutputPath": file}
			if tc == "wrong-size" {
				result["persistedOutputSize"] = len(data) + 1
			}
			if tc == "wrong-type" {
				result["persistedOutputSize"] = "invalid"
			}
			e := decodeOutput(t, "claude", shellEvent(result))
			switch tc {
			case "current":
				got, why := f.Prepare(e, e.Root, ScopeTools, nil)
				if why != "" || got.Body != text || got.RecoveredFrom != "host_file" || got.Missing != "" || got.Truncated {
					t.Fatal("lost Claude persisted output")
				}
				e.Failed = true
				requirePreview(t, f, e, "tail", prefix)
			case "sensitive", "binary":
				if o, reason := f.Prepare(e, e.Root, ScopeTools, nil); reason != "excluded output" || o.Body != "" {
					t.Fatal("unsafe full output stored")
				}
			default:
				requirePreview(t, f, e, "tail", prefix)
			}
		})
	}
}

func TestShellPreviewEnvelopes(t *testing.T) {
	f := HostFiles{}
	const codex = "Warning: truncated output (original token count: 11000)\nTotal output lines: 900\n\nhead…760 tokens truncated…tail"
	requirePreview(t, f, decodeOutput(t, "codex", shellEvent(codex)), "middle", codex)
	normal := decodeOutput(t, "codex", shellEvent("message about truncation: 1 token"))
	if o, why := f.Prepare(normal, normal.Root, ScopeTools, nil); why != "" || o.Truncated || o.Body != normal.Result {
		t.Fatal("ordinary text was changed")
	}
	oc := shellEvent("...output truncated...\n\nFull output saved to: /untrusted/private\n\nremaining")
	oc["tool_name"], oc["truncated"] = "bash", true
	requirePreview(t, f, decodeOutput(t, "opencode", oc), "head_and_possibly_tail", "remaining")
	const failure = "Exit code 17\nfirst\n\n... [20013 characters truncated] ...\n\nlast visible"
	fail := shellEvent(nil)
	fail["hook_event_name"], fail["error"] = "PostToolUseFailure", failure
	bad := decodeOutput(t, "claude", fail)
	requirePreview(t, f, bad, "middle_and_possibly_tail", failure)
	if bad.ExitCode == nil || *bad.ExitCode != 17 {
		t.Fatal("lost failing command status")
	}
	const tail = "one line\nnext"
	pi := shellEvent(tail + "\n\n[Showing lines 200-201 of 201 (50.0KB limit). Full output: /tmp/pi-bash-example.log]")
	pi["tool_name"] = "bash"
	requirePreview(t, f, decodeOutput(t, "pi", pi), "head", tail)
	pi["truncated"], pi["exit_code"], pi["tool_response"] = true, 7, tail
	set := func(text string, n int) protocol.ContextIngestRequest {
		pi["structured_output"] = map[string]any{"bytes": n, "text": text}
		return decodeOutput(t, "pi", pi)
	}
	full := "早先的命令结果\n" + tail + "\n"
	e := set(full, len(full))
	o, why := f.Prepare(e, e.Root, ScopeTools, nil)
	if why != "" || o.ExitCode == nil || *o.ExitCode != 7 || o.Body != full || o.Truncated || o.RecoveredFrom != "structured" {
		t.Fatal("did not select matching structured output")
	}
	requirePreview(t, f, set(full, len(full)-1), "head", tail)
	requirePreview(t, f, set("other", 5), "head", tail)
	secret := "TOKEN=canary\n" + tail
	if o, why := f.Prepare(set(secret, len(secret)), e.Root, ScopeTools, nil); o.Body != "" || why != "excluded output" {
		t.Fatal("hidden Pi secret passed screening")
	}
}

func TestFileContentsDoNotBecomeShellNotices(t *testing.T) {
	for host, contents := range map[string]string{
		"pi":       "Example\n\n[Showing lines 2-3 of 3. Full output: /tmp/example]",
		"opencode": "...output truncated...\n\nFull output saved to: example\n\nbody",
	} {
		e := protocol.ContextIngestRequest{Host: host, Root: "/project", ConversationID: "session", ToolCallID: "call",
			ToolName: "read", Path: "README.md", Result: contents}
		got, skip := (HostFiles{}).Prepare(e, e.Root, ScopeTools, nil)
		if skip != "" || got.Body != contents || got.Completeness != "full" {
			t.Fatalf("%s file content was mistaken for a shell preview", host)
		}
	}
}
