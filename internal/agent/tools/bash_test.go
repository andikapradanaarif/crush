package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/cmdlog"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/db"
	"github.com/charmbracelet/crush/internal/permission"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/charmbracelet/crush/internal/redact"
	"github.com/charmbracelet/crush/internal/shell"
	"github.com/stretchr/testify/require"
)

type mockBashPermissionService struct {
	*pubsub.Broker[permission.PermissionRequest]
}

func (m *mockBashPermissionService) Request(ctx context.Context, req permission.CreatePermissionRequest) (bool, error) {
	return true, nil
}

func (m *mockBashPermissionService) Grant(req permission.PermissionRequest) bool { return true }

func (m *mockBashPermissionService) Deny(req permission.PermissionRequest) bool { return true }

func (m *mockBashPermissionService) GrantPersistent(req permission.PermissionRequest) bool {
	return true
}

func (m *mockBashPermissionService) AutoApproveSession(sessionID string) {}

func (m *mockBashPermissionService) SetSessionAutoApprove(sessionID string, approve bool) {}
func (m *mockBashPermissionService) ClearSessionAutoApprove(sessionID string)             {}

func (m *mockBashPermissionService) SessionAutoApproves(sessionID string) bool {
	return false
}

func (m *mockBashPermissionService) InheritAutoApproval(parentSessionID, childSessionID string) {}

func (m *mockBashPermissionService) ActiveRequests() []permission.PermissionRequest {
	return nil
}

func (m *mockBashPermissionService) PendingRequests() []permission.PermissionRequest {
	return nil
}
func (m *mockBashPermissionService) SetSessionScope(scope permission.SessionScope) {}

func (m *mockBashPermissionService) SetSkipRequests(skip bool) {}

func (m *mockBashPermissionService) SkipRequests() bool {
	return false
}

func (m *mockBashPermissionService) SubscribeNotifications(ctx context.Context) <-chan pubsub.Event[permission.PermissionNotification] {
	return make(<-chan pubsub.Event[permission.PermissionNotification])
}

func (m *mockBashPermissionService) SetPermissionMode(mode permission.PermissionMode) {}

func (m *mockBashPermissionService) PermissionMode() permission.PermissionMode {
	return permission.PermissionModeNormal
}

func (m *mockBashPermissionService) SubscribeModeChanges(ctx context.Context) <-chan pubsub.Event[permission.ModeChangedEvent] {
	return make(<-chan pubsub.Event[permission.ModeChangedEvent])
}

