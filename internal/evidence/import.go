package evidence

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/stillpluto/swarx/internal/policy"
	"github.com/stillpluto/swarx/internal/store"
)

const (
	importMaxFiles   = store.ContextRoundMaxCount
	importMaxBytes   = store.ContextRoundMaxBytes
	importMaxFile    = store.ContextObservationMaxBytes
	importMaxEntries = 2048
	importBatchSize  = 128
)

const (
	importExcluded = "excluded path"
	importUnread   = "unreadable path"
	importSpecial  = "unsupported file type"
	importLarge    = "file size limit reached"
	importBudget   = "import byte limit reached"
	importFiles    = "import file limit reached"
	importEntries  = "import directory scan limit reached"
)

// WalkImport reads an explicit regular file or the eligible files under an
// explicit directory in the canonical project root. An explicit file may be
// Git-ignored. Directory discovery skips symbolic links and prunes ignored
// trees. The callback takes a canonical project-relative source and either
// text or a fixed skip reason. Unshareable paths and scan limits omit source.
func WalkImport(ctx context.Context, root, path string, visit func(source, text, skip string) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !filepath.IsAbs(root) || strings.TrimSpace(path) == "" {
		return errors.New("import requires a project path")
	}
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if part == ".." {
			return errors.New("import path leaves the project")
		}
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	name, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(name) {
		return errors.New("import path leaves the project")
	}
	if excludedImportPath(name) {
		return visit("", "", importExcluded)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return errors.New("cannot resolve import path")
	}
	name, err = filepath.Rel(root, resolved)
	if err != nil || !filepath.IsLocal(name) {
		return errors.New("import path leaves the project")
	}
	if excludedImportPath(name) {
		return visit("", "", importExcluded)
	}
	project, err := os.OpenRoot(root)
	if err != nil {
		return errors.New("cannot open import project")
	}
	defer project.Close()
	w := importWalker{ctx: ctx, project: project, visit: visit}
	info, err := project.Lstat(name)
	if err != nil {
		return errors.New("cannot stat import path")
	}
	if !info.IsDir() {
		if !info.Mode().IsRegular() {
			return visit(filepath.ToSlash(name), "", importSpecial)
		}
		return w.read(name, info)
	}
	if dependencyImportPath(name) {
		return visit("", "", importExcluded)
	}
	return w.walk(name)
}

type importWalker struct {
	ctx     context.Context
	project *os.Root
	visit   func(source, text, skip string) error
	files   int
	bytes   int
	entries int
	git     *importIgnore
	pending []string
}

func (w *importWalker) walk(start string) error {
	defer func() {
		if w.git != nil && w.git.dir != "" {
			_ = os.RemoveAll(w.git.dir)
		}
	}()
	w.pending = []string{start}
	for len(w.pending) != 0 {
		name := w.pending[0]
		w.pending = w.pending[1:]
		if err := w.ctx.Err(); err != nil {
			return err
		}
		if name != "." {
			// A nested project belongs to a separate repository. Prune it
			// before invoking Git or reading its children.
			_, err := w.project.Lstat(filepath.Join(name, ".git"))
			if !errors.Is(err, fs.ErrNotExist) {
				if err := w.visit("", "", importExcluded); err != nil {
					return err
				}
				continue
			}
		}
		file, info := openImportPath(w.project, name)
		if file == nil || !info.IsDir() {
			if file != nil {
				_ = file.Close()
			}
			if err := w.visit(filepath.ToSlash(name), "", importUnread); err != nil {
				return err
			}
			continue
		}
		more, err := w.scanDirectory(file, name)
		_ = file.Close()
		if err != nil || !more {
			return err
		}
	}
	return nil
}

