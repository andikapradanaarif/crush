package tools

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"fmt"
	"html/template"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/cmdlog"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/fsext"
	"github.com/charmbracelet/crush/internal/lsp"
	"github.com/charmbracelet/crush/internal/permission"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/charmbracelet/crush/internal/shell"
	"github.com/charmbracelet/crush/internal/toolclass"
)

type BashParams struct {
	Description         string `json:"description" description:"A brief description of what the command does, try to keep it under 30 characters or so"`
	Command             string `json:"command" description:"The command to execute"`
	WorkingDir          string `json:"working_dir,omitempty" description:"The working directory to execute the command in (defaults to current directory)"`
	RunInBackground     bool   `json:"run_in_background,omitempty" description:"Set to true (boolean) to run this command in the background. Use job_output to read the output later."`
	AutoBackgroundAfter int    `json:"auto_background_after,omitempty" description:"Seconds to wait before automatically moving the command to a background job (default: 60)"`
}

type BashPermissionsParams struct {
	Description         string `json:"description"`
	Command             string `json:"command"`
	WorkingDir          string `json:"working_dir"`
	RunInBackground     bool   `json:"run_in_background"`
	AutoBackgroundAfter int    `json:"auto_background_after"`
	// SessionProgram is set when "allow for session" would approve every
	// later call of this program rather than only this exact command, so
	// the prompt can say so.
	SessionProgram string `json:"session_program,omitempty"`
}

type BashResponseMetadata struct {
	StartTime        int64  `json:"start_time"`
	EndTime          int64  `json:"end_time"`
	Output           string `json:"output"`
	Description      string `json:"description"`
	WorkingDirectory string `json:"working_directory"`
	Background       bool   `json:"background,omitempty"`
	ShellID          string `json:"shell_id,omitempty"`
	// Done/ExitCode record the run's verdict when the command completed
	// within the tool call. A non-zero exit is reported as text output,
	// not an error response — consumers that need the verdict (e.g. the
	// verification gate) must read exit_code, not the result type. Both
	// marshal explicitly (no omitempty) so done:true + exit_code:0 is
	// distinguishable from a still-running command by a consumer that
	// checks key presence.
	Done     bool `json:"done"`
	ExitCode int  `json:"exit_code"`
}

const (
	BashToolName = "bash"

	DefaultAutoBackgroundAfter = 60 // Commands taking longer automatically become background jobs
	MaxOutputLength            = 30000
	BashNoOutput               = "no output"

	// backgroundFastFailWait is how long a background command is watched
	// for an early exit before it is reported as a running job.
	backgroundFastFailWait = time.Second
)

//go:embed bash.md.tpl
var bashDescriptionTmpl []byte

var bashDescriptionTpl = template.Must(
	template.New("bashDescription").
		Parse(string(bashDescriptionTmpl)),
)

type bashDescriptionData struct {
	BannedCommands  string
	MaxOutputLength int
	Attribution     config.Attribution
	ModelID         string
	RgAvailable     bool
	GhAvailable     bool
	JobReports      bool
	Coreutils       bool
}

// defaultBlockedCommands is the built-in dangerous-command list. It is a
// default, not a hardcoded policy: the `permissions` config block can add
// to it and take away from it (see resolveBlockedCommands).
var defaultBlockedCommands = []string{
	// Network/Download tools
	"alias",
	"aria2c",
	"axel",
	"chrome",
	"curl",
	"curlie",
	"firefox",
	"http-prompt",
	"httpie",
	"links",
	"lynx",
	"nc",
	"safari",
	"scp",
	"ssh",
	"telnet",
	"w3m",
	"wget",
	"xh",

	// System administration
	"doas",
	"su",
	"sudo",

	// Indirect execution. eval and xargs run commands the check can't see;
	// env and nohup are looked through, so these only catch them bare.
	"env",
	"eval",
	"nohup",
	"xargs",

	// Package managers
	"apk",
	"apt",
	"apt-cache",
	"apt-get",
	"dnf",
	"dpkg",
	"emerge",
	"home-manager",
	"makepkg",
	"opkg",
	"pacman",
	"paru",
	"pkg",
	"pkg_add",
	"pkg_delete",
	"portage",
	"rpm",
	"yay",
	"yum",
	"zypper",

	// System modification
	"at",
	"batch",
	"chkconfig",
	"crontab",
	"fdisk",
	"mkfs",
	"mount",
	"parted",
	"service",
	"systemctl",
	"umount",

	// Network configuration
	"firewall-cmd",
	"ifconfig",
	"ip",
	"iptables",
	"netstat",
	"pfctl",
	"route",
	"ufw",
}

