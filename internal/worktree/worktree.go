// Package worktree manages shared workspaces and on-demand isolated Git
// worktrees for Swarx background workers.
//
// Workers submit a Git tree snapshot or an existing isolated commit.
// Merging requires the confirmed target branch and verified commit SHA.
package worktree

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/stillpluto/swarx/internal/protocol"
)

// Machine-readable reasons populated in protocol.MergeConflictInfo.Reason.
const (
	ReasonNonFastForward = "non_fast_forward"
	ReasonMergeConflict  = "merge_conflict"
	ReasonDirtyWorktree  = "dirty_worktree"
	ReasonSHADrift       = "sha_drift"
)

// ErrNotGitRepository distinguishes an ordinary non-Git directory from an
// inaccessible or otherwise broken Git workspace.
var ErrNotGitRepository = errors.New("not a Git repository")

var invalidRefChars = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

// Option configures a Manager.
type Option func(*Manager)

// WithWorktreeRoot overrides the base directory where on-demand worktree
// checkouts are placed. Keeping this outside the main repository prevents
// untracked directory noise in `git status`.
func WithWorktreeRoot(dir string) Option {
	return func(m *Manager) { m.worktreeRoot = dir }
}

// WithStateDir overrides the base Swarx state directory used to derive per-repo
// worktree directories when WithWorktreeRoot is not explicitly set.
func WithStateDir(dir string) Option {
	return func(m *Manager) { m.stateDir = strings.TrimSpace(dir) }
}

// Manager coordinates workspace and Git worktree operations for a single
// repository root.
type Manager struct {
	repoRoot     string
	worktreeRoot string
	stateDir     string

	mergeMu sync.Mutex
}

// PrepareOptions describes how to prepare a worker's working directory.
type PrepareOptions struct {
	TaskID                string
	Round                 int
	WorkerID              string
	WorkerName            string
	BranchName            string
	Mode                  protocol.WorktreeMode
	ExistingActiveWriters int
	BaseSHA               string
}

// Handle identifies a prepared working directory for a worker (either the
// shared repository root or an isolated Git worktree on its own branch).
type Handle struct {
	NamedBranch     bool                     `json:"-"`
	VersionKind     protocol.VersionKind     `json:"-"` // Set from the delivery for verification.
	TaskID          string                   `json:"task_id"`
	WorkerID        string                   `json:"worker_id,omitempty"`
	WorkerName      string                   `json:"worker_name"`
	Mode            protocol.WorktreeMode    `json:"mode"`
	Shared          bool                     `json:"shared"`
	FallbackReason  protocol.WorktreeReason  `json:"fallback_reason,omitempty"`
	Path            string                   `json:"path"`
	BranchName      string                   `json:"branch_name,omitempty"`
	TaskRootGitKind protocol.TaskRootGitKind `json:"task_root_git_kind,omitempty"`
	TaskRootBranch  string                   `json:"task_root_branch,omitempty"`
	BaseSHA         string                   `json:"base_sha"`
	HeadSHA         string                   `json:"head_sha"`
}

// Anchor is the immutable revision snapshot created when a worker submits work
// for verification: a clean isolated commit or a Git tree object ID.
type Anchor struct {
	VersionKind  protocol.VersionKind `json:"version_kind"`
	BranchName   string               `json:"branch_name,omitempty"`
	BaseSHA      string               `json:"base_sha"`
	HeadSHA      string               `json:"head_sha"`
	HasChanges   bool                 `json:"has_changes"`
	ChangedFiles []string             `json:"changed_files,omitempty"`
	Stat         string               `json:"stat,omitempty"`
	PatchSummary string               `json:"patch_summary,omitempty"`
}

// MergeOptions configures an attempt to fast-forward merge a worker's verified
// branch into the main branch/workspace.
type MergeOptions struct {
	Handle       Handle
	ExpectedSHA  string
	TargetBranch string
}

// MergeResult captures the outcome of a merge attempt. When Merged is false,
// Conflict contains structured context suitable for WaitEvent / waiting_merge.
type MergeResult struct {
	Merged          bool                        `json:"merged"`
	BranchName      string                      `json:"branch_name,omitempty"`
	MergedSHA       string                      `json:"merged_sha,omitempty"`
	FastForward     bool                        `json:"fast_forward,omitempty"`
	Conflict        *protocol.MergeConflictInfo `json:"conflict,omitempty"`
	ConflictedFiles []string                    `json:"conflicted_files,omitempty"`
	Message         string                      `json:"message,omitempty"`
}

// CleanupOptions gates removal of an isolated worktree and its branch.
// At least one of ConfirmedMerged or ExplicitDiscard must be true.
type CleanupOptions struct {
	ConfirmedMerged bool
	ExplicitDiscard bool
}

// NewManager creates a Git worktree Manager bound to repoRoot.
func NewManager(repoRoot string, opts ...Option) (*Manager, error) {
	if strings.TrimSpace(repoRoot) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "repo root path is required")
	}
	abs, err := canonicalPath(repoRoot)
	if err != nil {
		return nil, protocol.WrapError(protocol.ErrInvalidArgument, "resolve repo root", err)
	}
	top, err := revParse(context.Background(), abs, "--show-toplevel")
	if err != nil {
		if gitExited(err, 128) && strings.Contains(err.Error(), "not a git repository") {
			return nil, ErrNotGitRepository
		}
		return nil, protocol.WrapError(protocol.ErrInvalidArgument, "resolve Git workspace", err)
	}
	top, err = canonicalPath(top)
	if err != nil {
		return nil, protocol.WrapError(protocol.ErrInternal, "resolve Git workspace path", err)
	}

	m := &Manager{repoRoot: top}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	if strings.TrimSpace(m.worktreeRoot) == "" {
		if strings.TrimSpace(m.stateDir) != "" {
			m.worktreeRoot = filepath.Join(m.stateDir, "worktrees", repoSlug(top))
		} else {
			m.worktreeRoot = defaultWorktreeRoot(top)
		}
	}
	return m, nil
}