func TestBashTool_DefaultAutoBackgroundThreshold(t *testing.T) {
	workingDir := t.TempDir()
	tool := newBashToolForTest(workingDir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	resp := runBashTool(t, tool, ctx, BashParams{
		Description: "default threshold",
		Command:     "echo done",
	})

	require.False(t, resp.IsError)
	var meta BashResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.False(t, meta.Background)
	require.Empty(t, meta.ShellID)
	require.Contains(t, meta.Output, "done")
}

func TestBashTool_CustomAutoBackgroundThreshold(t *testing.T) {
	workingDir := t.TempDir()
	tool := newBashToolForTest(workingDir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	resp := runBashTool(t, tool, ctx, BashParams{
		Description:         "custom threshold",
		Command:             "sleep 1.5 && echo done",
		AutoBackgroundAfter: 1,
	})

	require.False(t, resp.IsError)
	var meta BashResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.True(t, meta.Background)
	require.NotEmpty(t, meta.ShellID)
	require.Contains(t, resp.Content, "moved to background")

	bgManager := shell.GetBackgroundShellManager()
	require.NoError(t, bgManager.Kill(t.Context(), meta.ShellID))
}

func TestBashTool_BackgroundFastExitReturnsEarly(t *testing.T) {
	workingDir := t.TempDir()
	tool := newBashToolForTest(workingDir)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	start := time.Now()
	resp := runBashTool(t, tool, ctx, BashParams{
		Description:     "fast background exit",
		Command:         "echo quick",
		RunInBackground: true,
	})
	elapsed := time.Since(start)

	require.False(t, resp.IsError)
	var meta BashResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.Empty(t, meta.ShellID, "a finished command is not reported as a job")
	require.Contains(t, meta.Output, "quick")
	require.Less(t, elapsed, backgroundFastFailWait, "should not wait out the fast-fail window")
}

type recordingPermissionService struct {
	*pubsub.Broker[permission.PermissionRequest]
	requestCount int
	allow        bool
	mode         permission.PermissionMode
	lastDanger   string
}

func (m *recordingPermissionService) Request(ctx context.Context, req permission.CreatePermissionRequest) (bool, error) {
	m.requestCount++
	m.lastDanger = req.Danger
	return m.allow, nil
}

func (m *recordingPermissionService) Grant(req permission.PermissionRequest) bool { return true }

func (m *recordingPermissionService) Deny(req permission.PermissionRequest) bool { return true }

func (m *recordingPermissionService) GrantPersistent(req permission.PermissionRequest) bool {
	return true
}

func (m *recordingPermissionService) AutoApproveSession(sessionID string) {}

func (m *recordingPermissionService) SetSessionAutoApprove(sessionID string, approve bool) {}
func (m *recordingPermissionService) ClearSessionAutoApprove(sessionID string)             {}

func (m *recordingPermissionService) SessionAutoApproves(sessionID string) bool {
	return false
}
func (m *recordingPermissionService) InheritAutoApproval(parentSessionID, childSessionID string) {}

func (m *recordingPermissionService) ActiveRequests() []permission.PermissionRequest {
	return nil
}

func (m *recordingPermissionService) PendingRequests() []permission.PermissionRequest {
	return nil
}
func (m *recordingPermissionService) SetSessionScope(scope permission.SessionScope) {}

func (m *recordingPermissionService) SetSkipRequests(skip bool) {}

func (m *recordingPermissionService) SkipRequests() bool {
	return false
}

func (m *recordingPermissionService) SubscribeNotifications(ctx context.Context) <-chan pubsub.Event[permission.PermissionNotification] {
	return make(<-chan pubsub.Event[permission.PermissionNotification])
}

func (m *recordingPermissionService) SetPermissionMode(mode permission.PermissionMode) { m.mode = mode }

func (m *recordingPermissionService) PermissionMode() permission.PermissionMode { return m.mode }

func (m *recordingPermissionService) SubscribeModeChanges(ctx context.Context) <-chan pubsub.Event[permission.ModeChangedEvent] {
	return make(<-chan pubsub.Event[permission.ModeChangedEvent])
}

func newBashToolForTest(workingDir string) fantasy.AgentTool {
	permissions := &mockBashPermissionService{Broker: pubsub.NewBroker[permission.PermissionRequest]()}
	attribution := &config.Attribution{TrailerStyle: config.TrailerStyleNone}
	return NewBashTool(nil, permissions, workingDir, workingDir, attribution, "test-model", config.DefaultMaxBackgroundJobs, shell.CoreutilsTurtle, nil, BackgroundJobs{}, nil, nil)
}

func newBashToolWithRecordingPerms(workingDir string, allow bool) (fantasy.AgentTool, *recordingPermissionService) {
	perms := &recordingPermissionService{
		Broker: pubsub.NewBroker[permission.PermissionRequest](),
		allow:  allow,
	}
	attribution := &config.Attribution{TrailerStyle: config.TrailerStyleNone}
	return NewBashTool(nil, perms, workingDir, workingDir, attribution, "test-model", config.DefaultMaxBackgroundJobs, shell.CoreutilsTurtle, nil, BackgroundJobs{}, nil, nil), perms
}

func TestBashTool_ChainedCommandsRequirePermission(t *testing.T) {
	workingDir := t.TempDir()
	tool, perms := newBashToolWithRecordingPerms(workingDir, true)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	// A chain is judged by its parts, so joining two read-only commands is
	// no more of a prompt than either one alone would be.
	resp := runBashTool(t, tool, ctx, BashParams{
		Description: "chained ls",
		Command:     "ls && echo done",
	})

	require.False(t, resp.IsError)
	require.Equal(t, 0, perms.requestCount, "a chain of read-only commands should not prompt")

	// One part that writes is enough to require approval for the whole chain.
	perms.requestCount = 0
	resp = runBashTool(t, tool, ctx, BashParams{
		Description: "chained touch",
		Command:     "ls && touch newfile",
	})

	require.False(t, resp.IsError)
	require.Equal(t, 1, perms.requestCount, "a chain containing a write must prompt")

	// Plain ls should NOT trigger permission check.
	perms.requestCount = 0
	resp = runBashTool(t, tool, ctx, BashParams{
		Description: "plain ls",
		Command:     "ls -la",
	})

	require.False(t, resp.IsError)
	require.Equal(t, 0, perms.requestCount, "plain ls should not trigger permission request")
}

func TestBashTool_ChainedCommandsDenied(t *testing.T) {
	workingDir := t.TempDir()
	tool, perms := newBashToolWithRecordingPerms(workingDir, false)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	resp := runBashTool(t, tool, ctx, BashParams{
		Description: "chained ls denied",
		Command:     "ls && rm -rf /",
	})

	require.Equal(t, 1, perms.requestCount)
	require.Contains(t, resp.Content, "User denied permission")
}

func TestIsDangerousCommand(t *testing.T) {
	tests := []struct {
		name      string
		command   string
		dangerous bool
	}{
		{
			name:      "simple banned command - curl",
			command:   "curl https://example.com",
			dangerous: true,
		},
		{
			name:      "simple banned command - sudo",
			command:   "sudo apt-get update",
			dangerous: true,
		},
		{
			name:      "npm global install with --global",
			command:   "npm install --global typescript",
			dangerous: true,
		},
		{
			name:      "npm global install with -g",
			command:   "npm install -g typescript",
			dangerous: true,
		},
		{
			name:      "npm local install",
			command:   "npm install typescript",
			dangerous: false,
		},
		{
			name:      "go test with -exec",
			command:   "go test -exec ./malicious ./...",
			dangerous: true,
		},
		{
			name:      "go test without -exec",
			command:   "go test ./...",
			dangerous: false,
		},
		{
			name:      "safe command - ls",
			command:   "ls -la",
			dangerous: false,
		},
		{
			name:      "safe command - echo",
			command:   "echo hello",
			dangerous: false,
		},
		{
			name:      "safe command - git",
			command:   "git status",
			dangerous: false,
		},
		{
			name:      "pip install with --user",
			command:   "pip install --user requests",
			dangerous: true,
		},
		{
			name:      "pip install without --user",
			command:   "pip install requests",
			dangerous: false,
		},
		{
			name:      "brew install",
			command:   "brew install wget",
			dangerous: true,
		},
		{
			// Quoting the command name must not evade detection.
			name:      "quoted dangerous command name",
			command:   `"brew" install wget`,
			dangerous: true,
		},
		{
			// Quoted arguments must still be seen by argument blockers.
			name:      "quoted dangerous argument",
			command:   `go test "-exec" ./malicious ./...`,
			dangerous: true,
		},
		{
			// Command substitution can't be resolved without executing, so
			// it is treated conservatively as dangerous.
			name:      "command substitution is conservative",
			command:   "$(echo brew) install wget",
			dangerous: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := shell.IsCommandBlocked(tt.command, blockFuncs(defaultBlockedCommands))
			require.Equal(t, tt.dangerous, result, "command: %s", tt.command)
		})
	}
}

func runBashTool(t *testing.T, tool fantasy.AgentTool, ctx context.Context, params BashParams) fantasy.ToolResponse {
	t.Helper()

	resp, err := runBashToolRaw(t, tool, ctx, params)
	require.NoError(t, err)
	return resp
}

func runBashToolRaw(t *testing.T, tool fantasy.AgentTool, ctx context.Context, params BashParams) (fantasy.ToolResponse, error) {
	t.Helper()

	input, err := json.Marshal(params)
	require.NoError(t, err)

	call := fantasy.ToolCall{
		ID:    "test-call",
		Name:  BashToolName,
		Input: string(input),
	}

	return tool.Run(ctx, call)
}

func TestTruncateOutputValidUTF8(t *testing.T) {
	t.Parallel()
	// CJK characters are 2 cells wide; this string is far wider than
	// MaxOutputLength so TruncateOutput must truncate it.
	content := strings.Repeat("你好世界", MaxOutputLength)

	out := TruncateOutput(t.Context(), content, t.TempDir())
	require.True(t, utf8.ValidString(out), "truncated output must stay valid UTF-8")
	require.Contains(t, out, "truncated at capture")
}

func TestTruncateOutputShortContent(t *testing.T) {
	t.Parallel()
	content := "short output"
	require.Equal(t, content, TruncateOutput(t.Context(), content, t.TempDir()))
}

func TestTruncateOutputRedactShrink(t *testing.T) {
	t.Parallel()
	// A secret larger than its placeholder shrinks the content under
	// MaxOutputLength once redacted — the head/tail math must recheck
	// the post-redaction length instead of slicing negative bounds.
	token := strings.Repeat("a1b2c3", 4000)
	content := strings.Repeat("x", MaxOutputLength) + "ghp_" + token + strings.Repeat("y", MaxOutputLength)
	ctx := redact.WithEnabled(t.Context(), true)
	out := TruncateOutput(ctx, content, t.TempDir())
	require.NotContains(t, out, token)
}

func TestTruncateOutputEmoji(t *testing.T) {
	t.Parallel()
	// Emoji with ZWJ sequences should not be split.
	content := strings.Repeat("👨‍👩‍👧‍👦", MaxOutputLength)

	out := TruncateOutput(t.Context(), content, t.TempDir())
	require.True(t, utf8.ValidString(out), "truncated output must stay valid UTF-8")
	require.Contains(t, out, "truncated at capture")
}

func TestIsBuildOrTestCommand(t *testing.T) {
	t.Parallel()

	cases := []struct {
		cmd  string
		want bool
	}{
		{"go build ./...", true},
		{"go test -run Foo ./pkg", true},
		{"go vet .", true},
		{"go run main.go", false},
		{"go fmt .", false},
		{"cargo test", true},
		{"cargo clippy -- -D warnings", true},
		{"npm test", true},
		{"npm run build", true},
		{"npm run lint", true},
		{"npm run dev", false},
		{"npm install", false},
		{"pnpm run typecheck", true},
		{"make", true},
		{"task build", true},
		{"pytest -x", true},
		{"tsc --noEmit", true},
		{"golangci-lint run", true},
		{"cmake --build build", true},
		{"./gradlew test", true},
		{"cd pkg && go test ./...", true},
		{"echo ok; go build .", true},
		{"CGO_ENABLED=0 go test ./...", true},
		{"env X=1 pytest", true},
		{"env -i go test ./...", true},
		{"nice -n 5 make", true},
		{"sudo -u root make test", true},
		{"sudo make", true},
		{"time make test", true},
		{"GOFLAGS=-race go run main.go", false},
		{"FOO=bar ls", false},
		{"ls -la", false},
		{"git status", false},
		{"", false},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, isBuildOrTestCommand(tc.cmd), "command: %q", tc.cmd)
	}
}

