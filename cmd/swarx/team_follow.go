package main

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/worktree"
)

// Follow from the public snapshot and lead-visible board, without consuming
// wait events or claiming an existing lead's cursor.
type teamReport struct {
	Issue       string                       `json:"issue,omitempty"`
	State       string                       `json:"state"`
	Task        protocol.Task                `json:"task"`
	Workers     []protocol.Worker            `json:"workers"`
	Posts       []protocol.BoardPost         `json:"posts"`
	Questions   []protocol.BoardPost         `json:"pending_clarifications,omitempty"`
	Permissions []protocol.PermissionRequest `json:"pending_permissions,omitempty"`
	Pending     []protocol.BoardPost         `json:"pending_assignments,omitempty"`
}

func (a *invocation) followTeam(ctx context.Context, id string, once bool, input *teamInput) int {
	var posts []protocol.BoardPost
	var lastSeq int64
	var previous string
	start := time.Now()
	if !a.jsonOut && !once {
		fmt.Fprintf(a.Stdout, "Ctrl+C detaches. Resume with swarx team --task %s\n", id)
	}
	for {
		r, err := a.readTeam(ctx, id, posts, lastSeq)
		if ctx.Err() != nil {
			return 130
		}
		if err != nil {
			return a.fail(err)
		}
		if a.jsonOut {
			return a.succeed(r, nil)
		}
		if previous == "" {
			fmt.Fprintf(a.Stdout, "\n%s  ·  round %d  ·  approval=%s\n", id, r.Task.Round, r.Task.LeadApprovalMode)
			fmt.Fprintln(a.Stdout, r.Task.Title)
			if r.Task.LeadOwner != "" && r.Task.LeadOwner != currentLeadSource() {
				fmt.Fprintf(a.Stdout, "Viewing only. Lead: %s. Return to that session for lead actions.\n", r.Task.LeadOwner)
			}
		}
		posts = r.Posts
		for _, p := range posts {
			if p.Seq > lastSeq {
				lastSeq = p.Seq
				printTeamPost(a.Stdout, p)
			}
		}
		var members []string
		for _, w := range r.Workers {
			members = append(members, fmt.Sprintf("@%s %s", w.Name, w.Status))
		}
		line := strings.Join(append([]string{r.State}, members...), "  ·  ")
		if previous != line {
			fmt.Fprintf(a.Stdout, "[%s]  %s\n", time.Since(start).Round(time.Second), line)
			previous = line
		}
		if r.State != "working" || once {
			r.printActions(a.Stdout)
			interactive := !once && input.scanner != nil && r.Task.LeadOwner == currentLeadSource() && !r.Task.Status.Closed()
			if interactive && len(r.Questions) > 0 {
				q := r.Questions[0]
				body := input.ask(fmt.Sprintf("Reply to #%d (Enter to detach): ", q.Seq))
				if body != "" {
					_, err := a.client().Reply(ctx, id, protocol.ReplyRequest{AuthorID: protocol.MemberLead, ReplyToSeq: q.Seq, Body: body})
					if err != nil {
						return a.fail(err)
					}
					continue
				}
			}
			if interactive && r.State == "reports_ready" && strings.EqualFold(input.ask("Reviewed the results? Close this task? [y/N] "), "y") {
				current, err := a.readTeam(ctx, id, nil, 0)
				if err != nil {
					return a.fail(err)
				}
				if current.State != "reports_ready" || current.Task.Round != r.Task.Round || current.Posts[len(current.Posts)-1].Seq != lastSeq {
					fmt.Fprintln(a.Stdout, "The task changed. Review the latest state before closing.")
					continue
				}
				task, err := a.client().CompleteTask(ctx, id, protocol.CompleteTaskRequest{})
				if err != nil {
					return a.fail(err)
				}
				fmt.Fprintf(a.Stdout, "%s  ·  %s\n", task.ID, task.Status)
				return 0
			}
			if !once && (r.State == "needs_attention" || r.State == "needs_input" || r.Task.Status.Terminal()) {
				return 1
			}
			return 0
		}
		select {
		case <-ctx.Done():
			return 130
		case <-time.After(time.Second):
		}
	}
}

