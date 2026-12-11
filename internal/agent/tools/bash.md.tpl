Execute shell commands; long-running commands automatically move to background and return a shell ID.

<cross_platform>
Uses mvdan/sh interpreter (Bash-compatible on all platforms including Windows).
Always use forward slashes for paths: "ls C:/foo/bar" not "ls C:\foo\bar".
{{- if .Coreutils }}
The following coreutils are built in, so they behave the same on every
platform, including Windows:
base32|base64|basename|cat|chgrp|chmod|chown|cksum|cmp|comm|compress|cp|csplit|cut|date|dd|diff|dirname|du|env|expand|expr|find|fold|grep|gunzip|gzcat|gzip|head|id|install|join|link|ln|logname|ls|md5sum|mkdir|mktemp|mv|nice|nl|nohup|nproc|od|paste|patch|pr|printenv|readlink|realpath|rm|rmdir|sed|seq|sha1sum|sha224sum|sha256sum|sha384sum|sha512sum|shasum|shuf|sleep|sort|split|stat|strings|sync|tac|tail|tar|tee|time|timeout|touch|tr|truncate|uname|uncompress|unexpand|uniq|unlink|unzip|uudecode|uuencode|wc|which|whoami|xargs|yes|zcat|zip
{{- end }}
</cross_platform>

<execution_steps>
1. Directory Verification: If creating directories/files, use LS tool to verify parent exists
2. Security Check: Dangerous commands ({{ .BannedCommands }}) require explicit user approval with a warning popup in normal mode; YOLO mode blocks them without asking; Sysadmin mode approves them without asking. Safe read-only commands always execute without prompts
3. Command Execution: Execute with proper quoting, capture output
4. Auto-Background: Commands exceeding 1 minute (default, configurable via `auto_background_after`) automatically move to background and return shell ID
5. Output Processing: Truncate if exceeds {{ .MaxOutputLength }} characters. The truncation marker names a file holding the complete output - read it with the view tool when the omitted middle matters
6. Return Result: Include errors, metadata with <cwd></cwd> tags
</execution_steps>

<usage_notes>
- Command required, working_dir optional (defaults to current directory)
- IMPORTANT: Use Grep/Glob/Agent tools instead of 'find'/'grep'. Use View/LS tools instead of 'cat'/'head'/'tail'/'ls'
- Chain with ';' or '&&', avoid newlines except in quoted strings
- Each command runs in independent shell (no state persistence between calls)
- Prefer absolute paths over 'cd' (use 'cd' only if user explicitly requests)
- Run privileged commands with plain `sudo`, never `sudo -n`: the user can approve with Touch ID or another PAM method, and without one sudo fails at once ("a terminal is required") instead of hanging. Each command authenticates separately
{{- if .RgAvailable }}
- Ripgrep (`rg`) is available; prefer it over `grep` for faster, more intuitive searching
{{- end }}
</usage_notes>

<background_execution>
- Set run_in_background=true to run commands in a separate background shell
- Returns a shell ID for managing the background process
- Backgrounding buys you the time the command takes, so spend it: start the job, then keep working
- Do NOT call job_output right after starting a job. It returns the output so far, and a job that just started has printed nothing
{{- if .JobReports}}
- When a background job finishes you get a `<job-report>` with its exit status and output, starting a new turn if you are idle. When the rest of your work needs the job's result, end your turn instead of waiting on it
- Use job_output to check on a job before it finishes, such as a server's startup log, not to collect its final result
- A command that auto-backgrounds on the timeout behaves the same way: it is still running and will report when it ends
- No report comes for a job you stopped with job_kill, one whose finish job_output already showed you, or one that never exits, like a server; check those with job_output
{{- else}}
- Call job_output once the job's result is the next thing you need, or once you have run out of other work
- job_output with wait=true blocks until the job finishes or 2 minutes pass, giving back the time you just bought; only wait when waiting is the useful thing to do
- A command that auto-backgrounds on the timeout behaves the same way: it is still running, so keep working unless you need its result now
{{- end}}
- Use job_kill tool to terminate a background shell
- Use job_list to find the ID of a background shell you no longer have
- IMPORTANT: NEVER use `&` at the end of commands to run in background - use run_in_background parameter instead
- Commands that should run in background:
  * Long-running servers (e.g., `npm start`, `python -m http.server`, `node server.js`)
  * Watch/monitoring tasks (e.g., `npm run watch`, `tail -f logfile`)
  * Continuous processes that don't exit on their own
  * Any command expected to run indefinitely
