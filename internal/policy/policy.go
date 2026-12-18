// Package policy provides lightweight accidental-damage guardrails for local
// trusted agents and loads optional history exclusion paths.
//
// Swarx assumes a personal single-machine environment where the user trusts
// their local coding agents. Guardrails catch obvious footguns (such as force
// pushes or recursive root deletion) and prevent background workers from
// calling foreground lead tools, without attempting adversarial shell parsing.
package policy

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// GuardRequest captures the minimal fields needed for accidental-damage checks.
type GuardRequest struct {
	ToolName string
	Command  string
}

// GuardDecision reports whether a tool call is allowed or blocked by a guardrail.
type GuardDecision struct {
	Blocked bool
	Reason  string
}

// CheckGuardrail runs fast, synchronous accidental-damage checks.
// It explicitly does not try to parse nested shells or defeat adversarial bypasses.
func CheckGuardrail(req GuardRequest) GuardDecision {
	tool := strings.ToLower(strings.TrimSpace(req.ToolName))
	if strings.HasPrefix(tool, "swarm_") || strings.Contains(tool, ".swarm_") || strings.Contains(tool, "_swarm_") {
		return GuardDecision{
			Blocked: true,
			Reason:  "background workers cannot call foreground lead swarm_* tools",
		}
	}

	return checkDestructiveCommand(req.Command)
}

func checkDestructiveCommand(raw string) GuardDecision {
	cmd := strings.TrimSpace(raw)
	if cmd == "" {
		return GuardDecision{}
	}
	lower := strings.ToLower(cmd)

	if strings.Contains(cmd, ":(){") || strings.Contains(lower, "--no-preserve-root") {
		return GuardDecision{
			Blocked: true,
			Reason:  "blocked destructive shell pattern",
		}
	}

	fields := strings.Fields(lower)
	if len(fields) == 0 {
		return GuardDecision{}
	}
	bin := filepath.Base(fields[0])
	rest := fields[1:]

	switch bin {
	case "mkfs", "mkfs.ext4", "mkfs.xfs", "mkfs.btrfs", "fdisk", "diskutil", "shutdown", "reboot", "halt", "poweroff":
		return GuardDecision{
			Blocked: true,
			Reason:  "blocked destructive system administration command: " + bin,
		}
	case "dd":
		for _, tok := range rest {
			if strings.HasPrefix(tok, "of=/dev/") {
				return GuardDecision{
					Blocked: true,
					Reason:  "blocked raw device write with dd",
				}
			}
		}
	case "git":
		if isGitForcePush(rest) {
			return GuardDecision{
				Blocked: true,
				Reason:  "blocked git force push; push manually if intended",
			}
		}
	case "rm":
		if isRootOrHomeRecursiveRemove(rest) {
			return GuardDecision{
				Blocked: true,
				Reason:  "blocked recursive deletion targeting root or home directory",
			}
		}
	}
	return GuardDecision{}
}

func isGitForcePush(args []string) bool {
	pushIdx := -1
	for i, a := range args {
		if a == "push" {
			pushIdx = i
			break
		}
	}
	if pushIdx < 0 {
		return false
	}
	for _, a := range args[pushIdx+1:] {
		if a == "-f" || a == "--force" || a == "--force-with-lease" || strings.HasPrefix(a, "--force-with-lease=") || a == "--force-if-includes" {
			return true
		}
	}
	return false
}

func isRootOrHomeRecursiveRemove(args []string) bool {
	recursive := false
	var targets []string
	endFlags := false
	for _, a := range args {
		if !endFlags && a == "--" {
			endFlags = true
			continue
		}
		if !endFlags && strings.HasPrefix(a, "-") {
			if a == "--recursive" || (strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsAny(a[1:], "rR")) {
				recursive = true
			}
			continue
		}
		targets = append(targets, a)
	}
	if !recursive {
		return false
	}
	for _, t := range targets {
		cleaned := strings.TrimRight(t, "/")
		if t == "/" || cleaned == "" || t == "~" || t == "$home" || t == "${home}" || t == "/*" {
			return true
		}
	}
	return false
}

type historyConfigFile struct {
	HistoryExcludePaths []string `yaml:"history_exclude_paths,omitempty"`
}

// DefaultGlobalPath returns `~/.config/swarx/policy.yaml` (honoring SWARX_CONFIG_DIR).
func DefaultGlobalPath() (string, error) {
	if dir := strings.TrimSpace(os.Getenv("SWARX_CONFIG_DIR")); dir != "" {
		return filepath.Join(filepath.Clean(dir), "policy.yaml"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "swarx", "policy.yaml"), nil
}

// LoadHistoryExcludePaths reads optional history_exclude_paths from global and
// repository config files when present. Missing files are ignored.
func LoadHistoryExcludePaths(globalPath, repoRoot string) ([]string, error) {
	paths := []string{globalPath}
	if strings.TrimSpace(repoRoot) != "" {
		paths = append(paths, filepath.Join(repoRoot, ".swarx", "policy.yaml"))
	}
	var out []string
	for _, path := range paths {
		if strings.TrimSpace(path) == "" {
			continue
		}
		raw, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var cfg historyConfigFile
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			return nil, fmt.Errorf("read history exclusions from %s: %w", path, err)
		}
		for _, p := range cfg.HistoryExcludePaths {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
	}
	return out, nil
}
