package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/evidence"
	"github.com/stillpluto/swarx/internal/testutil"
)

func runContextHook(t *testing.T, project, host, binary string, flags ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	app := &App{
		Stdout: &stdout,
		Stderr: &stderr,
		Getwd:  func() (string, error) { return project, nil },
	}
	args := append([]string{"context", "hook", "--host", host}, flags...)
	if binary != "" {
		args = append(args, "--binary", binary)
	}
	code := app.Run(context.Background(), args)
	return code, stdout.String(), stderr.String()
}

func requireContextHook(t *testing.T, project, host, binary string, flags ...string) string {
	t.Helper()
	code, out, errOut := runContextHook(t, project, host, binary, flags...)
	if code != 0 {
		t.Fatalf("context hook %s %v: exit %d, %s", host, flags, code, errOut)
	}
	return out
}

func readContextHook(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	testutil.NoError(t, err, "read project hook")
	return data
}

func seedContextHook(t *testing.T, path, content string) {
	t.Helper()
	testutil.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	testutil.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func TestContextHookPortableLauncher(t *testing.T) {
	t.Setenv(client.EnvWorkerToken, "")
	exe, err := os.Executable()
	testutil.NoError(t, err)
	// The consuming host can have a different PATH from the installer.
	t.Setenv("PATH", t.TempDir())
	for _, host := range []string{"agy", "codex", "claude", "pi", "opencode"} {
		t.Run(host, func(t *testing.T) {
			project := t.TempDir()
			path := filepath.Join(project, contextHookSpecs[host].path)
			preview := requireContextHook(t, project, host, "")
			want := "swarx context ingest --host " + host
			if host == "pi" || host == "opencode" {
				want = `const binary = "swarx";`
			}
			if !strings.Contains(preview, want) || strings.Contains(preview, exe) {
				t.Fatal("preview should resolve swarx on the host PATH")
			}
			// Previous releases pinned the invoking executable by default.
			old := requireContextHook(t, project, host, exe)
			seedContextHook(t, path, old)
			for _, action := range []string{"updated", "unchanged"} {
				out := requireContextHook(t, project, host, "", "--install")
				if !strings.Contains(out, action) || string(readContextHook(t, path)) != preview {
					t.Fatalf("wanted a portable, idempotent installation, got %s", out)
				}
			}
			requireContextHook(t, project, host, "", "--remove")
			seedContextHook(t, path, old)
			if out := requireContextHook(t, project, host, "", "--remove"); !strings.Contains(out, "removed") {
				t.Fatalf("could not remove the previous default: %s", out)
			}
			pinned := requireContextHook(t, project, host, filepath.Join(project, "other", "swarx"))
			seedContextHook(t, path, pinned)
			for _, action := range []string{"--install", "--remove"} {
				if code, _, _ := runContextHook(t, project, host, "", action); code == 0 || string(readContextHook(t, path)) != pinned {
					t.Fatalf("%s should respect an explicit launcher", action)
				}
			}
		})
	}
}

func TestContextHookPreviewAndNativeLifecycle(t *testing.T) {
	t.Setenv(client.EnvWorkerToken, "")
	for _, tc := range []struct {
		host, path, existing string
	}{
		{"agy", ".agents/hooks.json", `{"custom":{"PostToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"keep"}]}]}}`},
		{"codex", ".codex/hooks.json", `{"hooks":{"PostToolUse":[{"matcher":".*","hooks":[{"type":"command","command":"keep"}]}],"Stop":[]},"other":42}`},
		{"claude", ".claude/settings.local.json", `{"hooks":{"PostToolUse":[{"matcher":"Read","hooks":[{"type":"command","command":"keep"}]}],"PostToolUseFailure":[{"matcher":".*","hooks":[{"type":"command","command":"keep"}]}]},"permissions":{"allow":["Read"]}}`},
	} {
		t.Run(tc.host, func(t *testing.T) {
			project := t.TempDir()
			path := filepath.Join(project, tc.path)
			// No binary override is required during preview.
			preview := requireContextHook(t, project, tc.host, "")
			if !strings.Contains(preview, " context ingest --host "+tc.host) {
				t.Fatalf("preview missing the native hook command: %s", preview)
			}
			if _, err := os.Lstat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("preview created a project config directory: %v", err)
			}
			seedContextHook(t, path, tc.existing)
			binary := filepath.Join(project, "we're testing", "swarx")
			requireContextHook(t, project, tc.host, binary, "--install")
			installed := readContextHook(t, path)
			eventCount := 1
			if tc.host == "claude" {
				eventCount = 2
			}
			if got := strings.Count(string(installed), " context ingest --host "+tc.host); got != eventCount ||
				!strings.Contains(string(installed), `we'\\''re testing/swarx' context ingest`) ||
				!strings.Contains(string(installed), `"command": "keep"`) {
				t.Fatalf("incorrect native settings after install: %s", installed)
			}
			requireContextHook(t, project, tc.host, binary, "--install")
			if again := readContextHook(t, path); !bytes.Equal(again, installed) {
				t.Fatal("repeat install changed the project config")
			}
			requireContextHook(t, project, tc.host, binary, "--remove")
			var got, want any
			testutil.NoError(t, json.Unmarshal(readContextHook(t, path), &got))
			testutil.NoError(t, json.Unmarshal([]byte(tc.existing), &want))
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("remove altered unrelated settings: %#v", got)
			}
		})
	}
}