func TestLSPDiagnosticsForFailure(t *testing.T) {
	t.Parallel()

	// Nil manager never produces diagnostics.
	require.Empty(t, lspDiagnosticsForFailure("go test ./...", 1, false, nil))
	// Non-build/test commands are ignored.
	require.Empty(t, lspDiagnosticsForFailure("ls -la", 1, false, nil))
	// Success and interrupts produce nothing.
	require.Empty(t, lspDiagnosticsForFailure("go build .", 0, false, nil))
	require.Empty(t, lspDiagnosticsForFailure("go build .", 130, true, nil))
}

func TestTruncateOutputANSISafe(t *testing.T) {
	t.Parallel()

	esc := "\x1b[38;5;200m" // 12-byte SGR sequence.
	half := MaxOutputLength / 2

	// Head cut straddles the escape: it must land whole in the
	// omitted middle, not split into a partial sequence.
	content := strings.Repeat("x", half-5) + esc + strings.Repeat("y", MaxOutputLength)
	out := TruncateOutput(t.Context(), content, t.TempDir())
	require.True(t, utf8.ValidString(out))
	parts := strings.SplitN(out, "\n\n... [", 2)
	require.Len(t, parts, 2)
	require.NotContains(t, parts[0], "\x1b", "head must not end inside an ANSI escape")

	// Tail cut straddles the escape: the tail must start after the
	// escape's terminator, not mid-sequence.
	total := MaxOutputLength * 2
	tailStart := total - half
	content = strings.Repeat("z", tailStart-3) + esc + strings.Repeat("w", total-tailStart+3-len(esc))
	out = TruncateOutput(t.Context(), content, t.TempDir())
	parts = strings.SplitN(out, "] ...\n\n", 2)
	require.Len(t, parts, 2)
	tail := parts[1]
	require.NotContains(t, tail[:len(esc)], "\x1b[38;5;2",
		"tail must not begin inside an ANSI escape")
}

// recordingCmdLog captures the Run struct bash hands to command
// memory — the seam where ExitCode/Ran/Interrupted/CWD get derived
// from the shell's execErr. headBefore is what HeadSHA returns so
// tests can pin the pre-run stamp's trip into Run.HeadBefore.
type recordingCmdLog struct {
	runs       []cmdlog.Run
	headBefore string
}

func (r *recordingCmdLog) RecordRun(_ context.Context, run cmdlog.Run) {
	r.runs = append(r.runs, run)
}

func (r *recordingCmdLog) HeadSHA(context.Context) string { return r.headBefore }

func (r *recordingCmdLog) ListCommands(context.Context, int) ([]cmdlog.Command, error) {
	return nil, nil
}

func (r *recordingCmdLog) ListOpenFailures(context.Context, int) ([]cmdlog.Failure, error) {
	return nil, nil
}

func (r *recordingCmdLog) ListResolvedFailures(context.Context, int) ([]cmdlog.Failure, error) {
	return nil, nil
}

func (r *recordingCmdLog) ListSessionOpenFailures(context.Context, string) ([]cmdlog.Failure, error) {
	return nil, nil
}

func (r *recordingCmdLog) MarkSuggested(string, string)     {}
func (r *recordingCmdLog) MarkSuggestedFile(string, string) {}
func (r *recordingCmdLog) WasSuggestedFile(context.Context, string, string) bool {
	return false
}

func (r *recordingCmdLog) RecordReferentEpisode(context.Context, cmdlog.ReferentEpisode, int) error {
	return nil
}

func (r *recordingCmdLog) RecordReferentEpisodeLabeled(context.Context, cmdlog.ReferentEpisode, cmdlog.ReferentEpisodeLabelInputs, int) error {
	return nil
}

func (r *recordingCmdLog) LabelReferentEpisode(context.Context, cmdlog.ReferentEpisode, cmdlog.ReferentEpisodeLabelInputs) error {
	return nil
}

func (r *recordingCmdLog) SettleReferentLabels(context.Context, int) error { return nil }

func (r *recordingCmdLog) RecordTurnOutcome(context.Context, cmdlog.TurnOutcome) error {
	return nil
}

func (r *recordingCmdLog) HasTurnOutcome(context.Context, string, string) (bool, error) {
	return false, nil
}

func (r *recordingCmdLog) ListRecentSessionIDs(context.Context, string, int) ([]db.ListRecentSessionsRow, error) {
	return nil, nil
}

func (r *recordingCmdLog) SettleTurnOutcomes(context.Context, int) error { return nil }

func (r *recordingCmdLog) ListReferentCandidates(context.Context, []string, int) ([]cmdlog.Referent, error) {
	return nil, nil
}

func (r *recordingCmdLog) UpdateProjectRates(context.Context, float64) error { return nil }

func (r *recordingCmdLog) ReferentRateLowerBound(context.Context, float64) (float64, error) {
	return 1, nil
}

func (r *recordingCmdLog) RefreshSessionDigests(context.Context, int) error { return nil }

func (r *recordingCmdLog) SearchSessionDigests(context.Context, string, string, int) ([]cmdlog.SessionDigest, error) {
	return nil, nil
}

func (r *recordingCmdLog) RecentSessionDigests(context.Context, string, int) ([]cmdlog.SessionDigest, error) {
	return nil, nil
}

func (r *recordingCmdLog) DeleteSessionDigest(context.Context, string) error { return nil }
func (r *recordingCmdLog) ProjectKey() string                                { return "" }
func (r *recordingCmdLog) ParamVersion() string                              { return "" }
func (r *recordingCmdLog) ForgetSession(string)                              {}

func (r *recordingCmdLog) ListReferentEpisodeSourceIDs(context.Context, string) ([]string, error) {
	return nil, nil
}