// RepoRoot returns the canonical repository root path.
func (m *Manager) RepoRoot() string { return m.repoRoot }

// ShouldIsolate determines whether a worker should receive an isolated Git
// worktree based on mode and whether another active writer already exists.
func ShouldIsolate(mode protocol.WorktreeMode, existingActiveWriters int) bool {
	switch mode {
	case protocol.WorktreeOn:
		return true
	case protocol.WorktreeAuto, "":
		return existingActiveWriters > 0
	default:
		return false
	}
}

// A lossy Git ref conversion must never select a different candidate's
// checkout. Keep simple names readable and disambiguate transformed names.
func workerRefSegment(name string) string {
	segment := sanitizeRefSegment(name, "worker")
	if segment == name {
		return segment
	}
	sum := sha256.Sum256([]byte(name))
	return segment + "-" + hex.EncodeToString(sum[:6])
}

func branchName(taskID string, round int, workerName string) string {
	taskSeg := sanitizeRefSegment(taskID, "task")
	workerSeg := workerRefSegment(workerName)
	if round > 1 {
		// Use a distinct top-level ref prefix (`swarm-r<round>/...`) so a
		// round-1 worker named `r2` (`swarm/<task>/r2`) can never cause a Git
		// ref directory/file collision with round-2 branches.
		return fmt.Sprintf("swarm-r%d/%s/%s", round, taskSeg, workerSeg)
	}
	return fmt.Sprintf("swarm/%s/%s", taskSeg, workerSeg)
}

func worktreePath(worktreeRoot, taskID string, round int, workerName string) string {
	taskSeg := sanitizeRefSegment(taskID, "task")
	workerSeg := workerRefSegment(workerName)
	return filepath.Join(worktreeRoot, fmt.Sprintf("r%d", max(round, 1)), taskSeg, workerSeg)
}

// MainHeadSHA returns the current HEAD commit SHA of the main repository.
func (m *Manager) MainHeadSHA(ctx context.Context) (string, error) {
	sha, err := revParse(ctx, m.repoRoot, "HEAD")
	if err != nil {
		return "", protocol.WrapError(protocol.ErrInternal, "read main HEAD SHA", err)
	}
	return sha, nil
}

// Prepare returns either a shared workspace Handle or creates an on-demand
// isolated Git worktree checked out on a dedicated branch `swarm/<task>/<worker>`.
func (m *Manager) Prepare(ctx context.Context, opts PrepareOptions) (Handle, error) {
	if strings.TrimSpace(opts.TaskID) == "" || strings.TrimSpace(opts.WorkerName) == "" {
		return Handle{}, protocol.NewError(protocol.ErrInvalidArgument, "task_id and worker_name are required")
	}
	mode := opts.Mode
	if mode == "" {
		mode = protocol.WorktreeAuto
	}
	if !mode.Valid() {
		return Handle{}, protocol.Errorf(protocol.ErrInvalidArgument, "invalid worktree mode %q", mode)
	}

	if opts.BranchName != "" {
		if mode == protocol.WorktreeOff {
			return Handle{}, protocol.NewError(protocol.ErrInvalidArgument, "branch_name requires an isolated worktree")
		}
		mode = protocol.WorktreeOn
		// Git may expand a previous-checkout expression. Accept only literal short names.
		name, err := runGit(ctx, m.repoRoot, "check-ref-format", "--branch", opts.BranchName)
		if err != nil || strings.TrimSuffix(name, "\n") != opts.BranchName || strings.HasPrefix(opts.BranchName, "refs/") {
			return Handle{}, protocol.NewError(protocol.ErrInvalidArgument, "branch_name must be a valid short Git branch name")
		}
	}

	baseRef := strings.TrimSpace(opts.BaseSHA)
	if baseRef == "" {
		baseRef = "HEAD"
	}
	baseSHA, err := revParse(ctx, m.repoRoot, "--verify", baseRef+"^{commit}")
	if err != nil {
		return Handle{}, protocol.WrapError(protocol.ErrInvalidArgument, "resolve worktree base commit", err)
	}
	if opts.BaseSHA != "" && baseSHA != opts.BaseSHA {
		return Handle{}, protocol.NewError(protocol.ErrInvalidArgument, "base_sha must be the full commit SHA")
	}

	rootKind, rootBranch := taskRootGitCheckout(ctx, m.repoRoot)
	h := Handle{
		TaskID:          opts.TaskID,
		WorkerID:        opts.WorkerID,
		WorkerName:      opts.WorkerName,
		TaskRootGitKind: rootKind,
		TaskRootBranch:  rootBranch,
		BaseSHA:         baseSHA,
		HeadSHA:         baseSHA,
	}
	if !ShouldIsolate(mode, opts.ExistingActiveWriters) {
		h.Mode, h.Shared, h.Path = protocol.WorktreeOff, true, m.repoRoot
		return h, nil
	}

	branch := opts.BranchName
	if branch == "" {
		branch = branchName(opts.TaskID, opts.Round, opts.WorkerName)
	}
	h.NamedBranch = opts.BranchName != ""
	wtPath := worktreePath(m.worktreeRoot, opts.TaskID, opts.Round, opts.WorkerName)
	h.Mode, h.Path, h.BranchName = protocol.WorktreeOn, wtPath, branch
	if err := os.MkdirAll(filepath.Dir(wtPath), 0o755); err != nil {
		return Handle{}, protocol.WrapError(protocol.ErrInternal, "create worktree parent directory", err)
	}

	// Reuse existing worktree on disk if it is already checked out on this branch.
	if info, statErr := os.Stat(wtPath); statErr == nil && info.IsDir() {
		curBranch, brErr := revParse(ctx, wtPath, "--abbrev-ref", "HEAD")
		curHead, headErr := revParse(ctx, wtPath, "HEAD")
		if !h.NamedBranch && brErr == nil && headErr == nil && curBranch == branch {
			h.HeadSHA = curHead
			return h, nil
		}
		return Handle{}, protocol.Errorf(protocol.ErrConflict, "worktree path %q already exists and does not match branch %q", wtPath, branch)
	}

	// Attach an existing branch (e.g. resumed worker without checkout dir) or create a new one.
	exists, err := findBranch(ctx, m.repoRoot, branch)
	if err != nil {
		return Handle{}, err
	}
	// Custom names have no task identity. Never adopt another worker's branch.
	if exists && h.NamedBranch {
		if holder := m.branchCheckoutPath(ctx, branch); holder != "" {
			return Handle{}, protocol.Errorf(protocol.ErrConflict, "branch %q already exists (checked out at %q). Choose a new branch_name or resume its original worker", branch, holder)
		}
		return Handle{}, protocol.Errorf(protocol.ErrConflict, "branch %q already exists. Choose a new branch_name or resume its original worker", branch)
	}
	if exists {
		if _, err := runGit(ctx, m.repoRoot, "worktree", "prune"); err != nil {
			return Handle{}, protocol.WrapError(protocol.ErrInternal, "prune stale Git worktrees", err)
		}
		if _, err := runGit(ctx, m.repoRoot, "worktree", "add", wtPath, branch); err != nil {
			return Handle{}, protocol.WrapError(protocol.ErrInternal, fmt.Sprintf("attach existing branch %q worktree", branch), err)
		}
		curHead, err := revParse(ctx, wtPath, "HEAD")
		if err != nil {
			return Handle{}, protocol.WrapError(protocol.ErrInternal, "read worktree HEAD SHA", err)
		}
		h.HeadSHA = curHead
		return h, nil
	}
	if _, err := runGit(ctx, m.repoRoot, "worktree", "add", "-b", branch, wtPath, baseSHA); err != nil {
		return Handle{}, protocol.WrapError(protocol.ErrInternal, fmt.Sprintf("create worktree for branch %q", branch), err)
	}
	return h, nil
}

