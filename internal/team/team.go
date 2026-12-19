// Package team composes the existing lead operations into two small workflows.
// The daemon remains authoritative for dispatch, delivery, and verification.
package team

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/stillpluto/swarx/internal/profile"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/worktree"
)

type Backend interface {
	ListProfiles(context.Context, protocol.ListProfilesRequest) (*protocol.ListProfilesResponse, error)
	CreateTask(context.Context, protocol.CreateTaskRequest) (*protocol.CreateTaskResponse, error)
	SpawnWorker(context.Context, string, protocol.SpawnWorkerRequest) (*protocol.SpawnWorkerResponse, error)
}

type Request struct {
	WorkspacePath   string `json:"workspace_path" mcp:"Project directory, defaults to the server working directory."`
	LeadAgent       string `json:"lead_agent" mcp:"Foreground client for self (agy, codex, claude, pi or opencode)."`
	Goal            string `json:"goal" mcp:"Goal, scope and observable acceptance criteria." required:"nonblank"`
	Fix             bool   `json:"fix,omitempty" mcp:"Allow one writer in the shared workspace and pair it with a verifier. Omit for two independent review assignments."`
	Profile         string `json:"profile,omitempty" mcp:"Allowlisted profile for the first member. Defaults to self."`
	Reviewer        string `json:"reviewer,omitempty" mcp:"Allowlisted second reviewer or verifier profile. Defaults to the first member's profile."`
	ForegroundModel string `json:"foreground_model,omitempty" mcp:"Exact foreground model for synthesized self. Otherwise the driver chooses its default."`
	DryRun          bool   `json:"dry_run,omitempty" mcp:"Preview the plan without creating tasks or starting workers."`
}

type Member struct {
	Name            string                  `json:"name"`
	Role            protocol.WorkerRole     `json:"role"`
	Profile         string                  `json:"profile"`
	Agent           string                  `json:"agent"`
	Model           string                  `json:"model,omitempty"`
	Thinking        string                  `json:"thinking,omitempty"`
	Duty            string                  `json:"duty"`
	Verifier        string                  `json:"verifier,omitempty"`
	Assignment      protocol.AssignmentType `json:"assignment_type,omitempty"`
	WorkerID        string                  `json:"worker_id,omitempty"`
	AssignmentSeq   int64                   `json:"assignment_seq,omitempty"`
	foregroundModel string
}

type Plan struct {
	PreviewNote   string         `json:"preview_note,omitempty"`
	WorkspacePath string         `json:"workspace_path"`
	Goal          string         `json:"goal"`
	Mode          string         `json:"mode"`
	Members       []Member       `json:"members"`
	Task          *protocol.Task `json:"task,omitempty"`
	leadAgent     string
}

const (
	trace     = "Trace the affected code and its callers. Check correctness and compatibility against the goal. Cite concrete file locations and inputs."
	probe     = "Check the goal from the user's entry point. Exercise a normal case and a counterexample. Report reproducible steps, expected and observed results."
	implement = "Reproduce the problem, make the smallest change that meets the goal and run targeted checks. Submit with the assignment number, changed paths and reproducible commands. On failure, fix and resubmit the same assignment."
	verify    = "Independently verify each submission from @builder, including a boundary case. Wait for a submission before testing its exact version against the goal. Report the submission number, actual results and any failing reproducer via worker_verdict. Recheck each resubmission."
)