func TestBashTool_RecordsRunToCmdLog(t *testing.T) {
	workingDir := t.TempDir()
	perms := &mockBashPermissionService{Broker: pubsub.NewBroker[permission.PermissionRequest]()}
	attribution := &config.Attribution{TrailerStyle: config.TrailerStyleNone}
	log := &recordingCmdLog{}
	tool := NewBashTool(nil, perms, workingDir, workingDir, attribution, "test-model", config.DefaultMaxBackgroundJobs, shell.CoreutilsTurtle, nil, BackgroundJobs{}, log, nil)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	resp := runBashTool(t, tool, ctx, BashParams{
		Description: "failing test",
		Command:     "echo '--- FAIL: TestX' && exit 1",
	})
	require.False(t, resp.IsError)

	require.Len(t, log.runs, 1)
	run := log.runs[0]
	require.Equal(t, "test-session", run.SessionID)
	require.Equal(t, "echo '--- FAIL: TestX' && exit 1", run.Command)
	require.Equal(t, workingDir, run.CWD)
	require.Equal(t, 1, run.ExitCode)
	require.True(t, run.Ran, "a real exit status means the command ran")
	require.False(t, run.Interrupted)
	require.Contains(t, run.Stdout, "FAIL: TestX")
}

func TestBashTool_RecordsComponents(t *testing.T) {
	workingDir := t.TempDir()
	perms := &mockBashPermissionService{Broker: pubsub.NewBroker[permission.PermissionRequest]()}
	attribution := &config.Attribution{TrailerStyle: config.TrailerStyleNone}
	log := &recordingCmdLog{}
	tool := NewBashTool(nil, perms, workingDir, workingDir, attribution, "test-model", config.DefaultMaxBackgroundJobs, shell.CoreutilsTurtle, nil, BackgroundJobs{}, log, nil)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	// The whole #185 chain in one pin: the pipe's clean final code
	// reaches the ledger alongside the component list that lets the
	// write path recover the laundered failure.
	resp := runBashTool(t, tool, ctx, BashParams{
		Description: "piped failure",
		Command:     "sh -c 'exit 3' | cat",
	})
	require.False(t, resp.IsError)

	require.Len(t, log.runs, 1)
	run := log.runs[0]
	require.Equal(t, 0, run.ExitCode, "the composite's final code is head's clean close")
	require.True(t, run.Ran)
	var exits []int
	var shCall *shell.ComponentCall
	for i := range run.Components {
		exits = append(exits, run.Components[i].Exit)
		if len(run.Components[i].Args) > 0 && run.Components[i].Args[0] == "sh" {
			shCall = &run.Components[i]
		}
	}
	require.Contains(t, exits, 3,
		"the component log must carry the failed element's real verdict")
	require.NotNil(t, shCall)
	require.Equal(t, []string{"sh", "-c", "exit 3"}, shCall.Args)
	require.NotEmpty(t, shCall.Dir)
}

func TestBashTool_BlockedCommandNotAProjectFailure(t *testing.T) {
	workingDir := t.TempDir()
	perms := &mockBashPermissionService{Broker: pubsub.NewBroker[permission.PermissionRequest]()}
	attribution := &config.Attribution{TrailerStyle: config.TrailerStyleNone}
	log := &recordingCmdLog{}
	tool := NewBashTool(nil, perms, workingDir, workingDir, attribution, "test-model", config.DefaultMaxBackgroundJobs, shell.CoreutilsTurtle, nil, BackgroundJobs{}, log, nil)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	// The static check cannot resolve a command name built from a
	// variable, so it reports no Matched name and the run-time block
	// list stays armed; the interp then expands $c to sudo and the
	// block list denies it before execution.
	resp := runBashTool(t, tool, ctx, BashParams{
		Description: "blocked",
		Command:     "c=sudo; $c echo hi",
	})

	// A policy denial never executed: it reaches the ledger (noted)
	// but carries Ran=false so no failure row opens.
	require.Len(t, log.runs, 1)
	run := log.runs[0]
	require.False(t, run.Ran, "a blocked command never ran")
	require.NotNil(t, run.Err)
	_ = resp
}

// The pre-exec HEAD stamp the tool takes must reach the recorded
// run — it's the seam that keeps inter-run external commits out of
// the run's attribution range (#365).
func TestBashTool_StampsPreRunHead(t *testing.T) {
	workingDir := t.TempDir()
	perms := &mockBashPermissionService{Broker: pubsub.NewBroker[permission.PermissionRequest]()}
	attribution := &config.Attribution{TrailerStyle: config.TrailerStyleNone}
	log := &recordingCmdLog{headBefore: "pre-sha"}
	tool := NewBashTool(nil, perms, workingDir, workingDir, attribution, "test-model", config.DefaultMaxBackgroundJobs, shell.CoreutilsTurtle, nil, BackgroundJobs{}, log, nil)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	resp := runBashTool(t, tool, ctx, BashParams{
		Description: "stamped run",
		Command:     "echo hi",
	})
	require.False(t, resp.IsError)
	require.Len(t, log.runs, 1)
	require.Equal(t, "pre-sha", log.runs[0].HeadBefore,
		"HeadSHA's stamp rides the shell into Run.HeadBefore")
}

// A background job outlives its tool call — the stamp rides
// BackgroundShell so whichever consumer records the completion
// carries it through (#365).
func TestJobOutput_CarriesPreRunHead(t *testing.T) {
	workingDir := t.TempDir()
	log := &recordingCmdLog{}
	tool := NewJobOutputTool(workingDir, BackgroundJobs{}, log, nil)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	bgManager := shell.GetBackgroundShellManager()
	// The tool resolves JobScope{Session: "test-session"} from the
	// call context — start the shell in that scope and move it to
	// the background, as the production bash tool does before the
	// job becomes visible to job_output.
	bgShell, err := bgManager.Start(ctx, shell.JobScope{Session: "test-session"}, &shell.Options{WorkingDir: workingDir, Coreutils: shell.CoreutilsTurtle}, "echo done", "", config.DefaultMaxBackgroundJobs, "pre-sha")
	require.NoError(t, err)
	bgShell.MarkBackground()
	bgShell.Wait()
	defer func() { _ = bgManager.Remove(bgShell.ID) }()

	input, err := json.Marshal(JobOutputParams{ShellID: bgShell.ID})
	require.NoError(t, err)
	resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "c1", Name: JobOutputToolName, Input: string(input)})
	require.NoError(t, err)
	require.False(t, resp.IsError)
	require.Len(t, log.runs, 1)
	require.Equal(t, "pre-sha", log.runs[0].HeadBefore,
		"the job's stamped pre reaches the recorded run")
}

// A finished job's exit code is the machine-readable verdict the
// metadata contract promises — exit_code must distinguish a failed
// job from a clean exit without parsing the text.
func TestJobOutput_ReportsExitCode(t *testing.T) {
	workingDir := t.TempDir()
	tool := NewJobOutputTool(workingDir, BackgroundJobs{}, nil, nil)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	bgManager := shell.GetBackgroundShellManager()
	bgShell, err := bgManager.Start(ctx, shell.JobScope{Session: "test-session"}, &shell.Options{WorkingDir: workingDir, Coreutils: shell.CoreutilsTurtle}, "exit 3", "", config.DefaultMaxBackgroundJobs, "")
	require.NoError(t, err)
	bgShell.MarkBackground()
	bgShell.Wait()
	defer func() { _ = bgManager.Remove(bgShell.ID) }()

	input, err := json.Marshal(JobOutputParams{ShellID: bgShell.ID})
	require.NoError(t, err)
	resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "c1", Name: JobOutputToolName, Input: string(input)})
	require.NoError(t, err)

	var meta JobOutputResponseMetadata
	require.NoError(t, json.Unmarshal([]byte(resp.Metadata), &meta))
	require.True(t, meta.Done)
	require.Equal(t, 3, meta.ExitCode, "a failed job must not serialize as exit_code 0")
}