func taskRootGitCheckout(ctx context.Context, repoRoot string) (protocol.TaskRootGitKind, string) {
	out, err := runGit(ctx, repoRoot, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir", "--symbolic-full-name", "HEAD")
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if err != nil || len(lines) != 3 || !filepath.IsAbs(lines[0]) || !filepath.IsAbs(lines[1]) {
		return "", ""
	}
	branch, onBranch := strings.CutPrefix(lines[2], "refs/heads/")
	if !onBranch {
		if lines[2] != "HEAD" {
			return "", ""
		}
		branch = ""
	}
	if filepath.Clean(lines[0]) != filepath.Clean(lines[1]) {
		return protocol.TaskRootGitLinkedWorktree, branch
	}
	return protocol.TaskRootGitCheckout, branch
}

// Anchor preserves the user's index and branch. A dirty isolated checkout
// can be reviewed as a tree, but only a clean new commit can be merged.
func (m *Manager) Anchor(ctx context.Context, handle Handle) (Anchor, error) {
	if strings.TrimSpace(handle.Path) == "" {
		return Anchor{}, protocol.NewError(protocol.ErrInvalidArgument, "worktree handle path is required")
	}

	versionKind := protocol.VersionTree
	var headRef string
	var err error
	if !handle.Shared {
		headRef, err = m.isolatedHead(ctx, handle)
		if err != nil {
			return Anchor{}, err
		}
		dirty, _, err := isDirty(ctx, handle.Path)
		if err != nil {
			return Anchor{}, err
		}
		if !dirty {
			versionKind = protocol.VersionCommit
		}
		if handle.BaseSHA == "" || (!dirty && headRef == handle.BaseSHA) {
			return Anchor{}, protocol.NewError(protocol.ErrConflict, "isolated delivery requires changes beyond the original baseline")
		}
	}
	if versionKind == protocol.VersionTree {
		headRef, err = SharedTreeID(ctx, handle.Path)
		if err != nil {
			return Anchor{}, err
		}
	}

	baseRef := handle.BaseSHA
	if versionKind == protocol.VersionTree {
		if handle.Shared {
			baseRef = "HEAD"
		}
		baseRef, err = revParse(ctx, handle.Path, baseRef+"^{tree}")
		if err != nil {
			return Anchor{}, protocol.WrapError(protocol.ErrInternal, "read current commit tree", err)
		}
		if !handle.Shared && headRef == baseRef {
			return Anchor{}, protocol.NewError(protocol.ErrConflict, "isolated draft matches the original baseline")
		}
	}
	a := Anchor{
		VersionKind: versionKind,
		BranchName:  handle.BranchName,
		BaseSHA:     handle.BaseSHA,
		HeadSHA:     headRef,
		HasChanges:  headRef != baseRef,
	}
	if !a.HasChanges {
		return a, nil
	}
	// The captured tree already includes untracked files. Diff the immutable
	// objects so the file list, stat and preview all describe the same version.
	names, err := runGit(ctx, handle.Path, "diff", "--no-renames", "--name-only", "-z", baseRef, headRef, "--")
	if err != nil {
		return Anchor{}, protocol.WrapError(protocol.ErrInternal, "list snapshot changes", err)
	}
	a.ChangedFiles = splitPaths(names)
	stat, err := runGit(ctx, handle.Path, "diff", "--no-renames", "--stat", baseRef, headRef, "--")
	if err != nil {
		return Anchor{}, protocol.WrapError(protocol.ErrInternal, "compute snapshot stat", err)
	}
	a.Stat = strings.TrimSpace(stat)
	a.PatchSummary, err = snapshotPatchSummary(ctx, handle.Path, baseRef, headRef)
	if err != nil {
		return Anchor{}, protocol.WrapError(protocol.ErrInternal, "summarize snapshot patch", err)
	}
	return a, nil
}

// Read one extra byte to distinguish an exact fit from a truncated patch.
// Only an explicit Diff request needs the entire patch.
func snapshotPatchSummary(ctx context.Context, dir, base, head string) (string, error) {
	const budget = 4096
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := gitCommand(child, dir, "diff", "--no-renames", "--no-ext-diff", "--no-textconv", base, head, "--")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	prefix, err := io.ReadAll(io.LimitReader(out, budget+1))
	if err != nil || len(prefix) > budget {
		cancel()
	}
	waitErr := cmd.Wait()
	if err != nil {
		return "", err
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if waitErr != nil && len(prefix) <= budget {
		return "", fmt.Errorf("git diff: %w: %s", waitErr, strings.TrimSpace(stderr.String()))
	}
	return truncateSummary(string(prefix), budget), nil
}

// isolatedHead checks the checkout identity for both draft and commit deliveries.
func (m *Manager) isolatedHead(ctx context.Context, handle Handle) (string, error) {
	if strings.TrimSpace(handle.BranchName) == "" || strings.TrimSpace(handle.Path) == "" {
		return "", protocol.NewError(protocol.ErrInvalidArgument, "isolated worktree path and branch are required")
	}
	branchSHA, err := revParse(ctx, m.repoRoot, "--verify", "refs/heads/"+handle.BranchName)
	if err != nil {
		return "", protocol.WrapError(protocol.ErrNotFound, fmt.Sprintf("resolve branch %q", handle.BranchName), err)
	}
	curBranch, err := revParse(ctx, handle.Path, "--abbrev-ref", "HEAD")
	if err != nil {
		return "", protocol.WrapError(protocol.ErrInternal, "read worktree branch", err)
	}
	actualHead, err := revParse(ctx, handle.Path, "HEAD")
	if err != nil {
		return "", protocol.WrapError(protocol.ErrInternal, "read worktree HEAD", err)
	}
	if curBranch != handle.BranchName || actualHead != branchSHA {
		return "", protocol.Errorf(protocol.ErrSHADrift, "worktree %q no longer matches branch %q", handle.Path, handle.BranchName)
	}
	return branchSHA, nil
}

// VerifyAnchor compares the live checkout with the submitted version.
func (m *Manager) VerifyAnchor(ctx context.Context, handle Handle, expectedSHA string) error {
	expectedSHA = strings.TrimSpace(expectedSHA)
	if expectedSHA == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, "expected SHA is required")
	}
	if handle.Shared {
		if strings.TrimSpace(handle.Path) == "" {
			handle.Path = m.repoRoot
		}
		return VerifySharedAnchor(ctx, handle, expectedSHA)
	}
	branchSHA, err := m.isolatedHead(ctx, handle)
	if err != nil {
		return err
	}
	if handle.VersionKind == protocol.VersionTree {
		return VerifySharedAnchor(ctx, handle, expectedSHA)
	}
	if branchSHA != expectedSHA {
		return protocol.Errorf(protocol.ErrSHADrift, "branch %q drifted from verified SHA %s to %s", handle.BranchName, expectedSHA, branchSHA).
			WithDetails(map[string]any{"branch": handle.BranchName, "expected_sha": expectedSHA, "actual_sha": branchSHA})
	}
	dirty, dirtyFiles, err := isDirty(ctx, handle.Path)
	if err != nil {
		return err
	}
	if dirty {
		return protocol.Errorf(protocol.ErrSHADrift, "worktree %q has uncommitted modifications after anchor %s", handle.Path, expectedSHA).
			WithDetails(map[string]any{"branch": handle.BranchName, "expected_sha": expectedSHA, "dirty_files": dirtyFiles})
	}
	return nil
}