func (a *invocation) readTeam(ctx context.Context, id string, posts []protocol.BoardPost, since int64) (teamReport, error) {
	cli := a.client()
	var r teamReport
	s, err := cli.GetTask(ctx, id)
	if err != nil {
		return r, err
	}
	r.Task, r.Permissions, r.Pending = s.Task, s.PendingPermissions, s.PendingAssignments
	for _, w := range s.Workers {
		if w.Round == 0 || w.Round == s.Task.Round {
			r.Workers = append(r.Workers, w)
		}
	}
	if since < s.LatestBoardSeq {
		b, err := cli.ListBoard(ctx, id, client.ListBoardOptions{SinceSeq: since})
		if err != nil {
			return r, err
		}
		for _, p := range b.Posts {
			if p.Seq > s.LatestBoardSeq {
				break
			}
			if p.Kind == protocol.PostTaskReopened {
				posts = nil
			}
			posts = append(posts, p)
		}
	}
	r.Posts = posts
	if !s.Task.Status.Closed() && (s.Task.Status == protocol.TaskWaitingConfirmation || slices.ContainsFunc(r.Workers, func(w protocol.Worker) bool { return w.Status.Blocked() })) {
		inbox, err := cli.Inbox(ctx, id, protocol.MemberLead)
		if err != nil {
			return r, err
		}
		r.Questions = inbox.PendingClarifications
	}
	r.State = r.state(s.WorkerStates)
	if r.State == "reports_ready" {
		if err := r.checkVersion(ctx); err != nil {
			r.State = "needs_attention"
			r.Issue = err.Error()
		}
	}
	return r, nil
}

// A quiet process is not a delivery. Account for work already routed but not
// yet picked up (especially fail -> rework), and require formal evidence.
func (r teamReport) state(states []protocol.WorkerRuntimeState) string {
	if r.Task.Status.Closed() {
		return string(r.Task.Status)
	}
	if len(r.Questions) > 0 || len(r.Permissions) > 0 {
		return "needs_input"
	}
	if r.Task.Status != protocol.TaskActive {
		return "needs_attention"
	}
	active, unverified := false, false
	delivered := make(map[string]bool)
	for _, w := range r.Workers {
		if w.Status.Blocked() {
			return "needs_input"
		}
		if !w.Status.Active() && w.Status != protocol.WorkerIdle && w.Status != protocol.WorkerStopped {
			return "needs_attention"
		}
		active = active || w.Status.Active()
		for _, st := range states {
			if st.WorkerID != w.ID {
				continue
			}
			unverified = unverified || st.UnverifiedSubmitSeq != 0
			for _, p := range r.Posts {
				if w.Status != protocol.WorkerStopped && p.Seq > st.Cursor.LastProcessedSeq && slices.Contains(p.Recipients, w.Name) &&
					(p.Kind == protocol.PostAssignment || p.Kind == protocol.PostSubmitVerify || p.Kind == protocol.PostVerifyFail || p.Kind == protocol.PostReply) {
					active = true
				}
			}
		}
	}
	if active {
		return "working"
	}
	if unverified || len(r.Pending) > 0 || len(r.Workers) < 2 {
		return "needs_attention"
	}
	for _, p := range r.Posts {
		switch p.Kind {
		case protocol.PostReviewPass:
			delivered[p.AuthorID] = true
		case protocol.PostVerifyPass:
			if p.MetaInt64("submit_post_seq") > 0 && p.MetaInt64("assignment_seq") > 0 {
				delivered[p.AuthorID] = true
				delivered[p.MetaString("target_worker_name")] = true
			}
		}
	}
	for _, w := range r.Workers {
		if !delivered[w.Name] {
			return "needs_attention"
		}
	}
	return "reports_ready"
}

