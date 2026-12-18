package worktree

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// A custom state directory can be inside the checkout. In that case keep
// verification output under the system temporary directory instead.
func verificationOutputRoot(stateDir, workspace string) (string, error) {
	root, err := canonicalPath(workspace)
	if err != nil {
		return "", err
	}
	for _, base := range []string{strings.TrimSpace(stateDir), os.TempDir()} {
		if base == "" {
			continue
		}
		parent, err := canonicalPath(base)
		if err != nil {
			return "", err
		}
		rel, err := filepath.Rel(root, parent)
		if err != nil {
			return "", err
		}
		if !filepath.IsLocal(rel) {
			if base == os.TempDir() {
				return filepath.Join(parent, "swarx-verify"), nil
			}
			return filepath.Join(parent, "verify"), nil
		}
	}
	return "", fmt.Errorf("choose a state or temporary directory outside the workspace for verification output")
}

// VerificationOutput reuses the verifier's private scratch directory on
// retry. A missing directory (e.g. after a reboot) gets a fresh allocation.
func VerificationOutput(stateDir, workspace, previous string) (string, error) {
	base, err := verificationOutputRoot(stateDir, workspace)
	if err != nil {
		return "", err
	}
	if previous != "" && filepath.Dir(previous) == base && strings.HasPrefix(filepath.Base(previous), "run-") {
		info, err := os.Lstat(previous)
		if err == nil && info.IsDir() {
			return previous, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("inspect previous verification output: %w", err)
		}
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", fmt.Errorf("create verification output root: %w", err)
	}
	dir, err := os.MkdirTemp(base, "run-*")
	if err != nil {
		return "", fmt.Errorf("create verification output: %w", err)
	}
	return dir, nil
}

// CleanupVerificationOutput removes only a direct child allocated above.
func CleanupVerificationOutput(stateDir, workspace, dir string) error {
	base, err := verificationOutputRoot(stateDir, workspace)
	if err != nil {
		return err
	}
	if filepath.Dir(dir) != base || !strings.HasPrefix(filepath.Base(dir), "run-") {
		return nil
	}
	return os.RemoveAll(dir)
}
