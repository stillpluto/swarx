package evidence

import (
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/stillpluto/swarx/internal/policy"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/store"
)

// HostFiles is supplied by the daemon after checking the active tools
// binding. It is never derived from a hook's cwd, URL or environment.
type HostFiles struct {
	Home      string
	EnabledAt time.Time
}

const (
	agyPreview     = "Here is a preview with the middle of the output truncated:\n"
	agyNotice      = "The tool's output was truncated due to being too long. You can find the full output in a file at "
	openCodeNotice = "...output truncated...\n\nFull output saved to: "
)

var (
	agyGap            = regexp.MustCompile(`\n<truncated ([0-9]+) of ([0-9]+) bytes from the middle of the output>\n`)
	codexGap          = regexp.MustCompile(`…[0-9]+ (?:tokens|chars|characters) truncated…`)
	claudeExit        = regexp.MustCompile(`^Exit code (-?[0-9]+)(?:\r?\n|$)`)
	claudeGap         = regexp.MustCompile(`(?i)(?:\.\.\.|…)\s*\[?[0-9,]+ (?:characters|chars|lines) (?:truncated|omitted)`)
	piNotice          = regexp.MustCompile(`(?:^|\n\n)\[(?:Showing (?:lines|last) |[^\r\n]* exceeds [^\r\n]*limit)[^\r\n]*Full output:[^\r\n]*\]((?:\n\nCommand exited with code -?\d+)?\s*)$`)
	sessionUUID       = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
	claudeFile        = regexp.MustCompile(`^b[a-z0-9]{8}\.txt$`)
	claudeProjectChar = regexp.MustCompile(`[^a-zA-Z0-9]`)
)

// Strip host file notices rather than passing their private paths to workers.
// A notice can mark a result incomplete; it never authorizes a filesystem read.
func visibleOutput(e protocol.ContextIngestRequest) (body, missing string) {
	body = e.Result
	if e.Preview {
		missing = "unknown"
	}
	switch e.Host {
	case protocol.AgentAntigravity:
		if strings.HasPrefix(body, "The tool's output was truncated") {
			_, body, _ = strings.Cut(body, agyPreview)
			return body, "middle"
		}
	case protocol.AgentCodex:
		if strings.HasPrefix(body, "Warning: truncated output (original token count:") || codexGap.MatchString(body) {
			missing = "middle"
		}
	case protocol.AgentOpenCode:
		if e.Preview && e.ToolName == "bash" && strings.HasPrefix(body, openCodeNotice) {
			_, body, _ = strings.Cut(strings.TrimPrefix(body, openCodeNotice), "\n\n")
			missing = "head_and_possibly_tail"
		} else if e.Preview && e.ToolName == "bash" {
			missing = "head_and_possibly_tail"
		} else if e.Preview && e.ToolName == "read" {
			missing = "tail"
		}
	case protocol.AgentPi:
		if piShell(e.ToolName) {
			if loc := piNotice.FindStringSubmatchIndex(body); loc != nil {
				body = body[:loc[0]] + body[loc[2]:]
				missing = "head"
			} else if e.Preview {
				missing = "head"
			}
		} else if e.Preview && e.ToolName == "read" {
			missing = "tail"
		}
	case protocol.AgentClaude:
		if e.Preview && (e.ToolName == "Bash" || e.ToolName == "Read") {
			missing = "tail"
		}
		if e.Failed && claudeGap.MatchString(body) {
			missing = "middle_and_possibly_tail"
		}
	}
	return body, missing
}

func piShell(name string) bool { return name == "bash" || name == "powershell" }