// resolveBlockedCommands returns the effective dangerous-command list:
// the built-in defaults plus perms.BlockedCommands, minus
// perms.AllowedCommands.
//
// The built-in order is preserved and user additions are appended. The list is
// embedded verbatim in the tool description, so it has to be deterministic, but
// sorting it would scramble the category grouping the defaults are written in
// and churn the prompt for every existing user.
func resolveBlockedCommands(perms *config.Permissions) []string {
	if perms == nil {
		return slices.Clone(defaultBlockedCommands)
	}
	// Both sides are normalized the way the block list itself matches, so a
	// config entry spelled "/usr/bin/CURL" or " curl " lines up with the
	// "curl" already on the list. Without this, allowing a command by a
	// slightly different spelling did nothing at all, which is the worst way
	// for a permission setting to be wrong: it looks applied.
	allowed := make(map[string]struct{}, len(perms.AllowedCommands))
	for _, cmd := range perms.AllowedCommands {
		allowed[shell.NormalizeCommandName(cmd)] = struct{}{}
	}

	blocked := make([]string, 0, len(defaultBlockedCommands)+len(perms.BlockedCommands))
	blocked = append(blocked, defaultBlockedCommands...)
	for _, cmd := range perms.BlockedCommands {
		if name := shell.NormalizeCommandName(cmd); name != "" {
			blocked = append(blocked, name)
		}
	}
	blocked = slices.DeleteFunc(blocked, func(c string) bool {
		_, ok := allowed[shell.NormalizeCommandName(c)]
		return ok
	})

	seen := make(map[string]struct{}, len(blocked))
	deduped := blocked[:0]
	for _, cmd := range blocked {
		if _, dup := seen[cmd]; dup {
			continue
		}
		seen[cmd] = struct{}{}
		deduped = append(deduped, cmd)
	}
	return deduped
}

func bashDescription(attribution *config.Attribution, modelID string, blocked []string, jobReports bool, coreutils shell.CoreutilsMode) string {
	var out bytes.Buffer
	if err := bashDescriptionTpl.Execute(&out, bashDescriptionData{
		BannedCommands:  strings.Join(blocked, ", "),
		MaxOutputLength: MaxOutputLength,
		Attribution:     *attribution,
		ModelID:         modelID,
		RgAvailable:     getRg() != "",
		GhAvailable:     ghAvailable,
		JobReports:      jobReports,
		Coreutils:       coreutils != shell.CoreutilsOff,
	}); err != nil {
		// this should never happen.
		panic("failed to execute bash description template: " + err.Error())
	}
	return out.String()
}

// blockFuncs builds the block list from the resolved dangerous commands.
// The flat command list is configurable; the argument blockers below are
// structural rules about specific flags rather than a list of binaries, so
// they stay built in.
func blockFuncs(blocked []string) []shell.BlockFunc {
	return []shell.BlockFunc{
		shell.CommandsBlocker(blocked),
		shell.OpaqueWrapperBlocker(),

		// System package managers
		shell.ArgumentsBlocker("apk", []string{"add"}, nil),
		shell.ArgumentsBlocker("apt", []string{"install"}, nil),
		shell.ArgumentsBlocker("apt-get", []string{"install"}, nil),
		shell.ArgumentsBlocker("dnf", []string{"install"}, nil),
		shell.ArgumentsBlocker("pacman", nil, []string{"-S"}),
		shell.ArgumentsBlocker("pkg", []string{"install"}, nil),
		shell.ArgumentsBlocker("yum", []string{"install"}, nil),
		shell.ArgumentsBlocker("zypper", []string{"install"}, nil),

		// Language-specific package managers
		shell.ArgumentsBlocker("brew", []string{"install"}, nil),
		shell.ArgumentsBlocker("cargo", []string{"install"}, nil),
		shell.ArgumentsBlocker("gem", []string{"install"}, nil),
		shell.ArgumentsBlocker("go", []string{"install"}, nil),
		shell.ArgumentsBlocker("npm", []string{"install"}, []string{"--global"}),
		shell.ArgumentsBlocker("npm", []string{"install"}, []string{"-g"}),
		shell.ArgumentsBlocker("pip", []string{"install"}, []string{"--user"}),
		shell.ArgumentsBlocker("pip3", []string{"install"}, []string{"--user"}),
		shell.ArgumentsBlocker("pnpm", []string{"add"}, []string{"--global"}),
		shell.ArgumentsBlocker("pnpm", []string{"add"}, []string{"-g"}),
		shell.ArgumentsBlocker("yarn", []string{"global", "add"}, nil),

		// `go test -exec` can run arbitrary commands
		shell.ArgumentsBlocker("go", []string{"test"}, []string{"-exec"}),
	}
}

