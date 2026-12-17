package agent

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/charmbracelet/crush/internal/cmdlog"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/redact"
	"github.com/charmbracelet/crush/internal/shell"
)

// reportJob tells sessionID that a background job it started has finished:
// folded into a turn in progress, or starting one, so the agent need not
// poll or block on the job. Jobs that finish together each deliver their
// own report; the session lock serializes them into the next step.
func (c *coordinator) reportJob(sessionID string, job *shell.BackgroundShell) {
	ctx := context.Background()
	// The report is the completion verdict most jobs get — the agent
	// is told it can rely on reports instead of polling, so this is
	// the path that must not lose the run to command memory.
	// TakeRecorded keeps it exactly-once against the synchronous
	// return, job_output, and job_kill consumers.
	if c.cmdlog != nil && job.TakeRecorded() {
		stdout, stderr, _, execErr := job.GetOutput()
		interrupted := shell.IsInterrupt(execErr)
		c.cmdlog.RecordRun(ctx, cmdlog.Run{
			SessionID:   sessionID,
			ToolCallID:  job.ToolCallID,
			Command:     job.Command,
			CWD:         job.Shell.GetWorkingDir(),
			Stdout:      stdout,
			Stderr:      stderr,
			Err:         execErr,
			ExitCode:    shell.ExitCode(execErr),
			Ran:         shell.IsExitStatus(execErr),
			Interrupted: interrupted,
			HeadBefore:  job.HeadBefore,
			Components:  job.Shell.TakeComponents(),
		})
	}
	// The session may have been deleted while the job ran, and waking it
	// would only build a model to fail on the missing row.
	if _, err := c.sessions.Get(ctx, sessionID); err != nil {
		slog.Debug("Dropping a job report for a missing session", "job", job.ID, "session", sessionID, "error", err)
		return
	}
	opts := c.cfg.Config().Options
	ctx = redact.WithEnabled(ctx, opts.SecretsRedacted())
	c.deliverReport(sessionID, jobReport(ctx, job, opts.DataDirectory))
}

// jobReport describes a finished job: its command, how it ended, how long
// it ran, and its output as job_output shows it.
func jobReport(ctx context.Context, job *shell.BackgroundShell, spillDir string) message.SubAgentReport {
	result := tools.ReadJobResult(ctx, job, spillDir)
	outcome := "Completed"
	if result.Failed {
		outcome = "Failed"
	}
	if done := job.CompletedAt(); !done.IsZero() {
		outcome += fmt.Sprintf(" after %s", done.Sub(job.StartedAt).Round(time.Second))
	}
	return message.SubAgentReport{
		Label:  tools.JobLabel(job),
		Output: redact.Secrets(ctx, fmt.Sprintf("Command: %s\n%s\n\n%s", job.Command, outcome, result.Text)),
		Failed: result.Failed,
		Job:    job.ID,
	}
}