func TestContextHookProjectPluginsAndModifiedFiles(t *testing.T) {
	t.Setenv(client.EnvWorkerToken, "")
	for _, tc := range []struct {
		host, path, event string
	}{
		{"pi", ".pi/extensions/swarx-context.ts", "tool_result"},
		{"opencode", ".opencode/plugins/swarx-context.js", "tool.execute.after"},
	} {
		t.Run(tc.host, func(t *testing.T) {
			project := t.TempDir()
			path := filepath.Join(project, tc.path)
			binary := filepath.Join(project, "bin with spaces", "swarx")
			preview := requireContextHook(t, project, tc.host, binary)
			if !strings.Contains(preview, tc.event) || !strings.Contains(preview, binary) {
				t.Fatalf("incorrect plugin preview: %s", preview)
			}
			if _, err := os.Lstat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("preview created a plugin directory: %v", err)
			}
			requireContextHook(t, project, tc.host, binary, "--install")
			requireContextHook(t, project, tc.host, binary, "--install")
			if got := string(readContextHook(t, path)); got != preview {
				t.Fatal("plugin differs from default preview")
			}
			modified := preview + "\n// Local edit\n"
			seedContextHook(t, path, modified)
			for _, action := range []string{"--install", "--remove"} {
				if code, _, _ := runContextHook(t, project, tc.host, binary, action); code == 0 {
					t.Fatalf("%s accepted a modified plugin", action)
				}
				if got := string(readContextHook(t, path)); got != modified {
					t.Fatalf("%s changed a locally modified plugin", action)
				}
			}
			seedContextHook(t, path, preview)
			requireContextHook(t, project, tc.host, binary, "--remove")
			requireContextHook(t, project, tc.host, binary, "--remove")
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unchanged plugin remains after remove: %v", err)
			}
		})
	}
}

func TestContextHookPreservesNativeConflictsAndProjectBoundary(t *testing.T) {
	t.Setenv(client.EnvWorkerToken, "")
	project := t.TempDir()
	path := filepath.Join(project, ".codex", "hooks.json")
	binary := filepath.Join(project, "swarx")
	requireContextHook(t, project, "codex", binary, "--install")
	installed := string(readContextHook(t, path))
	for _, config := range []string{
		strings.Replace(installed, `"timeout": 3`, `"timeout": 5`, 1),
		`{"hooks": {`,
		`{"hooks": {}, "hooks": {"Stop": []}}`,
		`{"hooks": {"PostToolUse": null}}`,
	} {
		seedContextHook(t, path, config)
		for _, action := range []string{"--install", "--remove"} {
			if code, _, _ := runContextHook(t, project, "codex", binary, action); code == 0 {
				t.Fatalf("%s accepted a changed hook or invalid config", action)
			}
			if got := string(readContextHook(t, path)); got != config {
				t.Fatalf("%s changed a config despite the conflict", action)
			}
		}
	}
	outside := t.TempDir()
	target := filepath.Join(outside, "hooks.json")
	seedContextHook(t, target, installed)
	testutil.NoError(t, os.Remove(path))
	testutil.NoError(t, os.Symlink(target, path))
	for _, action := range []string{"--install", "--remove"} {
		if code, _, _ := runContextHook(t, project, "codex", binary, action); code == 0 {
			t.Fatalf("%s accepted a symlink to another location", action)
		}
		if got := string(readContextHook(t, target)); got != installed {
			t.Fatalf("%s changed settings outside the project", action)
		}
	}
	t.Setenv(client.EnvWorkerToken, "fixture-worker")
	if code, _, _ := runContextHook(t, t.TempDir(), "codex", binary, "--install"); code == 0 {
		t.Fatal("worker credentials allowed installing the hook")
	}
}