// NewBashTool returns the bash tool. Every shell it starts is tagged with
// the scope jobs gives it, so the job tools can find it and the owner can
// stop it with [shell.BackgroundShellManager.KillOwned].
func NewBashTool(lspManager *lsp.Manager, permissions permission.Service, workingDir, spillDir string, attribution *config.Attribution, modelID string, maxBackgroundJobs int, coreutils shell.CoreutilsMode, perms *config.Permissions, jobs BackgroundJobs, cmdLog cmdlog.Service, progress pubsub.Publisher[ToolProgress]) fantasy.AgentTool {
	blocked := resolveBlockedCommands(perms)
	userSafe := userSafeCommands(perms)
	return fantasy.NewAgentTool(
		BashToolName,
		string(bashDescription(attribution, modelID, blocked, jobs.Reports(), coreutils)),
		func(ctx context.Context, params BashParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.Command == "" {
				return fantasy.NewTextErrorResponse("missing command"), nil
			}

			// Determine working directory
			execWorkingDir := cmp.Or(params.WorkingDir, workingDir)

			// Check whether the command is dangerous so we can surface a
			// warning in the permission dialog.
			check := shell.CheckCommand(params.Command, blockFuncs(blocked))
			auto, gitReason := autoApproved(ctx, params.Command, execWorkingDir, check, userSafe)

			sessionID := GetSessionFromContext(ctx)
			if sessionID == "" {
				return fantasy.ToolResponse{}, fmt.Errorf("session ID is required for executing shell command")
			}
			mode := permissions.PermissionMode()
			if !auto {
				if check.Matched && mode.RefusesDangerous() {
					return fantasy.NewTextErrorResponse(yoloBlockedMessage(check, blocked)), nil
				}

				// Path is only the working directory here, so key the
				// session grant to the program being run, or to the exact
				// command when a program-wide grant would be too broad.
				grantKey := bashGrantKey(params.Command, check.Matched)
				permParams := BashPermissionsParams{
					Description:         params.Description,
					Command:             params.Command,
					WorkingDir:          params.WorkingDir,
					RunInBackground:     params.RunInBackground,
					AutoBackgroundAfter: params.AutoBackgroundAfter,
				}
				description := fmt.Sprintf("Execute command: %s", params.Command)
				if grantKey != params.Command {
					permParams.SessionProgram = grantKey
					description += fmt.Sprintf(" (allow for session allows every `%s` command)", grantKey)
				}
				p, err := permissions.Request(
					ctx,
					permission.CreatePermissionRequest{
						SessionID:   sessionID,
						Path:        execWorkingDir,
						ToolCallID:  call.ID,
						ToolName:    BashToolName,
						Action:      "execute",
						Description: description,
						Params:      permParams,
						Danger:      cmp.Or(check.Reason, gitReason),
						GrantKey:    grantKey,
					},
				)
				if err != nil {
					return fantasy.ToolResponse{}, err
				}
				if !p {
					return NewPermissionDeniedResponse(), nil
				}
			}

			// A match reaching here was approved at a prompt. Waive exactly
			// what the prompt showed and keep the block list for
			// everything else, so approving one command cannot carry
			// another on the line past it.
			var blocksToUse []shell.BlockFunc
			if mode != permission.PermissionModeSysadmin {
				blocksToUse = shell.Approve(blockFuncs(blocked), check)
			}
			scope, err := jobs.Scope(ctx)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			reporter := newProgressReporter(ctx, progress, sessionID, call.ID)
			shellOpts := &shell.Options{
				WorkingDir: execWorkingDir,
				BlockFuncs: blocksToUse,
				Coreutils:  coreutils,
				// Nobody approved this command, so git runs hardened.
				HardenGit: auto,
			}
			return executeBashCommand(ctx, params, shellOpts, spillDir, maxBackgroundJobs, lspManager, jobs, scope, cmdLog, sessionID, call.ID, reporter)
		},
	)
}