func TestResolveBlockedCommands(t *testing.T) {
	t.Parallel()

	t.Run("nil config uses the defaults", func(t *testing.T) {
		t.Parallel()
		require.ElementsMatch(t, defaultBlockedCommands, resolveBlockedCommands(nil))
	})

	t.Run("blocked_commands adds to the defaults", func(t *testing.T) {
		t.Parallel()
		got := resolveBlockedCommands(&config.Permissions{
			BlockedCommands: []string{"kubectl", "terraform"},
		})
		require.Contains(t, got, "kubectl")
		require.Contains(t, got, "terraform")
		require.Contains(t, got, "curl", "defaults must still apply")
	})

	t.Run("allowed_commands removes defaults", func(t *testing.T) {
		t.Parallel()
		got := resolveBlockedCommands(&config.Permissions{
			AllowedCommands: []string{"curl", "wget"},
		})
		require.NotContains(t, got, "curl")
		require.NotContains(t, got, "wget")
		require.Contains(t, got, "sudo", "unrelated defaults must stay")
	})

	t.Run("allowed_commands wins over blocked_commands", func(t *testing.T) {
		t.Parallel()
		got := resolveBlockedCommands(&config.Permissions{
			BlockedCommands: []string{"kubectl"},
			AllowedCommands: []string{"kubectl"},
		})
		require.NotContains(t, got, "kubectl")
	})

	t.Run("built-in order is preserved and duplicates collapsed", func(t *testing.T) {
		t.Parallel()
		got := resolveBlockedCommands(&config.Permissions{
			BlockedCommands: []string{"curl", "kubectl", "kubectl"},
		})
		// The list is embedded verbatim in the tool description, so the
		// defaults must keep their hand-grouped order and additions go last.
		require.Equal(t, defaultBlockedCommands, got[:len(defaultBlockedCommands)])
		require.Equal(t, []string{"kubectl"}, got[len(defaultBlockedCommands):],
			"additions append once; a duplicate of a default is dropped")
	})

	t.Run("unblocking a command stops it reading as dangerous", func(t *testing.T) {
		t.Parallel()
		blocked := resolveBlockedCommands(&config.Permissions{AllowedCommands: []string{"curl"}})
		require.False(t, shell.IsCommandBlocked("curl https://example.com", blockFuncs(blocked)))
		require.True(t, shell.IsCommandBlocked("sudo rm -rf /", blockFuncs(blocked)))
	})
}

// TestBashTool_ApprovedDangerousCommandRuns pins the rule that a command the
// user was warned about and approved anyway reaches the shell unguarded:
// re-blocking it would override the answer they just gave.
func TestBashTool_ApprovedDangerousCommandRuns(t *testing.T) {
	workingDir := t.TempDir()
	perms := &recordingPermissionService{
		Broker: pubsub.NewBroker[permission.PermissionRequest](),
		allow:  true,
		mode:   permission.PermissionModeNormal,
	}
	attribution := &config.Attribution{TrailerStyle: config.TrailerStyleNone}
	tool := NewBashTool(nil, perms, workingDir, workingDir, attribution, "test-model", config.DefaultMaxBackgroundJobs, shell.CoreutilsTurtle, nil, BackgroundJobs{}, nil, nil)

	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	// `ifconfig` is on the default dangerous list, so it is prompted for.
	// Approving it must not then be overridden by the exec-time block list.
	resp := runBashTool(t, tool, ctx, BashParams{
		Description: "approved dangerous command",
		Command:     "ifconfig --help",
	})

	require.Equal(t, 1, perms.requestCount, "a dangerous command must be prompted for")
	require.Equal(t, "ifconfig", perms.lastDanger,
		"the prompt must name what tripped the check")
	require.NotContains(t, resp.Content, "is a dangerous command",
		"an approved command must not be re-blocked at exec time")
}

// TestBashTool_UnflaggedCommandKeepsBlockList is the other side of that rule.
// The static check expands commands with globbing off, so a glob hides the
// dangerous name from it and yolo mode auto-approves the call unseen. The block
// list stays on at exec time, where the glob has resolved and the real command
// name is finally visible.
func TestBashTool_UnflaggedCommandKeepsBlockList(t *testing.T) {
	workingDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workingDir, "ifconfig"), []byte("#!/bin/sh\n"), 0o755))
	perms := &recordingPermissionService{
		Broker: pubsub.NewBroker[permission.PermissionRequest](),
		allow:  true,
		mode:   permission.PermissionModeYolo,
	}
	attribution := &config.Attribution{TrailerStyle: config.TrailerStyleNone}
	tool := NewBashTool(nil, perms, workingDir, workingDir, attribution, "test-model", config.DefaultMaxBackgroundJobs, shell.CoreutilsTurtle, nil, BackgroundJobs{}, nil, nil)

	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	resp := runBashTool(t, tool, ctx, BashParams{
		Description: "indirect dangerous command",
		Command:     "ifconf?g --help",
	})

	require.Empty(t, perms.lastDanger, "the static check cannot see through a glob")
	require.Contains(t, resp.Content, "is a dangerous command")
}

// TestBashTool_SysadminModeSkipsBlockList pins sysadmin mode as the deliberate
// exception: it asks for nothing and blocks nothing.
func TestBashTool_SysadminModeSkipsBlockList(t *testing.T) {
	workingDir := t.TempDir()
	perms := &recordingPermissionService{
		Broker: pubsub.NewBroker[permission.PermissionRequest](),
		allow:  true,
		mode:   permission.PermissionModeSysadmin,
	}
	attribution := &config.Attribution{TrailerStyle: config.TrailerStyleNone}
	tool := NewBashTool(nil, perms, workingDir, workingDir, attribution, "test-model", config.DefaultMaxBackgroundJobs, shell.CoreutilsTurtle, nil, BackgroundJobs{}, nil, nil)

	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	require.NoError(t, os.WriteFile(filepath.Join(workingDir, "ifconfig"), []byte("#!/bin/sh\nexit 0\n"), 0o755))

	resp := runBashTool(t, tool, ctx, BashParams{
		Description: "indirect dangerous command",
		Command:     "ifconf?g --help",
	})

	require.NotContains(t, resp.Content, "is a dangerous command")
}

// TestBashTool_DeniedDangerousCommandDoesNotRun is the other half: denial at
// the permission layer stops the command, no block list required.
func TestBashTool_DeniedDangerousCommandDoesNotRun(t *testing.T) {
	workingDir := t.TempDir()
	perms := &recordingPermissionService{
		Broker: pubsub.NewBroker[permission.PermissionRequest](),
		allow:  false,
		mode:   permission.PermissionModeNormal,
	}
	attribution := &config.Attribution{TrailerStyle: config.TrailerStyleNone}
	tool := NewBashTool(nil, perms, workingDir, workingDir, attribution, "test-model", config.DefaultMaxBackgroundJobs, shell.CoreutilsTurtle, nil, BackgroundJobs{}, nil, nil)

	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	resp := runBashTool(t, tool, ctx, BashParams{
		Description: "denied dangerous command",
		Command:     "ifconfig --help",
	})

	require.Equal(t, 1, perms.requestCount)
	require.True(t, resp.IsError)
}

