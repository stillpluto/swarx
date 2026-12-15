package evidence

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/stillpluto/swarx/internal/policy"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/store"
)

const (
	ScopeTests = "tests"
	ScopeTools = "tools"
)

var (
	goTestCommand = regexp.MustCompile(`^go[ \t]+test(?:[ \t]+-count=1)?(?:[ \t]+-run(?:[ \t]+|=)Test[A-Za-z0-9_]+)?(?:[ \t]+\.(?:/\.\.\.)?)?$`)
	exitLine      = regexp.MustCompile(`^(?:Duration: [^\n]+\n)?Command exited with code (-?[0-9]+)\.\r?\n`)
	diagnostic    = regexp.MustCompile(`(?i)\b(?:warn(?:ing)?|error|failed|failure|conflict|invalid|diagnostic|denied)\b`)
	sensitive     = regexp.MustCompile(`(?i)` + strings.Join([]string{
		`(?:^|[/\\\s"'=:])\.(?:env|pi|gemini|codex|claude|docker|opencode)(?:[/\\.\s:"']|$)`,
		`(?:^|[/\\])(?:credentials|auth\.json|id_rsa|id_ed25519)\b`,
		`-----BEGIN [^\n]*PRIVATE KEY`,
		`(?:api[_-]?key|access[_-]?key(?:[_-]?id)?|secret(?:[_-]?key)?|password|passwd|token|authorization|cookie|signature|x-amz-credential)["']?\s*[:=]`,
		`\bbearer\s+\S+|://[^\s/]+:[^\s/]+@`,
		`\b(?:sk-[a-z0-9_-]{8,}|gh[pousr]_[a-z0-9_]+|github_pat_\S+|(?:AKIA|ASIA)[0-9A-Z]{16}|xox[baprs]-[a-z0-9-]+|AIza[0-9a-z_-]{35})`,
		`\beyJ[a-z0-9_-]+\.eyJ[a-z0-9_-]+\.[a-z0-9_-]+`,
		`[?&](?:sig|signature|x-amz-signature|x-goog-signature|access_token|api_key|key|auth|jwt)=`,
		`(?m)^> [a-zA-Z][a-zA-Z0-9-]*:\s`,
		`(?m)^Task task_[a-f0-9]+ round [0-9]+: collection=(?:true|false),`,
		`worker_search_context|\bswarx\s+(?:context|board|post|inbox|status)\b`,
	}, "|"))
	privateRequest  = regexp.MustCompile(`(?i)\b(?:curl|wget|http|https)\b[^\r\n|;]*\s(?:-u\S*|-b|-H|--header|--user|--cookie|--password|--http-password)(?:\s|=|$)`)
	selfCommand     = regexp.MustCompile(`(?i)(?:^|[\s/\\'";|&$()])swarx(?:d|\.exe)?(?:$|[\s'";|&()])`)
	excludedCommand = regexp.MustCompile(`(?i)(?:^|[\s/\\'";|&$()])(?:printenv|setenv|export|declare|env|set|Get-ChildItem\s+env:)(?:$|[\s'";|&()])|\b(?:os\.environ|process\.env|os\.Getenv)\b|(?:^|\s)(?:--user|--password|--oauth2-bearer|--cookie|--netrc|--api-key|--token)(?:\s|=)`)
)

// Ignore our own calls before recording a skip, so status and import
// cannot displace a real collection diagnostic.
func Feedback(e protocol.ContextIngestRequest) bool {
	return selfCommand.MatchString(e.Command) || (kind(e) == "mcp" && (strings.Contains(strings.ToLower(e.ToolName), "swarx") || strings.Contains(strings.ToLower(e.Server), "swarx")))
}

func binaryControl(r rune) bool {
	return r < ' ' && !strings.ContainsRune("\t\r\n\f\b\x1b", r)
}

func excluded(s string) bool {
	return s != "" && (!utf8.ValidString(s) || strings.ContainsFunc(s, binaryControl) || sensitive.MatchString(s) || policy.ContainsCredentialPath(s))
}