// autoApproved reports whether command may run without a prompt: it is
// read-only, the block list doesn't name it, and any git it runs sees only
// inert repository config. gitReason says why git config stopped it.
func autoApproved(ctx context.Context, command, dir string, check shell.CommandCheck, userSafe []safeCommand) (ok bool, gitReason string) {
	programs, safe := safeCommandsIn(command, userSafe)
	if !safe || check.Matched {
		return false, ""
	}
	if slices.Contains(programs, "git") {
		if reason, untrusted := shell.UntrustedGitConfig(ctx, dir); untrusted {
			return false, reason
		}
	}
	return true, ""
}

// yoloBlockedMessage names the way out so the model doesn't retry variations.
// `permissions unblock` only lifts the flat command list, so it is offered
// only for commands on it; the argument rules have no switch of their own.
func yoloBlockedMessage(check shell.CommandCheck, blocked []string) string {
	var fix string
	unblockable := slices.DeleteFunc(slices.Clone(check.Names), func(name string) bool {
		return !slices.Contains(blocked, name)
	})
	if len(unblockable) > 0 {
		fix += ", or drop it from the block list with `permissions unblock " + strings.Join(unblockable, " ") + "`"
	}
	// A wrapper named by path is opaque only because it may be any file,
	// so the way out is its bare name; anything else needs the wrapper gone.
	// The bare name only helps when no command on the line is refused by
	// name: `nice curl x` is still refused for curl.
	byPath := len(check.Names) == 0 && slices.ContainsFunc(check.Wrappers, shell.OpaqueOnlyByPath)
	hides := slices.ContainsFunc(check.Wrappers, func(argv []string) bool { return !shell.OpaqueOnlyByPath(argv) })
	if byPath {
		fix += ", or call the wrapper by its bare name instead of a path"
	}
	if hides || (check.Hidden && len(check.Wrappers) == 0) {
		fix += ", or run the command without the wrapper"
	}
	return fmt.Sprintf("blocked: %s, and yolo mode blocks dangerous commands without asking. Tell the user: they can switch to normal mode to be asked about it or use sysadmin mode to allow it%s.", check.Blocked(), fix)
}