// Diff returns the diff summary, changed file list, and unified patch for a
// worker handle.
func (m *Manager) Diff(ctx context.Context, handle Handle) (protocol.BranchDiff, error) {
	if strings.TrimSpace(handle.Path) == "" {
		return protocol.BranchDiff{}, protocol.NewError(protocol.ErrInvalidArgument, "worktree handle path is required")
	}
	headRef, err := revParse(ctx, handle.Path, "HEAD")
	if err != nil {
		return protocol.BranchDiff{}, protocol.WrapError(protocol.ErrInternal, "read worktree HEAD", err)
	}
	baseRef := handle.BaseSHA
	if handle.Shared || baseRef == "" {
		baseRef = headRef
	}
	return readWorkspaceDiff(ctx, handle, baseRef, headRef)
}

// Merge fast-forward merges a verified isolated worker branch into the main
// repository branch/workspace. Authorization is handled in the foreground
// conversation rather than a runtime switch.
//
// If the target branch mismatches, the verified SHA drifted, the main worktree
// is dirty, or the branch cannot be fast-forwarded cleanly, Merge pauses
// without modifying user edits or rewriting history and keeps the branch intact.
func (m *Manager) Merge(ctx context.Context, opts MergeOptions) (MergeResult, error) {
	m.mergeMu.Lock()
	defer m.mergeMu.Unlock()

	h := opts.Handle
	if h.VersionKind == protocol.VersionTree {
		return MergeResult{}, protocol.NewError(protocol.ErrSHADrift, "submit and verify a clean commit before merging")
	}
	if h.Shared {
		return MergeResult{}, protocol.NewError(protocol.ErrInvalidArgument, "shared workspace has no isolated branch to merge")
	}
	if strings.TrimSpace(h.BranchName) == "" {
		return MergeResult{}, protocol.NewError(protocol.ErrInvalidArgument, "worktree branch name is required for merge")
	}

	expectedSHA := strings.TrimSpace(opts.ExpectedSHA)
	if expectedSHA == "" || strings.TrimSpace(opts.TargetBranch) == "" {
		return MergeResult{}, protocol.NewError(protocol.ErrInvalidArgument, "explicit expected SHA and target branch are required")
	}

	makeConflict := func(reason string, code protocol.ErrorCode, msg string, files []string, actualHead string) (MergeResult, error) {
		if actualHead == "" {
			actualHead = expectedSHA
		}
		info := &protocol.MergeConflictInfo{
			WorkerID:        h.WorkerID,
			WorkerName:      h.WorkerName,
			BranchName:      h.BranchName,
			BaseSHA:         h.BaseSHA,
			HeadSHA:         actualHead,
			Reason:          reason,
			ConflictedFiles: files,
			Message:         msg,
		}
		err := protocol.NewError(code, msg).WithDetails(map[string]any{
			"reason":           reason,
			"branch":           h.BranchName,
			"conflicted_files": files,
		})
		return MergeResult{BranchName: h.BranchName, Conflict: info, ConflictedFiles: files, Message: msg}, err
	}

	// 1. Verify the explicit target branch is currently checked out.
	target := strings.TrimSpace(opts.TargetBranch)
	curBranch, err := revParse(ctx, m.repoRoot, "--abbrev-ref", "HEAD")
	if err != nil {
		return MergeResult{}, protocol.WrapError(protocol.ErrInternal, "read main branch", err)
	}
	if curBranch == "HEAD" || curBranch != target {
		return MergeResult{}, protocol.Errorf(protocol.ErrConflict, "main workspace is on branch %q, expected %q", curBranch, target)
	}

	// 2. Check the verified immutable SHA and worker checkout.
	if err := m.VerifyAnchor(ctx, h, expectedSHA); err != nil {
		if !protocol.IsCode(err, protocol.ErrSHADrift) {
			return MergeResult{}, err
		}
		actualSHA := expectedSHA
		if sha, revErr := revParse(ctx, m.repoRoot, "--verify", "refs/heads/"+h.BranchName); revErr == nil {
			actualSHA = sha
		}
		var dirtyFiles []string
		var pe *protocol.Error
		if errors.As(err, &pe) && pe.Details != nil {
			dirtyFiles, _ = pe.Details["dirty_files"].([]string)
		}
		return makeConflict(ReasonSHADrift, protocol.ErrSHADrift, err.Error(), dirtyFiles, actualSHA)
	}

	// 3. Dirty main worktree gate.
	dirty, dirtyFiles, err := isDirty(ctx, m.repoRoot)
	if err != nil {
		return MergeResult{}, err
	}
	if dirty {
		return makeConflict(ReasonDirtyWorktree, protocol.ErrDirtyWorktree,
			fmt.Sprintf("main worktree has uncommitted changes (%s); paused safely without touching user edits", strings.Join(dirtyFiles, ", ")),
			dirtyFiles, expectedSHA)
	}

	beforeHead, err := m.MainHeadSHA(ctx)
	if err != nil {
		return MergeResult{}, err
	}
	// A daemon can exit after Git succeeds but before a previous pause is
	// cleared. An authorized retry at the exact target can finish that write.
	if beforeHead == expectedSHA {
		return MergeResult{
			Merged: true, BranchName: h.BranchName, MergedSHA: beforeHead,
			Message: fmt.Sprintf("target %q is already at verified commit %s", target, shortSHA(beforeHead)),
		}, nil
	}

	// 4. Fast-forward merge using the verified immutable commit SHA.
	// An already-integrated commit is also a valid fast-forward outcome.
	if _, err := runGit(ctx, m.repoRoot, "merge-base", "--is-ancestor", beforeHead, expectedSHA); err != nil {
		if !gitExited(err, 1) {
			return MergeResult{}, protocol.WrapError(protocol.ErrInternal, "check fast-forward ancestry", err)
		}
		alreadyMerged, err := m.IsMerged(ctx, expectedSHA)
		if err != nil {
			return MergeResult{}, err
		}
		if !alreadyMerged {
			msg := fmt.Sprintf("branch %q (%s) cannot be fast-forwarded onto %s; preserve the branch, update/rebase per repository rules, and re-verify before merging", h.BranchName, shortSHA(expectedSHA), shortSHA(beforeHead))
			return makeConflict(ReasonNonFastForward, protocol.ErrMergeConflict, msg, nil, expectedSHA)
		}
	}
	if _, err := runGit(ctx, m.repoRoot, "merge", "--ff-only", expectedSHA); err != nil {
		return MergeResult{}, protocol.WrapError(protocol.ErrInternal, "fast-forward merge verified commit", err)
	}

	afterHead, err := m.MainHeadSHA(ctx)
	if err != nil {
		return MergeResult{}, err
	}
	res := MergeResult{
		Merged:      true,
		BranchName:  h.BranchName,
		MergedSHA:   afterHead,
		FastForward: true,
		Message:     fmt.Sprintf("fast-forward merged branch %q at %s", h.BranchName, shortSHA(afterHead)),
	}

	return res, nil
}