// Prepare performs passive discovery only. Never infer a preset from list order
// or ask other providers for their model catalogs.
func Prepare(ctx context.Context, b Backend, r Request) (*Plan, error) {
	r.Goal = strings.TrimSpace(r.Goal)
	r.LeadAgent = profile.NormalizeAgent(r.LeadAgent)
	r.Profile = cmp.Or(strings.TrimSpace(r.Profile), "self")
	r.Reviewer = cmp.Or(strings.TrimSpace(r.Reviewer), r.Profile)
	r.ForegroundModel = strings.TrimSpace(r.ForegroundModel)
	if r.Goal == "" || strings.TrimSpace(r.WorkspacePath) == "" || r.LeadAgent == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "goal, workspace_path and lead_agent are required")
	}
	dir, err := filepath.Abs(r.WorkspacePath)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return nil, protocol.Errorf(protocol.ErrInvalidArgument, "workspace is not an accessible directory: %s", dir)
	}
	if repo, err := worktree.NewManager(dir); err == nil {
		if _, err := repo.MainHeadSHA(ctx); err != nil {
			return nil, protocol.WrapError(protocol.ErrInvalidArgument, "Git workspace needs a valid initial commit before team launch", err)
		}
	}
	r.WorkspacePath = dir
	p := &Plan{WorkspacePath: r.WorkspacePath, Goal: r.Goal, leadAgent: r.LeadAgent, Mode: "review", Members: []Member{
		{Name: "trace", Role: protocol.RoleGeneral, Duty: trace, Assignment: protocol.AssignmentReview, Profile: r.Profile},
		{Name: "probe", Role: protocol.RoleGeneral, Duty: probe, Assignment: protocol.AssignmentReview, Profile: r.Reviewer},
	}}
	if r.Fix {
		p.Mode = "fix"
		p.Members = []Member{
			{Name: "check", Role: protocol.RoleVerifier, Profile: r.Reviewer, Duty: verify, Assignment: protocol.AssignmentReview},
			{Name: "builder", Role: protocol.RoleFixer, Profile: r.Profile, Duty: implement, Verifier: "check", Assignment: protocol.AssignmentImplementation},
		}
	}
	list, err := b.ListProfiles(ctx, protocol.ListProfilesRequest{WorkspacePath: p.WorkspacePath, LeadAgent: p.leadAgent, TaskAllowlist: p.profiles(), IncludeDetect: true})
	if err != nil {
		return nil, err
	}
	usedModel := false
	for i := range p.Members {
		m := &p.Members[i]
		idx := slices.IndexFunc(list.Profiles, func(v protocol.ProfileView) bool { return v.ID == m.Profile })
		if idx < 0 {
			return nil, protocol.Errorf(protocol.ErrProfileNotAllowed, "profile %q is missing or outside the project allowlist. Choose an allowed profile with --profile or --reviewer", m.Profile)
		}
		v := list.Profiles[idx]
		if !v.Available {
			return nil, protocol.Errorf(protocol.ErrDriverUnavailable, "profile %q requires a working %s driver. Check swarx doctor", v.ID, v.Agent)
		}
		m.Agent, m.Model, m.Thinking = v.Agent, v.Model, v.Thinking
		if v.ID == "self" && v.Source == "synthesized" {
			if !slices.ContainsFunc(list.Candidates, func(c protocol.DetectedCLI) bool { return c.Agent == v.Agent && c.Authorized }) {
				return nil, protocol.NewError(protocol.ErrProfileNotAllowed, "choose an explicit allowed profile for this driver")
			}
			for _, c := range list.Candidates {
				if c.Agent == v.Agent && c.ViaFallback {
					return nil, protocol.Errorf(protocol.ErrDriverUnavailable, "install %s locally for automatic team launch, or select a configured profile", c.ACPBinary)
				}
			}
			m.foregroundModel, m.Model, usedModel = r.ForegroundModel, r.ForegroundModel, true
		} else if v.ID == "self" && v.Agent != p.leadAgent {
			return nil, protocol.Errorf(protocol.ErrConflict, "configured self uses %s, not %s. Select a matching profile", v.Agent, p.leadAgent)
		}
	}
	if !usedModel && r.ForegroundModel != "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "foreground_model requires a synthesized self member")
	}
	if r.DryRun {
		p.PreviewNote = "Local configuration and driver paths checked. Model availability, login and quota are unverified until launch."
	}
	return p, nil
}

func (p *Plan) profiles() []string {
	return slices.Compact([]string{p.Members[0].Profile, p.Members[1].Profile})
}

func (p *Plan) Launch(ctx context.Context, b Backend) error {
	title := []rune(strings.Join(strings.Fields(p.Goal), " "))
	if len(title) > 72 {
		title = append(title[:71], '…')
	}
	rules := []string{"Preserve existing work. No commits, staging, merges, pushes or delegation. Keep temporary artifacts outside the project. Report in the language of the goal."}
	if p.Mode == "review" {
		rules = append(rules, "Read-only review. Do not change the workspace. Work independently. Report failures with evidence, and explicitly state any untested assumptions.")
	} else {
		rules = append(rules, "Only @builder may edit the shared workspace. @check must not edit it.")
	}
	created, err := b.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: p.WorkspacePath, Title: string(title), Goal: p.Goal, LeadAgent: p.leadAgent,
		AllowedProfiles: p.profiles(), WorktreeMode: protocol.WorktreeOff, Conventions: rules,
		Isolated: p.Mode == "review", CheckWriterSlot: p.Mode == "fix",
	})
	if err != nil {
		return err
	}
	p.Task = &created.Task
	id := p.Task.ID
	partial := func(step string, err error) error {
		return protocol.Errorf(protocol.CodeOf(err), "task %s: %s failed (%v). Inspect this task before retrying: swarx status --task %s", id, step, err, id).WithDetails(map[string]any{"task_id": id, "step": step, "members": p.Members})
	}
	if p.Mode == "review" && !p.Task.Isolated {
		return partial("isolate", protocol.NewError(protocol.ErrConflict, "board isolation not confirmed"))
	}
	// In fix mode, register the verifier before releasing the writer.
	for i := range p.Members {
		m := &p.Members[i]
		spawned, err := b.SpawnWorker(ctx, id, protocol.SpawnWorkerRequest{
			Name: m.Name, Role: m.Role, ProfileID: m.Profile, ForegroundModel: m.foregroundModel,
			Verifier: m.Verifier, Brief: m.Duty, InitialAssignment: m.Assignment,
		})
		if err != nil {
			return partial("spawn @"+m.Name, err)
		}
		m.WorkerID = spawned.Worker.ID
		post := spawned.AssignmentPost
		if post == nil || post.Kind != protocol.PostAssignment || post.Seq <= 0 {
			return partial("assign @"+m.Name, protocol.NewError(protocol.ErrConflict, "initial assignment was not confirmed"))
		}
		m.AssignmentSeq = post.Seq
	}
	return nil
}