func executeBashCommand(ctx context.Context, params BashParams, shellOpts *shell.Options, spillDir string, maxBackgroundJobs int, lspManager *lsp.Manager, jobs BackgroundJobs, scope shell.JobScope, cmdLog cmdlog.Service, sessionID, toolCallID string, progress *progressReporter) (fantasy.ToolResponse, error) {
	// If explicitly requested as background, start immediately with detached context
	if params.RunInBackground {
		startTime := time.Now()
		bgManager := shell.GetBackgroundShellManager()
		// The pre-exec stamp rides the job to whichever path
		// records it — sync fast-exit, job_output, or kill.
		headBefore := preRunHead(ctx, cmdLog)
		// Use background context so it continues after tool returns
		bgShell, err := bgManager.Start(context.Background(), scope, shellOpts, params.Command, params.Description, maxBackgroundJobs, headBefore)
		if err != nil {
			return fantasy.NewTextErrorResponse("Failed to start background shell: " + err.Error()), nil
		}
		bgShell.ToolCallID = toolCallID
		bgShell.MarkBackground()

		// Wait a short time to detect fast failures (blocked commands,
		// syntax errors, etc.), returning early when the command finishes
		// or the call is cancelled. A cancelled call still reports the
		// job, which keeps running detached.
		fastFailTimer := time.NewTimer(backgroundFastFailWait)
		select {
		case <-bgShell.Done():
		case <-fastFailTimer.C:
		case <-ctx.Done():
		}
		fastFailTimer.Stop()
		stdout, stderr, done, execErr := bgShell.GetOutput()

		if done {
			// Command failed or completed very quickly
			bgManager.Remove(bgShell.ID)

			interrupted := shell.IsInterrupt(execErr)
			exitCode := shell.ExitCode(execErr)
			recordRun(ctx, cmdLog, sessionID, toolCallID, bgShell, stdout, stderr, execErr)

			stdout = formatOutput(ctx, stdout, stderr, execErr, spillDir)
			stdout += lspDiagnosticsForFailure(params.Command, exitCode, interrupted, lspManager)

			metadata := BashResponseMetadata{
				StartTime:        startTime.UnixMilli(),
				EndTime:          time.Now().UnixMilli(),
				Output:           stdout,
				Description:      params.Description,
				Background:       params.RunInBackground,
				WorkingDirectory: bgShell.WorkingDir,
				Done:             true,
				ExitCode:         exitCode,
			}
			if stdout == "" {
				return fantasy.WithResponseMetadata(fantasy.NewTextResponse(BashNoOutput), metadata), nil
			}
			stdout += fmt.Sprintf("\n\n<cwd>%s</cwd>", normalizeWorkingDir(bgShell.WorkingDir))
			return fantasy.WithResponseMetadata(fantasy.NewTextResponse(stdout), metadata), nil
		}

		// Still running after fast-failure check - return as background job
		jobs.watch(scope, bgShell)
		metadata := BashResponseMetadata{
			StartTime:        startTime.UnixMilli(),
			EndTime:          time.Now().UnixMilli(),
			Description:      params.Description,
			WorkingDirectory: bgShell.WorkingDir,
			Background:       true,
			ShellID:          bgShell.ID,
		}
		response := fmt.Sprintf("Background shell started with ID: %s\n\n%s", bgShell.ID, jobs.nextSteps())
		return fantasy.WithResponseMetadata(fantasy.NewTextResponse(response), metadata), nil
	}

	// Start synchronous execution with auto-background support
	startTime := time.Now()

	// Start with detached context so it can survive if moved to background
	bgManager := shell.GetBackgroundShellManager()
	headBefore := preRunHead(ctx, cmdLog)
	bgShell, err := bgManager.Start(context.Background(), scope, shellOpts, params.Command, params.Description, maxBackgroundJobs, headBefore)
	if err != nil {
		return fantasy.NewTextErrorResponse("Failed to start shell: " + err.Error()), nil
	}

	// Wait for either completion, auto-background threshold, or context cancellation
	autoBackgroundAfter := cmp.Or(params.AutoBackgroundAfter, DefaultAutoBackgroundAfter)
	autoBackgroundThreshold := time.Duration(autoBackgroundAfter) * time.Second
	timer := time.NewTimer(autoBackgroundThreshold)
	defer timer.Stop()
	progressTicker := time.NewTicker(progressPollInterval)
	defer progressTicker.Stop()

wait:
	for {
		select {
		case <-bgShell.Done():
			break wait
		case <-timer.C:
			break wait
		case <-progressTicker.C:
			progress.report(bgShell)
		case <-ctx.Done():
			// Incoming context was cancelled before we moved to background
			// Kill the shell and return error
			bgManager.Kill(ctx, bgShell.ID)
			if cmdLog != nil && bgShell.TakeRecorded() {
				killOut, killErr, kDone, kErr := bgShell.GetOutput()
				run := cmdlog.Run{
					SessionID:   sessionID,
					ToolCallID:  toolCallID,
					Command:     params.Command,
					CWD:         bgShell.Shell.GetWorkingDir(),
					Stdout:      killOut,
					Stderr:      killErr,
					Err:         ctx.Err(),
					Interrupted: true,
					HeadBefore:  bgShell.HeadBefore,
					Components:  bgShell.Shell.TakeComponents(),
				}
				// The job may have reached its own verdict
				// just before the kill landed — record it.
				if kDone {
					run.Err = kErr
					run.ExitCode = shell.ExitCode(kErr)
					run.Ran = shell.IsExitStatus(kErr)
					run.Interrupted = shell.IsInterrupt(kErr)
				}
				cmdLog.RecordRun(ctx, run)
			}
			return fantasy.ToolResponse{}, ctx.Err()
		}
	}
	stdout, stderr, done, execErr := bgShell.GetOutput()

	if done {
		// Command completed within threshold - return synchronously
		// Remove from background manager since we're returning directly
		// Don't call Kill() as it cancels the context and corrupts the exit code
		bgManager.Remove(bgShell.ID)

		interrupted := shell.IsInterrupt(execErr)
		exitCode := shell.ExitCode(execErr)
		recordRun(ctx, cmdLog, sessionID, toolCallID, bgShell, stdout, stderr, execErr)

		stdout = formatOutput(ctx, stdout, stderr, execErr, spillDir)
		stdout += lspDiagnosticsForFailure(params.Command, exitCode, interrupted, lspManager)

		metadata := BashResponseMetadata{
			StartTime:        startTime.UnixMilli(),
			EndTime:          time.Now().UnixMilli(),
			Output:           stdout,
			Description:      params.Description,
			Background:       params.RunInBackground,
			WorkingDirectory: bgShell.WorkingDir,
			Done:             true,
			ExitCode:         exitCode,
		}
		if stdout == "" {
			return fantasy.WithResponseMetadata(fantasy.NewTextResponse(BashNoOutput), metadata), nil
		}
		stdout += fmt.Sprintf("\n\n<cwd>%s</cwd>", normalizeWorkingDir(bgShell.WorkingDir))
		return fantasy.WithResponseMetadata(fantasy.NewTextResponse(stdout), metadata), nil
	}

	// Still running - keep as background job
	bgShell.ToolCallID = toolCallID
	bgShell.MarkBackground()
	jobs.watch(scope, bgShell)
	metadata := BashResponseMetadata{
		StartTime:        startTime.UnixMilli(),
		EndTime:          time.Now().UnixMilli(),
		Description:      params.Description,
		WorkingDirectory: bgShell.WorkingDir,
		Background:       true,
		ShellID:          bgShell.ID,
	}
	response := fmt.Sprintf("Command is taking longer than expected and has been moved to background.\n\nBackground shell ID: %s\n\n%s", bgShell.ID, jobs.nextSteps())
	return fantasy.WithResponseMetadata(fantasy.NewTextResponse(response), metadata), nil
}

