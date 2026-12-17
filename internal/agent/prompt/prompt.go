package prompt

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"text/template"
	"time"

	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/filepathext"
	"github.com/charmbracelet/crush/internal/gitutil"
	"github.com/charmbracelet/crush/internal/home"
	"github.com/charmbracelet/crush/internal/shell"
	"github.com/charmbracelet/crush/internal/skills"
)

// Prompt represents a template-based prompt generator.
type Prompt struct {
	name        string
	template    *template.Template
	now         func() time.Time
	platform    string
	workingDir  string
	interactive bool
	canWrite    bool
	toolNames   []string

	// needsGitStatus reports whether the template mentions GitStatus.
	// Collecting it spawns git twice, and prompts such as the task
	// subagent's are rebuilt on every turn without ever rendering it.
	needsGitStatus bool

	// skillOverrides fetches the repository-scoped skill toggle state at
	// Build time: which skills the repository disabled and which it
	// re-enabled over the config. Nil means no overrides.
	skillOverrides func(ctx context.Context) (disabled, enabled []string)
}

type PromptDat struct {
	Provider           string
	Model              string
	Config             config.Config
	WorkingDir         string
	IsGitRepo          bool
	Platform           string
	Date               string
	GitStatus          string
	ContextFiles       []ContextFile
	GlobalContextFiles []ContextFile
	AvailSkillXML      string
	NotebookEnabled    bool
	// AgentTools is the AllowedTools list of the agent this prompt is
	// built for — templates must not advertise tools the agent lacks.
	// Resolved from cfg.Agents[p.name]; prompt names match agent IDs,
	// and prompts without an agent entry (initialize, agentic_fetch)
	// leave it nil. Snapshotted at Build time: the system prompt
	// renders once per agent build, so a config reload swapping the
	// tool palette leaves it stale until the next build — the same
	// lifecycle as every other config-derived PromptDat field. Note
	// the contract is "allowed, not built" — conditional builds
	// (question when headless, map without an index) can still be
	// absent from the live set; safe for tools whose registration
	// tracks AllowedTools exactly, like recall/notebook_search.
	AgentTools []string
	// ProjectIndexEnabled reports whether the map tool is registered —
	// the prompt's map hint must not render when the tool is absent, or
	// the model calls a tool it doesn't have and burns turns on
	// tool-not-found errors.
	ProjectIndexEnabled bool
	// Interactive reports whether the run can ask the user (the TUI
	// path). Headless renders must never mention interactive-only
	// tools — a model that hallucinates a `question` call it doesn't
	// have burns turns on tool-not-found errors.
	Interactive bool
	// CanWrite marks an agent that may edit files — the task template
	// renders its write-capable clauses only under it.
	CanWrite bool
	// ToolNames are the tools the agent is actually given, which is not
	// always its whole configured set: some tools depend on the run mode.
	ToolNames []string
}

// HasTool reports whether the agent is given the named tool.
func (d PromptDat) HasTool(name string) bool {
	return slices.Contains(d.ToolNames, name)
}

// Tools returns the subset of names the agent is given, in the order asked.
func (d PromptDat) Tools(names ...string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return !d.HasTool(name) })
}

type ContextFile struct {
	Path    string
	Content string
}

type Option func(*Prompt)

func WithTimeFunc(fn func() time.Time) Option {
	return func(p *Prompt) {
		p.now = fn
	}
}

func WithPlatform(platform string) Option {
	return func(p *Prompt) {
		p.platform = platform
	}
}

// WithCanWrite marks the prompt as belonging to an agent that can edit files.
func WithCanWrite(canWrite bool) Option {
	return func(p *Prompt) {
		p.canWrite = canWrite
	}
}

// WithToolNames sets the tools the agent is actually given, so a prompt that
// advertises its tools cannot promise one that was never attached.
func WithToolNames(names []string) Option {
	return func(p *Prompt) {
		p.toolNames = names
	}
}

func WithWorkingDir(workingDir string) Option {
	return func(p *Prompt) {
		p.workingDir = workingDir
	}
}

// WithInteractive marks whether the rendered prompt is for a run that
// can ask the user — the template renders the ask-capable clauses only
// in that mode.
func WithInteractive(interactive bool) Option {
	return func(p *Prompt) {
		p.interactive = interactive
	}
}

// WithSkillOverrides supplies the repository-scoped skill toggle state,
// evaluated when the prompt is built. disabled lists skills turned off
// for the repository; enabled lists config-disabled skills turned back
// on for it.
func WithSkillOverrides(disabled, enabled func(ctx context.Context) []string) Option {
	return func(p *Prompt) {
		p.skillOverrides = func(ctx context.Context) (d, e []string) {
			if disabled != nil {
				d = disabled(ctx)
			}
			if enabled != nil {
				e = enabled(ctx)
			}
			return d, e
		}
	}
}

