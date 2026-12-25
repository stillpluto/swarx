package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mattn/go-isatty"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/profile"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/team"
)

func (a *invocation) cmdTeam(ctx context.Context, args []string) int {
	var req team.Request
	var taskID string
	var detach bool
	fs := a.newFlagSet("team")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), `Usage:
  swarx team                            Guided setup in this directory
  swarx team [flags] "goal"             Two separate reviews, shared files
  swarx team --fix [flags] "goal"       One writer and an independent verifier
  swarx team --task ID                  Follow a task using read-only snapshots

Quote the goal and put all flags before it. Both members use your accounts.
Review is a read-only instruction, not a filesystem sandbox. Fix edits in place.
Ctrl+C detaches. JSON returns the launch receipt or a single task report.`)
		fs.PrintDefaults()
	}
	fs.StringVar(&req.WorkspacePath, "workspace", "", "Project root (defaults to cwd)")
	fs.StringVar(&req.LeadAgent, "agent", "", "Client for self, agy, codex, claude, pi or opencode (defaults to the foreground client)")
	fs.StringVar(&req.Profile, "profile", "", "Allowed profile for both members (defaults to self)")
	fs.StringVar(&req.Reviewer, "reviewer", "", "Override second reviewer or verifier with another allowed profile")
	fs.StringVar(&req.ForegroundModel, "foreground-model", "", "Model ID for synthesized self, or current to read the active Codex or Antigravity turn")
	fs.BoolVar(&req.Fix, "fix", false, "Allow the builder to edit files in the shared workspace")
	fs.BoolVar(&req.DryRun, "dry-run", false, "Preview roles and profiles without creating a task or starting workers")
	fs.BoolVar(&detach, "detach", false, "Return after dispatch, or show one snapshot with --task")
	fs.StringVar(&taskID, "task", "", "Follow a task by ID (defaults to SWARX_TASK_ID)")
	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}
	for _, key := range []string{"SWARX_WORKER_ID", "SWARX_WORKER_TOKEN"} {
		if os.Getenv(key) != "" {
			return a.failArg("team is a foreground command. Use the worker tools in a worker session")
		}
	}
	flags := explicitFlags(fs)
	for _, k := range []string{"task", "agent", "profile", "reviewer", "foreground-model", "workspace"} {
		if flags[k] && strings.TrimSpace(fs.Lookup(k).Value.String()) == "" {
			return a.failArg("--%s cannot be empty", k)
		}
	}
	taskID, _ = a.resolveTaskIDFlag(ctx, taskID)
	input := &teamInput{ctx: ctx, out: a.Stdout}
	stdin, hasInput := a.Stdin.(*os.File)
	stdout, hasOutput := a.Stdout.(*os.File)
	if !a.jsonOut && hasInput && hasOutput && isatty.IsTerminal(stdin.Fd()) && isatty.IsTerminal(stdout.Fd()) {
		input.scanner = bufio.NewScanner(stdin)
	}
	if taskID != "" {
		if fs.NArg() != 0 || req.DryRun || req.Fix || req.WorkspacePath != "" || req.Profile != "" || req.Reviewer != "" || req.LeadAgent != "" || req.ForegroundModel != "" {
			return a.failArg("task %s already selected. Use team --task %s to follow it, or start a new team outside that task", taskID, taskID)
		}
		return a.followTeam(ctx, taskID, detach)
	}
	if fs.NArg() > 1 {
		return a.failArg("quote the goal as one argument and put all flags before it")
	}
	dir, err := filepath.Abs(a.defaultWorkspace(req.WorkspacePath))
	if err != nil {
		return a.fail(err)
	}
	req.WorkspacePath = dir
	guided := fs.NArg() == 0
	if guided {
		if input.scanner == nil {
			return a.failArg("provide a quoted goal, e.g. swarx team \"Review the export changes\"")
		}
		fmt.Fprintf(a.Stdout, "Swarx team  ·  %s\n", dir)
		var open []protocol.Task
		if len(args) == 0 {
			list, err := a.client().ListTasks(ctx, client.ListTasksFilter{WorkspacePath: dir})
			if err != nil {
				return a.fail(err)
			}
			for _, t := range list.Tasks {
				if !t.Status.Closed() {
					open = append(open, t)
					fmt.Fprintf(a.Stdout, "  /%d  %s  [%s]\n", len(open), t.Title, t.Label(t.Status))
					if len(open) == 5 {
						break
					}
				}
			}
		}
		if len(open) > 0 {
			req.Goal = input.ask("Enter a new goal or /number to resume: ")
			if n, err := strconv.Atoi(strings.TrimPrefix(req.Goal, "/")); strings.HasPrefix(req.Goal, "/") && err == nil {
				if n < 1 || n > len(open) {
					return a.failArg("choose a listed task or enter a new goal")
				}
				return a.followTeam(ctx, open[n-1].ID, false)
			}
		} else {
			req.Goal = input.ask("What should the team deliver? ")
		}
		if req.Goal != "" && !flags["fix"] {
			switch input.ask("1  Review only    2  Edit and verify    [1] ") {
			case "", "1":
			case "2":
				req.Fix = true
			default:
				return a.failArg("choose 1 or 2")
			}
		}
	} else {
		req.Goal = strings.TrimSpace(fs.Arg(0))
	}
	if req.Goal == "" {
		return a.failArg("a goal is required")
	}
	if req.LeadAgent == "" {
		host, _, _ := strings.Cut(foregroundSessionSource(), ":")
		switch {
		case slices.Contains(teamAgents, host):
			req.LeadAgent = host
		case req.Profile != "" && req.Profile != "self" && req.Reviewer != "self":
			req.LeadAgent = "shell"
		default:
			if err := a.pickTeamProfile(ctx, &req, input); err != nil {
				return a.fail(err)
			}
		}
	}
	if req.ForegroundModel == "current" {
		req.ForegroundModel, err = currentFrontendModel(profile.NormalizeAgent(req.LeadAgent))
		if err != nil {
			return a.fail(err)
		}
	}
	p, err := team.Prepare(ctx, a.client(), req)
	if err != nil {
		return a.fail(err)
	}
	if !a.jsonOut {
		printTeamPlan(a.Stdout, p)
	}
	if req.DryRun {
		return a.succeed(p, func(w io.Writer) {
			fmt.Fprintln(w, "Preview only. No task or workers started.")
			fmt.Fprintln(w, p.PreviewNote)
		})
	}
	if guided && !strings.EqualFold(input.ask("Start these two sessions? [y/N] "), "y") {
		fmt.Fprintln(a.Stdout, "Cancelled. No task created.")
		return 0
	}
	if err := p.Launch(ctx, a.client()); err != nil {
		return a.fail(err)
	}
	if a.jsonOut || detach {
		return a.succeed(p, func(w io.Writer) {
			fmt.Fprintf(w, "Dispatched %s\nFollow: swarx team --task %s\n", p.Task.ID, p.Task.ID)
		})
	}
	return a.followTeam(ctx, p.Task.ID, false)
}