// recordRun writes the finished job to command memory when a service is
// wired and the shell still owns the record — the first consumer to
// TakeRecorded wins, so a job_output read that got there first leaves
// nothing to double-count.
func recordRun(ctx context.Context, cmdLog cmdlog.Service, sessionID, toolCallID string, bgShell *shell.BackgroundShell, stdout, stderr string, execErr error) {
	if cmdLog == nil || !bgShell.TakeRecorded() {
		return
	}
	interrupted := shell.IsInterrupt(execErr)
	cmdLog.RecordRun(ctx, cmdlog.Run{
		SessionID:   sessionID,
		ToolCallID:  toolCallID,
		Command:     bgShell.Command,
		CWD:         bgShell.Shell.GetWorkingDir(),
		Stdout:      stdout,
		Stderr:      stderr,
		Err:         execErr,
		ExitCode:    shell.ExitCode(execErr),
		Ran:         shell.IsExitStatus(execErr),
		Interrupted: interrupted,
		HeadBefore:  bgShell.HeadBefore,
		Components:  bgShell.Shell.TakeComponents(),
	})
}

// preRunHead stamps HEAD just before the command execs — the
// recorded run then attributes only the movement in [pre, post], so
// an external commit landing between two runs stays outside every
// run's range (#365). Empty without a memory service or outside a
// repo; the run then falls back to the ledger baseline. The read
// sits on the exec critical path — normally ~ms, worst case
// HeadSHA's 3s cap when .git is wedged.
func preRunHead(ctx context.Context, cmdLog cmdlog.Service) string {
	if cmdLog == nil {
		return ""
	}
	return cmdLog.HeadSHA(ctx)
}

// isBuildOrTestCommand reports whether command invokes a known build,
// test, or lint tool. The vocabulary lives in internal/toolclass so
// command-memory classification shares it.
func isBuildOrTestCommand(command string) bool {
	return toolclass.IsBuildOrTestCommand(command)
}

// lspDiagnosticsForFailure appends current LSP project diagnostics to
// failed build/test command output so the model gets ground truth to
// fix against without a separate lsp_diagnostics call. Returns "" when
// the command is not a known build/test invocation, when the command
// did not fail, or when no diagnostics are available.
func lspDiagnosticsForFailure(command string, exitCode int, interrupted bool, lspManager *lsp.Manager) string {
	if interrupted || exitCode == 0 || lspManager == nil || !isBuildOrTestCommand(command) {
		return ""
	}
	diags := FormatDiagnostics("", lspManager)
	if diags == "" {
		return ""
	}
	return "\n\n" + diags
}

// formatOutput joins stdout, stderr, and how the command ended.
func formatOutput(ctx context.Context, stdout, stderr string, execErr error, spillDir string) string {
	stdout = TruncateOutput(ctx, stdout, spillDir)
	stderr = TruncateOutput(ctx, stderr, spillDir)

	errorMessage := stderr
	if status := shell.Describe(execErr); status != "" {
		if errorMessage != "" {
			errorMessage += "\n"
		}
		errorMessage += status
	}

	hasBothOutputs := stdout != "" && stderr != ""

	if hasBothOutputs {
		stdout += "\n"
	}

	if errorMessage != "" {
		stdout += "\n" + errorMessage
	}

	return stdout
}

func normalizeWorkingDir(path string) string {
	if runtime.GOOS == "windows" {
		path = strings.ReplaceAll(path, fsext.WindowsWorkingDirDrive(), "")
	}
	return filepath.ToSlash(path)
}
