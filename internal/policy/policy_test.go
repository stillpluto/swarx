package policy

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckGuardrailBlocksObviousFootguns(t *testing.T) {
	blocked := []GuardRequest{
		{ToolName: "swarm_manage"},
		{ToolName: "mcp.swarx.swarm_create"},
		{Command: "git push --force origin main"},
		{Command: "git push -f"},
		{Command: "git push --force-with-lease origin feat"},
		{Command: "rm -rf /"},
		{Command: "rm -rf ~"},
		{Command: "rm -rf --no-preserve-root /tmp/x"},
		{Command: "dd if=/dev/zero of=/dev/disk0"},
		{Command: "mkfs.ext4 /dev/sda1"},
		{Command: ":(){ :|:& };:"},
	}
	for _, req := range blocked {
		dec := CheckGuardrail(req)
		if !dec.Blocked || dec.Reason == "" {
			t.Errorf("expected guardrail to block %+v, got %+v", req, dec)
		}
	}
}

func TestCheckGuardrailAllowsNormalWork(t *testing.T) {
	allowed := []GuardRequest{
		{ToolName: "worker_submit"},
		{Command: "go test -race ./..."},
		{Command: "git status"},
		{Command: "git push origin feat"},
		{Command: "rm -rf ./tmp-build"},
		{ToolName: "write_file"},
		{ToolName: "read_file"},
	}
	for _, req := range allowed {
		dec := CheckGuardrail(req)
		if dec.Blocked {
			t.Errorf("expected guardrail to allow %+v, got %+v", req, dec)
		}
	}
}

func TestLoadHistoryExcludePaths(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SWARX_CONFIG_DIR", dir)
	global, err := DefaultGlobalPath()
	if err != nil || global != filepath.Join(dir, "policy.yaml") {
		t.Fatalf("history exclusion config location: %q, %v", global, err)
	}
	repo := filepath.Join(dir, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".swarx"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(global, []byte("history_exclude_paths:\n  - /private/a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".swarx", "policy.yaml"), []byte("history_exclude_paths:\n  - /private/b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := LoadHistoryExcludePaths(global, repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "/private/a" || got[1] != "/private/b" {
		t.Fatalf("unexpected history exclude paths: %v", got)
	}
	if err := os.WriteFile(global, []byte("history_exclude_paths: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadHistoryExcludePaths(global, repo); err == nil {
		t.Fatal("malformed exclusion list silently ignored")
	}
}
