package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
)

//go:embed context_hook_pi.ts
var contextHookPi string

//go:embed context_hook_opencode.js
var contextHookOpenCode string

const contextHookName = "swarx-context"
const contextHookMarker = " # " + contextHookName

type contextHookSpec struct {
	path      string
	namespace string
	matcher   string
	events    []string
	template  string
}

var contextHookSpecs = map[string]contextHookSpec{
	"agy": {
		path: ".agents/hooks.json", namespace: contextHookName, matcher: "*",
		events: []string{"PostToolUse"},
	},
	"codex": {
		path: ".codex/hooks.json", namespace: "hooks", matcher: ".*",
		events: []string{"PostToolUse"},
	},
	"claude": {
		path: ".claude/settings.local.json", namespace: "hooks", matcher: ".*",
		events: []string{"PostToolUse", "PostToolUseFailure"},
	},
	"pi":       {path: ".pi/extensions/swarx-context.ts", template: contextHookPi},
	"opencode": {path: ".opencode/plugins/swarx-context.js", template: contextHookOpenCode},
}

func (a *invocation) contextHook(args []string) int {
	fs := a.newFlagSet("context hook")
	host := fs.String("host", "", "Host: agy, codex, claude, pi or opencode")
	binary := fs.String("binary", "", "Override the swarx binary path")
	install := fs.Bool("install", false, "Install the hook in the current project")
	remove := fs.Bool("remove", false, "Remove the unchanged Swarx hook from the current project")
	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}
	spec, known := contextHookSpecs[*host]
	if !known || fs.NArg() != 0 || (*install && *remove) {
		return a.failArg("usage: swarx context hook --host agy|codex|claude|pi|opencode [--install|--remove] [--binary PATH]")
	}
	if (*install || *remove) && os.Getenv(client.EnvWorkerToken) != "" {
		return a.fail(protocol.NewError(protocol.ErrForbidden, "worker credentials cannot change project hooks"))
	}
	exe, err := contextHookBinary(*binary)
	if err != nil {
		return a.fail(err)
	}
	var plugin, literal []byte
	var matcher map[string]any
	if spec.template != "" {
		literal, err = json.Marshal(exe)
		if err != nil {
			return a.fail(err)
		}
		plugin = []byte(strings.Replace(spec.template, "__SWARX_BINARY__", string(literal), 1))
	} else {
		command := "'" + strings.ReplaceAll(exe, "'", `'\''`) + "' context ingest --host " + *host + contextHookMarker
		matcher = map[string]any{
			"matcher": spec.matcher,
			"hooks":   []any{map[string]any{"type": "command", "command": command, "timeout": json.Number("3")}},
		}
	}
	if !*install && !*remove {
		content := plugin
		if matcher != nil {
			hooks := make(map[string]any, len(spec.events))
			for _, event := range spec.events {
				hooks[event] = []any{matcher}
			}
			content, err = marshalContextHookConfig(map[string]any{spec.namespace: hooks})
			if err != nil {
				return a.fail(err)
			}
		}
		return a.succeed(map[string]any{"host": *host, "path": spec.path, "content": string(content)}, func(w io.Writer) {
			fmt.Fprint(w, string(content))
		})
	}

	cwd, err := a.Getwd()
	if err != nil {
		return a.fail(err)
	}
	project, err := os.OpenRoot(cwd)
	if err != nil {
		return a.fail(err)
	}
	defer project.Close()
	action, err := updateContextHook(project, spec, plugin, literal, matcher, *remove)
	if err != nil {
		return a.fail(fmt.Errorf("%s: %w", spec.path, err))
	}
	return a.succeed(map[string]any{"host": *host, "path": spec.path, "action": action}, func(w io.Writer) {
		fmt.Fprintf(w, "%s hook %s: %s\n", *host, action, spec.path)
	})
}