type teamInput struct {
	ctx     context.Context
	out     io.Writer
	scanner *bufio.Scanner
}

// An interrupt while reading a terminal prompt must also detach the viewer.
func (in *teamInput) ask(prompt string) string {
	fmt.Fprint(in.out, prompt)
	line := make(chan string, 1)
	go func() {
		if in.scanner.Scan() {
			line <- strings.TrimSpace(in.scanner.Text())
		} else {
			line <- ""
		}
	}()
	select {
	case <-in.ctx.Done():
		return ""
	case s := <-line:
		return s
	}
}

func (a *invocation) pickTeamProfile(ctx context.Context, r *team.Request, in *teamInput) error {
	// Resolve self for each built-in client: a project can allow a named
	// profile for a driver while excluding that driver's self profile.
	type choice struct{ agent, profile, label string }
	var choices []choice
	var profiles []protocol.ProfileView
	for _, agent := range teamAgents {
		list, err := a.client().ListProfiles(ctx, protocol.ListProfilesRequest{WorkspacePath: r.WorkspacePath, LeadAgent: agent, IncludeDetect: true})
		if err != nil {
			return err
		}
		profiles = list.Profiles
		for _, v := range profiles {
			if v.ID != "self" || v.Agent != agent || !v.Available {
				continue
			}
			if slices.ContainsFunc(list.Candidates, func(c protocol.DetectedCLI) bool { return c.Agent == agent && c.ViaFallback }) {
				continue
			}
			choices = append(choices, choice{agent, r.Profile, "--agent " + agent})
		}
	}
	if r.Profile == "" && r.Reviewer != "self" && r.ForegroundModel == "" {
		for _, p := range profiles {
			if p.Available && p.ID != "self" {
				label := "--profile " + p.ID + " (" + strings.TrimSpace(p.Agent+" "+p.Model+" "+p.Thinking) + ")"
				choices = append(choices, choice{"shell", p.ID, label})
			}
		}
	}
	if len(choices) == 0 {
		return protocol.NewError(protocol.ErrDriverUnavailable, "no available team profile. Check swarx doctor and the project profile allowlist")
	}
	idx := 0
	if len(choices) > 1 {
		var options []string
		for i, c := range choices {
			options = append(options, fmt.Sprintf("%d  %s", i+1, c.label))
		}
		if in.scanner == nil {
			return protocol.Errorf(protocol.ErrInvalidArgument, "choose a team source:\n%s", strings.Join(options, "\n"))
		}
		fmt.Fprintln(a.Stdout, strings.Join(options, "\n"))
		n, err := strconv.Atoi(in.ask("Use which source for the team? "))
		if err != nil || n < 1 || n > len(choices) {
			return protocol.NewError(protocol.ErrInvalidArgument, "choose a listed number")
		}
		idx = n - 1
	}
	r.LeadAgent, r.Profile = choices[idx].agent, choices[idx].profile
	return nil
}