// NewPrompt parses promptTemplate up front, so a malformed template fails
// here instead of on every turn that builds it.
func NewPrompt(name, promptTemplate string, opts ...Option) (*Prompt, error) {
	t, err := template.New(name).Funcs(template.FuncMap{
		"join": strings.Join,
		"hasTool": func(tools []string, name string) bool {
			return slices.Contains(tools, name)
		},
	}).Parse(promptTemplate)
	if err != nil {
		return nil, fmt.Errorf("parsing %s prompt template: %w", name, err)
	}
	p := &Prompt{
		name:     name,
		template: t,
		now:      time.Now,
		// A plain text match is deliberately conservative: any template
		// that could reach the field names it, so none goes without.
		needsGitStatus: strings.Contains(promptTemplate, "GitStatus"),
	}
	for _, opt := range opts {
		opt(p)
	}
	return p, nil
}

func (p *Prompt) Build(ctx context.Context, provider, model string, store *config.ConfigStore) (BuiltPrompt, error) {
	var sb strings.Builder
	d, err := p.promptData(ctx, provider, model, store)
	if err != nil {
		return BuiltPrompt{}, err
	}
	if err := p.template.Execute(&sb, d); err != nil {
		return BuiltPrompt{}, fmt.Errorf("executing template: %w", err)
	}

	text := sb.String()
	return BuiltPrompt{
		Text:     text,
		Sections: extractSections(text),
	}, nil
}

func processFile(filePath string) *ContextFile {
	content, truncated, err := readBounded(filePath)
	if err != nil {
		return nil
	}
	if truncated {
		slog.Warn("Context file exceeds read limit, truncating",
			"path", filePath,
			"limit_bytes", maxContextFileReadSize)
	}
	return &ContextFile{
		Path:    filePath,
		Content: content,
	}
}

func processContextPath(p string, store *config.ConfigStore) []ContextFile {
	var contexts []ContextFile
	fullPath := filepathext.SmartJoin(store.WorkingDir(), p)
	info, err := os.Stat(fullPath)
	if err != nil {
		return contexts
	}
	if info.IsDir() {
		// WalkDir visits entries in lexical order, so directory-loaded
		// context is already deterministic.
		filepath.WalkDir(fullPath, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() {
				if result := processFile(path); result != nil {
					contexts = append(contexts, *result)
				}
			}
			return nil
		})
	} else {
		result := processFile(fullPath)
		if result != nil {
			contexts = append(contexts, *result)
		}
	}
	return contexts
}

// ExpandPath resolves ~ and environment variables in a config-supplied path.
func ExpandPath(path string, store *config.ConfigStore) string {
	path = home.Long(path)
	// Handle environment variable expansion using the same pattern as config
	if strings.HasPrefix(path, "$") {
		if expanded, err := store.Resolver().ResolveValue(path); err == nil {
			path = expanded
		}
	}

	return path
}

// loadContextFiles loads and deduplicates context files from a list of
// paths. The configured order is preserved for explicit paths — a user
// who deliberately orders context files (general rules before specific
// overrides) keeps that order — and directory walks already return
// entries in lexical order, so the result is deterministic.
func loadContextFiles(paths []string, store *config.ConfigStore) []ContextFile {
	var files []ContextFile
	seen := map[string]bool{}
	for _, pth := range paths {
		expanded := ExpandPath(pth, store)
		pathKey := strings.ToLower(expanded)
		if seen[pathKey] {
			continue
		}
		seen[pathKey] = true
		files = append(files, processContextPath(expanded, store)...)
	}
	return files
}