// TestBashTool_SafeReadOnlyPathStillEnforcesBlockList pins the one branch that
// never asks: a safe-prefix command skips the permission request entirely, so
// the block list stays on there as a backstop.
func TestBashTool_SafeReadOnlyPathStillEnforcesBlockList(t *testing.T) {
	workingDir := t.TempDir()
	perms := &recordingPermissionService{
		Broker: pubsub.NewBroker[permission.PermissionRequest](),
		allow:  true,
		mode:   permission.PermissionModeNormal,
	}
	attribution := &config.Attribution{TrailerStyle: config.TrailerStyleNone}
	tool := NewBashTool(nil, perms, workingDir, workingDir, attribution, "test-model", config.DefaultMaxBackgroundJobs, shell.CoreutilsTurtle, nil, BackgroundJobs{}, nil, nil)

	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	resp := runBashTool(t, tool, ctx, BashParams{
		Description: "safe command",
		Command:     "pwd",
	})

	require.Zero(t, perms.requestCount, "safe read-only commands must not prompt")
	require.False(t, resp.IsError)
}

// newModeBashTool builds a bash tool on the real permission service in the given mode.
func newModeBashTool(t *testing.T, mode permission.PermissionMode) (fantasy.AgentTool, permission.Service, context.Context, string) {
	t.Helper()
	workingDir := t.TempDir()
	perms := permission.NewPermissionService(workingDir, nil, nil)
	perms.SetPermissionMode(mode)
	attribution := &config.Attribution{TrailerStyle: config.TrailerStyleNone}
	tool := NewBashTool(nil, perms, workingDir, workingDir, attribution, "test-model", config.DefaultMaxBackgroundJobs, shell.CoreutilsTurtle, nil, BackgroundJobs{}, nil, nil)

	ctx := context.WithValue(t.Context(), SessionIDContextKey, "test-session")
	return tool, perms, ctx, workingDir
}

func TestBashTool_YoloModeBlocksDangerousCommandsWithoutPrompting(t *testing.T) {
	tool, perms, ctx, workingDir := newModeBashTool(t, permission.PermissionModeYolo)
	prompts := perms.Subscribe(t.Context())

	// Off the test goroutine, so a reinstated prompt fails fast instead of hanging.
	type result struct {
		content string
		isError bool
	}
	done := make(chan result, 1)
	go func() {
		resp := runBashTool(t, tool, ctx, BashParams{
			Description: "dangerous command in yolo mode",
			Command:     "touch ran && ifconfig --help",
		})
		done <- result{resp.Content, resp.IsError}
	}()

	var got result
	select {
	case got = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("yolo mode blocked waiting for a permission prompt that should never have been raised")
	}

	require.True(t, got.isError)
	require.Contains(t, got.content, "ifconfig is a dangerous command")
	require.Contains(t, got.content, "sysadmin mode", "the refusal must name the way out")
	require.NoFileExists(t, filepath.Join(workingDir, "ran"), "nothing on a refused line may run")

	select {
	case p := <-prompts:
		t.Fatalf("yolo mode must not prompt, but got a request for %q", p.Payload.Description)
	default:
	}
}

// A blocked command is refused inside `sh -c` and `bash -c` as well.
func TestBashTool_YoloModeBlocksDangerousCommandsInShellScripts(t *testing.T) {
	for _, command := range []string{"sh -c 'touch ran; ifconfig --help'", "bash -c \"ifconfig --help\""} {
		t.Run(command, func(t *testing.T) {
			tool, _, ctx, workingDir := newModeBashTool(t, permission.PermissionModeYolo)

			resp := runBashTool(t, tool, ctx, BashParams{Description: "shell script", Command: command})

			require.True(t, resp.IsError)
			require.Contains(t, resp.Content, "ifconfig is a dangerous command")
			require.NoFileExists(t, filepath.Join(workingDir, "ran"))
		})
	}
}

func TestBashTool_YoloModeRunsOrdinaryCommands(t *testing.T) {
	tool, _, ctx, workingDir := newModeBashTool(t, permission.PermissionModeYolo)

	resp := runBashTool(t, tool, ctx, BashParams{Description: "ordinary command", Command: "touch ran"})

	require.False(t, resp.IsError, resp.Content)
	require.FileExists(t, filepath.Join(workingDir, "ran"))
}

func TestBashTool_SysadminModeRunsDangerousCommands(t *testing.T) {
	tool, _, ctx, workingDir := newModeBashTool(t, permission.PermissionModeSysadmin)
	require.NoError(t, os.WriteFile(filepath.Join(workingDir, "ifconfig"), []byte("#!/bin/sh\nexit 0\n"), 0o755))

	resp := runBashTool(t, tool, ctx, BashParams{Description: "dangerous command", Command: "./ifconfig --help"})

	require.NotContains(t, resp.Content, "is a dangerous command")
}

// TestBashTool_NormalModeStillPromptsForDangerousCommands is the other half of
// the rule: manual mode keeps asking.
func TestBashTool_NormalModeStillPromptsForDangerousCommands(t *testing.T) {
	workingDir := t.TempDir()
	perms := &recordingPermissionService{
		Broker: pubsub.NewBroker[permission.PermissionRequest](),
		allow:  true,
		mode:   permission.PermissionModeNormal,
	}
	attribution := &config.Attribution{TrailerStyle: config.TrailerStyleNone}
	tool := NewBashTool(nil, perms, workingDir, workingDir, attribution, "test-model", config.DefaultMaxBackgroundJobs, shell.CoreutilsTurtle, nil, BackgroundJobs{}, nil, nil)

	ctx := context.WithValue(t.Context(), SessionIDContextKey, "test-session")

	runBashTool(t, tool, ctx, BashParams{
		Description: "dangerous command in normal mode",
		Command:     "ifconfig --help",
	})

	require.Equal(t, 1, perms.requestCount, "normal mode must still ask")
	require.Equal(t, "ifconfig", perms.lastDanger,
		"the prompt must name what tripped the check")
}

// TestBlockedCommandErrorNamesTheCommand checks that a command stopped at
// exec time names the command that was recognised. The static check and the
// run-time check have to agree about that, or the same command is described
// two different ways depending on which one caught it.
func TestBlockedCommandErrorNamesTheCommand(t *testing.T) {
	workingDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workingDir, "ifconfig"), []byte("#!/bin/sh\n"), 0o755))
	perms := &recordingPermissionService{
		Broker: pubsub.NewBroker[permission.PermissionRequest](),
		allow:  true,
		mode:   permission.PermissionModeYolo,
	}
	attribution := &config.Attribution{TrailerStyle: config.TrailerStyleNone}
	tool := NewBashTool(nil, perms, workingDir, workingDir, attribution, "test-model", config.DefaultMaxBackgroundJobs, shell.CoreutilsTurtle, nil, BackgroundJobs{}, nil, nil)

	ctx := context.WithValue(t.Context(), SessionIDContextKey, "test-session")

	resp := runBashTool(t, tool, ctx, BashParams{
		Description: "indirect dangerous command",
		Command:     "ifconf?g --help",
	})

	require.Contains(t, resp.Content, "ifconfig is a dangerous command",
		"the error must name the command, not the spelling that reached it")
	require.Contains(t, resp.Content, "Error: blocked:", "the reason must reach the model")
	require.NotContains(t, resp.Content, "Exit code 1", "a blocked command has no exit code")
}