func contextHookBinary(path string) (string, error) {
	var err error
	if path == "" {
		path, err = os.Executable()
		if err != nil {
			return "", err
		}
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	if strings.ContainsAny(path, "\x00\r\n") {
		return "", protocol.NewError(protocol.ErrInvalidArgument, "hook binary path contains an invalid character")
	}
	return path, nil
}

func updateContextHook(project *os.Root, spec contextHookSpec, plugin, literal []byte, matcher map[string]any, remove bool) (string, error) {
	for dir := filepath.Dir(spec.path); dir != "."; dir = filepath.Dir(dir) {
		info, err := project.Lstat(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if err == nil && !info.IsDir() {
			return "", protocol.NewError(protocol.ErrConflict, "project hook directory is not a regular directory")
		}
	}
	var old []byte
	mode := os.FileMode(0o600)
	info, err := project.Lstat(spec.path)
	if err == nil {
		if !info.Mode().IsRegular() {
			return "", protocol.NewError(protocol.ErrConflict, "project hook path is not a regular file")
		}
		mode = info.Mode().Perm()
		old, err = project.ReadFile(spec.path)
		if err != nil {
			return "", err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	} else if remove {
		return "unchanged", nil
	}
	if plugin != nil {
		if info != nil {
			if !bytes.Equal(plugin, old) {
				// Only replace the exact Pi template shipped before structured output
				// support, with the same launcher. Local changes always win.
				const previousPi = "79e4e62c9362726ad4feefdf3cb986c56023ffeeef76b56b6b61d56c363cbe3c"
				original := bytes.Replace(old, literal, []byte("__SWARX_BINARY__"), 1)
				if spec.template != contextHookPi || !bytes.Contains(old, literal) || fmt.Sprintf("%x", sha256.Sum256(original)) != previousPi {
					return "", protocol.NewError(protocol.ErrConflict, "existing plugin differs from the generated Swarx plugin")
				}
				if !remove {
					return "updated", writeContextHook(project, spec.path, plugin, mode)
				}
			}
			if remove {
				return "removed", project.Remove(spec.path)
			}
			return "unchanged", nil
		}
		return "installed", writeContextHook(project, spec.path, plugin, mode)
	}
	config := make(map[string]any)
	if info != nil {
		decoder := json.NewDecoder(bytes.NewReader(old))
		decoder.UseNumber()
		if !jsontext.Value(old).IsValid() || decoder.Decode(&config) != nil || config == nil {
			return "", protocol.NewError(protocol.ErrInvalidArgument, "existing hook config must be a JSON object without duplicate names")
		}
	}
	changed, err := spec.editConfig(config, matcher, remove)
	if err != nil || !changed {
		return "unchanged", err
	}
	content, err := marshalContextHookConfig(config)
	if err != nil {
		return "", err
	}
	action := "installed"
	if remove {
		action = "removed"
	}
	return action, writeContextHook(project, spec.path, content, mode)
}

func (spec contextHookSpec) editConfig(config, matcher map[string]any, remove bool) (bool, error) {
	value, exists := config[spec.namespace]
	if spec.namespace == contextHookName {
		group := map[string]any{spec.events[0]: []any{matcher}}
		if exists && !reflect.DeepEqual(value, group) {
			return false, protocol.NewError(protocol.ErrConflict, "existing Swarx hook group has been changed")
		}
		if remove && exists {
			delete(config, spec.namespace)
		} else if !remove && !exists {
			config[spec.namespace] = group
		}
		return exists == remove, nil
	}
	hooks := make(map[string]any)
	if exists {
		var ok bool
		hooks, ok = value.(map[string]any)
		if !ok {
			return false, protocol.NewError(protocol.ErrInvalidArgument, "hooks must be a JSON object")
		}
	}
	var changed bool
	for _, event := range spec.events {
		var matchers []any
		if value, exists := hooks[event]; exists {
			var ok bool
			matchers, ok = value.([]any)
			if !ok {
				return false, protocol.Errorf(protocol.ErrInvalidArgument, "%s hooks must be a JSON array", event)
			}
		}
		kept := make([]any, 0, len(matchers)+1)
		found := false
		for _, entry := range matchers {
			if isManagedContextHook(entry) {
				if !reflect.DeepEqual(entry, matcher) {
					return false, protocol.Errorf(protocol.ErrConflict, "existing Swarx %s hook has been changed", event)
				}
				found = true
				if remove {
					continue
				}
			}
			kept = append(kept, entry)
		}
		if remove && found {
			if len(kept) == 0 {
				delete(hooks, event)
			} else {
				hooks[event] = kept
			}
			changed = true
		} else if !remove && !found {
			hooks[event] = append(kept, matcher)
			changed = true
		}
	}
	if changed {
		config[spec.namespace] = hooks
	}
	return changed, nil
}

func isManagedContextHook(entry any) bool {
	group, _ := entry.(map[string]any)
	hooks, _ := group["hooks"].([]any)
	for _, entry := range hooks {
		hook, _ := entry.(map[string]any)
		command, _ := hook["command"].(string)
		if strings.HasSuffix(command, contextHookMarker) {
			return true
		}
	}
	return false
}

func marshalContextHookConfig(config map[string]any) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(config)
	return out.Bytes(), err
}

func writeContextHook(project *os.Root, path string, contents []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := project.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmpPath := filepath.Join(dir, ".swarx-context-"+rand.Text()+".tmp")
	tmp, err := project.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer project.Remove(tmpPath)
	_, writeErr := tmp.Write(contents)
	if writeErr == nil {
		writeErr = tmp.Chmod(mode)
	}
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		return err
	}
	return project.Rename(tmpPath, path)
}
