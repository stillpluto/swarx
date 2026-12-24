package swarm

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/store"
)

const workerCommunicationRule = "Use worker_ask_lead for decisions. No delegation, merge, push, history rewrite or worktree deletion."

func writeWorkerContext(b *strings.Builder, t protocol.Task, w protocol.Worker, goalCovered bool) {
	fmt.Fprintf(b, "Swarx worker @%s (%s), task %q, round %d.\nWorkspace: %s (stay in this checkout).\n", w.Name, w.Role, t.Title, t.Round, w.WorktreePath)
	if !goalCovered && strings.TrimSpace(t.Goal) != "" {
		fmt.Fprintf(b, "Goal: %s\n", t.Goal)
	}
	for _, rule := range t.Conventions {
		fmt.Fprintf(b, "- %s\n", rule)
	}
	b.WriteString(workerCommunicationRule + "\n")
	b.WriteString("Never create or switch worktrees or branches. Ask lead about any conflict before editing. Progress cannot replace submission.\n")
	if t.Isolated {
		b.WriteString("Independent round. Keep findings private. Address ordinary messages only to lead.\n")
	}
	b.WriteString("worker_post(to) for useful updates only. End turn to wait. No polling.\n")
	b.WriteString("Independent review/investigation (read-only) or implementation: worker_submit(assignment_seq) once per assignment. Rework: same ID, changes only.\n")
	if w.Driver == protocol.AgentOpenCode {
		b.WriteString("In OpenCode Code Mode search for worker_submit and call the returned path under this session's swarx-prefixed server. Never guess a server name or use a shell to submit.\n")
	}
	b.WriteString("Target checks. Report outcome, evidence paths and risks (simple work ≤500 chars). Never repeat the report in progress or final text.\n")
	if w.Role == protocol.RoleVerifier {
		b.WriteString("Paired check: await and test exact worktree_path/ref_sha. Use worker_verdict(delivery_seq, result=pass/fail, summary). Combined check: test all requirements at assigned path/ref. Send review_assignment_seq and all delivery_seqs from covered_submits. On drift ask lead to reassign. No second report.\n")
	} else {
		if w.BranchName != "" {
			fmt.Fprintf(b, "Branch %s: submit uncommitted edits as a tree. Commit only if explicitly authorized.\n", w.BranchName)
		} else {
			b.WriteString("Keep shared edits uncommitted and unstaged; preserve others' changes. Only this checkout is captured. If another worktree is needed, ask lead before editing.\n")
		}
	}
}

func buildInitialWorkerPrompt(task protocol.Task, w protocol.Worker, assignment protocol.BoardPost, roster []protocol.Worker) string {
	var b strings.Builder
	writeWorkerContext(&b, task, w, strings.Contains(assignment.Body, strings.TrimSpace(task.Goal)))
	if !task.Isolated {
		b.WriteString("Team: @lead")
		for _, m := range roster {
			fmt.Fprintf(&b, ", @%s (%s)", m.Name, m.Role)
		}
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "Assignment #%d (%s):\n%s\n", assignment.Seq, assignment.MetaString("assignment_type"), assignment.Body)
	return b.String()
}

func (c *Coordinator) buildHandoffPrompt(ctx context.Context, t protocol.Task, w protocol.Worker, reason, extra string) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "Context handoff (%s).\n", reason)
	cur, err := c.store.GetMemberCursor(ctx, t.ID, w.ID)
	if err != nil {
		return "", err
	}
	// Pending messages are delivered separately by the runner. Rebuild only
	// this member's processed work, through the same visibility query as MCP.
	posts, err := c.store.VisibleBoard(ctx, t.ID, store.BoardQuery{Viewer: w.ID})
	if err != nil {
		return "", err
	}
	var history []protocol.BoardPost
	goalCovered := false
	for _, p := range posts {
		addressed := store.IsAddressedTo(p.Recipients, w.Name)
		ownVerdict := p.Kind == protocol.PostVerdict && slices.Contains(p.MetaStrings("target_worker_ids"), w.ID)
		if addressed && p.Seq > cur.LastProcessedSeq {
			continue
		} // will arrive as a queued notification
		if p.AuthorID == w.Name || addressed || ownVerdict {
			if p.Kind != protocol.PostProgress && p.Kind != protocol.PostMonitorPing {
				history = append(history, p)
				if p.Kind == protocol.PostAssignment && strings.Contains(truncatePromptBlock(p.Body, 4096), strings.TrimSpace(t.Goal)) {
					goalCovered = true
				}
			}
		}
	}
	writeWorkerContext(&b, t, w, goalCovered)
	if len(history) > 0 {
		b.WriteString("Prior assignments and outcomes:\n" + formatPostsForPrompt(history))
	}
	if extra != "" {
		fmt.Fprintf(&b, "\nAdditional instructions:\n%s\n", extra)
	}
	return b.String(), nil
}

func formatPostsForPrompt(posts []protocol.BoardPost) string {
	latest := make(map[int64]int64)
	for _, p := range posts {
		if p.Kind == protocol.PostRevision {
			latest[p.MetaInt64("assignment_seq")] = p.Seq
		}
	}
	var b strings.Builder
	for _, p := range posts {
		fmt.Fprintf(&b, "#%d [%s] @%s: %s\n", p.Seq, p.Kind, p.AuthorID, truncatePromptBlock(p.Body, 4096))
		if p.Kind == protocol.PostAssignment && p.Metadata["covered_submits"] == nil {
			fmt.Fprintf(&b, "assignment_seq=%d\n", p.Seq)
		}
		if p.Kind == protocol.PostRevision {
			assignmentSeq := p.MetaInt64("assignment_seq")
			fmt.Fprintf(&b, "This updates assignment #%d.", assignmentSeq)
			if len(strings.TrimSpace(p.Body)) > 4096 {
				fmt.Fprintf(&b, " Read full post via worker_read_board(seqs=[%d]).", p.Seq)
			}
			if latest[assignmentSeq] == p.Seq {
				fmt.Fprintf(&b, " Resubmit with assignment_seq=%d, revision_seq=%d.", assignmentSeq, p.Seq)
			}
			b.WriteByte('\n')
			continue
		}
		if p.RefSHA != "" {
			fmt.Fprintf(&b, "ref_sha: %s\n", p.RefSHA)
		}
		if len(p.Metadata) > 0 {
			data, _ := json.Marshal(p.Metadata)
			b.WriteString(truncatePromptBlock(string(data), 4096) + "\n")
		}
	}
	return b.String()
}

func truncateUTF8(s string, maxBytes int, suffix string, trimRight bool) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= len(suffix) {
		return utf8Prefix(s, maxBytes)
	}
	prefix := utf8Prefix(s, maxBytes-len(suffix))
	if trimRight {
		prefix = strings.TrimRight(prefix, " \t\r\n")
	}
	return prefix + suffix
}

func truncatePromptBlock(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if maxBytes <= 0 {
		return s
	}
	return truncateUTF8(s, maxBytes, "... (truncated)", true)
}

func truncateOneLine(s string, max int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " "))
	return truncateUTF8(s, max, "...", false)
}

func truncateActivityChunkText(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 3 {
		return s[len(s)-maxBytes:]
	}
	start := len(s) - (maxBytes - 3)
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return "..." + s[start:]
}

func utf8Prefix(s string, limit int) string {
	for limit > 0 && limit < len(s) && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}

func nonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