// IsMerged reports whether sha is an ancestor of the main repository's HEAD.
func (m *Manager) IsMerged(ctx context.Context, sha string) (bool, error) {
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return false, protocol.NewError(protocol.ErrInvalidArgument, "sha is required")
	}
	if _, err := runGit(ctx, m.repoRoot, "merge-base", "--is-ancestor", sha, "HEAD"); err == nil {
		return true, nil
	} else if gitExited(err, 1) {
		return false, nil
	} else {
		return false, protocol.WrapError(protocol.ErrInternal, "check merge-base ancestry", err)
	}
}

// Cleanup removes an isolated worktree directory and deletes its branch ONLY
// after confirmed merge (verified via git merge-base --is-ancestor) or explicit
// discard. Shared workspace handles are a safe no-op.
func (m *Manager) Cleanup(ctx context.Context, handle Handle, opts CleanupOptions) error {
	if handle.Shared {
		return nil
	}
	if !opts.ConfirmedMerged && !opts.ExplicitDiscard {
		return protocol.NewError(protocol.ErrForbidden, "cannot clean up worktree without confirmed merge or explicit discard")
	}

	if opts.ConfirmedMerged && !opts.ExplicitDiscard {
		if strings.TrimSpace(handle.Path) != "" {
			if info, statErr := os.Stat(handle.Path); statErr == nil && info.IsDir() {
				dirty, dirtyFiles, err := isDirty(ctx, handle.Path)
				if err != nil {
					return err
				}
				if dirty {
					return protocol.Errorf(protocol.ErrConflict, "refusing cleanup: worktree %q has uncommitted changes (%s)", handle.Path, strings.Join(dirtyFiles, ", "))
				}
			}
		}

		var shasToVerify []string
		exists, err := findBranch(ctx, m.repoRoot, handle.BranchName)
		if err != nil {
			return err
		}
		if strings.TrimSpace(handle.BranchName) != "" && exists {
			tip, err := revParse(ctx, m.repoRoot, "--verify", "refs/heads/"+handle.BranchName)
			if err != nil {
				return protocol.WrapError(protocol.ErrInternal, fmt.Sprintf("resolve branch tip %q", handle.BranchName), err)
			}
			if tip != "" {
				shasToVerify = append(shasToVerify, tip)
			}
		}
		if headSHA := strings.TrimSpace(handle.HeadSHA); headSHA != "" && !slices.Contains(shasToVerify, headSHA) {
			shasToVerify = append(shasToVerify, headSHA)
		}
		if len(shasToVerify) == 0 {
			return protocol.NewError(protocol.ErrConflict, "cannot verify merge status: missing branch/head SHA")
		}
		for _, sha := range shasToVerify {
			merged, err := m.IsMerged(ctx, sha)
			if err != nil {
				return err
			}
			if !merged {
				return protocol.Errorf(protocol.ErrConflict, "refusing cleanup: commit %s on branch %q is not merged into main HEAD", shortSHA(sha), handle.BranchName)
			}
		}
	}

	if strings.TrimSpace(handle.Path) != "" {
		if absPath, err := canonicalPath(handle.Path); err == nil && absPath == m.repoRoot {
			return protocol.NewError(protocol.ErrForbidden, "refusing to remove main repository root")
		}
		if _, err := os.Stat(handle.Path); err == nil {
			if _, err := runGit(ctx, m.repoRoot, "worktree", "remove", "--force", handle.Path); err != nil {
				return protocol.WrapError(protocol.ErrInternal, "remove worktree directory", err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return protocol.WrapError(protocol.ErrInternal, "inspect worktree directory", err)
		}
		if _, err := runGit(ctx, m.repoRoot, "worktree", "prune"); err != nil {
			return protocol.WrapError(protocol.ErrInternal, "prune Git worktrees", err)
		}
		pruneEmptyWorktreeParents(handle.Path, m.worktreeRoot)
	}

	exists, err := findBranch(ctx, m.repoRoot, handle.BranchName)
	if err != nil {
		return err
	}
	if strings.TrimSpace(handle.BranchName) != "" && exists {
		if _, err := runGit(ctx, m.repoRoot, "branch", "-D", handle.BranchName); err != nil {
			return protocol.WrapError(protocol.ErrInternal, fmt.Sprintf("delete worktree branch %q", handle.BranchName), err)
		}
	}
	return nil
}

func canonicalPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved), nil
	}
	return filepath.Clean(abs), nil
}

