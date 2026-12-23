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

const workerCommunicationRule = "Route user decisions through worker_ask_lead. Do not spawn private subagents, merge, push, rewrite history, or delete worktrees."

func writeWorkerContext(b *strings.Builder, t protocol.Task, w protocol.Worker) {
	fmt.Fprintf(b, "You are background worker @%s (%s) in Swarx task %q, round %d.\nGoal: %s\nWorkspace: %s\n", w.Name, w.Role, t.Title, t.Round, t.Goal, w.WorktreePath)
	for _, rule := range t.Conventions {
		fmt.Fprintf(b, "- %s\n", rule)
	}
	b.WriteString(workerCommunicationRule + "\n")
	if t.Isolated {
		b.WriteString("Independent round. Keep findings private. Address ordinary messages only to lead.\n")
	}
	b.WriteString("Use worker_post for progress. Use to for explicit recipients. Mentions in text do not wake anyone. Read evidence with worker_read_board by seq or cursor, and inspect changes with worker_diff. Do not poll. End your turn when waiting.\n")
	if w.Role == protocol.RoleVerifier {
		b.WriteString("Wait for an assigned delivery. Independently check its exact version in the submitted worktree_path. Use worker_verdict with delivery_seq, result pass or fail, and a summary of evidence. For a combined check, test all covered requirements at the review post's worktree_path and ref_sha (shared tree or isolated commit). Send review_assignment_seq equal to the review post number and delivery_seqs from covered_submits. If inputs changed, ask lead to reassign. A verdict completes your paired check.\n")
	} else {
		b.WriteString("For review or investigation, stay read-only. Deliver reports and implementations with worker_submit using assignment_seq and a summary of evidence. On fail or revision, repair and submit again under the same assignment. Each submission gets a new delivery number.\n")
		if w.BranchName != "" {
			fmt.Fprintf(b, "Your branch is %s. Before submitting code it must contain a clean new commit. Commit only if explicitly authorized. For comparison without commit permission, keep the draft uncommitted. Use worker_post with to=[\"lead\"] to report the assignment number, changed files and checks. End the turn without submitting an old HEAD.\n", w.BranchName)
		} else {
			b.WriteString("Keep shared changes uncommitted and preserve others' edits. Do not stage files.\n")
		}
	}
}

func buildInitialWorkerPrompt(task protocol.Task, w protocol.Worker, assignment protocol.BoardPost, roster []protocol.Worker) string {
	var b strings.Builder
	writeWorkerContext(&b, task, w)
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
	writeWorkerContext(&b, t, w)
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
	for _, p := range posts {
		addressed := store.IsAddressedTo(p.Recipients, w.Name)
		ownVerdict := p.Kind == protocol.PostVerdict && slices.Contains(p.MetaStrings("target_worker_ids"), w.ID)
		if addressed && p.Seq > cur.LastProcessedSeq {
			continue
		} // will arrive as a queued notification
		if p.AuthorID == w.Name || addressed || ownVerdict {
			if p.Kind != protocol.PostProgress && p.Kind != protocol.PostMonitorPing {
				history = append(history, p)
			}
		}
	}
	if len(history) > 0 {
		b.WriteString("Prior assignments and outcomes:\n" + formatPostsForPrompt(history))
	}
	if extra != "" {
		fmt.Fprintf(&b, "\nAdditional instructions:\n%s\n", extra)
	}
	return b.String(), nil
}

func formatPostsForPrompt(posts []protocol.BoardPost) string {
	var b strings.Builder
	for _, p := range posts {
		fmt.Fprintf(&b, "#%d [%s] @%s: %s\n", p.Seq, p.Kind, p.AuthorID, truncatePromptBlock(p.Body, 4096))
		if p.Kind == protocol.PostRevision {
			fmt.Fprintf(&b, "This updates assignment #%d. Reuse that assignment_seq.\n", p.MetaInt64("assignment_seq"))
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