func (w *importWalker) scanDirectory(file *os.File, dir string) (bool, error) {
	for {
		if err := w.ctx.Err(); err != nil {
			return false, err
		}
		limit := min(importBatchSize, importMaxEntries-w.entries+1)
		entries, err := file.ReadDir(limit)
		if err == io.EOF {
			return true, nil
		}
		if err != nil {
			return true, w.visit(filepath.ToSlash(dir), "", importUnread)
		}
		remaining := importMaxEntries - w.entries
		full := len(entries) > remaining
		if full {
			entries = entries[:remaining]
		}
		w.entries += len(entries)
		paths := make([]string, 0, len(entries))
		for _, entry := range entries {
			name := filepath.Join(dir, entry.Name())
			switch {
			case excludedImportPath(name), dependencyImportPath(name):
				if err := w.visit("", "", importExcluded); err != nil {
					return false, err
				}
			case entry.Type()&os.ModeSymlink != 0:
				if err := w.visit("", "", "symbolic link skipped"); err != nil {
					return false, err
				}
			default:
				paths = append(paths, name)
			}
		}
		if len(paths) != 0 {
			if w.git == nil {
				w.git, err = newImportIgnore(w.ctx, w.project)
				if err != nil {
					return false, err
				}
			}
			ignored, err := w.git.check(w.ctx, paths)
			if err != nil {
				return false, err
			}
			for _, name := range paths {
				more, err := w.inspect(name, ignored)
				if err != nil || !more {
					return more, err
				}
			}
		}
		if full {
			return false, w.visit("", "", importEntries)
		}
	}
}

func (w *importWalker) inspect(name string, ignored map[string]bool) (bool, error) {
	if err := w.ctx.Err(); err != nil {
		return false, err
	}
	source := filepath.ToSlash(name)
	if ignored[source] {
		return true, w.visit("", "", "ignored path")
	}
	info, err := w.project.Lstat(name)
	if err != nil {
		return true, w.visit(source, "", importUnread)
	}
	if info.IsDir() {
		w.pending = append(w.pending, name)
		return true, nil
	}
	if !info.Mode().IsRegular() {
		return true, w.visit(source, "", importSpecial)
	}
	if w.files == importMaxFiles {
		return false, w.visit("", "", importFiles)
	}
	return true, w.read(name, info)
}

func (w *importWalker) read(name string, known os.FileInfo) error {
	w.files++
	source := filepath.ToSlash(name)
	if known.Size() > importMaxFile {
		return w.visit(source, "", importLarge)
	}
	if known.Size() > int64(importMaxBytes-w.bytes) {
		return w.visit(source, "", importBudget)
	}
	file, info := openImportPath(w.project, name)
	if file == nil {
		return w.visit(source, "", importUnread)
	}
	defer file.Close()
	if !info.Mode().IsRegular() || !os.SameFile(known, info) {
		return w.visit(source, "", importUnread)
	}
	available := min(importMaxFile, importMaxBytes-w.bytes)
	data, err := io.ReadAll(io.LimitReader(file, int64(available)+1))
	w.bytes += min(len(data), importMaxBytes-w.bytes)
	if err != nil {
		return w.visit(source, "", importUnread)
	}
	if len(data) > importMaxFile {
		return w.visit(source, "", importLarge)
	}
	if len(data) > available {
		return w.visit(source, "", importBudget)
	}
	if !utf8.Valid(data) || bytes.ContainsFunc(data, binaryControl) {
		return w.visit(source, "", "binary file")
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return w.visit(source, "", "empty file")
	}
	return w.visit(source, string(data), "")
}

// Check both the canonical name and the already-open descriptor before use.
// Nonblocking open keeps a replaced FIFO from trapping the import.
func openImportPath(project *os.Root, name string) (*os.File, os.FileInfo) {
	resolved, err := filepath.EvalSymlinks(filepath.Join(project.Name(), name))
	if err != nil || resolved != filepath.Join(project.Name(), name) {
		return nil, nil
	}
	known, err := project.Lstat(name)
	if err != nil || !known.IsDir() && !known.Mode().IsRegular() {
		return nil, nil
	}
	file, err := project.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil
	}
	info, err := file.Stat()
	if err != nil || !os.SameFile(known, info) {
		_ = file.Close()
		return nil, nil
	}
	return file, info
}