func revParse(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := runGit(ctx, dir, append([]string{"rev-parse"}, args...)...)
	return strings.TrimSpace(out), err
}

func repoSlug(repoRoot string) string {
	sum := sha256.Sum256([]byte(repoRoot))
	return sanitizeRefSegment(filepath.Base(repoRoot), "repo") + "-" + hex.EncodeToString(sum[:4])
}

func defaultWorktreeRoot(repoRoot string) string {
	slug := repoSlug(repoRoot)
	if stateDir := strings.TrimSpace(os.Getenv("SWARX_STATE_DIR")); stateDir != "" {
		return filepath.Join(stateDir, "worktrees", slug)
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); xdg != "" {
		return filepath.Join(xdg, "swarx", "worktrees", slug)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "state", "swarx", "worktrees", slug)
	}
	return filepath.Join(os.TempDir(), "swarx-worktrees", slug)
}

func sanitizeRefSegment(raw, fallback string) string {
	s := strings.Trim(invalidRefChars.ReplaceAllString(strings.TrimSpace(raw), "-"), "-./")
	for strings.Contains(s, "..") {
		s = strings.ReplaceAll(s, "..", "-")
	}
	for strings.HasSuffix(s, ".lock") {
		s = strings.Trim(strings.TrimSuffix(s, ".lock"), "-./")
	}
	if s == "" {
		return fallback
	}
	return s
}