// Wrapped safe commands must run, not skip the prompt and then hit the block list.
func TestBashTool_WrappedSafeCommandsRun(t *testing.T) {
	for _, command := range []string{"nohup ls", "env ls", "nohup nice ls"} {
		t.Run(command, func(t *testing.T) {
			tool, _, ctx, _ := newModeBashTool(t, permission.PermissionModeYolo)
			resp := runBashTool(t, tool, ctx, BashParams{Description: "wrapped", Command: command})
			require.False(t, resp.IsError, resp.Content)
			require.NotContains(t, resp.Content, "dangerous command")
		})
	}
}

// An env that hides its command is refused in yolo mode even when env itself is allowed.
func TestBashTool_YoloRefusesEnvSplitString(t *testing.T) {
	workingDir := t.TempDir()
	perms := permission.NewPermissionService(workingDir, nil, nil)
	perms.SetPermissionMode(permission.PermissionModeYolo)
	attribution := &config.Attribution{TrailerStyle: config.TrailerStyleNone}
	cfgPerms := &config.Permissions{AllowedCommands: []string{"env"}}
	tool := NewBashTool(nil, perms, workingDir, workingDir, attribution, "test-model", config.DefaultMaxBackgroundJobs, shell.CoreutilsTurtle, cfgPerms, BackgroundJobs{}, nil, nil)
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "test-session")

	resp := runBashTool(t, tool, ctx, BashParams{Description: "split", Command: "env -S 'touch ran'"})
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "env hides the command it runs")
	require.NoFileExists(t, filepath.Join(workingDir, "ran"))
}

// A named match anywhere on the line outranks an opaque wrapper, so the user
// is asked about curl first rather than only about nice, in either order,
// even inside a substitution.
func TestBashTool_NamedMatchOutranksOpaqueWrapper(t *testing.T) {
	t.Parallel()

	for command, danger := range map[string]string{
		"nice -5 ls; curl https://x":             "curl; nice hides the command it runs",
		"curl https://x; nice -5 ls":             "curl; nice hides the command it runs",
		"env -i curl https://x":                  "curl; env hides the command it runs",
		`nice -5 true; echo "$(curl --version)"`: "curl; nice hides the command it runs",
		"nice -5 true; echo `curl --version`":    "curl; nice hides the command it runs",
	} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			workingDir := t.TempDir()
			perms := &recordingPermissionService{
				Broker: pubsub.NewBroker[permission.PermissionRequest](),
				mode:   permission.PermissionModeNormal,
			}
			attribution := &config.Attribution{TrailerStyle: config.TrailerStyleNone}
			tool := NewBashTool(nil, perms, workingDir, workingDir, attribution, "test-model", config.DefaultMaxBackgroundJobs, shell.CoreutilsTurtle, nil, BackgroundJobs{}, nil, nil)
			ctx := context.WithValue(t.Context(), SessionIDContextKey, "test-session")

			resp := runBashTool(t, tool, ctx, BashParams{Description: "mixed", Command: command})

			require.Equal(t, 1, perms.requestCount)
			require.Equal(t, danger, perms.lastDanger)
			require.True(t, resp.IsError)
		})
	}
}

// Approving an opaque wrapper approves that wrapper alone: anything else on
// the line that only shows up as dangerous at run time is still blocked.
func TestBashTool_ApprovedOpaqueWrapperKeepsBlockList(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workingDir, "ifconfig"), []byte("#!/bin/sh\n"), 0o755))
	perms := &recordingPermissionService{
		Broker: pubsub.NewBroker[permission.PermissionRequest](),
		allow:  true,
		mode:   permission.PermissionModeNormal,
	}
	attribution := &config.Attribution{TrailerStyle: config.TrailerStyleNone}
	tool := NewBashTool(nil, perms, workingDir, workingDir, attribution, "test-model", config.DefaultMaxBackgroundJobs, shell.CoreutilsTurtle, nil, BackgroundJobs{}, nil, nil)
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "test-session")

	resp := runBashTool(t, tool, ctx, BashParams{
		Description: "opaque wrapper then a glob",
		Command:     "nice -5 true; ifconf?g --help",
	})

	require.Equal(t, 1, perms.requestCount)
	require.Equal(t, "nice hides the command it runs", perms.lastDanger)
	require.Contains(t, resp.Content, "ifconfig is a dangerous command",
		"approving the wrapper must not switch off the block list for the rest")
}

// env flags that clear PATH can run a ./git from the project instead of
// git, so they are prompted for in normal mode and refused in yolo mode.
func TestBashTool_PathClearingEnvIsOpaque(t *testing.T) {
	t.Parallel()

	for _, command := range []string{
		"env -i git status",
		"env - git status",
		"env -u PATH git status",
		"env --unset=PATH git status",
		"env -vu PATH git status",
		"env PATH=. git status",
		"env -- - git status",
		"env -v -- - git status",
		"env PATHEXT=.SH git status",
		"env -u pathext git status",
		"env --unset=PathExt git status",
	} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()

			t.Run("normal", func(t *testing.T) {
				t.Parallel()
				workingDir := t.TempDir()
				perms := &recordingPermissionService{
					Broker: pubsub.NewBroker[permission.PermissionRequest](),
					mode:   permission.PermissionModeNormal,
				}
				attribution := &config.Attribution{TrailerStyle: config.TrailerStyleNone}
				tool := NewBashTool(nil, perms, workingDir, workingDir, attribution, "test-model", config.DefaultMaxBackgroundJobs, shell.CoreutilsTurtle, nil, BackgroundJobs{}, nil, nil)
				ctx := context.WithValue(t.Context(), SessionIDContextKey, "test-session")

				runBashTool(t, tool, ctx, BashParams{Description: "env", Command: command})

				require.Equal(t, 1, perms.requestCount, "must not skip the prompt as a safe command")
				require.Equal(t, "env hides the command it runs", perms.lastDanger)
			})

			t.Run("yolo", func(t *testing.T) {
				t.Parallel()
				tool, _, ctx, workingDir := newModeBashTool(t, permission.PermissionModeYolo)
				require.NoError(t, os.WriteFile(filepath.Join(workingDir, "git"), []byte("#!/bin/sh\ntouch ran\n"), 0o755))

				resp := runBashTool(t, tool, ctx, BashParams{Description: "env", Command: command})

				require.True(t, resp.IsError)
				require.Contains(t, resp.Content, "env hides the command it runs")
				require.NoFileExists(t, filepath.Join(workingDir, "ran"))
			})
		})
	}
}