func excludedImportPath(name string) bool {
	if len(name) > 512 || !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) ||
		strings.ContainsRune(name, '\\') || policy.ContainsCredentialPath(name) {
		return true
	}
	for _, part := range strings.Split(strings.ToLower(filepath.ToSlash(name)), "/") {
		switch part {
		case ".git", ".hg", ".svn", ".codex", ".claude", ".gemini", ".pi", ".opencode", ".swarx", ".docker",
			"credentials", "credentials.json", "auth.json", "secrets", "secrets.json", "id_rsa", "id_ed25519":
			return true
		}
		if part == ".env" || strings.HasPrefix(part, ".env.") || strings.HasPrefix(part, ".env-") ||
			strings.HasPrefix(part, "credentials.") || strings.HasPrefix(part, "secrets.") ||
			strings.HasSuffix(part, ".pem") || strings.HasSuffix(part, ".key") || strings.HasSuffix(part, ".p12") || strings.HasSuffix(part, ".pfx") {
			return true
		}
	}
	return false
}

func dependencyImportPath(name string) bool {
	for _, part := range strings.Split(strings.ToLower(filepath.ToSlash(name)), "/") {
		switch part {
		case "node_modules", "bower_components", "vendor", ".venv", "venv", ".pnpm-store", "__pycache__", ".gradle":
			return true
		}
	}
	return false
}

type importIgnore struct {
	root string
	dir  string
	env  []string
}

func newImportIgnore(ctx context.Context, project *os.Root) (*importIgnore, error) {
	root := project.Name()
	git := &importIgnore{root: root}
	for _, env := range os.Environ() {
		if !strings.HasPrefix(env, "GIT_") {
			git.env = append(git.env, env)
		}
	}
	git.env = append(git.env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_OPTIONAL_LOCKS=0", "GIT_CEILING_DIRECTORIES="+filepath.Dir(root))
	if _, err := project.Lstat(".git"); err == nil {
		return git, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, errors.New("cannot evaluate import ignore rules")
	}
	// Git evaluates the same .gitignore syntax in unversioned projects using
	// an empty repository outside the project.
	dir, err := os.MkdirTemp("", "swarx-import-ignore-*")
	if err != nil {
		return nil, errors.New("cannot evaluate import ignore rules")
	}
	probeCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, "git", "init", "--quiet", "--bare", "--template=", dir)
	cmd.Env, cmd.Dir = git.env, dir
	if err := cmd.Run(); err != nil {
		_ = os.RemoveAll(dir)
		return nil, errors.New("cannot evaluate import ignore rules")
	}
	git.dir = dir
	return git, nil
}

func (g *importIgnore) check(ctx context.Context, paths []string) (map[string]bool, error) {
	args := []string{"-C", g.root, "-c", "core.excludesFile=" + os.DevNull}
	if g.dir != "" {
		args = append(args, "--git-dir", g.dir, "--work-tree", g.root)
	}
	args = append(args, "check-ignore", "--no-index", "--stdin", "-z")
	var input strings.Builder
	for _, path := range paths {
		// A leading ./ prevents a real name beginning in ':' from being
		// parsed as pathspec magic. check-ignore rejects literal pathspecs.
		input.WriteString("./")
		input.WriteString(filepath.ToSlash(path))
		input.WriteByte(0)
	}
	probeCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, "git", args...)
	cmd.Env, cmd.Stdin = g.env, strings.NewReader(input.String())
	out, err := cmd.Output()
	if err != nil {
		var failure *exec.ExitError
		if !errors.As(err, &failure) || failure.ExitCode() != 1 {
			return nil, errors.New("cannot evaluate import ignore rules")
		}
	}
	ignored := make(map[string]bool)
	for name := range strings.SplitSeq(string(out), "\x00") {
		if name != "" {
			ignored[strings.TrimPrefix(name, "./")] = true
		}
	}
	return ignored, nil
}