func shortSHA(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

func pruneEmptyWorktreeParents(wtPath, root string) {
	if strings.TrimSpace(wtPath) == "" || strings.TrimSpace(root) == "" {
		return
	}
	cleanRoot, err := canonicalPath(root)
	if err != nil {
		return
	}
	// Resolve the existing parent directory rather than wtPath itself, because
	// wtPath has already been removed and EvalSymlinks would fail on macOS /var.
	parentDir, err := canonicalPath(filepath.Dir(wtPath))
	if err != nil {
		return
	}
	rel, err := filepath.Rel(cleanRoot, parentDir)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return
	}
	for dir := parentDir; dir != cleanRoot && dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if err := os.Remove(dir); err != nil {
			return
		}
	}
}

func truncateSummary(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return "\n... (truncated)"
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "\n... (truncated)"
}

func findBranch(ctx context.Context, repoRoot, branch string) (bool, error) {
	if strings.TrimSpace(branch) == "" {
		return false, nil
	}
	_, err := runGit(ctx, repoRoot, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	if err != nil && !gitExited(err, 1) {
		return false, protocol.WrapError(protocol.ErrInternal, "check Git branch", err)
	}
	return err == nil, nil
}

func isDirty(ctx context.Context, dir string) (bool, []string, error) {
	out, err := runGit(ctx, dir, "status", "--porcelain", "-z", "--untracked-files=all")
	if err != nil {
		return false, nil, protocol.WrapError(protocol.ErrInternal, "check git status", err)
	}
	records := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	var files []string
	for i := 0; i < len(records); i++ {
		record := records[i]
		if len(record) < 4 {
			continue
		}
		files = append(files, record[3:])
		// Porcelain -z emits the destination first and the old path as a
		// separate NUL-terminated record for renames and copies.
		if strings.ContainsAny(record[:2], "RC") {
			i++
		}
	}
	return len(files) > 0, files, nil
}

// SharedTreeID returns a Git tree object ID capturing the complete tracked and
// unignored working-tree state of repoPath without modifying the user's index,
// branch, or commit history.
func SharedTreeID(ctx context.Context, repoPath string) (string, error) {
	top, err := revParse(ctx, repoPath, "--show-toplevel")
	if err != nil {
		return "", protocol.WrapError(protocol.ErrInternal, "resolve shared Git root", err)
	}
	unmerged, err := runGit(ctx, top, "ls-files", "--unmerged")
	if err != nil {
		return "", protocol.WrapError(protocol.ErrInternal, "check unresolved git conflicts", err)
	}
	if strings.TrimSpace(unmerged) != "" {
		return "", protocol.NewError(protocol.ErrConflict, "shared Git workspace has unresolved merge conflicts; resolve them before anchoring")
	}

	dirty, _, err := isDirty(ctx, top)
	if err != nil {
		return "", err
	}
	if !dirty {
		treeID, err := revParse(ctx, top, "HEAD^{tree}")
		if err != nil {
			return "", protocol.WrapError(protocol.ErrInternal, "read clean HEAD tree ID", err)
		}
		return treeID, nil
	}

	indexRel, err := revParse(ctx, top, "--git-path", "index")
	if err != nil {
		return "", protocol.WrapError(protocol.ErrInternal, "locate git index", err)
	}
	indexPath := indexRel
	if !filepath.IsAbs(indexPath) {
		indexPath = filepath.Join(top, indexPath)
	}

	tmpDir, err := os.MkdirTemp("", "swarx-tree-*")
	if err != nil {
		return "", protocol.WrapError(protocol.ErrInternal, "create temporary index dir", err)
	}
	defer os.RemoveAll(tmpDir)

	tmpIndex := filepath.Join(tmpDir, "index")
	if src, openErr := os.Open(indexPath); openErr == nil {
		// Git detects racily clean entries by comparing the index mtime
		// with each cached file mtime. Keep the original index timestamp
		// so copying it cannot suppress that detection.
		info, statErr := src.Stat()
		if statErr != nil {
			_ = src.Close()
			return "", protocol.WrapError(protocol.ErrInternal, "stat original Git index", statErr)
		}
		dst, createErr := os.OpenFile(tmpIndex, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if createErr != nil {
			_ = src.Close()
			return "", protocol.WrapError(protocol.ErrInternal, "create temporary git index", createErr)
		}
		_, copyErr := io.Copy(dst, src)
		_ = src.Close()
		closeErr := dst.Close()
		if copyErr != nil || closeErr != nil {
			return "", protocol.WrapError(protocol.ErrInternal, "copy git index", errors.Join(copyErr, closeErr))
		}
		if err := os.Chtimes(tmpIndex, info.ModTime(), info.ModTime()); err != nil {
			return "", protocol.WrapError(protocol.ErrInternal, "preserve temporary Git index timestamp", err)
		}
	} else if !errors.Is(openErr, os.ErrNotExist) {
		return "", protocol.WrapError(protocol.ErrInternal, "read git index", openErr)
	}

	runWithTmpIndex := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = top
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "GIT_INDEX_FILE="+tmpIndex)
		out, err := runGitCommand(cmd)
		return strings.TrimSpace(string(out)), err
	}
	if _, err := runWithTmpIndex("add", "-A"); err != nil {
		return "", protocol.WrapError(protocol.ErrInternal, "stage working tree into temporary index", err)
	}
	treeID, err := runWithTmpIndex("write-tree")
	if err != nil {
		return "", protocol.WrapError(protocol.ErrInternal, "write temporary Git tree", err)
	}
	if treeID == "" {
		return "", protocol.NewError(protocol.ErrInternal, "Git write-tree returned an empty tree ID")
	}
	return treeID, nil
}

