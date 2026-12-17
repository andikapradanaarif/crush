package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/charmbracelet/crush/internal/cmdlog"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/db"
	"github.com/charmbracelet/crush/internal/params"
	"github.com/charmbracelet/crush/internal/session"
	"github.com/charmbracelet/crush/internal/shell"
	"github.com/stretchr/testify/require"
)

func finishedJob(t *testing.T, command, description string) *shell.BackgroundShell {
	t.Helper()
	m := shell.GetBackgroundShellManager()
	job, err := m.Start(t.Context(), shell.JobScope{}, &shell.Options{WorkingDir: t.TempDir(), Coreutils: shell.CoreutilsTurtle}, command, description, 50, "")

	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Kill(context.Background(), job.ID) })
	job.Wait()
	return job
}

func TestJobReport(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		job := finishedJob(t, "echo built", "build it")
		report := jobReport(t.Context(), job, t.TempDir())
		require.Equal(t, job.ID, report.Job)
		require.Equal(t, "build it", report.Label)
		require.False(t, report.Failed)
		require.Contains(t, report.Output, "Command: echo built\nCompleted after ")
		require.Contains(t, report.Output, "built")
	})

	t.Run("failure carries the exit code and stderr", func(t *testing.T) {
		t.Parallel()
		job := finishedJob(t, "echo oops >&2; exit 3", "")
		report := jobReport(t.Context(), job, t.TempDir())
		require.True(t, report.Failed)
		require.Contains(t, report.Output, "\nFailed after ")
		require.Contains(t, report.Output, "Exit code 3")
		require.Contains(t, report.Output, "oops")
		require.Equal(t, "echo oops >&2; exit 3", report.Label, "no description falls back to the command")
	})

	t.Run("no output says so", func(t *testing.T) {
		t.Parallel()
		report := jobReport(t.Context(), finishedJob(t, "true", "quiet"), t.TempDir())
		require.True(t, strings.HasSuffix(report.Output, "no output"), report.Output)
	})
}

func TestReportJobRecordsRunOnce(t *testing.T) {
	t.Parallel()

	dataDir := t.TempDir()
	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	// Release through the pool — an unpaired Connect holds the db file
	// open and the TempDir cleanup cannot unlink it on Windows (#253).
	t.Cleanup(func() { _ = db.Release(dataDir) })
	q := db.New(conn)
	sessions := session.NewService(q, conn)
	workingDir := t.TempDir()
	cmdlogService := cmdlog.NewService(q, workingDir, params.DefaultMemory())
	cfg, err := config.Init(t.Context(), t.TempDir(), "", false)
	require.NoError(t, err)
	c := &coordinator{cfg: cfg, sessions: sessions, cmdlog: cmdlogService}

	m := shell.GetBackgroundShellManager()
	job, err := m.Start(t.Context(), shell.JobScope{}, &shell.Options{WorkingDir: workingDir, Coreutils: shell.CoreutilsTurtle}, "echo reported", "report it", 50, "pre-sha")
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Kill(context.Background(), job.ID) })
	job.ToolCallID = "call-originating"
	job.MarkBackground()
	job.Wait()

	// The session is missing, so the report itself is dropped — but the
	// run must reach command memory first, since the agent is told it
	// can rely on reports instead of polling job_output.
	c.reportJob("missing-session", job)

	cmds, err := cmdlogService.ListCommands(t.Context(), 10)
	require.NoError(t, err)
	require.Len(t, cmds, 1, "the report path records the finished job")
	require.Equal(t, "echo reported", cmds[0].CmdNorm)
	require.Equal(t, "missing-session", cmds[0].LastSessionID)
	require.Equal(t, "call-originating", cmds[0].LastToolCallID,
		"the originating call, not a polling call, attributes the run")

	// A competing consumer must not double-count: the record is taken.
	require.False(t, job.TakeRecorded())
	c.reportJob("missing-session", job)
	cmds, err = cmdlogService.ListCommands(t.Context(), 10)
	require.NoError(t, err)
	require.Len(t, cmds, 1, "exactly once across repeated reports")
}

func TestJobReportHidesSecrets(t *testing.T) {
	t.Parallel()

	token := fake("ghp_", 36)
	report := jobReport(t.Context(), finishedJob(t, "echo GITHUB_TOKEN="+token, "leak"), t.TempDir())
	require.NotContains(t, report.Output, token)
	require.Contains(t, noIDs(report.Output), "GITHUB_TOKEN=[REDACTED:github-token]")
}
