package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stillpluto/swarx/internal/client"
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