func (p *Prompt) promptData(ctx context.Context, provider, model string, store *config.ConfigStore) (PromptDat, error) {
	workingDir := cmp.Or(p.workingDir, store.WorkingDir())
	platform := cmp.Or(p.platform, runtime.GOOS)

	cfg := store.Config()
	contextFiles := loadContextFiles(cfg.Options.ContextPaths, store)
	globalContextFiles := loadContextFiles(cfg.Options.GlobalContextPaths, store)

	// Discover and load skills metadata.
	var availSkillXML string

	// Start with builtin skills.
	allSkills := skills.DiscoverBuiltin()
	builtinNames := make(map[string]bool, len(allSkills))
	for _, s := range allSkills {
		builtinNames[s.Name] = true
	}

	// Discover user skills from configured paths.
	if len(cfg.Options.SkillsPaths) > 0 {
		expandedPaths := make([]string, 0, len(cfg.Options.SkillsPaths))
		for _, pth := range cfg.Options.SkillsPaths {
			expandedPaths = append(expandedPaths, ExpandPath(pth, store))
		}
		for _, userSkill := range skills.Discover(expandedPaths) {
			if builtinNames[userSkill.Name] {
				slog.Warn("User skill overrides builtin skill", "name", userSkill.Name)
			}
			allSkills = append(allSkills, userSkill)
		}
	}

	// Deduplicate: user skills override builtins with the same name.
	allSkills = skills.Deduplicate(allSkills)

	// Filter out disabled skills. Repository-scoped overrides merge into
	// the config list: repo-disabled skills hide even without a config
	// entry, and a repo-enabled override restores a config-disabled
	// skill unless the repository also disables it.
	disabled := cfg.Options.DisabledSkills
	if p.skillOverrides != nil {
		repoDisabled, repoEnabled := p.skillOverrides(ctx)
		disabled = skills.EffectiveDisabled(disabled, repoDisabled, repoEnabled)
	}
	allSkills = skills.Filter(allSkills, disabled)

	if len(allSkills) > 0 {
		availSkillXML = skills.ToPromptXML(allSkills)
	}

	isGit := isGitRepo(store.WorkingDir())
	data := PromptDat{
		Provider:            provider,
		Model:               model,
		Config:              *cfg,
		WorkingDir:          filepath.ToSlash(workingDir),
		IsGitRepo:           isGit,
		Platform:            platform,
		Date:                p.now().Format("1/2/2006"),
		AvailSkillXML:       availSkillXML,
		NotebookEnabled:     cfg.Options.NotebookIsEnabled(),
		ProjectIndexEnabled: cfg.Options.ProjectIndexEnabled(),
		Interactive:         p.interactive,
		CanWrite:            p.canWrite,
		ToolNames:           p.toolNames,
	}
	// AgentTools resolves unconditionally — templates render it as the
	// tool list outside any gated section. The notebook tools register
	// only when the notebook is on, so templates gate recall/search
	// guidance behind NotebookEnabled as well.
	if agent, ok := cfg.Agents[p.name]; ok {
		data.AgentTools = agent.AllowedTools
	}
	if isGit && p.needsGitStatus {
		var err error
		data.GitStatus, err = getGitStatus(ctx, store.WorkingDir())
		if err != nil {
			return PromptDat{}, err
		}
	}

	data.ContextFiles = contextFiles
	data.GlobalContextFiles = globalContextFiles
	return data, nil
}

func isGitRepo(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

func getGitStatus(ctx context.Context, dir string) (string, error) {
	branch := getGitBranch(dir)
	// Nobody approved these commands, so git runs hardened, and not at all
	// unless the repository's config is known to be inert.
	if _, untrusted := shell.UntrustedGitConfig(ctx, dir); untrusted {
		return branch, nil
	}
	sh := shell.NewShell(&shell.Options{
		WorkingDir: dir,
		HardenGit:  true,
	})
	status, err := getGitStatusSummary(ctx, sh)
	if err != nil {
		return "", err
	}
	commits, err := getGitRecentCommits(ctx, sh)
	if err != nil {
		return "", err
	}
	return branch + status + commits, nil
}

// getGitBranch reads the checked-out branch straight from the repository.
// This runs on every prompt build, so it stays off the shell: spawning git
// each turn is wasted work, and a detail of prompt assembly has no business
// passing through command blocking and permission policy.
func getGitBranch(dir string) string {
	branch := gitutil.CurrentBranch(dir)
	if branch == "" {
		return ""
	}
	return fmt.Sprintf("Current branch: %s\n", branch)
}

func getGitStatusSummary(ctx context.Context, sh *shell.Shell) (string, error) {
	out, _, err := sh.Exec(ctx, "git status --short 2>/dev/null | head -20")
	if err != nil {
		return "", nil
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return "Status: clean\n", nil
	}
	return fmt.Sprintf("Status:\n%s\n", out), nil
}

func getGitRecentCommits(ctx context.Context, sh *shell.Shell) (string, error) {
	out, _, err := sh.Exec(ctx, "git log --oneline -n 3 2>/dev/null")
	if err != nil || out == "" {
		return "", nil
	}
	out = strings.TrimSpace(out)
	return fmt.Sprintf("Recent commits:\n%s\n", out), nil
}

func (p *Prompt) Name() string {
	return p.name
}
