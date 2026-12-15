package evidence

import (
	"regexp"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/store"
)

// Background belongs to exactly one live binding. Never poll the host or
// infer the success of a job merely from its launch receipt.
type Background struct {
	command, cwd, call string
	step               int
}

var receipt = regexp.MustCompile(`^(?:Command|Task) ID: ([a-zA-Z0-9_.:-]{1,256})\r?\n(?:The )?(?:command|task) is running\b`)

func Correlate(e *protocol.ContextIngestRequest, jobs map[string]Background) string {
	switch e.ToolName {
	case "run_command":
		m := receipt.FindStringSubmatch(e.Result)
		if m == nil {
			return ""
		}
		if len(jobs) >= store.ContextRoundMaxCount || len(e.Command) > 4096 || len(e.Cwd) > 4096 || excluded(e.Result) || excluded(e.Command) || excluded(e.Cwd) || excludedCommand.MatchString(e.Command) {
			return "excluded background task"
		}
		if _, ok := jobs[m[1]]; !ok {
			jobs[m[1]] = Background{e.Command, e.Cwd, e.ToolCallID, e.Step}
		}
		return "background task started"
	case "manage_task":
		job, ok := jobs[e.BackgroundID]
		if !ok || e.Action != "status" || e.Step <= job.step || !exitLine.MatchString(e.Result) {
			return "no matching completed task"
		}
		e.Command, e.Cwd, e.ToolCallID = job.command, job.cwd, job.call
	}
	return ""
}