// Recover only the three native shell result shapes with an independently
// checkable source. In particular, OpenCode's outputPath is shared between
// sessions and can itself lack the end of the command. Never follow it.
func (f HostFiles) recoverOutput(e protocol.ContextIngestRequest, root, preview string) (string, string) {
	ref := e.Output
	if ref == nil || preview == "" {
		return "", ""
	}
	if e.Host == protocol.AgentPi && piShell(e.ToolName) && e.Preview && e.ExitCode != nil &&
		ref.Bytes == int64(len(ref.Text)) && ref.Bytes <= store.ContextObservationMaxBytes &&
		len(ref.Text) > len(preview) &&
		// Pi's rendered tail may exclude the last newline of the structured result.
		(strings.HasSuffix(ref.Text, preview) || strings.HasSuffix(strings.TrimSuffix(ref.Text, "\n"), preview)) {
		return ref.Text, "structured"
	}
	if f.EnabledAt.IsZero() || !sessionUUID.MatchString(e.ConversationID) {
		return "", ""
	}
	if f.Home == "" {
		f.Home, _ = os.UserHomeDir()
	}
	if !filepath.IsAbs(f.Home) || filepath.Clean(f.Home) != f.Home || policy.ContainsCredentialPath(f.Home) {
		return "", ""
	}
	var full string
	switch {
	case e.Host == protocol.AgentAntigravity && e.ToolName == "run_command" && e.RootConversationID == e.ConversationID && e.Step > 0:
		dir := filepath.Join(f.Home, ".gemini", "antigravity-cli", "brain", e.ConversationID)
		if ref.ArtifactDir != dir {
			return "", ""
		}
		file := filepath.Join(dir, ".system_generated", "steps", strconv.Itoa(e.Step), "output.txt")
		// Construct the path ourselves. Require the native notice to agree with
		// this exact session/step, even if an earlier hook replaced the output.
		expected := agyNotice + (&url.URL{Scheme: "file", Path: file}).String() + ".\n\n" + agyPreview
		if e.Result != expected+preview || !exitLine.MatchString(preview) {
			return "", ""
		}
		gaps := agyGap.FindAllStringSubmatchIndex(preview, 2)
		if len(gaps) != 1 {
			return "", ""
		}
		gap := gaps[0]
		head, tail := preview[:gap[0]], preview[gap[1]:]
		omitted, err1 := strconv.ParseInt(preview[gap[2]:gap[3]], 10, 64)
		size, err2 := strconv.ParseInt(preview[gap[4]:gap[5]], 10, 64)
		if err1 != nil || err2 != nil || omitted <= 0 || size-int64(len(head)+len(tail)) != omitted || head == "" || tail == "" {
			return "", ""
		}
		full = f.read(file, size)
		if !strings.HasPrefix(full, head) || !strings.HasSuffix(full, tail) {
			return "", ""
		}
	case e.Host == protocol.AgentClaude && e.ToolName == "Bash" && e.Preview && !e.Failed:
		name := filepath.Base(ref.PersistedPath)
		if !claudeFile.MatchString(name) || ref.Bytes <= int64(len(preview)) {
			return "", ""
		}
		// Claude names Bash spills independently of the tool call. Require the
		// project slug, current session, exact size and entire stdout prefix.
		project := claudeProjectChar.ReplaceAllString(root, "-")
		file := filepath.Join(f.Home, ".claude", "projects", project, e.ConversationID, "tool-results", name)
		if ref.PersistedPath != file {
			return "", ""
		}
		full = f.read(file, ref.Bytes)
		if !strings.HasPrefix(full, preview) {
			return "", ""
		}
	default:
		return "", ""
	}
	return full, "host_file"
}

// The reader never accepts a raw host-supplied target. Every component below
// the daemon's home must be owned by the current user and not writable by
// others. A stale, linked, changing or over-budget file leaves the preview.
func (f HostFiles) read(file string, size int64) string {
	if size <= 0 || size > store.ContextObservationMaxBytes {
		return ""
	}
	rel, err := filepath.Rel(f.Home, file)
	if err != nil || !filepath.IsLocal(rel) {
		return ""
	}
	home, err := os.Lstat(f.Home)
	if err != nil || !home.IsDir() || !owned(home) {
		return ""
	}
	root, err := os.OpenRoot(f.Home)
	if err != nil {
		return ""
	}
	defer root.Close()
	dir := filepath.Dir(rel)
	parent := ""
	for _, part := range strings.Split(dir, string(filepath.Separator)) {
		parent = filepath.Join(parent, part)
		info, err := root.Lstat(parent)
		if err != nil || !info.IsDir() || !owned(info) {
			return ""
		}
	}
	info, err := root.Lstat(rel)
	if err != nil || !info.Mode().IsRegular() || !owned(info) || info.Size() != size || info.ModTime().Before(f.EnabledAt) || info.ModTime().After(time.Now()) {
		return ""
	}
	input, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return ""
	}
	defer input.Close()
	same := func() bool {
		opened, err := input.Stat()
		return err == nil && opened.Mode().IsRegular() && owned(opened) && os.SameFile(info, opened) && opened.Size() == size && opened.ModTime().Equal(info.ModTime())
	}
	if !same() {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(input, size+1))
	if err != nil || int64(len(data)) != size || !same() {
		return ""
	}
	return string(data)
}

func owned(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(os.Geteuid()) && info.Mode().Perm()&0022 == 0 && (info.IsDir() || st.Nlink == 1)
}