func printTeamPlan(w io.Writer, p *team.Plan) {
	mode := "Review  ·  private reports, shared files, no edits requested"
	if p.Mode == "fix" {
		mode = "Fix  ·  @builder edits in place, @check verifies each submission"
	}
	fmt.Fprintf(w, "\n%s\n%s\n%s\n", mode, p.WorkspacePath, p.Goal)
	for _, m := range p.Members {
		model := fallback(m.Model, "driver default")
		if m.Thinking != "" {
			model += " · " + m.Thinking
		}
		duty, _, _ := strings.Cut(m.Duty, ". ")
		fmt.Fprintf(w, "  @%-8s %s / %s  [%s]\n            %s.\n", m.Name, m.Agent, model, m.Profile, strings.TrimSuffix(duty, "."))
	}
	fmt.Fprintln(w)
}

var teamAgents = []string{protocol.AgentCodex, protocol.AgentAntigravity, protocol.AgentPi, protocol.AgentClaude, protocol.AgentOpenCode}

// Follow only changes to the daemon's display. Never advance the lead wait cursor.
func (a *invocation) followTeam(ctx context.Context, id string, once bool) int {
	var previous string
	for {
		snap, err := a.client().GetTask(ctx, id)
		if ctx.Err() != nil {
			return 0
		}
		if err != nil {
			return a.fail(err)
		}
		if once || a.jsonOut {
			return a.succeed(snap, func(w io.Writer) { printSnapshot(w, snap) })
		}
		var out bytes.Buffer
		printSnapshot(&out, snap)
		if text := out.String(); text != previous {
			fmt.Fprint(a.Stdout, text)
			previous = text
		}
		if snap.Task.Status.Closed() {
			return 0
		}
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(5 * time.Second):
		}
	}
}