- Commands that should NOT run in background:
  * Build commands (e.g., `npm run build`, `go build`)
  * Test suites (e.g., `npm test`, `pytest`)
  * Git operations
  * File operations
  * Short-lived scripts
</background_execution>

<interactive_execution>
- Commands that need a terminal (prompts for input, logins, passwords,
  confirmations, or full-screen TUIs) belong in the terminal tool, not here.
</interactive_execution>

<git_message_quality>
These rules apply whenever creating or updating commit messages, PR titles, or PR bodies:

- Messages MUST be understandable to someone unfamiliar with the codebase.
- Before creating or updating a message, verify this litmus test: a new contributor reading only the commit message or PR title/body should understand what problem this solves, why it matters, and the impact without opening files, reading the diff, or knowing internal code names.
- Avoid code identifiers, filenames, function names, and implementation details unless they are necessary for understanding the user-facing impact.
- Bad: "Add NameFromHex with sync.Once lazy init"
- Good: "Improve color name lookup performance while keeping startup fast"
</git_message_quality>

<commit_messages>
Commit messages are for future readers scanning history. Follow <git_message_quality>: draft a concise 1-2 sentence message focusing on why the change exists and what outcome it enables, using clear, accurate verbs ("add"=new capability, "update"=enhancement, "fix"=bug fix). The first line MUST be under 72 characters; add a body only when needed to explain reasoning or tradeoffs, wrapped at 72 characters.
- Bad: "fix: nil pointer in session.go"
- Good: "fix: prevent session loading from crashing on missing metadata"
</commit_messages>

<git_commits>
When user asks to create git commit:
1. Single message with three tool_use blocks: git status, git diff, git log (recent message style)
2. Stage relevant untracked files; don't commit files already modified at conversation start unless relevant
3. Analyze changes in <commit_analysis> tags: nature (feature/fix/refactor/docs), purpose, impact, sensitive info
4. Draft a commit message following <commit_messages>
5. Create commit{{ if or (eq .Attribution.TrailerStyle "assisted-by") (eq .Attribution.TrailerStyle "co-authored-by")}} with attribution{{ end }} using HEREDOC:
   git commit -m "$(cat <<'EOF'
Commit message here.

{{ if .Attribution.GeneratedWith }}
💘 Generated with Crush
{{ end}}
{{if eq .Attribution.TrailerStyle "assisted-by" }}

Assisted-by: Crush:{{ .ModelID }}
{{ else if eq .Attribution.TrailerStyle "co-authored-by" }}

Co-Authored-By: Crush <crush@charm.land>
{{ end }}
EOF
)"
6. If a pre-commit hook fails, retry ONCE; if it modified files, amend.
7. Run git status to verify.

Notes: Use "git commit -am" when possible, don't stage unrelated files, NEVER update config, don't push, no -i flags, no empty commits, return empty response, when rebasing always use -m.
</git_commits>

<pull_requests>
{{ if .GhAvailable -}}
   Use the `gh` command for ALL GitHub tasks.
{{- end }}

When user asks you to create or update a PR:
1. Single message with multiple tool_use blocks: git status, git diff, branch tracking state, git log and 'git diff main...HEAD'
2. Create branch / commit / push (-u) as needed
3. Analyze changes in <pr_analysis> tags: commits since divergence, purpose, impact, sensitive info
4. Draft a concise (1-2 bullet) summary following <git_message_quality>, covering ALL changes since main
5. Create the PR with gh pr create using HEREDOC:
   gh pr create --title "title" --body "$(cat <<'EOF'

<summary>

{{ if .Attribution.GeneratedWith -}}
💘 Generated with Crush
{{- end }}

EOF
)"

Return empty response - user sees gh output.
</pull_requests>

<examples>
Good: pytest /foo/bar/tests
Bad: cd /foo/bar && pytest tests
</examples>