// Native tool names are allowlisted; shell programs are not. Classification
// of the program only contributes search hints, never eligibility.
func kind(e protocol.ContextIngestRequest) string {
	switch e.ToolName {
	case "run_command", "Bash", "bash", "exec_command", "PowerShell", "powershell":
		return "shell"
	case "read_file", "Read", "read":
		return "file"
	case "Grep", "Glob", "grep", "glob", "ls", "find", "list", "list_directory", "grep_search", "find_by_name":
		return "find"
	case "search_web", "read_url_content", "view_content_chunk", "WebSearch", "WebFetch", "webfetch", "websearch", "browser_get_dom", "browser_get_text", "browser_read_page":
		return "web"
	case "write_file", "edit_file", "Write", "Edit", "write", "edit", "apply_patch":
		return "diagnostic"
	case "manage_task":
		return "background"
	case "call_mcp_tool", "list_resources", "read_resource":
		return "mcp"
	}
	if strings.HasPrefix(e.ToolName, "mcp_") ||
		(e.Host == protocol.AgentOpenCode && strings.Contains(e.ToolName, "_")) {
		return "mcp"
	}
	return ""
}

func ValidServer(s string) bool {
	server, tool, specific := strings.Cut(s, "/")
	return ValidID(server) && (!specific || ValidID(tool)) && !strings.Contains(strings.ToLower(s), "swarx") && !excluded(s)
}

func mcpSource(e protocol.ContextIngestRequest, allowed []string) string {
	if len(allowed) == 0 || strings.Contains(strings.ToLower(e.ToolName), "swarx") {
		return ""
	}
	server, tool := e.Server, e.Tool
	switch {
	case strings.HasPrefix(e.ToolName, "mcp__"):
		server, tool, _ = strings.Cut(strings.TrimPrefix(e.ToolName, "mcp__"), "__")
	case strings.HasPrefix(e.ToolName, "mcp_") || e.Host == protocol.AgentOpenCode:
		// OpenCode can report server_tool. A single separator elsewhere
		// also makes a_b_c ambiguous between a/b_c and a_b/c.
		name := strings.TrimPrefix(e.ToolName, "mcp_")
		if strings.Count(name, "_") != 1 || e.Host == protocol.AgentOpenCode {
			for _, entry := range allowed {
				if s, t, ok := strings.Cut(entry, "/"); ok && name == s+"_"+t {
					return entry
				}
			}
			return ""
		}
		server, tool, _ = strings.Cut(name, "_")
	case e.ToolName != "call_mcp_tool":
		tool = e.ToolName
	}
	pair := server + "/" + tool
	if !ValidServer(pair) || (!slices.Contains(allowed, server) && !slices.Contains(allowed, pair)) {
		return ""
	}
	return pair
}