// VerifySharedAnchor verifies that the shared Git workspace's current tree ID
// still matches expectedTreeID.
func VerifySharedAnchor(ctx context.Context, handle Handle, expectedTreeID string) error {
	expectedTreeID = strings.TrimSpace(expectedTreeID)
	if expectedTreeID == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, "expected tree ID is required")
	}
	actual, err := SharedTreeID(ctx, handle.Path)
	if err != nil {
		return err
	}
	if actual != expectedTreeID {
		return protocol.Errorf(protocol.ErrSHADrift, "shared workspace tree drifted from verified %s to %s", shortSHA(expectedTreeID), shortSHA(actual)).
			WithDetails(map[string]any{"expected_sha": expectedTreeID, "actual_sha": actual})
	}
	return nil
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := runGitBytes(ctx, dir, args...)
	return string(out), err
}

func runGitBytes(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return runGitCommand(gitCommand(ctx, dir, args...))
}

func gitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	return cmd
}

func runGitCommand(cmd *exec.Cmd) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		args := strings.Join(cmd.Args[1:], " ")
		if msg != "" {
			return stdout.Bytes(), fmt.Errorf("git %s: %w: %s", args, err, msg)
		}
		return stdout.Bytes(), fmt.Errorf("git %s: %w", args, err)
	}
	return stdout.Bytes(), nil
}

func gitExited(err error, code int) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == code
}

// readWorkspaceDiff compares the baseline with the actual working directory,
// including staged, unstaged and untracked changes without writing the index.
func readWorkspaceDiff(ctx context.Context, handle Handle, baseRef, headRef string) (protocol.BranchDiff, error) {
	names, err := runGit(ctx, handle.Path, "diff", "--name-only", "-z", baseRef, "--")
	if err != nil {
		return protocol.BranchDiff{}, protocol.WrapError(protocol.ErrInternal, "compute diff file list", err)
	}
	stat, err := runGit(ctx, handle.Path, "diff", "--stat", baseRef, "--")
	if err != nil {
		return protocol.BranchDiff{}, protocol.WrapError(protocol.ErrInternal, "compute diff stat", err)
	}
	patch, err := runGit(ctx, handle.Path, "diff", baseRef, "--")
	if err != nil {
		return protocol.BranchDiff{}, protocol.WrapError(protocol.ErrInternal, "compute unified diff", err)
	}
	untracked, err := runGit(ctx, handle.Path, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return protocol.BranchDiff{}, protocol.WrapError(protocol.ErrInternal, "list untracked files", err)
	}
	changed := splitPaths(names)
	for _, path := range splitPaths(untracked) {
		changed = append(changed, path)
		fileStat, err := runGit(ctx, handle.Path, "diff", "--no-index", "--stat", "--", os.DevNull, path)
		if err != nil && !gitExited(err, 1) {
			return protocol.BranchDiff{}, protocol.WrapError(protocol.ErrInternal, "compute untracked diff stat", err)
		}
		filePatch, err := runGit(ctx, handle.Path, "diff", "--no-index", "--", os.DevNull, path)
		if err != nil && !gitExited(err, 1) {
			return protocol.BranchDiff{}, protocol.WrapError(protocol.ErrInternal, "compute untracked diff", err)
		}
		stat += fileStat
		patch += filePatch
	}

	return protocol.BranchDiff{
		WorkerID:     handle.WorkerID,
		WorkerName:   handle.WorkerName,
		BranchName:   handle.BranchName,
		BaseSHA:      baseRef,
		HeadSHA:      headRef,
		Stat:         strings.TrimSpace(stat),
		Patch:        patch,
		ChangedFiles: changed,
	}, nil
}

func splitPaths(output string) []string {
	if output == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(output, "\x00"), "\x00")
}

// branchCheckoutPath returns the worktree path currently holding refs/heads/<branch>, if any.
func (m *Manager) branchCheckoutPath(ctx context.Context, branch string) string {
	out, err := runGit(ctx, m.repoRoot, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return ""
	}
	want := "refs/heads/" + branch
	for _, record := range strings.Split(out, "\x00\x00") {
		fields := strings.Split(record, "\x00")
		path, ok := strings.CutPrefix(fields[0], "worktree ")
		if !ok {
			continue
		}
		for _, field := range fields[1:] {
			if field == "branch "+want {
				return path
			}
		}
	}
	return ""
}