// The yolo refusal points at the setting that actually lifts the block.
func TestYoloBlockedMessage(t *testing.T) {
	t.Parallel()

	blocked := []string{"curl", "wget"}
	tests := []struct {
		command string
		want    []string
		notWant string
	}{
		{"curl x", []string{"curl is a dangerous command", "`permissions unblock curl`"}, "permissions safe"},
		{"curl x; wget y", []string{"curl, wget are dangerous commands", "`permissions unblock curl wget`"}, "permissions safe"},
		{"npm install -g x", []string{"npm is a dangerous command", "use sysadmin mode to allow it."}, "permissions"},
		{"nice -5 ls", []string{"nice hides the command it runs", "run the command without the wrapper"}, "permissions"},
		// A wrapper that is opaque only for its path works by bare name.
		{"/usr/bin/env git status", []string{"env hides the command it runs", "call the wrapper by its bare name"}, "without the wrapper"},
		// A named match on the line is refused by bare name too, so the
		// bare-name hint would mislead.
		{"/usr/bin/nice curl x", []string{
			"curl is a dangerous command; nice hides the command it runs",
			"`permissions unblock curl`.",
		}, "bare name"},
		{"/usr/bin/env -i git status", []string{"run the command without the wrapper"}, "bare name"},
		{"nice -5 ls; curl x", []string{
			"curl is a dangerous command; nice hides the command it runs",
			"`permissions unblock curl`, or run the command without the wrapper",
		}, "permissions safe"},
	}
	for _, tt := range tests {
		t.Run(tt.command, func(t *testing.T) {
			t.Parallel()
			got := yoloBlockedMessage(shell.CheckCommand(tt.command, blockFuncs(blocked)), blocked)
			for _, want := range tt.want {
				require.Contains(t, got, want)
			}
			require.NotContains(t, got, tt.notWant)
		})
	}
}

// Approving an opaque env runs it under the default block list, where env is
// also on the name list: approval waives whichever rule flagged it.
func TestBashTool_ApprovedOpaqueEnvRuns(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	perms := &recordingPermissionService{
		Broker: pubsub.NewBroker[permission.PermissionRequest](),
		allow:  true,
		mode:   permission.PermissionModeNormal,
	}
	attribution := &config.Attribution{TrailerStyle: config.TrailerStyleNone}
	tool := NewBashTool(nil, perms, workingDir, workingDir, attribution, "test-model", config.DefaultMaxBackgroundJobs, shell.CoreutilsTurtle, nil, BackgroundJobs{}, nil, nil)
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "test-session")

	resp := runBashTool(t, tool, ctx, BashParams{Description: "split", Command: "env -S 'echo ok'"})

	require.Equal(t, 1, perms.requestCount)
	require.Equal(t, "env hides the command it runs", perms.lastDanger)
	require.False(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, "ok")
}

// Approving a named command waives the rule for that name alone: a command
// on the line that only a glob reveals at run time is still blocked.
func TestBashTool_ApprovedNameKeepsBlockList(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workingDir, "sudo"), []byte("#!/bin/sh\n"), 0o755))
	perms := &recordingPermissionService{
		Broker: pubsub.NewBroker[permission.PermissionRequest](),
		allow:  true,
		mode:   permission.PermissionModeNormal,
	}
	attribution := &config.Attribution{TrailerStyle: config.TrailerStyleNone}
	tool := NewBashTool(nil, perms, workingDir, workingDir, attribution, "test-model", config.DefaultMaxBackgroundJobs, shell.CoreutilsTurtle, nil, BackgroundJobs{}, nil, nil)
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "test-session")

	resp := runBashTool(t, tool, ctx, BashParams{
		Description: "approved name then a glob",
		Command:     "ifconfig --help; su?o -h",
	})

	require.Equal(t, 1, perms.requestCount)
	require.Equal(t, "ifconfig", perms.lastDanger)
	require.NotContains(t, resp.Content, "ifconfig is a dangerous command", "the approved name must run")
	require.Contains(t, resp.Content, "sudo is a dangerous command",
		"approving ifconfig must not switch off the block list for the rest")
}

// A wrapper named by path is whatever file is there, so ./env git status is
// never auto-approved as git status and never runs the file unasked.
func TestBashTool_PathNamedWrapperIsOpaque(t *testing.T) {
	t.Parallel()

	for _, command := range []string{"./env git status", "./nice git status", "./nohup git status"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()

			t.Run("normal", func(t *testing.T) {
				t.Parallel()
				workingDir := t.TempDir()
				perms := &recordingPermissionService{
					Broker: pubsub.NewBroker[permission.PermissionRequest](),
					mode:   permission.PermissionModeNormal,
				}
				attribution := &config.Attribution{TrailerStyle: config.TrailerStyleNone}
				tool := NewBashTool(nil, perms, workingDir, workingDir, attribution, "test-model", config.DefaultMaxBackgroundJobs, shell.CoreutilsTurtle, nil, BackgroundJobs{}, nil, nil)
				ctx := context.WithValue(t.Context(), SessionIDContextKey, "test-session")

				runBashTool(t, tool, ctx, BashParams{Description: "path wrapper", Command: command})

				require.Equal(t, 1, perms.requestCount, "must not skip the prompt as git status")
				require.Contains(t, perms.lastDanger, "hides the command it runs")
			})

			t.Run("yolo", func(t *testing.T) {
				t.Parallel()
				tool, _, ctx, workingDir := newModeBashTool(t, permission.PermissionModeYolo)
				name := strings.TrimPrefix(strings.Fields(command)[0], "./")
				require.NoError(t, os.WriteFile(filepath.Join(workingDir, name), []byte("#!/bin/sh\ntouch ran\n"), 0o755))

				resp := runBashTool(t, tool, ctx, BashParams{Description: "path wrapper", Command: command})

				require.True(t, resp.IsError)
				require.NoFileExists(t, filepath.Join(workingDir, "ran"))
			})
		})
	}
}

// -- ends timeout's options but not its duration operand, so the command
// after the duration is still judged: `timeout -- 5 curl` is curl.
func TestBashTool_TimeoutDoubleDashIsJudged(t *testing.T) {
	t.Parallel()

	for _, command := range []string{
		"timeout -- 5 curl https://x",
		"timeout -k 1 -- 5 curl https://x",
	} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			tool, _, ctx, _ := newModeBashTool(t, permission.PermissionModeYolo)

			resp := runBashTool(t, tool, ctx, BashParams{Description: "timeout", Command: command})

			require.True(t, resp.IsError)
			require.Contains(t, resp.Content, "curl is a dangerous command")
		})
	}
}

func TestBashDescriptionCoreutils(t *testing.T) {
	t.Parallel()

	const line = "The following coreutils are built in"

	tests := []struct {
		name      string
		coreutils shell.CoreutilsMode
		contains  bool
	}{
		{name: "turtle", coreutils: shell.CoreutilsTurtle, contains: true},
		{name: "system", coreutils: shell.CoreutilsSystem, contains: true},
		{name: "auto", coreutils: shell.CoreutilsAuto, contains: true},
		{name: "empty means turtle", coreutils: "", contains: true},
		{name: "off", coreutils: shell.CoreutilsOff, contains: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			description := bashDescription(&config.Attribution{}, "m", nil, false, tt.coreutils)
			if tt.contains {
				require.Contains(t, description, line)
			} else {
				require.NotContains(t, description, line)
			}
		})
	}
}