func projectPath(root, cwd, path string) string {
	if path == "" || strings.HasPrefix(path, "~") || strings.HasPrefix(path, "$") || excluded(path) {
		return ""
	}
	resolved, err := policy.ResolvePath(path, cwd, "")
	if err != nil {
		return ""
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil || !filepath.IsLocal(rel) || excludedImportPath(rel) {
		return ""
	}
	return filepath.ToSlash(rel)
}

func publicHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !ValidID(u.Hostname()) || excluded(u.Hostname()) {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// ImportSource drops URI paths, fragments, credentials and queries. Other
// labels are short local identifiers, not arbitrary command lines.
func ImportSource(label string) string {
	if strings.Contains(label, "://") {
		return publicHost(label)
	}
	if len(label) > 256 || strings.TrimSpace(label) == "" || excluded(label) || strings.ContainsFunc(label, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune(" ._-", r)
	}) {
		return ""
	}
	return strings.TrimSpace(label)
}

var (
	word        = regexp.MustCompile(`"[^"]*"|'[^']*'|[^\s;|&<>]+`)
	safeName    = regexp.MustCompile(`^[\p{L}\p{N}_.+@ -]{1,100}$`)
	testName    = regexp.MustCompile(`^Test[A-Za-z0-9_]+$`)
	packagePath = regexp.MustCompile(`^\./[a-zA-Z0-9_./-]+$`)
)

// This is deliberately not a shell evaluator. Extract a basename, common
// test identifiers and existing project paths only. Never index a whole argv.
func commandSource(root, cwd, line string) string {
	tokens := word.FindAllString(line, 48)
	if len(tokens) == 0 {
		return ""
	}
	program := filepath.Base(strings.Trim(tokens[0], `"'`))
	var names []string
	if safeName.MatchString(program) && program != "." && program != ".." {
		names = append(names, program)
	}
	for i, t := range tokens[1:] {
		t = strings.Trim(t, `"'`)
		if t == "-c" || t == "-e" || t == "--eval" || t == "--" && i == 0 {
			break
		}
		if i == 0 && ((program == "go" && t == "test") || (program == "git" && slices.Contains([]string{"show", "diff", "status", "log", "blame"}, t))) {
			names = append(names, t)
			continue
		}
		if host := publicHost(t); host != "" {
			names = append(names, host)
			continue
		}
		if program == "go" && (testName.MatchString(strings.TrimPrefix(t, "-run=")) || packagePath.MatchString(t)) {
			names = append(names, strings.TrimPrefix(t, "-run="))
			continue
		}
		if len(t) > 256 || strings.HasPrefix(t, "-") || strings.ContainsAny(t, "=$(){}") {
			continue
		}
		if !strings.ContainsAny(t, "/.") && !slices.Contains([]string{"cat", "head", "tail", "sed", "less", "bat", "more", "jq", "grep", "rg", "ls", "find"}, program) {
			continue
		}
		if path := projectPath(root, cwd, t); path != "" {
			if fi, err := os.Stat(filepath.Join(root, path)); err == nil && fi.Mode().IsRegular() {
				names = append(names, path)
			}
		}
	}
	return strings.Join(names, " ")
}

func readRange(e protocol.ContextIngestRequest) string {
	if e.ByteOffset != nil {
		return fmt.Sprintf("byte %d", *e.ByteOffset)
	}
	if e.Start != nil || e.End != nil {
		start := max(value(e.Start), 1)
		if e.End != nil {
			return fmt.Sprintf("lines %d-%d", start, *e.End)
		}
		return fmt.Sprintf("from line %d", start)
	}
	return ""
}

// Prepare validates the complete visible result before cutting a snippet or
// deriving a source. Unknown receipts are never turned into observations.
func (files HostFiles) Prepare(e protocol.ContextIngestRequest, root, scope string, servers []string) (store.ContextObservation, string) {
	var o store.ContextObservation
	if !Normalize(&e) || Feedback(e) {
		return o, "unsupported event"
	}
	if scope != ScopeTools && !(scope == ScopeTests && e.Host == "agy" && e.ToolName == "run_command" && goTestCommand.MatchString(e.Command)) {
		return o, "outside scope"
	}
	cwd := root
	if e.Cwd != "" {
		rel := projectPath(root, root, e.Cwd)
		if rel == "" || scope == ScopeTests && rel != "." {
			return o, "outside project"
		}
		cwd = filepath.Join(root, rel)
	}
	k := kind(e)
	body, missing := visibleOutput(e)
	if k == "shell" || k == "background" {
		if strings.TrimSpace(e.Command) == "" || excludedCommand.MatchString(e.Command) || privateRequest.MatchString(e.Command) {
			return o, "excluded command"
		}
	}
	if excluded(e.Command) || excluded(e.Path) || excluded(e.ToolName) || excluded(body) || excluded(e.ToolCallID) || excluded(e.ConversationID) {
		return o, "excluded output"
	}
	if scope == ScopeTools && k == "shell" && missing != "" {
		if full, from := files.recoverOutput(e, root, body); from != "" {
			// A secret in the hidden portion vetoes the entire observation.
			if excluded(full) {
				return o, "excluded output"
			}
			body, missing, o.RecoveredFrom = full, "", from
		}
	}
	if e.Host == "agy" && (k == "shell" || k == "background") {
		if strings.HasPrefix(body, "Command ID:") || strings.HasPrefix(body, "Task ID:") {
			return o, "no completed command output"
		}
		m := exitLine.FindStringSubmatch(body)
		_, output, ok := strings.Cut(body, "Command output:\n")
		if !ok || m == nil || strings.TrimSpace(output) == "" {
			if scope == ScopeTests || !e.Failed || strings.TrimSpace(body) == "" {
				return o, "no completed command output"
			}
		} else {
			code, err := strconv.Atoi(m[1])
			if err != nil {
				return o, "invalid exit code"
			}
			e.ExitCode = &code
			body = output
		}
	}
	if strings.TrimSpace(body) == "" {
		return o, "no visible text"
	}
	o.Host, o.ToolName, o.ExitCode = e.Host, e.ToolName, e.ExitCode
	switch k {
	case "shell", "background":
		o.Source = commandSource(root, cwd, e.Command)
	case "diagnostic", "file", "find":
		if k == "diagnostic" && !e.Failed && !diagnostic.MatchString(body) {
			return o, "no diagnostics"
		}
		if e.Path != "" || k == "file" {
			o.Source = projectPath(root, cwd, e.Path)
			if o.Source == "" {
				return o, "outside project"
			}
		}
		if e.Host == "opencode" && strings.HasPrefix(body, "<path>") {
			if _, rest, ok := strings.Cut(body, "</path>\n"); ok {
				body = rest
			}
		}
		o.Range = readRange(e)
	case "web":
		if e.ToolName == "search_web" || e.ToolName == "WebSearch" || e.ToolName == "websearch" {
			o.Source = "search summary"
		} else {
			o.Source = "web content"
		}
		if ValidID(e.Path) {
			o.Source += " " + e.Path
		}
	case "mcp":
		o.Source = mcpSource(e, servers)
		if o.Source == "" {
			return o, "MCP source not shared"
		}
	default:
		return o, "unsupported tool"
	}
	if len(o.Source) > 512 && k == "shell" {
		// Many matching paths must not disqualify otherwise useful output.
		o.Source, _, _ = strings.Cut(o.Source, " ")
	}
	if len(o.Source) > 512 || excluded(o.Source) {
		return o, "excluded source"
	}
	o.Completeness = "full"
	if o.Range != "" {
		o.Completeness = "range"
	}
	if missing != "" {
		o.Missing = missing
		o.Completeness = "preview"
		o.Truncated = true
	}
	limit := store.ContextObservationMaxBytes
	if scope == ScopeTests {
		limit = 32 << 10
	}
	if len(body) > limit {
		body = shorten(body, limit)
		o.Truncated = true
		o.Completeness = "truncated"
		if o.Missing != "" && o.Missing != "middle" {
			o.Missing = "unknown"
		} else {
			o.Missing = "middle"
		}
	}
	o.Body = body
	return o, ""
}

func shorten(s string, limit int) string {
	const marker = "\n[... truncated ...]\n"
	left := (limit - len(marker)) / 2
	right := len(s) - left
	for !utf8.RuneStart(s[left]) {
		left--
	}
	for !utf8.RuneStart(s[right]) {
		right++
	}
	return s[:left] + marker + s[right:]
}

// Imported text is checked against the same exclusion rules as tool output.
func Import(source, body string) (store.ContextObservation, string) {
	if strings.TrimSpace(body) == "" || excluded(source) || excluded(body) || len(body) > store.ContextObservationMaxBytes {
		return store.ContextObservation{}, "excluded output"
	}
	return store.ContextObservation{Source: source, Body: body, ToolName: "import", Completeness: "full"}, ""
}