func TestPiHookUsesStructuredShellOutputWithoutReadingPaths(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is needed to exercise the Pi extension")
	}
	t.Setenv(client.EnvWorkerToken, "")
	dir := t.TempDir()
	collector := filepath.Join(dir, "swarx")
	testutil.NoError(t, os.WriteFile(collector, []byte("#!/bin/sh\ncat > \"$PWD/$1.$2\"\n"), 0700))
	// The extension uses plain JavaScript syntax. Execute the generated source
	// unchanged with a synthetic Pi event emitter, without a live model.
	source := requireContextHook(t, dir, "pi", "")
	seedContextHook(t, filepath.Join(dir, "hook.mjs"), source)
	seedContextHook(t, filepath.Join(dir, "run.mjs"), `
import install from './hook.mjs';
import { readFileSync } from 'node:fs';
let listener;
install({on: (key,fn) => { if(key === "tool_result") listener=fn; }});
const clip="second line\nlast line";
const full="中文\nfirst line\n"+clip+"\n";
const rendered=clip+"\n\n[Showing lines 3-4 of 4 (50.0KB limit). Full output: /tmp/pi-bash-never-open.log]";
const event={
 toolCallId:"call_1",toolName:"bash",input:{command:"./once"},
 content:[{type:"text",text:rendered}],
 details:{truncation:{truncated:true,content:clip,totalBytes:Buffer.byteLength(full)},fullOutputPath:"/tmp/pi-bash-never-open.log"},
 structuredContent:{exit_code:0,output:full,truncated:false}
};
for (const sample of [event,{...event,structuredContent:{...event.structuredContent,truncated:true}},
  {...event,content:[{type:"text",text:"redacted"}]},
  {...event,toolName:"mcp__test__run",content:[{type:"text",text:"only visible text"}]}]) {
 await listener(sample,{cwd:"/project",sessionManager:{getSessionId:()=>"session"}});
 console.log(readFileSync("context.ingest","utf8"));
}
if (event.content[0].text!==rendered) throw Error("modified host output");
`)
	cmd := exec.CommandContext(t.Context(), node, "run.mjs")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	raw, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("extension failed: %v: %s", err, raw)
	}
	responses := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(responses) != 4 {
		t.Fatal("lost a Pi tool result")
	}
	for i, r := range responses {
		if strings.Contains(r, "never-open") {
			t.Fatal("raw output path reached the service")
		}
		if i > 0 && strings.Contains(r, "structured_output") {
			t.Fatal("did not respect redaction, truncation or tool origin")
		}
		if i == 3 {
			continue
		}
		e, ok := evidence.DecodeHook("pi", []byte(r))
		if !ok {
			t.Fatal("extension output not accepted")
		}
		o, skip := (evidence.HostFiles{}).Prepare(e, e.Root, evidence.ScopeTools, nil)
		if skip != "" {
			t.Fatalf("unexpected skip: %s", skip)
		}
		switch i {
		case 0:
			if o.Body != "中文\nfirst line\nsecond line\nlast line\n" || o.Truncated || o.RecoveredFrom != "structured" {
				t.Fatal("lost full Pi body with terminal newline")
			}
		case 1:
			if o.Body != "second line\nlast line" || o.Missing != "head" {
				t.Fatal("incomplete structured text hid the original tail")
			}
		case 2:
			if o.Body != "redacted" || !o.Truncated {
				t.Fatal("replaced a previous handler's result")
			}
		}
	}
}