// Verify the latest shared delivery again when the lead returns. Individual
// verification is a statement about a submission, not future local edits.
func (r teamReport) checkVersion(ctx context.Context) error {
	seen := make(map[string]bool)
	for _, p := range slices.Backward(r.Posts) {
		if p.Kind != protocol.PostReviewPass && p.Kind != protocol.PostSubmitVerify {
			continue
		}
		if seen[p.AuthorID] {
			continue
		}
		seen[p.AuthorID] = true
		if p.MetaString("branch_name") != "" {
			continue
		}
		h := worktree.Handle{Path: p.MetaString("worktree_path"), Shared: true, VerifyPaths: p.MetaStrings("verify_paths")}
		if p.Kind == protocol.PostReviewPass && strings.HasPrefix(p.RefSHA, "scope:") {
			h.VerifyPaths = []string{"."}
		}
		if err := worktree.VerifySharedAnchor(ctx, h, p.RefSHA); err != nil {
			return fmt.Errorf("cannot confirm the workspace for #%d. Request a fresh check before accepting: %w", p.Seq, err)
		}
	}
	return nil
}

func printTeamPost(out io.Writer, p protocol.BoardPost) {
	switch p.Kind {
	case protocol.PostBrief:
		return
	case protocol.PostAssignment:
		fmt.Fprintf(out, "#%d  %s → @%s\n", p.Seq, p.MetaString("assignment_type"), p.MetaString("target_worker_name"))
	default:
		fmt.Fprintf(out, "\n#%d  @%s  %s", p.Seq, p.AuthorID, p.Kind)
		if seq := p.MetaInt64("submit_post_seq"); seq > 0 {
			fmt.Fprintf(out, " for #%d", seq)
		}
		if p.RefSHA != "" {
			fmt.Fprintf(out, "  %s", p.RefSHA)
		}
		fmt.Fprintf(out, "\n%s\n", p.Body)
		if p.Evidence != "" && p.Evidence != p.Body {
			fmt.Fprintln(out, p.Evidence)
		}
		if p.Kind == protocol.PostSubmitVerify {
			for _, key := range []string{"changed_files", "sample_paths", "verify_commands"} {
				for _, v := range p.MetaStrings(key) {
					fmt.Fprintf(out, "  %s  %s\n", key, v)
				}
			}
		}
	}
}

func (r teamReport) printActions(out io.Writer) {
	id := r.Task.ID
	if r.Task.Status.Closed() {
		return
	}
	for _, w := range r.Workers {
		if r.State != "reports_ready" && (w.Status == protocol.WorkerStopped || w.Status == protocol.WorkerFailed || w.Status == protocol.WorkerQuotaExhausted) {
			fmt.Fprintf(out, "@%s %s\n  swarx retry --task %s --worker %s\n", w.Name, w.LastError, id, w.ID)
		}
	}
	for _, q := range r.Questions {
		fmt.Fprintf(out, "@%s asks: %s\n  swarx reply --task %s --reply-to %d --body '…'\n", q.AuthorID, q.Body, id, q.Seq)
	}
	for _, p := range r.Permissions {
		fmt.Fprintf(out, "Permission: %s  %s\n  swarx approve --task %s --id %s --decision <allow|deny>\n", p.ToolName, p.CommandOrPath, id, p.ID)
	}
	switch r.State {
	case "reports_ready":
		if slices.ContainsFunc(r.Workers, func(w protocol.Worker) bool { return w.Role == protocol.RoleFixer }) {
			fmt.Fprintf(out, "Inspect current changes: swarx diff --task %s\n", id)
		}
		fmt.Fprintf(out, "Reports are for the versions above. After final review: swarx complete --task %s\n", id)
	case "needs_attention":
		if r.Issue != "" {
			fmt.Fprintln(out, r.Issue)
		}
		for _, p := range r.Pending {
			fmt.Fprintf(out, "Open #%d · @%s · %s\n", p.Seq, p.MetaString("target_worker_name"), p.MetaString("assignment_type"))
		}
		fmt.Fprintf(out, "Inspect unresolved work: swarx status --task %s\n", id)
	case "working":
		fmt.Fprintf(out, "Follow: swarx team --task %s\n", id)
	}
}
