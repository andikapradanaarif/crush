// Package agent is the core orchestration layer for Crush AI agents.
//
// It provides session-based AI agent functionality for managing
// conversations, tool execution, and message handling. It coordinates
// interactions between language models, messages, sessions, and tools while
// handling features like automatic summarization, queuing, and token
// management.
package agent

import (
	"cmp"
	"context"
	cryptorand "crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"charm.land/catwalk/v3/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/bedrock"
	"charm.land/fantasy/providers/google"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openrouter"
	"charm.land/fantasy/providers/vercel"
	"charm.land/lipgloss/v2"
	"charm.land/tone"
	"github.com/charmbracelet/crush/internal/agent/hyper"
	"github.com/charmbracelet/crush/internal/agent/notify"
	"github.com/charmbracelet/crush/internal/agent/prompt"
	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/charmbracelet/crush/internal/agent/tools/mcp"
	notebooktool "github.com/charmbracelet/crush/internal/agent/tools/notebook"
	"github.com/charmbracelet/crush/internal/cmdlog"
	"github.com/charmbracelet/crush/internal/compaction"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/csync"
	"github.com/charmbracelet/crush/internal/filetracker"
	"github.com/charmbracelet/crush/internal/hooks"
	"github.com/charmbracelet/crush/internal/ledger"
	"github.com/charmbracelet/crush/internal/lsp"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/notebook"
	"github.com/charmbracelet/crush/internal/params"
	"github.com/charmbracelet/crush/internal/permission"
	"github.com/charmbracelet/crush/internal/proto"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/charmbracelet/crush/internal/redact"
	"github.com/charmbracelet/crush/internal/session"
	"github.com/charmbracelet/crush/internal/stringext"
	"github.com/charmbracelet/crush/internal/version"
	"github.com/charmbracelet/x/ansi"
)

const (
	DefaultSessionName = "Untitled Session"
)

// summarizeBuffer returns how many free tokens left in a context window of
// contextWindow tokens trigger auto-summarization when the user configured
// percent as how much of the window may fill first.
func summarizeBuffer(contextWindow int64, percent int) int64 {
	return contextWindow * int64(100-percent) / 100
}

var userAgent = fmt.Sprintf("Charm-Crush/%s (https://charm.land/crush)", version.Version)

// providerStoppedTurnMessage is the banner title recorded when a provider
// ends the response on its own terms (fantasy's error/other finish
// reasons) instead of completing it. Details are filled in per turn.
const providerStoppedTurnMessage = "Provider stopped the response"

// Used to remove <think> tags from generated titles.
var (
	thinkTagRegex       = regexp.MustCompile(`(?s)<think>.*?</think>`)
	orphanThinkTagRegex = regexp.MustCompile(`</?think>`)
)

type SessionAgentCall struct {
	SessionID string
	// RunID, when non-empty, is the caller-supplied correlator that
	// gets echoed back on the notify.RunComplete event emitted for
	// this turn. It is preserved when the call is enqueued behind a
	// busy session so the queued turn's terminal event is still
	// recognisable to the original caller. Callers that need a
	// reliable completion contract (e.g. `crush run` against a
	// session that may be busy) MUST set it; SessionID alone is
	// ambiguous when concurrent turns share the same session.
	RunID             string
	Channel           string
	HiddenUserMessage bool
	// QueueOnly delivers the call only into an active turn; on an idle
	// session Run returns ErrSessionIdle instead of starting one.
	QueueOnly bool
	Prompt    string
	// Report is a subagent or job report this call delivers. It is written to
	// the transcript only when delivered, so it lands where the model
	// reads it. Prompt is still what the model reads for it.
	Report *message.SubAgentReport
	// Model is the large model the options below were built for. Run pins
	// an unset one to the current model on entry.
	Model            Model
	ProviderOptions  fantasy.ProviderOptions
	Attachments      []message.Attachment
	MaxOutputTokens  int64
	Temperature      *float64
	TopP             *float64
	TopK             *int64
	FrequencyPenalty *float64
	PresencePenalty  *float64
	NonInteractive   bool
	// MaxSteps ends the run once it has taken this many model steps. Zero
	// means no limit.
	MaxSteps int

	// HostContext is what the host application had in view when the
	// prompt was sent. The model sees it with this prompt only; it is
	// not stored with the message.
	HostContext proto.HostContext
	// OnComplete, when non-nil, replaces the default RunComplete
	// publish path: the inner Run hands the terminal payload to this
	// callback instead of emitting it on the RunComplete broker. The
	// coordinator uses this hook to coalesce the unauthorized →
	// re-auth → retry chain into a single user-visible terminal
	// event, so non-interactive clients (e.g. `crush run`) don't
	// exit on a stale failed-attempt RunComplete before the
	// successful retry. It is intentionally stripped when queueing
	// a busy-session call (see Run): the originating
	// coordinator.Run has long returned by the time the queued
	// recursion drains, so falling back to the default broker
	// publish keeps the event visible to subscribers.
	OnComplete func(notify.RunComplete)
	// Accepted, when non-nil, is the accept reservation taken by
	// BeginAccepted before the call was dispatched onto a goroutine
	// (the client/server fire-and-forget path). Run consumes it under
	// dispatchMu[SessionID] once the accepted -> (cancel-on-entry |
	// queued | active) transition has been chosen. When nil
	// (in-process / local callers like AppWorkspace), behavior is
	// unchanged and no accept tracking applies.
	Accepted *AcceptedRun
	// acceptSeq carries the accept sequence of the handle that produced
	// this call after it has been enqueued and its Accepted handle
	// stripped. The queue-drain paths compare it against a session's
	// cancel mark so a follow-up queued before a cancel is dropped while
	// one queued after the cancel survives. 0 means untracked (an
	// in-process enqueue with no accept reservation), which the drain
	// paths treat as covered by any present mark, preserving the
	// pre-sequence behavior.
	acceptSeq uint64
	// currentUserMsgID is the persisted initiating user message's ID,
	// stamped by Run after createUserMessage (#340): prior-turn
	// bookkeeping re-reads the transcript AFTER the prompt persists, so
	// a fresh List returns the in-flight prompt itself — it must be
	// excluded or it mints a phantom turn that pre-empts its own
	// evidence row under the (session, turn_id) unique key.
	currentUserMsgID string
	// OnAuthRefresh, when non-nil, is called by fantasy when a stream
	// fails with an authentication error (HTTP 401). The callback should
	// refresh credentials and return nil on success, in which case
	// fantasy retries the stream transparently. Returning an error
	// surfaces the original auth error without retry.
	OnAuthRefresh func(ctx context.Context, err *fantasy.ProviderError) error
	// RepairAttempts counts the repair retries this call has already
	// consumed across every run-boundary edge (verification, todos,
	// stall). The edge layer builds each retry as a clone of the
	// caller with this field incremented, so the shared budget
	// propagates across the recursive Run boundary where a Run-local
	// counter would reset.
	RepairAttempts int
	// RunStamp identifies the user turn's run boundary for the scope
	// gate's explore→execute bookkeeping. Run stamps a zero value
	// once; repair retries clone the caller and keep it, so a user
	// turn gets one boundary check regardless of transport (TUI,
	// `crush run`, backend) rather than one per retry Run.
	RunStamp uint64
	// deferred carries the firing edge triggers that lost this
	// boundary's single prompt slot to an escalation-family winner —
	// the seam stamps it on the retry clone and merges the triggers
	// back at the next boundary (prompt slot if free, exhaustion note
	// if not, terminal note on a StopTurn-ended boundary).
	deferred []deferredTrigger
	// burnWatched marks a run-chain that already escalated write-less
	// spend once — stamped on the retry clone when the burn-watch
	// edge fires, cleared when a run in the chain makes a mutating
	// call. Per-chain scope: a fresh user turn starts unstamped —
	// including the user's answer to the escalation question, which
	// arrives as a new SessionAgentCall, so the bound is "one nag per
	// question round-trip", not per session.
	burnWatched bool
	// softWindowRetried marks a call chain that already consumed its
	// one summarize-and-continue compaction after a window-overflow
	// abort — stamped on the requeued clone by the summarize path.
	// Without it a post-compact render still over the window would
	// soft-cap forever: the guard bounds the chain at one attempt,
	// after which the request rides to the provider as before.
	softWindowRetried bool
	// reviewBase is the worktree's git baseline captured at this run's
	// start — the revision, pre-dirty paths, and pre-existing diff the
	// fresh-review edge diffs against so owner edits and mid-turn
	// commits don't corrupt the evidence. It rides the call so the
	// repair chain (`retry := call`) reviews the whole turn's delta,
	// not just the last attempt's patch.
	reviewBase *freshReviewState
	// resumed marks a call re-queued after auto-compaction cut its turn
	// short. Prompt stays the user's request; modelPrompt adds the note.
	resumed bool
	// stepsTaken counts the model steps earlier continuations of this call
	// already used, so MaxSteps bounds the whole turn across compactions.
	stepsTaken int
	// overflowRetried marks a call re-queued after the provider rejected the
	// request as too large, so a second rejection is reported, not retried.
	overflowRetried bool
}

// modelPrompt is the prompt text the model and the transcript see.
func (c SessionAgentCall) modelPrompt() string {
	if !c.resumed {
		return c.Prompt
	}
	return fmt.Sprintf("The previous session was interrupted because it got too long, the initial user request was: `%s`", c.Prompt)
}

// filterToolsForChannel scopes the tool list for a turn. A channel-originated
// turn (channel != "") sees only the originating channel server's tools plus
// all non-channel tools — the model's reach is restricted to the channel it
// is replying through, so it cannot accidentally send via a different
// messaging backend. A local turn (channel == "") keeps every tool,
// including channel server tools, so a user in the TUI can still ask the
// agent to send a message through Signal or any other enabled channel.
func filterToolsForChannel(agentTools []fantasy.AgentTool, channel string, states map[string]mcp.ClientInfo) []fantasy.AgentTool {
	if channel == "" {
		return agentTools
	}
	filtered := make([]fantasy.AgentTool, 0, len(agentTools))
	for _, agentTool := range agentTools {
		mcpTool, ok := agentTool.(interface{ MCP() string })
		if !ok {
			filtered = append(filtered, agentTool)
			continue
		}
		state, found := states[mcpTool.MCP()]
		if !found || !state.Channel || channel == mcpTool.MCP() {
			filtered = append(filtered, agentTool)
		}
	}
	return filtered
}

// ErrSessionIdle is returned for a QueueOnly call when no turn is active.
var ErrSessionIdle = errors.New("session is idle")

type SessionAgent interface {
	Run(context.Context, SessionAgentCall) (*fantasy.AgentResult, error)
	BeginAccepted(sessionID string) *AcceptedRun
	SetTools(tools []fantasy.AgentTool)
	SetSystemPrompt(systemPrompt prompt.BuiltPrompt)
	Cancel(sessionID string)
	CancelAll()
	HasActiveTurn(sessionID string) bool
	HasPendingWork(sessionID string) bool
	IsBusy() bool
	QueuedPrompts(sessionID string) int
	QueuedPromptsList(sessionID string) []string
	ClearQueue(sessionID string)
	AddNote(sessionID, text string)
	Summarize(context.Context, string, Model, string, fantasy.ProviderOptions, func(context.Context, *fantasy.ProviderError) error) error
	RestoreSummarize(context.Context, string) error
	SummarizePreview(context.Context, string, Model, string, fantasy.ProviderOptions, func(context.Context, *fantasy.ProviderError) error) (compaction.Preview, error)
	ConfirmSummarize(context.Context, string, compaction.Preview) error
	DiscardSummarize(context.Context, string, string) error
	Model() Model
	GenerateTitle(ctx context.Context, sessionID, userPrompt string)
}

type Model struct {
	Model      fantasy.LanguageModel
	CatwalkCfg catwalk.Model
	ModelCfg   config.SelectedModel
	FlatRate   bool
	// OAuth is true when the provider signs in by OAuth, so a rejected
	// credential calls for a new sign-in rather than a config change.
	OAuth bool
	// ProviderName is the provider's display name, such as "GitHub Copilot".
	ProviderName string
	// SystemPromptPrefix is the provider's configured system prompt prefix.
	SystemPromptPrefix string
	// SessionAffinityHeader is the provider's extra session header name,
	// sent alongside the defaults; empty sends only the defaults.
	SessionAffinityHeader string
	// build is the shared build this model came from; nil for test doubles.
	build *sharedBuild
}

// activeCancel wraps a context.CancelFunc with a unique pointer identity.
// The pointer is used for compare-and-delete in the dispatch completion path:
// when a finishing run's deferred cleanup fires, it must only remove its own
// entry — not a newer run's entry that was installed in the window between
// the explicit Del and the function return.
type activeCancel struct {
	cancel context.CancelFunc
}

type sessionAgent struct {
	// models hands out the agent's model set for a run on the given
	// session on every call, so a credential refresh reaches requests
	// already in flight. Session pins and overrides resolve inside the
	// closure; the shared default is the fallback.
	models       func(sessionID string) ModelSet
	systemPrompt *csync.Value[string]
	tools        *csync.Slice[fantasy.AgentTool]

	// promptSections holds the per-section measurements of the last
	// built system prompt, used for request composition telemetry.
	promptSections *csync.Slice[prompt.PromptSection]
	isSubAgent     bool
	sessions       session.Service
	messages       message.Service
	// cfg backs channel reply routing (config lookup + MCP tool
	// invocation) and cache warming settings. Nil in tests and subagents
	// that never see channel turns; sendChannelReply treats nil as
	// "routing disabled".
	cfg                  *config.ConfigStore
	disableAutoSummarize bool
	// autoSummarizeThreshold is the percent of the context window that may
	// fill before auto-summarizing. 0 uses the built-in thresholds.
	autoSummarizeThreshold int
	// prompts is every prompt's text as read at startup; summarize and
	// generateTitle take theirs from it. Nil falls back to the built-ins.
	prompts map[string]string
	// permissions answers whether the user is being asked about tool
	// calls at all. Nil in tests and anywhere that never needs to know.
	permissions permission.Service
	notify      pubsub.Publisher[notify.Notification]
	runComplete pubsub.Publisher[notify.RunComplete]
	hooks       *hooks.Runner
	// ledger is the session memory store; nil when observation is off.
	ledger        ledger.Service
	observeMemory bool

	// notebook provides per-event context summarization. Nil when
	// notebook is disabled.
	notebook notebook.Service
	// notebookEnabled controls whether notebook context compaction is
	// used instead of the legacy Summarize path.
	notebookEnabled bool
	// rawTokenBudget is the token budget for raw recent turns.
	rawTokenBudget int
	// configStore provides access to config for mem0 sync and
	// auto-inject lookups.
	configStore *config.ConfigStore
	// notebookSyncMem0 controls whether entries are synced to mem0.
	notebookSyncMem0 bool
	// notebookHydration controls whether a session's first turn seeds
	// its notebook from cross-session memory.
	notebookHydration bool
	// notebookMemoryServer is the MCP server name for mem0.
	notebookMemoryServer string
	// notebookAutoInject controls whether file references in the
	// user message trigger auto-injection of full notebook entries.
	notebookAutoInject bool
	// notebookCheckpoint controls the consolidated-position
	// checkpoint: generated at the write boundary and at run end.
	notebookCheckpoint bool
	// stubSuperseded enables replacing superseded file-read tool
	// results in the raw window with stub text once the notebook
	// boundary advances.
	stubSuperseded bool
	// priorTurns is the resolved options.notebook_prior_turns mode:
	// "verbatim", "stub", or "digest". Stub mode collapses completed,
	// covered turns' tool pairs at render; digest mode collapses the
	// same way and additionally consolidates each finished turn into
	// a granularity:turn notebook entry at run end.
	priorTurns string
	// foldTurns arms the ReFold-style frontier (#445, options.fold_turns):
	// the collapsible set quantizes to foldChunkTurns boundaries so the
	// folded prompt prefix stays byte-stable for the chunk's interior
	// boundaries — the cache-awareness a per-turn frontier would break.
	// The arm also runs the fold regardless of pressure engagement —
	// steady-state token savings are the point, not overflow insurance.
	foldTurns bool
	// foldSegments arms the segment-grain fold (#509,
	// options.fold_segments): covered, closed segments inside the
	// open turn collapse on the same quantized frontier at segment
	// grain — the only fold that can fire on a single-prompt
	// trajectory, where finished turns never exist.
	foldSegments bool
	// pressureGate gates the notebook render path — boundary
	// eviction, the prefix render, and prior-turn collapse — on
	// estimated request pressure vs. the context window. Below the
	// margin the render is verbatim; the machinery's value is
	// overflow insurance, and its steady-state cost is prefix cache
	// churn. When false the machinery runs unconditionally (the
	// pre-gate behavior). Coverage accrual is not gated: eviction
	// itself requires processed segments, so generation must run in
	// every regime for the gate to have anything to activate.
	pressureGate bool
	// enforceContextWindow turns the model's declared context_window
	// into a hard cap: a wire-bound render estimated to overflow it
	// fails with ErrContextWindowExceeded before the request leaves.
	// Unlike pressureGate it applies with or without the notebook —
	// it simulates the provider rejection an uncompressed control
	// arm would otherwise never hit on an endpoint whose real
	// window is larger than the manifest pin.
	enforceContextWindow bool
	// stubBoundary records the last raw-window boundary index per
	// session, so pending superseded flags promote to stubs only on
	// boundary moves.
	stubBoundary *csync.Map[string, int]
	// collapseRecorded marks prior turns whose collapse this process
	// already persisted, so per-step renders don't re-write the
	// collapsed_turns row — the table's primary key dedupes across
	// processes.
	collapseRecorded *csync.Map[string, *csync.Map[int64, bool]]
	// segCollapseRecorded marks segments whose fold this session
	// already counted — every render past the frontier move
	// collapses the same set again, and without the dedupe the
	// segments_collapsed telemetry would multiply by render count.
	segCollapseRecorded *csync.Map[string, *csync.Map[segmentKey, bool]]
	// stubStats accumulates per-session stubbing telemetry for
	// step-composition logging.
	stubStats *csync.Map[string, stubStats]
	// nbStats accumulates per-session notebook sufficiency telemetry
	// (recalls, re-views, selection pass contributions) shared with
	// the recall tool.
	nbStats *csync.Map[string, notebook.Stats]
	// nbScanIdx is the per-session high-water message index for
	// re-view scanning — only view/read calls past it count.
	nbScanIdx *csync.Map[string, int]
	// nbPendingReads holds view/read calls first seen unfinished
	// (toolCallID → file basename) so a call that completes after
	// the cursor swept past its index still counts once.
	nbPendingReads *csync.Map[string, map[string]string]
	// reconcileSeen is the reconcile edge's once-per-session
	// suppression: (session, failure signature, open epoch) → the row
	// already flagged at a boundary. A flagged row's explanation or
	// tolerance stands for the session; a resolve-and-reopen (new
	// first_seen) flags fresh, and a new session flags fresh.
	reconcileSeen sync.Map
	// turnSels is the once-per-user-turn open_failures selection,
	// session → {RunStamp, verdict}. Repair retries clone the caller
	// and keep the stamp, so a retry Run reuses the selection the
	// user prompt produced instead of re-binding its injected retry
	// text — which literally names the rows it complains about.
	turnSels *csync.Map[string, turnSelection]
	// cmdlog is the project command/failure memory. May be nil.
	cmdlog cmdlog.Service
	// failureMemory injects the <open_failures> tail — cmdlog's
	// unresolved rows — at the request tail. Recording is always on;
	// this gates injection.
	failureMemory bool
	// failureMemoryEdgesOff records the reconcile run-edge gated
	// under failure_memory instead of firing (options.failure_memory_edges
	// resolves off) — the edge's contribution can be ablated apart
	// from the tail (#249). Inverted so the zero value stays armed,
	// matching the flag's default-true semantics.
	failureMemoryEdgesOff bool
	// referentMemory injects the <referent_memory> tail — learned
	// phrase→target candidates (#165, options.referent_memory).
	// Episode recording is always on under cmdlog; this gates the
	// read side only.
	referentMemory bool
	// sessionMemory injects the <session_memory> tail — pointers to
	// prior sessions resolved from vague/continuation prompts via
	// per-session digests + FTS5 (#164, options.session_memory).
	sessionMemory bool
	// memoryTelemetry is the opt-in local-only usage log (issue #206)
	// — nil when disabled. agentID attributes its records in
	// multi-agent sessions.
	memoryTelemetry *memoryTelemetry
	agentID         string
	// filetracker provides the session's read/write working set for
	// notebook selection and turn-context augmentation. Nil skips the
	// working-set and liveness passes.
	filetracker filetracker.Service
	// turnContext selects the per-turn context augmentation tier
	// (options.turn_context): "off" or "session".
	turnContext string
	// memParams is the resolved memory parameter set (#228) — the
	// selector caps, text bounds, and TTL values this agent runs
	// under; the same snapshot cmdlog stamps as param_version.
	// Read through memoryParams(): fixtures that build the struct
	// literally leave it zero, which must mean defaults, not
	// all-zero caps.
	memParams params.Memory
	// edgeParams is the resolved run-edge set (#408) — the boundary
	// thresholds and per-edge flags this agent's edges consult;
	// read through edges(), same zero-means-defaults contract as
	// memParams.
	edgeParams params.Edges
	// resolverStates maps session → the L3 resolver's cache + call
	// budget counter (#216). Coordinator-owned and shared across
	// agent rebuilds, like usageLedger; nil allocates its own.
	resolverStates *csync.Map[string, *resolverState]
	// ambiguityClarification enables the calibrated-autonomy gates:
	// the turn-zero vagueness pre-filter and the first-write scope
	// gate (options.ambiguity_clarification).
	ambiguityClarification bool
	// freshReview arms the fresh-review edge's completion check
	// (options.fresh_review) — the flag gates the edge's scan; the
	// reviewer model is always the session's own large slot so the
	// A/B isolates context freshness, not model strength (#442).
	freshReview bool
	// findBugsReview swaps the reviewer's stance from confirming
	// completeness to hunting failure (options.find_bugs_review,
	// #443) — the L4 framing arm. Evidence and contract stay
	// identical so the paired read isolates the frame.
	findBugsReview bool
	// interactive records whether the run can ask the user — the
	// mode the clarification gates degrade on.
	interactive bool
	// advisorModel resolves the edge advisor's model per call —
	// nil when options.edge_advisor is off. The deterministic judge
	// still decides when an edge fires; the advisor only runs on a
	// fire and never on its own (#440). The ctx bounds a named
	// model's fire-time provider build.
	advisorModel func(ctx context.Context, sessionID string) Model
	// lspManager backs the plan-evidence scan's live diagnostics
	// re-check — a fix landing outside a covered write's window
	// (in-place bash edits, external tools) mints no resolution
	// entry, so a stale failed verdict would latch without it.
	lspManager *lsp.Manager
	// edgeStore persists run-boundary edge firing rows — harness
	// telemetry, not notebook concepts, so it is threaded directly
	// rather than riding a service. Nil skips the records.
	edgeStore EdgeFiringStore
	// edgeStats accumulates per-session edge firing counts for
	// SessionTelemetry, shared across agent rebuilds so a rebuilt
	// coordinator does not lose counts. Nil allocates its own.
	edgeStats *csync.Map[string, map[string]int]
	// reqStats accumulates per-session request-size telemetry — the
	// prompt-token growth curve and last rendered request's
	// composition — shared across agent rebuilds. Nil allocates its
	// own.
	reqStats *csync.Map[string, requestStats]
	// usageLedger accumulates usage from EVERY model invocation on
	// the session — main runs, queue/repair continuations, summarize
	// calls — the single ledger the eval export reads. Shared across
	// agent rebuilds. Nil allocates its own.
	usageLedger *csync.Map[string, ledgerUsage]
	// tailAudit snapshots the session's last rendered turn tail for
	// SessionTelemetry — the ephemeral tail's only durable trace.
	// Shared across agent rebuilds. Nil allocates its own.
	tailAudit *csync.Map[string, TailAudit]
	// tailRuns is the per-session audit history — every Run's
	// rendered tail in order, so a turn's repair-chain renders stay
	// individually inspectable instead of last-write-wins (#249).
	// Agent-local like reconcileSeen: a rebuild loses the history,
	// not the tail the telemetry reads.
	tailRuns *csync.Map[string, []TailAudit]
	// detachedWork tracks spawned detached goroutines (segment,
	// checkpoint, and digest generation, flagging, title) so a
	// short-lived process can join them before exiting instead of
	// killing them mid-flight. Shared across agent rebuilds. Nil
	// allocates its own.
	detachedWork *sync.WaitGroup
	// runStampGen is the monotonic source of per-Run stamps the scope
	// gate uses to reset its explore→execute boundary bookkeeping.
	// Atomic: Run invocations on different sessions can race on it.
	// The counter is seeded with a random epoch in the high bits —
	// checkpoint run:<stamp> tags are durable and segmentTrackers are
	// shared across rebuilds, so a stamp sequence that restarted at 1
	// would let a resumed session's stale tags and claims suppress
	// fresh checkpoints.
	runStampGen atomic.Uint64
	// segmentTrackers holds per-session intra-turn segment state:
	// in-flight generation marks and backfill claims, shared across
	// agent rebuilds so a rebuilt coordinator cannot double-fire.
	segmentTrackers *csync.Map[string, *segmentTracker]
	// prefixCache holds the last rendered notebook prefix per
	// session, reusable while the boundary and its inputs are
	// unchanged.
	prefixCache *csync.Map[string, cachedPrefix]
	// segmentTokenBudget and segmentMaxSteps override the segment
	// close thresholds; zero uses the package defaults.
	segmentTokenBudget int
	segmentMaxSteps    int
	// syncSegmentGen runs segment entry generation inline instead of
	// in a goroutine — a deterministic seam for tests.
	syncSegmentGen bool
	// hydrateFetch fetches hydration candidates; nil uses
	// notebook.FetchHydrationMemories. A test seam — production never
	// overrides it.
	hydrateFetch func(ctx context.Context, cfg *config.ConfigStore, serverName string) ([]map[string]any, error)

	messageQueue   *csync.Map[string, []SessionAgentCall]
	activeRequests *csync.Map[string, *activeCancel]
	// pendingPreviews tracks staged, unaccepted checkpoint message IDs by
	// session so they can be removed if the user keeps chatting or quits.
	pendingPreviews *csync.Map[string, string]
	// notes are what the host told the agent since its last turn, by
	// session, to add to the next prompt. They are not chat messages.
	notes *csync.Map[string, []string]
	// titles tracks in-flight title generation so CancelAll can drain it.
	titles *titleTracker

	// dispatchMu holds a per-session mutex that serializes the
	// accepted -> (cancel-on-entry | queued | active) transition in
	// Run against a concurrent Cancel. The lock is held only during
	// the brief handoff (no DB or LLM I/O under the lock).
	dispatchMu *csync.Map[string, *sync.Mutex]
	// acceptedRuns counts dispatched-but-not-yet-active runs per
	// session. A counter > 0 means a dispatched prompt is in flight
	// and has not yet completed the dispatch handoff in Run. Only
	// BeginAccepted increments it; only AcceptedRun.Close decrements
	// it.
	acceptedRuns *csync.Map[string, int]
	// cancelMark records, per session, a high-water accept sequence: an
	// accepted handle is canceled by it iff the handle's sequence is at
	// or below the mark. Cancel raises the mark to the latest sequence
	// assigned at cancel time, so a single Cancel covers every prompt
	// accepted-but-not-yet-active then, while a prompt accepted later
	// (higher sequence) is never poisoned. Absent or 0 means no pending
	// cancel. It is only raised by Cancel when acceptedRuns > 0, so an
	// idle Escape never records a mark.
	cancelMark *csync.Map[string, uint64]
	// dispatchMuCreate guards lazy creation of per-session entries in
	// dispatchMu so two goroutines can't race to lock different mutex
	// instances for the same session.
	dispatchMuCreate sync.Mutex
	// observeMu serializes background memory observation passes per session.
	observeMu       *csync.Map[string, *sync.Mutex]
	observeMuCreate sync.Mutex
	// acceptedMu serializes increments/decrements of acceptedRuns and
	// the assignment of accept sequence numbers from acceptSeqGen. It
	// is separate from dispatchMu so AcceptedRun.Close (which may run
	// while Run holds dispatchMu for the same session) does not
	// deadlock by re-entering the dispatch lock.
	acceptedMu sync.Mutex
	// acceptSeqGen is the monotonic source of accept sequence numbers.
	// Each BeginAccepted increments it under acceptedMu and stamps the
	// returned handle, so sequences strictly increase in accept order
	// across the agent. Cancel uses its current value as the per-session
	// high-water mark.
	acceptSeqGen uint64
}

type SessionAgentOptions struct {
	// Models hands out the agent's models for a run on the given
	// session on every call, so a credential refresh reaches requests
	// already in flight.
	Models               func(sessionID string) ModelSet
	SystemPrompt         string
	IsSubAgent           bool
	DisableAutoSummarize bool
	// AutoSummarizeThreshold is the percent of the context window that may
	// fill before auto-summarizing. 0 uses the built-in thresholds.
	AutoSummarizeThreshold int
	Sessions               session.Service
	Messages               message.Service
	Permissions            permission.Service
	Cfg                    *config.ConfigStore
	Tools                  []fantasy.AgentTool
	Notify                 pubsub.Publisher[notify.Notification]
	RunComplete            pubsub.Publisher[notify.RunComplete]
	// Notebook is the per-event context notebook service. May be nil
	// when notebook is disabled.
	Notebook notebook.Service
	// NotebookEnabled controls whether the notebook is used for context
	// compaction. When false, the existing Summarize path is used.
	NotebookEnabled bool
	// RawTokenBudget is the token budget for raw recent turns in
	// notebook mode.
	RawTokenBudget int
	// ConfigStore provides access to config for mem0 sync and
	// auto-inject lookups. May be nil when notebook is disabled.
	ConfigStore *config.ConfigStore
	// NotebookSyncMem0 controls whether entries are synced to mem0
	// for cross-session search.
	NotebookSyncMem0 bool
	// NotebookHydration controls whether a session's first turn seeds
	// its notebook from cross-session memory (the notebook_hydration
	// option). Only takes effect in notebook mode.
	NotebookHydration bool
	// NotebookMemoryServer is the MCP server name for mem0.
	NotebookMemoryServer string
	// NotebookAutoInject controls whether file references in the user
	// message trigger auto-injection of full notebook entries.
	NotebookAutoInject bool
	// StubSuperseded enables replacing superseded file-read tool
	// results in raw history with stub text once the notebook
	// boundary advances. Only takes effect in notebook mode.
	StubSuperseded bool
	// NotebookPriorTurns is the resolved options.notebook_prior_turns
	// mode ("verbatim" or "stub"). Only takes effect in notebook mode
	// — the coordinator coerces it to verbatim when the notebook is
	// disabled, since recall is the stub's recovery path.
	NotebookPriorTurns string
	// PressureGate gates the notebook render path on estimated
	// request pressure (options.notebook_pressure_gate, default on
	// under notebook). When false the machinery runs
	// unconditionally — the pre-gate behavior.
	PressureGate bool
	// EnforceContextWindow turns the model's declared
	// context_window into a hard cap (options.enforce_context_window,
	// default off): a render estimated to overflow the window fails
	// with ErrContextWindowExceeded before reaching the provider.
	// Eval-only knob for simulating a small-window endpoint — unlike
	// PressureGate it is NOT conditioned on the notebook, since the
	// uncompressed control arm is what must die.
	EnforceContextWindow bool
	// StubBoundary/StubStats let a coordinator share stub bookkeeping
	// across agent rebuilds; CollapseRecorded is the same for
	// prior-turn collapse and SegCollapseRecorded for segment-grain
	// fold counting (#509). When nil the agent allocates its own.
	StubBoundary        *csync.Map[string, int]
	StubStats           *csync.Map[string, stubStats]
	CollapseRecorded    *csync.Map[string, *csync.Map[int64, bool]]
	SegCollapseRecorded *csync.Map[string, *csync.Map[segmentKey, bool]]
	// SegmentTrackers/PrefixCache let a coordinator share segment
	// bookkeeping and the rendered-prefix cache across agent
	// rebuilds. When nil the agent allocates its own.
	SegmentTrackers *csync.Map[string, *segmentTracker]
	PrefixCache     *csync.Map[string, cachedPrefix]
	// NotebookStats/NotebookScanIdx share per-session notebook
	// sufficiency telemetry and the re-view scan cursor across agent
	// rebuilds; NotebookPendingReads tracks in-flight view/read
	// calls so a late finish still counts. When nil the agent
	// allocates its own.
	NotebookStats        *csync.Map[string, notebook.Stats]
	NotebookScanIdx      *csync.Map[string, int]
	NotebookPendingReads *csync.Map[string, map[string]string]
	// FileTracker provides the session's read/write working set for
	// notebook selection and turn-context augmentation. May be nil —
	// the working-set and liveness passes are skipped without it.
	FileTracker filetracker.Service
	// CmdLog is the project command/failure memory. May be nil; the
	// verify-gate's harness-run checks are not recorded without it.
	CmdLog cmdlog.Service
	// TurnContext is the resolved options.turn_context tier: "off"
	// or "session".
	TurnContext string
	// FailureMemory injects the <open_failures> tail
	// (options.failure_memory), independent of the turn_context tier.
	FailureMemory bool
	// FailureMemoryEdges narrows failure_memory's read side
	// (options.failure_memory_edges): off records the reconcile edge
	// gated instead of firing. On by default.
	FailureMemoryEdges bool
	// ReferentMemory injects the <referent_memory> tail —
	// promoted phrase→target candidates learned from accepted
	// outcomes (#165, options.referent_memory). Recording of
	// referent episodes happens regardless; this gates the read.
	ReferentMemory bool
	// SessionMemory injects the <session_memory> tail — pointers to
	// prior sessions (title, date, touched files) resolved from
	// vague/continuation prompts via per-session digests + FTS5
	// (#164, options.session_memory). Digest indexing is lazy; this
	// gates the read side.
	SessionMemory bool
	// MemoryTelemetry is the opt-in local-only usage log
	// (options.memory_telemetry); nil when disabled. Shared across
	// built agents so the holdout assignment is per-session, not
	// per-agent-instance. AgentID attributes the records.
	MemoryTelemetry *memoryTelemetry
	AgentID         string
	// AmbiguityClarification enables the calibrated-autonomy gates
	// (options.ambiguity_clarification).
	AmbiguityClarification bool
	// FreshReview arms the fresh-context completion review (#442): a
	// clean stop over real writes gets its {task, diff, check output}
	// judged by the solver model in a context that never saw the
	// transcript or the completion claim (options.fresh_review).
	FreshReview bool
	// FindBugsReview swaps the reviewer's stance from confirming
	// completeness to hunting failure (#443, options.find_bugs_review)
	// — the L4 framing arm: same evidence, same contract, adversarial
	// frame.
	FindBugsReview bool
	// FoldTurns arms the ReFold-style frontier (#445, options.fold_turns):
	// covered turns fold on a quantized three-turn frontier so the
	// folded prefix stays byte-stable between moves, and the fold runs
	// regardless of pressure — steady-state savings, not insurance.
	FoldTurns bool
	// FoldSegments arms the intra-turn fold (#509,
	// options.fold_segments): covered closed segments inside the
	// open turn fold on the same quantized frontier at segment
	// grain — the single-prompt-trajectory counterpart.
	FoldSegments bool
	// Interactive reports whether the run can ask the user —
	// coordinator's interactive flag threaded through for the gate
	// degrade branches.
	Interactive bool
	// AdvisorModel resolves the edge advisor's model per call — the
	// coordinator serves the configured edge_advisor_model key or the
	// session's large slot when unset. Nil disables the advisor. The
	// ctx bounds a named model's fire-time provider build.
	AdvisorModel func(ctx context.Context, sessionID string) Model
	// LSPManager lets the plan-evidence scan re-check attributed
	// diagnostics against the live snapshot — a fix landing outside a
	// covered write's window mints no resolution entry otherwise. May
	// be nil.
	LSPManager *lsp.Manager
	// NotebookCheckpoint enables the consolidated-position checkpoint
	// entry type (options.notebook_checkpoint, default on under
	// notebook). Detection lives in the per-step rebuild so it works
	// without the ambiguity-clarification gates.
	NotebookCheckpoint bool
	// EdgeStore persists run-boundary edge firing rows; may be nil —
	// the records and turn-sequence counts skip without it.
	EdgeStore EdgeFiringStore
	// EdgeStats shares per-session edge firing counts across agent
	// rebuilds. When nil the agent allocates its own.
	EdgeStats *csync.Map[string, map[string]int]
	// RequestStats shares per-session request-size telemetry (prompt
	// growth curve, rendered composition) across agent rebuilds.
	// When nil the agent allocates its own.
	RequestStats *csync.Map[string, requestStats]
	// UsageLedger shares the per-session all-invocation usage ledger
	// across agent rebuilds — every model call (runs, queue
	// continuations, summarize) accumulates here so exported totals
	// don't depend on which AgentResult returned last. When nil the
	// agent allocates its own.
	UsageLedger *csync.Map[string, ledgerUsage]
	// ResolverStates shares the L3 scope resolver's per-session cache
	// and call-budget counter across agent rebuilds (#216). When nil
	// the agent allocates its own.
	ResolverStates *csync.Map[string, *resolverState]
	// TailAudit shares the per-session tail audit across agent
	// rebuilds. When nil the agent allocates its own.
	TailAudit *csync.Map[string, TailAudit]
	// DetachedWork is the shared wait group for spawned detached
	// goroutines — the coordinator drains it on process exit. When
	// nil the agent allocates its own.
	DetachedWork *sync.WaitGroup
	// MemParams is the resolved memory parameter set (#228) the
	// selector and tail renderer consult. Zero value falls back to
	// the shipped defaults.
	MemParams params.Memory
	// EdgeParams is the resolved run-edge parameter set (#408) —
	// the boundary thresholds and per-edge flags this agent's
	// edges consult. Zero value falls back to the shipped defaults.
	EdgeParams params.Edges
	// Prompts is every prompt's text, read once at startup. Nil uses the
	// built-ins.
	Prompts map[string]string
	// Ledger persists session memory for the observer and the renderer. Nil
	// leaves observation off entirely, which is the default: this feature is
	// opt-in until it has measured well enough to trust.
	Ledger ledger.Service
	// ObserveMemory distills each completed turn into the ledger when true.
	ObserveMemory bool
	// Hooks runs lifecycle hooks for turns and compaction. Nil runs none.
	Hooks *hooks.Runner
	// titles is shared by a coordinator's agents so one drain covers all.
	titles *titleTracker
}

func NewSessionAgent(
	opts SessionAgentOptions,
) SessionAgent {
	a := &sessionAgent{
		models:                 opts.Models,
		systemPrompt:           csync.NewValue(opts.SystemPrompt),
		promptSections:         csync.NewSlice[prompt.PromptSection](),
		isSubAgent:             opts.IsSubAgent,
		sessions:               opts.Sessions,
		messages:               opts.Messages,
		cfg:                    opts.Cfg,
		disableAutoSummarize:   opts.DisableAutoSummarize,
		autoSummarizeThreshold: opts.AutoSummarizeThreshold,
		permissions:            opts.Permissions,
		hooks:                  opts.Hooks,
		notes:                  csync.NewMap[string, []string](),
		tools:                  csync.NewSliceFrom(opts.Tools),
		notify:                 opts.Notify,
		runComplete:            opts.RunComplete,
		messageQueue:           csync.NewMap[string, []SessionAgentCall](),
		activeRequests:         csync.NewMap[string, *activeCancel](),
		dispatchMu:             csync.NewMap[string, *sync.Mutex](),
		acceptedRuns:           csync.NewMap[string, int](),
		cancelMark:             csync.NewMap[string, uint64](),
		notebook:               opts.Notebook,
		notebookEnabled:        opts.NotebookEnabled,
		rawTokenBudget:         opts.RawTokenBudget,
		configStore:            opts.ConfigStore,
		notebookSyncMem0:       opts.NotebookSyncMem0,
		notebookHydration:      opts.NotebookHydration,
		notebookMemoryServer:   opts.NotebookMemoryServer,
		notebookAutoInject:     opts.NotebookAutoInject,
		notebookCheckpoint:     opts.NotebookCheckpoint,
		stubSuperseded:         opts.StubSuperseded,
		priorTurns:             opts.NotebookPriorTurns,
		pressureGate:           opts.PressureGate,
		enforceContextWindow:   opts.EnforceContextWindow,
		stubBoundary:           cmp.Or(opts.StubBoundary, csync.NewMap[string, int]()),
		stubStats:              cmp.Or(opts.StubStats, csync.NewMap[string, stubStats]()),
		collapseRecorded:       cmp.Or(opts.CollapseRecorded, csync.NewMap[string, *csync.Map[int64, bool]]()),
		segCollapseRecorded:    cmp.Or(opts.SegCollapseRecorded, csync.NewMap[string, *csync.Map[segmentKey, bool]]()),
		segmentTrackers:        cmp.Or(opts.SegmentTrackers, csync.NewMap[string, *segmentTracker]()),
		prefixCache:            cmp.Or(opts.PrefixCache, csync.NewMap[string, cachedPrefix]()),
		nbStats:                cmp.Or(opts.NotebookStats, csync.NewMap[string, notebook.Stats]()),
		nbScanIdx:              cmp.Or(opts.NotebookScanIdx, csync.NewMap[string, int]()),
		nbPendingReads:         cmp.Or(opts.NotebookPendingReads, csync.NewMap[string, map[string]string]()),
		filetracker:            opts.FileTracker,
		cmdlog:                 opts.CmdLog,
		turnContext:            opts.TurnContext,
		failureMemory:          opts.FailureMemory,
		failureMemoryEdgesOff:  !opts.FailureMemoryEdges,
		referentMemory:         opts.ReferentMemory,
		sessionMemory:          opts.SessionMemory,
		memParams:              opts.MemParams.OrDefault(),
		edgeParams:             opts.EdgeParams.OrDefault(),
		memoryTelemetry:        opts.MemoryTelemetry,
		agentID:                opts.AgentID,
		ambiguityClarification: opts.AmbiguityClarification,
		freshReview:            opts.FreshReview,
		findBugsReview:         opts.FindBugsReview,
		foldTurns:              opts.FoldTurns,
		foldSegments:           opts.FoldSegments,
		interactive:            opts.Interactive,
		advisorModel:           opts.AdvisorModel,
		lspManager:             opts.LSPManager,
		edgeStore:              opts.EdgeStore,
		edgeStats:              cmp.Or(opts.EdgeStats, csync.NewMap[string, map[string]int]()),
		reqStats:               cmp.Or(opts.RequestStats, csync.NewMap[string, requestStats]()),
		usageLedger:            cmp.Or(opts.UsageLedger, csync.NewMap[string, ledgerUsage]()),
		resolverStates:         cmp.Or(opts.ResolverStates, csync.NewMap[string, *resolverState]()),
		tailAudit:              cmp.Or(opts.TailAudit, csync.NewMap[string, TailAudit]()),
		turnSels:               csync.NewMap[string, turnSelection](),
		tailRuns:               csync.NewMap[string, []TailAudit](),
		detachedWork:           cmp.Or(opts.DetachedWork, &sync.WaitGroup{}),
		hydrateFetch:           notebook.FetchHydrationMemories,
		prompts:                opts.Prompts,
		ledger:                 opts.Ledger,
		observeMemory:          opts.ObserveMemory,
		pendingPreviews:        csync.NewMap[string, string](),
		observeMu:              csync.NewMap[string, *sync.Mutex](),
		titles:                 cmp.Or(opts.titles, new(titleTracker)),
	}
	a.runStampGen.Store(runStampEpoch())
	return a
}

// spawnDetached runs f as tracked detached work — the coordinator's
// WaitForDetachedWork joins these goroutines before a short-lived
// process exits. The Add happens before the goroutine starts so a
// drain issued the moment Run returns cannot slip past a pending
// spawn. A directly-constructed agent (tests bypassing
// NewSessionAgent) has no shared group — fall back to an untracked
// spawn, the pre-drain behavior.
func (a *sessionAgent) spawnDetached(f func()) {
	// A panic in detached work is fatal — goroutine panics crash
	// the process, and these goroutines carry recording paths whose
	// index math keeps growing. Recover and log instead.
	run := func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("Detached agent work panicked",
					"panic", r, "stack", string(debug.Stack()))
			}
		}()
		f()
	}
	if a.detachedWork == nil {
		go run()
		return
	}
	a.detachedWork.Add(1)
	go func() {
		defer a.detachedWork.Done()
		run()
	}()
}

// runStampEpoch returns the high-bit seed for runStampGen: a random
// 31-bit epoch per agent build, so each build owns a stamp space
// disjoint from other builds' (2^-31 collision odds — a collision
// degrades to the pre-epoch behavior of stale tags suppressing fresh
// checkpoints). Checkpoint run:<stamp> tags persist in the session DB
// and the shared segmentTrackers claim survives agent rebuilds — a
// plain 1,2,3… sequence would collide with a previous build's (or
// process lifetime's) tags. The low 32 bits stay a per-agent
// monotonic sequence. The mask keeps bit 63 clear so a stamp is
// always a positive int64, and a zero epoch is remapped so stamp 0
// stays free as the "no stamp" sentinel.
func runStampEpoch() uint64 {
	var b [4]byte
	if _, err := cryptorand.Read(b[:]); err != nil {
		// Near-unreachable fallback: low 32 bits of nanotime, which
		// wraps every ~4s — but still better than restarting at 1.
		binary.BigEndian.PutUint32(b[:], uint32(time.Now().UnixNano()))
	}
	epoch := uint64(binary.BigEndian.Uint32(b[:])&0x7FFFFFFF) << 32
	if epoch == 0 {
		epoch = 1 << 32
	}
	return epoch
}

// AcceptedRun owns exactly one accept reservation taken by
// BeginAccepted. It is the only carrier of accept-state across the
// backend.runAgent / Coordinator.Run / sessionAgent.Run layers: a
// counter > 0 means a dispatched prompt is in flight and has not yet
// completed the dispatch handoff in Run. Close is the only way to
// release the reservation and is idempotent.
type AcceptedRun struct {
	agent     *sessionAgent
	sessionID string
	// seq is the monotonic accept sequence stamped by BeginAccepted. A
	// cancel covers this handle iff seq is at or below the session's
	// cancel mark, so a handle accepted after a cancel (higher seq) is
	// never poisoned by it.
	seq  uint64
	done atomic.Bool
}

// Close decrements the accept counter for this reservation. It is safe
// to call multiple times; only the first call has effect.
func (r *AcceptedRun) Close() {
	if r == nil {
		return
	}
	if !r.done.CompareAndSwap(false, true) {
		return
	}
	r.agent.endAccepted(r.sessionID)
}

// SessionID exposes the session this reservation is for so the run path
// can use it without an extra parameter.
func (r *AcceptedRun) SessionID() string {
	if r == nil {
		return ""
	}
	return r.sessionID
}

// BeginAccepted increments the accept counter for sessionID and returns
// a handle whose Close is the only way to decrement it. It is the only
// entry point that mutates acceptedRuns.
func (a *sessionAgent) BeginAccepted(sessionID string) *AcceptedRun {
	a.acceptedMu.Lock()
	defer a.acceptedMu.Unlock()
	count, _ := a.acceptedRuns.Get(sessionID)
	a.acceptedRuns.Set(sessionID, count+1)
	a.acceptSeqGen++
	return &AcceptedRun{agent: a, sessionID: sessionID, seq: a.acceptSeqGen}
}

// endAccepted decrements the accept counter for sessionID. It is only
// called via AcceptedRun.Close. It uses a dedicated lock (not the
// per-session dispatch mutex) so it can run while Run holds dispatchMu
// for the same session without deadlocking.
//
// When the count reaches zero the session's cancel mark is dropped: no
// accepted handle remains for it to cover, and any handle accepted later
// gets a strictly higher sequence that the mark would not match anyway.
// Handles canceled on entry never reach RunComplete, so this is the only
// place that clears the mark for an all-canceled batch. Sibling handles
// covered by the same mark are serialized on the per-session dispatch
// mutex and read the mark before they Close, so this never clears it out
// from under a covered handle still waiting to enter Run.
func (a *sessionAgent) endAccepted(sessionID string) {
	a.acceptedMu.Lock()
	defer a.acceptedMu.Unlock()
	count, ok := a.acceptedRuns.Get(sessionID)
	if !ok || count <= 1 {
		a.acceptedRuns.Del(sessionID)
		a.cancelMark.Del(sessionID)
		return
	}
	a.acceptedRuns.Set(sessionID, count-1)
}

// sessionMu returns the per-session dispatch mutex, creating it on first
// use. Creation is guarded so concurrent callers always observe the same
// mutex instance for a given session.
func (a *sessionAgent) sessionMu(sessionID string) *sync.Mutex {
	if mu, ok := a.dispatchMu.Get(sessionID); ok {
		return mu
	}
	a.dispatchMuCreate.Lock()
	defer a.dispatchMuCreate.Unlock()
	if mu, ok := a.dispatchMu.Get(sessionID); ok {
		return mu
	}
	mu := &sync.Mutex{}
	a.dispatchMu.Set(sessionID, mu)
	return mu
}

// enqueueCall appends call to the session's message queue. The
// OnComplete hook is stripped: the caller that supplied it (typically
// coordinator.Run) has its own retry/coalesce scope that ends when it
// returns, so by the time the queue drains nobody is left to consume the
// buffered terminal event. The recursive Run falls back to the default
// broker publish, which is what existing subscribers expect for queued
// turns.
func (a *sessionAgent) enqueueCall(call SessionAgentCall) {
	existing, ok := a.messageQueue.Get(call.SessionID)
	if !ok {
		existing = []SessionAgentCall{}
	}
	queued := call
	if call.Accepted != nil {
		// Preserve the accept sequence after the handle is stripped so
		// the queue-drain paths can tell a follow-up queued before a
		// cancel (covered by the mark) from one queued after it.
		queued.acceptSeq = call.Accepted.seq
	}
	queued.OnComplete = nil
	queued.Accepted = nil
	// Once queued the call is accepted: if no step folds it in, it runs as
	// its own turn rather than being refused as idle.
	queued.QueueOnly = false
	a.messageQueue.Set(call.SessionID, insertQueued(existing, queued))
}

// insertQueued appends call, except that the user's own prompts go ahead of
// queued subagent reports: delivered together they read as one message, and
// a short line trailing a long report gets missed.
func insertQueued(queue []SessionAgentCall, call SessionAgentCall) []SessionAgentCall {
	at := len(queue)
	if call.Report == nil {
		for at > 0 && queue[at-1].Report != nil {
			at--
		}
	}
	return slices.Insert(queue, at, call)
}

// drainQueueForStep partitions the session's queued calls for the current
// streaming step under the per-session dispatch mutex so the filtering is
// atomic against a concurrent Cancel: canceledBySeq requires the caller to
// hold that mutex, and evaluating it here (rather than after unlocking)
// prevents a cancel recorded between the drain and the check from being
// observed inconsistently.
//
// Calls covered by a pending cancel are dropped and returned in canceled
// for the caller to settle (see settleDroppedCalls). Uncanceled calls without
// a RunID are returned in fold to be folded into the active turn,
// preserving the existing follow-up behavior. Uncanceled calls that carry
// a RunID are left in the queue so each runs as its own turn via the
// recursive run path and publishes its own RunComplete, giving every
// RunID-bearing prompt an explicit lifecycle instead of being silently
// absorbed into another turn. fold is processed by the caller without the
// lock held.
func (a *sessionAgent) drainQueueForStep(sessionID string) (fold, canceled []SessionAgentCall) {
	dispatchLock := a.sessionMu(sessionID)
	dispatchLock.Lock()
	defer dispatchLock.Unlock()
	queuedCalls, _ := a.messageQueue.Get(sessionID)
	var keep []SessionAgentCall
	for _, queued := range queuedCalls {
		if a.canceledBySeq(sessionID, queued.acceptSeq) {
			canceled = append(canceled, queued)
			continue
		}
		if queued.RunID != "" {
			keep = append(keep, queued)
			continue
		}
		fold = append(fold, queued)
	}
	if len(keep) == 0 {
		a.messageQueue.Del(sessionID)
	} else {
		a.messageQueue.Set(sessionID, keep)
	}
	return fold, canceled
}

// midTurnCall marks a queued call folded into a running turn and returns
// the model-only note to store ahead of its prompt. Folded calls share a
// user turn with the step's tool results, so each is framed as new input to
// act on. Hidden prompts are harness scaffolding and stay as they are.
func midTurnCall(call SessionAgentCall) (SessionAgentCall, string) {
	if call.Report != nil {
		report := *call.Report
		report.MidTurn = true
		call.Report = &report
		return call, ""
	}
	if call.HiddenUserMessage {
		return call, ""
	}
	return call, message.MidTurnUserNote
}

type foldedPromptInsertion struct {
	index    int
	messages []fantasy.Message
}

// applyFoldedPromptInsertions restores queued prompts that PrepareStep added
// during an earlier autonomous step. Fantasy rebuilds each step from its
// original prompt plus model/tool responses, so PrepareStep-only additions
// otherwise disappear on the following step and invalidate the prompt prefix.
func applyFoldedPromptInsertions(messages []fantasy.Message, insertions []foldedPromptInsertion) []fantasy.Message {
	if len(insertions) == 0 {
		return messages
	}

	extra := 0
	for _, insertion := range insertions {
		extra += len(insertion.messages)
	}
	result := make([]fantasy.Message, 0, len(messages)+extra)
	start := 0
	for _, insertion := range insertions {
		index := min(max(insertion.index, start), len(messages))
		result = append(result, messages[start:index]...)
		result = append(result, insertion.messages...)
		start = index
	}
	result = append(result, messages[start:]...)
	return result
}

// settleDroppedCalls settles queued calls removed without running. A
// subagent report is written to the transcript, where the model reads it
// next turn, so cancelling a turn never loses one. Each call that carries a
// RunID gets a terminal cancelled RunComplete. A queued prompt removed
// from the queue without ever running — covered by a pending cancel, or
// cleared by Cancel/ClearQueue — would otherwise leave a caller blocked on
// that RunID: `crush run` ignores live message events and exits only on a
// RunComplete whose RunID matches. Calls without a RunID had no such waiter
// and are dropped silently as before. A detached, bounded context keeps the
// must-deliver publish alive even when the run context that triggered the
// drop is already canceled.
func (a *sessionAgent) settleDroppedCalls(drops []SessionAgentCall) {
	if len(drops) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, d := range drops {
		if d.Report != nil {
			if _, err := a.createUserMessage(ctx, d, ""); err != nil {
				slog.Error("Failed to record a dropped report", "session_id", d.SessionID, "error", err)
			}
		}
		if d.RunID == "" {
			continue
		}
		a.publishRunComplete(ctx, d, notify.RunComplete{
			SessionID: d.SessionID,
			RunID:     d.RunID,
			Cancelled: true,
		})
	}
}

// clearQueueAndNotify removes all queued prompts for the session and
// publishes a terminal cancelled RunComplete for any that carried a RunID,
// so callers waiting on those RunIDs (e.g. `crush run`) are not left
// hanging when their queued prompt is discarded without running.
func (a *sessionAgent) clearQueueAndNotify(sessionID string) {
	queued, ok := a.messageQueue.Get(sessionID)
	a.messageQueue.Del(sessionID)
	if !ok {
		return
	}
	a.settleDroppedCalls(queued)
}

// clearPendingCancel removes any pending-cancel mark for sessionID. It
// takes the per-session dispatch lock so it is ordered against Cancel
// and the dispatch handoff.
func (a *sessionAgent) clearPendingCancel(sessionID string) {
	mu := a.sessionMu(sessionID)
	mu.Lock()
	defer mu.Unlock()
	a.cancelMark.Del(sessionID)
}

// canceledBySeq reports whether an accepted handle or queued call with
// the given accept sequence is covered by a pending cancel for the
// session. Callers must hold the session's dispatch mutex. A tracked
// sequence (seq > 0) is covered only when it is at or below the cancel
// high-water mark, so a prompt accepted after the cancel (higher seq) is
// never poisoned. An untracked sequence (seq == 0, an in-process enqueue
// with no accept reservation) is covered whenever any mark is present,
// preserving the pre-sequence behavior. The mark is not consumed: it
// stays so every sibling handle it covers observes the same cancel, and
// a later handle (higher seq) ignores it regardless.
func (a *sessionAgent) canceledBySeq(sessionID string, seq uint64) bool {
	mark, ok := a.cancelMark.Get(sessionID)
	if !ok || mark == 0 {
		return false
	}
	return seq == 0 || seq <= mark
}

// persistCanceledTurn writes the user/assistant records for a turn that
// was canceled before (or just as) streaming would have produced them.
// It creates the user message only when it was not already created by an
// earlier createUserMessage call (userMsgCreated), then writes an
// assistant message with FinishReasonCanceled. Both writes use
// context.WithoutCancel(ctx) so workspace shutdown (which cancels the run
// context) can't drop them.
func (a *sessionAgent) persistCanceledTurn(ctx context.Context, call SessionAgentCall, userMsgCreated bool) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if !userMsgCreated {
		if _, err := a.createUserMessage(writeCtx, call, ""); err != nil {
			return err
		}
	}
	largeModel := call.Model
	assistant, err := a.messages.Create(writeCtx, call.SessionID, message.CreateMessageParams{
		Role:      message.Assistant,
		Parts:     []message.ContentPart{},
		Model:     largeModel.ModelCfg.Model,
		ModelName: a.modelDisplayName(largeModel.ModelCfg),
		Provider:  largeModel.ModelCfg.Provider,
	})
	if err != nil {
		return err
	}
	assistant.AddFinish(message.FinishReasonCanceled, "User canceled request", "")
	return a.messages.Update(writeCtx, assistant)
}

// publishRunComplete emits the authoritative terminal event for a turn.
// It honors the per-call OnComplete hook when set (so the coordinator can
// coalesce retries) and otherwise falls back to the RunComplete broker.
// ctx is used only for the bounded-blocking must-deliver publish; the
// terminal payload is supplied by the caller. This is the single emit path
// shared by the streaming defer and the cancel-on-entry early return so a
// caller waiting on RunComplete (e.g. `crush run` with a RunID) always
// observes exactly one terminal event regardless of which Run branch ends
// the turn.
func (a *sessionAgent) publishRunComplete(ctx context.Context, call SessionAgentCall, complete notify.RunComplete) {
	// Memory is distilled before either terminal path is taken. The
	// coordinator always supplies an OnComplete hook, so a call placed after
	// the branch below never runs for an ordinary session - which is how this
	// feature sat inert while its own tests passed, because they drove the
	// distillation directly rather than through the event that triggers it.
	//
	// Firing on both paths is safe because observation is idempotent: a
	// retried attempt reports the same messages, entry ids are content
	// addressed, and covered messages are not read twice.
	if complete.Error == "" && !complete.Cancelled {
		a.observeTurn(complete)
	}

	if call.OnComplete != nil {
		call.OnComplete(complete)
		return
	}
	if a.runComplete == nil {
		return
	}
	a.runComplete.PublishMustDeliver(ctx, pubsub.UpdatedEvent, complete)
}

// ValidateCall performs the cheap structural validation that
// sessionAgent.Run requires before a call can be dispatched: a call must
// carry either a non-empty prompt or a text attachment, and it must name a
// session. It is exported so callers that accept a run before dispatching it
// (e.g. backend.SendMessage) can apply the same checks and keep the error
// contract consistent.
func ValidateCall(call SessionAgentCall) error {
	if strings.TrimSpace(call.Prompt) == "" && !message.ContainsTextAttachment(call.Attachments) {
		return ErrEmptyPrompt
	}
	if call.SessionID == "" {
		return ErrSessionMissing
	}
	return nil
}

// turnFinish maps the upstream finish reason of a step onto what the
// assistant message records: the reason itself plus the banner copy the
// agent owns for the stops it has to explain (empty copy means the TUI
// supplies its own). Abnormal stops are logged because they otherwise
// look exactly like a turn that completed normally — the response just
// stops short.
func turnFinish(largeModel Model, sessionID string, reason fantasy.FinishReason) (message.FinishReason, string, string) {
	switch reason {
	case fantasy.FinishReasonStop:
		return message.FinishReasonEndTurn, "", ""
	case fantasy.FinishReasonToolCalls:
		return message.FinishReasonToolUse, "", ""
	case fantasy.FinishReasonLength:
		// The turn looks like a normal, completed answer that simply
		// stops mid-sentence, so leave a trace in the log even though
		// the TUI owns the display copy.
		slog.Warn(
			"Model response truncated at the output token limit",
			"session_id", sessionID,
			"provider", largeModel.ModelCfg.Provider,
			"model", largeModel.ModelCfg.Model,
			"finish_reason", string(reason),
		)
		return message.FinishReasonMaxTokens, "", ""
	case fantasy.FinishReasonContentFilter:
		// Provider safety classifier stopped the model
		// (Anthropic stop_reason=refusal, OpenAI content_filter).
		// The TUI owns the display copy; we only persist the
		// reason so the UI can show a REFUSED banner.
		slog.Warn(
			"Provider content filter stopped the model",
			"session_id", sessionID,
			"finish_reason", string(reason),
		)
		return message.FinishReasonContentFilter, "", ""
	case fantasy.FinishReasonError, fantasy.FinishReasonOther:
		// The provider gave up on the response from its own side
		// (e.g. insufficient_system_resource) but the stream still
		// completed, so no error reaches the run's error path. Record
		// it as an error finish, with copy generic enough for any
		// provider reason, or the turn renders as a normal completed
		// answer that stops short.
		slog.Warn(
			"Provider stopped the model",
			"session_id", sessionID,
			"provider", largeModel.ModelCfg.Provider,
			"model", largeModel.ModelCfg.Model,
			"finish_reason", string(reason),
		)
		return message.FinishReasonError, providerStoppedTurnMessage, fmt.Sprintf(
			"The provider ended this response before it was complete (finish_reason=%s). Try again, or use a different model.",
			string(reason),
		)
	}
	return message.FinishReasonUnknown, "", ""
}

func (a *sessionAgent) Run(ctx context.Context, call SessionAgentCall) (result *fantasy.AgentResult, retErr error) {
	// Queued prompts fold back into this loop instead of a recursive
	// Run call — each queued turn re-enters the dispatch path as a
	// fresh iteration, so a burst of queued messages grows the
	// queue, not the stack.
	for {
		var next *SessionAgentCall
		result, next, retErr = a.runTurn(ctx, call)
		if next == nil {
			if retErr != nil {
				// A turn ending in error never reached its queue
				// drain — anything still queued is stranded (and
				// IsBusy counts it). Resolve the leftovers the way
				// Cancel does so RunID waiters get a terminal
				// cancelled RunComplete and the session can idle.
				mu := a.sessionMu(call.SessionID)
				mu.Lock()
				a.clearQueueAndNotify(call.SessionID)
				mu.Unlock()
			}
			return result, retErr
		}
		call = *next
	}
}

// runTurn executes one user turn: dispatch (cancel-on-entry, busy,
// active), streaming, and the queued-handoff tail. A non-nil next
// return hands the loop the dequeued prompt to run next; Run
// returns the terminal iteration's result, matching the old
// recursive handoff.
func (a *sessionAgent) runTurn(ctx context.Context, call SessionAgentCall) (result *fantasy.AgentResult, next *SessionAgentCall, retErr error) {
	if err := ValidateCall(call); err != nil {
		return nil, nil, err
	}
	if call.Model.Model == nil {
		call.Model = a.models(call.SessionID).Large
	}
	if a.cfg != nil {
		ctx = redact.WithEnabled(ctx, a.cfg.Config().Options.SecretsRedacted())
	}
	call.Attachments = hideAttachmentSecrets(ctx, call.Attachments)

	// genCtx/cancel are the run context and its cancel func, created under
	// the per-session dispatch mutex below so a concurrent Cancel can observe
	// the activeRequests entry before the assistant message exists.
	var (
		genCtx         context.Context
		cancel         context.CancelFunc
		userMsgCreated bool
	)

	// Serialize the dispatch decision (cancel-on-entry | queued | active)
	// against a concurrent Cancel. Cancel takes the same per-session lock, so
	// every cancel observes at least one of: a cancel mark, an activeRequests
	// entry, or a messageQueue entry it then clears. Holding the lock across
	// the busy check and the active registration also makes them atomic, so
	// two concurrent in-process callers — a burst of channel events, or a
	// channel event racing a typed prompt — cannot both pass the busy check
	// and start two runs on the same session.
	sessMu := a.sessionMu(call.SessionID)
	sessMu.Lock()

	if call.Accepted != nil && a.canceledBySeq(call.SessionID, call.Accepted.seq) {
		// Cancel-on-entry: a cancel arrived while this accepted run was
		// dispatched but not yet active, and this handle's accept sequence
		// is at or below the session's cancel mark. The mark is left in
		// place so sibling handles it also covers observe the same cancel;
		// release the accept reservation, drop the lock, and persist a
		// canceled turn without entering Stream.
		//
		// This path returns before the streaming defer that publishes
		// RunComplete is installed, so emit the terminal event explicitly.
		// Without it, a caller waiting on RunComplete for this RunID (e.g.
		// `crush run`, which ignores message events and blocks on
		// RunComplete) would hang on an immediately-canceled accepted run.
		call.Accepted.Close()
		sessMu.Unlock()
		complete := notify.RunComplete{
			SessionID: call.SessionID,
			RunID:     call.RunID,
			Cancelled: true,
		}
		if err := a.persistCanceledTurn(ctx, call, false); err != nil {
			complete.Error = err.Error()
			a.publishRunComplete(ctx, call, complete)
			return nil, nil, err
		}
		a.publishRunComplete(ctx, call, complete)
		return nil, nil, nil
	}

	if a.HasActiveTurn(call.SessionID) {
		// Busy: an earlier prompt is active. Queue this call so it is
		// folded into (or sequenced after) the active turn, and release any
		// accept reservation. A Cancel arriving after this point sees the
		// active entry and clears the queue.
		//
		// enqueueCall strips OnComplete: the caller that supplied the hook
		// (typically coordinator.Run) has its own retry/coalesce scope that
		// ends when it returns, so by the time the queue drains nobody is
		// left to consume the buffered terminal event. The queued turn falls
		// back to the default broker publish, which is what existing
		// subscribers expect.
		a.enqueueCall(call)
		if call.Accepted != nil {
			call.Accepted.Close()
		}
		sessMu.Unlock()
		return nil, nil, nil
	}

	if call.QueueOnly {
		if call.Accepted != nil {
			call.Accepted.Close()
		}
		sessMu.Unlock()
		return nil, nil, ErrSessionIdle
	}

	// Idle: become the active run. Register the cancel func before dropping
	// the lock so a Cancel that arrives between here and assistant creation
	// is not lost. The run stamp distinguishes this user turn's runs —
	// repair retries clone the caller and carry its stamp forward, so the
	// scope gate boundary is per turn, not per Run invocation.
	if call.RunStamp == 0 {
		call.RunStamp = a.runStampGen.Add(1)
	}
	runCtx := context.WithValue(ctx, tools.SessionIDContextKey, call.SessionID)
	runCtx = context.WithValue(runCtx, tools.RunStampContextKey, call.RunStamp)
	runCtx = withRefusalRetries(runCtx, refusalRetriesPerTurn)
	genCtx, cancel = context.WithCancel(runCtx)
	ac := &activeCancel{cancel: cancel}
	a.activeRequests.Set(call.SessionID, ac)
	if call.Accepted != nil {
		call.Accepted.Close()
	}
	sessMu.Unlock()

	defer cancel()
	// Conditional cleanup: only remove our entry if it hasn't been replaced
	// by a newer run. Without this guard, the deferred Del fires after a
	// concurrent run registers in the completion window, silently wiping
	// the new run's cancel and breaking cancellation.
	defer a.activeRequests.CompareAndDelete(call.SessionID, ac)

	// skipRunComplete is set just before the queued-recursion path so
	// the outer Run doesn't publish a RunComplete that would race
	// with — and be superseded by — the recursive call's own
	// RunComplete (each queued user prompt is its own turn and
	// publishes exactly one terminal event).
	var skipRunComplete bool
	// currentAssistant is declared here so the deferred RunComplete
	// publish below can capture the pointer that PrepareStep will
	// later (re)assign for each streaming step. The final assistant
	// message of the turn is the value reachable through this
	// pointer when the defer runs.
	var currentAssistant *message.Message
	// Drain any debounced message updates before returning. message.Service
	// already flushes synchronously on terminal updates, but a defer here
	// guarantees the contract at every Run exit (success, error, panic
	// recovery upstream) without callers needing to know.
	//
	// After the flush completes — meaning all per-message
	// Publish(UpdatedEvent) calls have fired and been buffered into
	// every subscriber's channel — publish the authoritative
	// RunComplete event for this turn. The flush-then-publish order
	// gives well-behaved clients the best chance of seeing the final
	// message event before RunComplete; the embedded Text field
	// reconciles for clients that observe the events out of order
	// (the pubsub broker fan-in does not serialize publishes from
	// different upstream brokers).
	defer func() {
		// Use a context detached from the run context: workspace
		// shutdown cancels ctx before this goroutine returns, but the
		// buffered streaming deltas must still land before the DB is
		// closed. A short timeout bounds the flush.
		flushCtx, flushCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer flushCancel()
		if flushErr := a.messages.FlushAll(flushCtx); flushErr != nil {
			slog.Error("Failed to flush pending message updates after run", "error", flushErr)
		}
		if skipRunComplete {
			return
		}
		complete := notify.RunComplete{SessionID: call.SessionID, RunID: call.RunID}
		if currentAssistant != nil {
			complete.MessageID = currentAssistant.ID
			complete.Text = currentAssistant.Content().String()
		}
		if retErr != nil {
			complete.Error = retErr.Error()
			complete.Cancelled = errors.Is(retErr, context.Canceled)
		} else if ctx.Err() != nil {
			complete.Cancelled = true
		}
		// Prefer the per-call hook when supplied so the coordinator
		// can coalesce retries (e.g. unauthorized → re-auth → retry)
		// into a single user-visible terminal event. The fallback
		// must-deliver publish applies bounded-blocking semantics to
		// the authoritative terminal event so a momentarily-full
		// subscriber channel can't silently drop it and hang
		// non-interactive clients waiting on RunComplete.
		a.publishRunComplete(ctx, call, complete)
	}()

	// Copy mutable fields under lock to avoid races with SetTools.
	agentTools := filterToolsForChannel(a.tools.Copy(), call.Channel, mcp.GetStates())
	largeModel := call.Model
	systemPrompt := a.systemPrompt.Get()
	promptPrefix := largeModel.SystemPromptPrefix
	var cacheWarmEvery time.Duration
	var spillDir string
	if a.cfg != nil {
		opts := a.cfg.Config().Options
		cacheWarmEvery = opts.GetCacheWarmingInterval()
		if opts != nil {
			spillDir = opts.DataDirectory
		}
	}
	mcpInstructions := collectMCPInstructions()
	basePromptBytes := len(systemPrompt)
	// base + name-sorted MCP instructions is already deterministic, so
	// the provider sees byte-identical prefixes every turn; a plain
	// concat is all that is needed.
	if mcpInstructions != "" {
		systemPrompt += "\n\n<mcp-instructions>\n" + mcpInstructions + "\n</mcp-instructions>"
	}

	if len(agentTools) > 0 {
		// Add Anthropic caching to the last tool.
		agentTools[len(agentTools)-1].SetProviderOptions(a.getCacheControlOptions())
		// When MCP tools are present, add a breakpoint after the last
		// built-in tool too: the stable built-in prefix survives MCP
		// servers connecting or changing their tool sets.
		for i := len(agentTools) - 1; i >= 0; i-- {
			if !isMCPTool(agentTools[i]) {
				if i < len(agentTools)-1 {
					agentTools[i].SetProviderOptions(a.getCacheControlOptions())
				}
				break
			}
		}
	}

	// Cap after the cache-breakpoint loop above: the loop identifies MCP
	// tools by concrete type, which the cap's wrapper would hide.
	agentTools = capToolResults(agentTools, spillDir)
	logPromptComposition(call.SessionID, basePromptBytes, mcpInstructions, agentTools, a.promptSections.Copy())

	agent := fantasy.NewAgent(
		largeModel.Model,
		fantasy.WithSystemPrompt(systemPrompt),
		fantasy.WithTools(agentTools...),
		fantasy.WithUserAgent(userAgent),
	)

	sessionLock := sync.Mutex{}
	a.discardPendingPreview(ctx, call.SessionID)
	currentSession, err := a.sessions.Get(ctx, call.SessionID)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get session: %w", err)
	}

	msgs, err := a.getSessionMessages(ctx, currentSession)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get session messages: %w", err)
	}
	// Record the message count before the user message is created so
	// we can identify the current turn's messages after the turn
	// completes. This is used for notebook entry generation.
	preTurnMsgCount := len(msgs)

	// Generate title from the first real (non-shell) user prompt in the
	// background; Run must not wait on it. The two trackers are
	// complementary: GenerateTitle self-registers with a.titles, so
	// CancelAll still stops it fast on TUI quit, while spawnDetached
	// puts it in the one-shot process-exit drain — a fast `crush run`
	// otherwise loses the title forever (the session is substantive by
	// the next run, so nothing retries it). spawnDetached's panic
	// recovery comes along.
	if !hasSubstantiveUserMessage(msgs) {
		titleCtx := context.WithoutCancel(ctx)
		// Capture the fields now — runEdges reassigns call at the
		// run-boundary seam, which the detached goroutine would race.
		titleSessionID, titlePrompt := call.SessionID, call.Prompt
		a.spawnDetached(func() { a.GenerateTitle(titleCtx, titleSessionID, titlePrompt) })
	}

	// Add the user message to the session. The context sent ahead of the
	// prompt is stored with it so later requests replay the same text.
	modelContext := hostContextPrompt(call.HostContext) + notesPrompt(a.takeNotes(call.SessionID))
	userMsg, err := a.createUserMessage(ctx, call, modelContext)
	if err != nil {
		return nil, nil, err
	}
	userMsgCreated = true
	call.currentUserMsgID = userMsg.ID

	// Snapshot the initiating user message's absolute ordinal for the
	// edge-firing records — counted now, before folded queued prompts
	// create non-initiating user messages mid-run.
	turnSeq := a.edgeTurnSeq(ctx, call.SessionID)
	// runStart anchors the reconcile edge's introduced-this-run
	// comparison — failure rows first seen after this instant are the
	// run's own, older ones are pre-existing observations.
	runStart := time.Now()
	// The git baseline rides the call: the reviewer diffs from the
	// revision the work began at, and owner-dirty state captured now
	// stays separable from the run's own writes at the boundary.
	// Gated on the edge — three git subprocesses on a large dirty
	// worktree are pure waste when fresh review can't fire.
	if a.freshReview && a.configStore != nil && call.reviewBase == nil {
		call.reviewBase = freshReviewBaseline(ctx, a.configStore.WorkingDir())
	}

	// Add the session to the context. The run context (genCtx) and its
	// cancel func were already created and registered under the dispatch
	// mutex above for both the accepted and in-process paths.
	ctx = context.WithValue(ctx, tools.SessionIDContextKey, call.SessionID)

	// Hydration seeds the notebook from cross-session memory before
	// the run's first prompt build so the seeds render on turn 1 —
	// gated on the option, a configured memory server, a top-level
	// session, and no existing hydrated marker.
	a.maybeHydrateNotebook(ctx, currentSession)

	// Stale tool output is dropped from the request rather than from storage:
	// it is the largest thing a long session carries, the least likely to
	// still matter, and trivially re-derivable by re-running the call.
	view, pruned := compaction.Prune(msgs, a.prunePolicy(int64(largeModel.CatwalkCfg.ContextWindow)))
	if pruned > 0 {
		slog.Debug("Pruned stale tool output from the request",
			"session_id", call.SessionID, "tokens", pruned)
	}
	// Prior-turn collapse compares against the turn that STARTED the
	// run, not the recomputed current turn: drainQueueForStep can fold
	// a queued prompt mid-run, advancing the positional turn count
	// under the active run, and the fold must not collapse the run's
	// own earlier events. msgs predates this run's user message, so
	// its user-message count is the new turn's index. The resolved
	// set freezes inside this first render — later coverage commits
	// can't flip a turn mid-window.
	collapse := a.newTurnCollapse(int64(countUserMessages(msgs)))
	history, files := a.preparePrompt(ctx, view, largeModel.CatwalkCfg.Capabilities.Vision, largeModel.CatwalkCfg.Capabilities.Audio, collapse, false, call.Attachments...)
	history = append(a.todoReminder(currentSession.Todos), history...)

	// Per-turn tail augmentation: the turn-context blob and the
	// vagueness pre-filter's clarify directive. Computed once here —
	// appended inside PrepareStep so they survive the notebook
	// rebuild and stay byte-stable across steps.
	tailMessages := a.turnTailMessages(ctx, call, msgs)

	startTime := time.Now()
	a.eventPromptSent(call.SessionID, call.Model)
	a.fireTurnHook(genCtx, call, hooks.Event{Name: hooks.EventTurnStart})

	// loopStopped records that the loop detector's StopWhen ended the
	// run — the stall edge's trigger at the run boundary.
	var loopStopped bool
	// verifyLoopStopped records that the post-write verify-streak
	// detector's StopWhen ended the run — the verify-loop edge's
	// trigger (#329). Distinct from loopStopped: the signature is a
	// write followed by converging-free checking, not one repeated
	// call, so the stall edge must not claim it.
	var verifyLoopStopped bool

	var stepMessages []fantasy.Message
	var foldedPromptInsertions []foldedPromptInsertion
	// Set when a queued owner message folded into this run's context is
	// a bare stop command — runEdges checks call.Prompt only, so the
	// folded stop must reach the boundary through edgeInput.
	var foldedOwnerStop atomic.Bool
	var shouldSummarize bool
	// spentTokens accumulates this run's per-step input+output usage —
	// the cumulative-spend meter CRUSH_EVAL_MAX_TOKENS reads. The
	// session's PromptTokens/CompletionTokens fields can't serve here:
	// they hold the last request's context size, reset on summarize,
	// and are bounded by the context window, so a multi-step burn at
	// stable context would never trip a cap read off them.
	var spentTokens atomic.Int64
	// stepsThisRun counts steps completed this run. The stream's result
	// is nil on a streaming-error exit, so requeues read this counter
	// rather than len(result.Steps).
	var stepsThisRun atomic.Int64
	// Written from OnToolCall and read from OnToolResult, which fantasy
	// invokes concurrently for parallel tool calls.
	sanitizedToolCalls := csync.NewMap[string, bool]()
	// Full names of tool calls that completed without error this turn.
	// Written from OnToolResult, which runs concurrently for parallel
	// tool calls, and read after Stream returns, where sendChannelReply
	// uses it to tell whether the model already replied on the
	// originating channel.
	completedToolCalls := csync.NewMap[string, struct{}]()
	// runActions records the run's first target-bearing tool calls —
	// name plus extracted referent — for the tail audit's "what the
	// agent acted on after the tail rendered" evidence (#221).
	// Target-less calls never match a candidate, so they don't spend
	// the cap. Written only from the sequential streaming callbacks
	// and read after Stream returns, same as completedToolCalls.
	var runActions []TailAction
	// Calls that got a reply this turn; the rest are settled when it ends.
	answeredToolCalls := csync.NewMap[string, struct{}]()
	// startToolCall stamps when a call begins running, so its duration
	// covers the run and not the time spent streaming the response or
	// queued behind other calls. Parallel calls start concurrently.
	var startMu sync.Mutex
	startToolCall := func(callID string) {
		startMu.Lock()
		defer startMu.Unlock()
		if currentAssistant == nil || !currentAssistant.StartToolCall(callID, time.Now().UnixMilli()) {
			return
		}
		if err := a.messages.Update(ctx, *currentAssistant); err != nil {
			slog.Error("Failed to record tool call start", "error", err)
		}
	}
	// Don't send MaxOutputTokens if 0 — some providers (e.g. LM Studio) reject it
	var maxOutputTokens *int64
	if call.MaxOutputTokens > 0 {
		maxOutputTokens = &call.MaxOutputTokens
	}
	result, err = agent.Stream(genCtx, fantasy.AgentStreamCall{
		Prompt:           modelContext + message.PromptWithTextAttachments(call.modelPrompt(), call.Attachments),
		Files:            files,
		Messages:         history,
		Headers:          sessionHeaders(call.SessionID, largeModel.SessionAffinityHeader),
		ProviderOptions:  call.ProviderOptions,
		MaxOutputTokens:  maxOutputTokens,
		TopP:             call.TopP,
		Temperature:      call.Temperature,
		PresencePenalty:  call.PresencePenalty,
		TopK:             call.TopK,
		FrequencyPenalty: call.FrequencyPenalty,
		PrepareStep: func(callContext context.Context, options fantasy.PrepareStepFunctionOptions) (_ context.Context, prepared fantasy.PrepareStepResult, err error) {
			// Use latest tools (updated by SetTools when MCP tools
			// change), filtered for the session's channel and minus MCP
			// servers disabled for this repository.
			prepared.Tools = reportToolStarts(a.filterDisabledMCPTools(
				callContext,
				filterToolsForChannel(a.tools.Copy(), call.Channel, mcp.GetStates()),
			), startToolCall)
			prepared.Tools = markLastToolForCache(capToolResults(prepared.Tools, spillDir), a.getCacheControlOptions())

			// Drain queued follow-up prompts for this step. Calls covered
			// by a cancel recorded while they sat in the queue are dropped:
			// a cancel that arrived after a prompt was queued must not let
			// it run as part of this step. Coverage is per-call by accept
			// sequence so a follow-up queued after the cancel (higher seq)
			// is not dropped. A dropped prompt carrying a RunID still gets
			// its terminal cancelled RunComplete so a caller waiting on it
			// does not hang. Uncanceled prompts without a RunID are folded
			// into this turn; uncanceled prompts with a RunID are left
			// queued so each runs as its own turn (with its own
			// RunComplete) via the recursive run path below.
			fold, canceled := a.drainQueueForStep(call.SessionID)
			a.settleDroppedCalls(canceled)
			notebookOn := a.notebookEnabled && a.notebook != nil
			var folded []message.Message
			var foldedMessages []fantasy.Message
			for _, queued := range fold {
				queued, note := midTurnCall(queued)
				userMessage, createErr := a.createUserMessage(callContext, queued, note)
				if createErr != nil {
					return callContext, prepared, createErr
				}
				// In notebook mode the per-step rebuild re-renders the
				// persisted folded message; appending it here would
				// duplicate it.
				if isOwnerStopPrompt(queued.Prompt) {
					foldedOwnerStop.Store(true)
				}
				if !notebookOn {
					foldedMessages = append(foldedMessages, userMessage.ToAIMessage()...)
				} else {
					folded = append(folded, userMessage)
				}
			}

			if len(foldedMessages) > 0 {
				foldedPromptInsertions = append(foldedPromptInsertions, foldedPromptInsertion{
					index:    len(options.Messages),
					messages: foldedMessages,
				})
			}

			// Per-step boundary application: Fantasy rebuilds
			// stepInputMessages every loop, so a prompt rewrite never
			// persists — the splice must run every step, or the tail
			// would flip-flop between pruned and verbatim. The fold
			// block runs first so folded user messages are already
			// persisted (and form hard segment boundaries) before the
			// rebuild lists messages.
			if notebookOn {
				if rebuilt, ok := a.rebuildStepMessages(callContext, call.SessionID, prepared.Messages, largeModel.CatwalkCfg.Capabilities.Vision, largeModel.CatwalkCfg.Capabilities.Audio, collapse); ok {
					prepared.Messages = rebuilt
				} else {
					// Rebuild failed — fall back to Fantasy's list and
					// append the folded messages it is missing.
					for _, um := range folded {
						prepared.Messages = append(prepared.Messages, um.ToAIMessage()...)
					}
				}
			} else {
				prepared.Messages = applyFoldedPromptInsertions(options.Messages, foldedPromptInsertions)
				for i := range prepared.Messages {
					prepared.Messages[i].ProviderOptions = nil
				}
			}
			prepared.Messages = uniqueMessageToolCallIDs(prepared.Messages)

			prepared.Messages = dropEmptyToolMedia(prepared.Messages)
			prepared.Messages = a.workaroundProviderMediaLimitations(prepared.Messages, largeModel)

			// Ephemeral tail augmentation: the turn-context blob and
			// clarify directive ride in the moving tail — the history
			// prefix still cache-reads, and the same byte-stable
			// messages re-append every step so the notebook rebuild
			// cannot drop them. One exception to byte-stability: a
			// rendered open failure that resolved mid-turn is dropped
			// — the section's "have not passed since" claim would
			// otherwise go false and loop the agent (#325).
			prepared.Messages = append(prepared.Messages, a.refreshOpenFailuresTail(callContext, call, tailMessages)...)

			// Anthropic allows at most 4 cache breakpoints per request.
			// With MCP tools present, Run adds a second tool breakpoint
			// (after the built-in partition), so cache only the last
			// message instead of the last two to stay under the limit.
			mcpToolsPresent := false
			for _, t := range prepared.Tools {
				if isMCPTool(t) {
					mcpToolsPresent = true
					break
				}
			}
			tailStart := max(len(prepared.Messages)-2, 0)
			if mcpToolsPresent {
				tailStart = max(len(prepared.Messages)-1, 0)
			}
			lastSystemRoleInx := 0
			systemMessageUpdated := false
			for i, msg := range prepared.Messages {
				// Only add cache control to the last message.
				if msg.Role == fantasy.MessageRoleSystem {
					lastSystemRoleInx = i
				} else if !systemMessageUpdated {
					prepared.Messages[lastSystemRoleInx].ProviderOptions = a.getCacheControlOptions()
					systemMessageUpdated = true
				}
				// Than add cache control to the tail messages.
				if i >= tailStart {
					prepared.Messages[i].ProviderOptions = a.getCacheControlOptions()
				}
			}

			if promptPrefix != "" {
				prepared.Messages = append([]fantasy.Message{fantasy.NewSystemMessage(promptPrefix)}, prepared.Messages...)
			}
			prepared.Tools = wrapToolsWithCacheWarmer(
				prepared.Tools,
				newCacheWarmer(largeModel, prepared.Messages, prepared.Tools, call.ProviderOptions, sessionHeaders(call.SessionID, largeModel.SessionAffinityHeader), cacheWarmEvery, a.recordWarmUsage(call.SessionID)),
			)

			// The window cap is checked on the final wire-bound list —
			// a rejection here plays exactly like a provider's own
			// overflow response: PrepareStep aborts the stream and the
			// error lands on the run's terminal path.
			if err := a.enforceWindowCap(call.SessionID, prepared.Messages, prepared.Tools, call.MaxOutputTokens); err != nil {
				return callContext, prepared, err
			}

			// The soft cap applies the same estimate without
			// enforcement: when the legacy summarize path is live and
			// this call hasn't already consumed its one
			// compact-and-retry, abort the step — the terminal path
			// converts the sentinel into summarize-and-continue
			// rather than sending a request the provider is
			// estimated to overflow. A post-compact render still
			// over the window rides to the provider as before: the
			// retry flag bounds the loop at one attempt.
			if !a.disableAutoSummarize && !a.notebookEnabled && !call.softWindowRetried &&
				a.windowOverflow(call.SessionID, prepared.Messages, prepared.Tools, call.MaxOutputTokens) {
				return callContext, prepared, errWindowSoftCap
			}

			stats, _ := a.stubStats.Get(call.SessionID)
			nbStats, _ := a.nbStats.Get(call.SessionID)
			comp := logStepComposition(call.SessionID, prepared.Messages, prepared.Tools, stats, nbStats)
			if a.reqStats != nil {
				rs, _ := a.reqStats.Get(call.SessionID)
				rs.SystemBytes = comp.SystemBytes
				rs.NotebookBytes = comp.NotebookBytes
				rs.HistoryBytes = comp.HistoryBytes
				rs.ToolCallBytes = comp.ToolCallBytes
				rs.ToolResultBytes = comp.ToolResultBytes
				if rs.PrevRequest.Empty() && len(rs.Steps) == 0 {
					// Restart boundary: a prior turn's process may
					// have handed its final request fingerprint
					// through the eval env — seeding it turns this
					// step's diff from "cold" into a real cause.
					rs.PrevRequest = restartVector(call.SessionID)
				}
				rs.Pending, rs.PrevRequest = attributeStep(prepared.Messages, prepared.Tools, rs.PrevRequest)
				a.reqStats.Set(call.SessionID, rs)
			}

			sessionLock.Lock()
			stepMessages = cloneFantasyMessages(prepared.Messages)
			sessionLock.Unlock()

			var assistantMsg message.Message
			assistantMsg, err = a.messages.Create(callContext, call.SessionID, message.CreateMessageParams{
				Role:      message.Assistant,
				Parts:     []message.ContentPart{},
				Model:     largeModel.ModelCfg.Model,
				ModelName: a.modelDisplayName(largeModel.ModelCfg),
				Provider:  largeModel.ModelCfg.Provider,
			})
			if err != nil {
				return callContext, prepared, err
			}
			callContext = context.WithValue(callContext, tools.MessageIDContextKey, assistantMsg.ID)
			callContext = context.WithValue(callContext, tools.ChannelContextKey, call.Channel)
			callContext = context.WithValue(callContext, tools.SupportsImagesContextKey, largeModel.CatwalkCfg.Capabilities.Vision)
			callContext = context.WithValue(callContext, tools.ModelNameContextKey, largeModel.CatwalkCfg.Name)
			// Tools that report the model (crush_info) read it per call, so a
			// concurrent session swapping the shared tool list cannot misreport.
			callContext = context.WithValue(callContext, tools.RunModelContextKey, largeModel.ModelCfg)
			currentAssistant = &assistantMsg
			return callContext, prepared, err
		},
		OnReasoningStart: func(id string, reasoning fantasy.ReasoningContent) error {
			currentAssistant.AppendReasoningContent(id, reasoning.Text)
			return a.messages.Update(genCtx, *currentAssistant)
		},
		OnReasoningDelta: func(id string, text string) error {
			currentAssistant.AppendReasoningContent(id, text)
			return a.messages.Update(genCtx, *currentAssistant)
		},
		OnReasoningEnd: func(id string, reasoning fantasy.ReasoningContent) error {
			storeReasoningMetadata(currentAssistant, id, reasoning)
			currentAssistant.FinishThinking(id)
			return a.messages.Update(genCtx, *currentAssistant)
		},
		OnTextDelta: func(id string, text string) error {
			// Strip the leading newline only when printing. This is
			// particularly important in non-interactive mode where leading
			// newlines are very visible.
			currentAssistant.AppendContent(text)
			return a.messages.Update(genCtx, *currentAssistant)
		},
		OnToolInputStart: func(id string, toolName string) error {
			toolCall := message.ToolCall{
				ID:               id,
				Name:             toolName,
				ProviderExecuted: false,
				Finished:         false,
			}
			currentAssistant.AddToolCall(toolCall)
			// Use parent ctx instead of genCtx to ensure the update succeeds
			// even if the request is canceled mid-stream
			return a.messages.Update(ctx, *currentAssistant)
		},
		OnRetry: func(err *fantasy.ProviderError, delay time.Duration) {
			slog.Warn("Provider request failed, retrying", providerRetryLogFields(err, delay)...)
			// Reset streamed content so the retried response doesn't
			// concatenate with partial content from the failed attempt.
			// On the final attempt (no more retries), any partial content
			// stays in the message as useful context beneath the error.
			currentAssistant.ResetStreamedContent()
			if updateErr := a.messages.Update(genCtx, *currentAssistant); updateErr != nil {
				slog.Error("Failed to reset message on retry", "error", updateErr)
			}
		},
		OnAuthRefresh: call.OnAuthRefresh,
		ModelProvider: func() fantasy.LanguageModel {
			slog.Info("ModelProvider called",
				"provider", largeModel.ModelCfg.Provider,
				"model", largeModel.ModelCfg.Model)
			return largeModel.latest()
		},
		OnToolCall: func(tc fantasy.ToolCallContent) error {
			input, wasSanitized := sanitizeToolInput(tc.ToolName, tc.ToolCallID, tc.Input)
			if wasSanitized {
				sanitizedToolCalls.Set(tc.ToolCallID, true)
			}
			if len(runActions) < tailActionsMax {
				if target := toolActionTarget(input); target != "" {
					runActions = append(runActions, TailAction{
						Tool:   tc.ToolName,
						Target: target,
					})
				}
			}
			// ProviderExecuted only arrives with the completed call —
			// OnToolInputStart's signature doesn't carry it, so the
			// streaming stub this replaces always reads false.
			toolCall := message.ToolCall{
				ID:               tc.ToolCallID,
				Name:             tc.ToolName,
				Input:            input,
				ProviderExecuted: tc.ProviderExecuted,
				Finished:         true,
			}
			currentAssistant.AddToolCall(toolCall)
			// Use parent ctx instead of genCtx to ensure the update succeeds
			// even if the request is canceled mid-stream
			return a.messages.Update(ctx, *currentAssistant)
		},
		OnToolResult: func(result fantasy.ToolResultContent) error {
			toolResult := a.convertToToolResult(result)
			if _, ok := sanitizedToolCalls.Get(result.ToolCallID); ok {
				toolResult.Content = "Tool call failed: arguments were not valid JSON. Please check your tool call format and try again."
				toolResult.IsError = true
			} else if toolResult.IsError && genCtx.Err() != nil {
				// The turn was cancelled out from under the tool.
				toolResult.Content = interruptedToolCallResult
				toolResult.Outcome = message.ToolResultOutcomeInterrupted
			}
			a.stampReadMtime(&toolResult, currentAssistant.ToolCalls())
			if !toolResult.IsError && toolResult.Name != "" {
				completedToolCalls.Set(toolResult.Name, struct{}{})
			}
			toolResult.FinishedAtMs = time.Now().UnixMilli()
			// Use parent ctx instead of genCtx to ensure the message is created
			// even if the request is canceled mid-stream
			_, createMsgErr := a.messages.Create(ctx, currentAssistant.SessionID, message.CreateMessageParams{
				Role: message.Tool,
				Parts: []message.ContentPart{
					toolResult,
				},
			})
			if createMsgErr == nil {
				answeredToolCalls.Set(result.ToolCallID, struct{}{})
			}
			return createMsgErr
		},
		OnStepFinish: func(stepResult fantasy.StepResult) error {
			stepsThisRun.Add(1)
			for _, w := range stepResult.Warnings {
				slog.Warn("Provider warning", "type", w.Type, "message", w.Message)
			}
			finishReason, finishMessage, finishDetails := turnFinish(largeModel, call.SessionID, stepResult.FinishReason)
			// If a tool result halted the turn (e.g. a hook halt or a
			// permission denial), the step ends on FinishReasonToolCalls but
			// the model will not be called again. Treat it as the end of the
			// turn so the UI can render the assistant footer.
			if finishReason == message.FinishReasonToolUse {
				for _, tr := range stepResult.Content.ToolResults() {
					if tr.StopTurn {
						finishReason = message.FinishReasonEndTurn
						break
					}
				}
			}
			currentAssistant.AddFinish(finishReason, finishMessage, finishDetails)
			setPrismModel(currentAssistant, extractPrismModel(stepResult.ProviderMetadata))
			currentAssistant.PrismHypercreditSavings, currentAssistant.PrismDollarSavings = extractPrismSavings(stepResult.ProviderMetadata)
			sessionLock.Lock()
			defer sessionLock.Unlock()

			updatedSession, getSessionErr := a.sessions.Get(ctx, call.SessionID)
			if getSessionErr != nil {
				return getSessionErr
			}
			usage, estimated := fallbackStepUsage(stepMessages, stepResult)
			spentTokens.Add(usage.InputTokens + usage.OutputTokens)
			logStepUsage(call.SessionID, usage, estimated)
			if a.reqStats != nil {
				rs, _ := a.reqStats.Get(call.SessionID)
				rs.Requests++
				rs.LastPromptTokens = normalizedPromptTokens(usage)
				if rs.LastPromptTokens > rs.PeakPromptTokens {
					rs.PeakPromptTokens = rs.LastPromptTokens
				}
				row := StepRecord{
					Step:              len(rs.Steps),
					InputTokens:       usage.InputTokens,
					OutputTokens:      usage.OutputTokens,
					CacheReadTokens:   usage.CacheReadTokens,
					CacheWriteTokens:  usage.CacheCreationTokens,
					Estimated:         estimated,
					PrefixHash:        rs.Pending.PrefixHash,
					FirstChanged:      rs.Pending.FirstChanged,
					FirstChangedCause: rs.Pending.FirstChangedCause,
					RequestHash:       rs.Pending.RequestHash,
					PID:               os.Getpid(),
					FirstOfProcess:    len(rs.Steps) == 0,
					PressureEstimate:  rs.pressureEstimate,
					PressureEngaged:   rs.pressureEngaged,
				}
				if cacheAnomaly(rs.Pending, usage.CacheReadTokens) {
					row.CacheAnomaly = "provider-side"
				}
				rs.Steps = append(rs.Steps, row)
				// The just-folded step's cache hits ride the vector
				// so a restarted process can still flag an
				// unexplained regression on its first step.
				rs.PrevRequest.CacheRead = usage.CacheReadTokens
				// Clear the folded attribution so a terminal error
				// later in the turn can't re-fold a stale Pending —
				// a non-empty Pending in the error path provably
				// belongs to the failed step.
				rs.Pending = stepAttribution{}
				a.reqStats.Set(call.SessionID, rs)
			}
			pricingModel := a.modelForStepCost(largeModel, stepResult.ProviderMetadata)
			a.updateSessionUsage(pricingModel, &updatedSession, usage, a.openrouterCost(stepResult.ProviderMetadata), estimated)
			_, sessionErr := a.sessions.Save(ctx, updatedSession)
			if sessionErr != nil {
				return sessionErr
			}
			currentSession = updatedSession
			return a.messages.Update(genCtx, *currentAssistant)
		},
		StopWhen: append([]fantasy.StopCondition{
			func(_ []fantasy.StepResult) bool {
				if a.disableAutoSummarize {
					return false
				}
				// The notebook is this fork's context-management mechanism:
				// with it on, auto-summarize is disabled entirely
				// (docs/design/NOTEBOOK_VS_SUMMARY.md).
				if a.notebookEnabled {
					return false
				}
				// A context window of zero means unknown: custom and local
				// models are then never summarized out from under the user.
				// The reserve also covers the completion this turn would ask
				// for, which the raw buffer did not. A configured threshold
				// replaces the built-in reserve.
				used := currentSession.PromptTokens + currentSession.CompletionTokens
				cw := int64(largeModel.CatwalkCfg.ContextWindow)
				if a.autoSummarizeThreshold > 0 {
					if cw <= 0 || cw-used > summarizeBuffer(cw, a.autoSummarizeThreshold) {
						return false
					}
				} else if !compaction.ShouldCompact(used, cw, call.MaxOutputTokens) {
					return false
				}
				shouldSummarize = true
				return true
			},
			func(steps []fantasy.StepResult) bool {
				if hasRepeatedToolCalls(steps, a.edges().LoopDetectionWindowSize, a.edges().LoopDetectionMaxRepeats) {
					loopStopped = true
					return true
				}
				return false
			},
			func(steps []fantasy.StepResult) bool {
				if hasPostWriteVerifyStreak(steps, a.edges().VerifyLoopMinSteps) {
					verifyLoopStopped = true
					return true
				}
				return false
			},
			func(steps []fantasy.StepResult) bool {
				return call.MaxSteps > 0 && call.stepsTaken+len(steps) >= call.MaxSteps
			},
		}, evalStepCaps(spentTokens.Load)...),
	})

	// runResult is this turn's own result — the named return is nil'd
	// by post-stream error exits and discarded at the queue handoff,
	// so snapshot it for the usage ledger now. Deferred so every exit
	// path (errors included) counts this turn exactly once, while each
	// queued continuation records its own through its own defer.
	runResult := result
	defer func() {
		a.recordUsage(call.SessionID, runResult)
	}()

	a.eventPromptResponded(call.SessionID, call.Model, time.Since(startTime).Truncate(time.Second))

	// The soft window cap's sentinel is control flow, not a failure:
	// the step aborted before its request reached the provider, so
	// take the same summarize-and-continue path a StopWhen trigger
	// produces. Settle, the pending-attribution fold, and the
	// error-finish branch below must not see it — a stale
	// currentAssistant from a prior step would otherwise carry a
	// phantom error finish.
	if errors.Is(err, errWindowSoftCap) {
		shouldSummarize = true
		err = nil
	}

	// Final writes use a context detached from the run: workspace shutdown
	// cancels ctx before agent goroutines finish, and the turn's ending
	// must still land.
	cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cleanupCancel()
	if currentAssistant != nil {
		answered := func(id string) bool {
			_, ok := answeredToolCalls.Get(id)
			return ok
		}
		if settleErr := a.settleTurn(cleanupCtx, currentAssistant, answered, err); settleErr != nil {
			slog.Error("Failed to settle unanswered tool calls",
				"session_id", call.SessionID, "error", settleErr)
		}
	}

	// stepsSoFar adds this run's completed steps to the count earlier
	// continuations carried, so a requeue keeps charging the subagent
	// budget against work already burned.
	stepsSoFar := call.stepsTaken + int(stepsThisRun.Load())

	// A request the provider rejects as too large would be rejected again
	// unchanged, so compact the session and retry the turn once. When
	// compaction cannot run or fails, the provider's error is reported as
	// for any other failure.
	overflowRetry := false
	if err != nil && currentAssistant != nil && !call.overflowRetried &&
		!a.disableAutoSummarize && isContextOverflow(err) {
		slog.Warn("Provider rejected the request as too large, compacting",
			"session_id", call.SessionID, "error", err)
		a.activeRequests.Del(call.SessionID)
		_, summarizeErr := a.runSummarize(genCtx, largeModel, call.SessionID, compactTriggerAuto, "", call.ProviderOptions, call.OnAuthRefresh, true)
		if summarizeErr != nil {
			slog.Warn("Could not compact after the provider rejected the request as too large",
				"session_id", call.SessionID, "error", summarizeErr)
		} else {
			currentAssistant.FinishThinking("")
			currentAssistant.AddFinish(message.FinishReasonEndTurn, "Context too large", "Compacted the session and retrying.")
			// A slow compaction can outlive cleanupCtx's deadline;
			// the terminal update needs a fresh one.
			updateCtx, updateCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			updateErr := a.messages.Update(updateCtx, *currentAssistant)
			updateCancel()
			if updateErr != nil {
				return nil, nil, updateErr
			}
			existing, _ := a.messageQueue.Get(call.SessionID)
			call.overflowRetried = true
			call.resumed = true
			call.stepsTaken = stepsSoFar
			// The retry is a new message, not the report.
			call.Report = nil
			a.messageQueue.Set(call.SessionID, append(existing, call))
			shouldSummarize = false
			overflowRetry = true
			err = nil
		}
	}

	if err != nil {
		// A terminal error after PrepareStep but before OnStepFinish
		// leaves the failed request's attribution in Pending — fold it
		// as a zero-usage Failed row so the request that broke the run
		// isn't invisible in step_records.
		if a.reqStats != nil {
			rs, _ := a.reqStats.Get(call.SessionID)
			if rs.Pending.PrefixHash != "" {
				rs.Steps = append(rs.Steps, StepRecord{
					Step:              len(rs.Steps),
					Failed:            true,
					PrefixHash:        rs.Pending.PrefixHash,
					FirstChanged:      rs.Pending.FirstChanged,
					FirstChangedCause: rs.Pending.FirstChangedCause,
					RequestHash:       rs.Pending.RequestHash,
					PID:               os.Getpid(),
					FirstOfProcess:    len(rs.Steps) == 0,
					PressureEstimate:  rs.pressureEstimate,
					PressureEngaged:   rs.pressureEngaged,
				})
				rs.Pending = stepAttribution{}
				a.reqStats.Set(call.SessionID, rs)
			}
		}
		isCancelErr := errors.Is(err, context.Canceled)
		slog.Info("Agent stream returned error",
			"error", err.Error(),
			"error_type", fmt.Sprintf("%T", err),
			"oauth", largeModel.OAuth,
			"is_cancel", isCancelErr)
		// Fire once the turn's final state is written, whichever return
		// below is taken, and outlive the cancelled run context.
		defer a.fireTurnHook(ctx, call, turnEndEvent(err, currentAssistant))
		if currentAssistant == nil {
			// Cancel-before-assistant-creation window: the run was
			// canceled after activeRequests.Set but before PrepareStep
			// created the assistant message. Without this, the turn
			// would return with no FinishReasonCanceled marker and no
			// user-visible record. The user message was already created
			// above, so persistCanceledTurn only writes the assistant
			// record.
			if isCancelErr {
				if persistErr := a.persistCanceledTurn(ctx, call, userMsgCreated); persistErr != nil {
					return nil, nil, persistErr
				}
			}
			return result, nil, err
		}
		// Ensure we finish thinking on error to close the reasoning state.
		currentAssistant.FinishThinking("")
		var fantasyErr *fantasy.Error
		var providerErr *fantasy.ProviderError
		var requestTimedOutErr *requestTimeoutError
		const defaultTitle = "Provider Error"
		linkStyle := lipgloss.NewStyle().Foreground(tone.Guac).Underline(true)
		if isCancelErr {
			currentAssistant.AddFinish(message.FinishReasonCanceled, "User canceled request", "")
		} else if errors.Is(err, errRefused) {
			// Every retry was refused; keep the refusal banner rather than
			// reporting a generic provider error.
			currentAssistant.AddFinish(message.FinishReasonContentFilter, "", "")
		} else if errors.As(err, &requestTimedOutErr) {
			// Checked before the provider branches so a deadline our own
			// request timeout imposed is never reported as a provider error.
			currentAssistant.AddFinish(message.FinishReasonError, "Request timed out", requestTimedOutErr.userMessage())
		} else if largeModel.OAuth && errors.As(err, &providerErr) && providerErr.StatusCode == http.StatusUnauthorized {
			currentAssistant.AddFinish(message.FinishReasonError, "Unauthorized", signInAgainMessage(largeModel))
		} else if errors.As(err, &providerErr) {
			if providerErr.Message == "The requested model is not supported." {
				url := "https://github.com/settings/copilot/features"
				link := linkStyle.Hyperlink(url, "id=copilot").Render(url)
				currentAssistant.AddFinish(
					message.FinishReasonError,
					"Copilot model not enabled",
					fmt.Sprintf("%q is not enabled in Copilot. Go to the following page to enable it. Then, wait 5 minutes before trying again. %s", largeModel.CatwalkCfg.Name, link),
				)
			} else {
				currentAssistant.AddFinish(message.FinishReasonError, cmp.Or(stringext.Capitalize(providerErr.Title), defaultTitle), providerErr.Message)
			}
		} else if errors.As(err, &fantasyErr) {
			currentAssistant.AddFinish(message.FinishReasonError, cmp.Or(stringext.Capitalize(fantasyErr.Title), defaultTitle), fantasyErr.Message)
		} else if fantasy.IsTransportError(err) {
			wrapped := fantasy.NewTransportError(err)
			currentAssistant.AddFinish(message.FinishReasonError, stringext.Capitalize(wrapped.Title), wrapped.Message)
		} else {
			currentAssistant.AddFinish(message.FinishReasonError, defaultTitle, err.Error())
		}
		updateErr := a.messages.Update(cleanupCtx, *currentAssistant)
		if updateErr != nil {
			return nil, nil, updateErr
		}
		// A channel-originated turn has no caller watching the error, so
		// tell the channel side something went wrong instead of leaving
		// the sender hanging. sendChannelReply detaches from the run
		// context so the notice survives a provider error that tore it down.
		if channelErrorReplyWanted(call.Channel, err) {
			a.sendChannelReply(ctx, call,
				"Something went wrong while handling your message. Please try again.",
				completedToolCalls.Copy())
		}
		return nil, nil, err
	}

	// Run-boundary edges: a run ending on a clean stop with failed or
	// pending checks — or session todos still open — does not get to
	// report done; a loop-detector stop escalates instead of dying
	// silently. The verification edge resolves its checks, lands
	// outcomes on stored tool-result metadata (flushed so the
	// notebook goroutine below observes them), and all firing edges
	// merge into one bounded retry prepended ahead of queued prompts.
	// Must run before the notebook goroutine spawn AND before the
	// queue dequeue.
	// genCtx, not ctx: Cancel() kills the run context via
	// activeRequests, so boundary evaluation must observe it — a TUI
	// Escape during the seam must still write cancelled rows and must
	// not enqueue a retry behind clearQueueAndNotify's back.
	repairQueued, call := a.runEdges(genCtx, call, edgeInput{
		result:           result,
		currentAssistant: currentAssistant,
		stalled:          loopStopped,
		verifyLoop:       verifyLoopStopped,
		turnSeq:          turnSeq,
		startedAt:        runStart,
		foldedOwnerStop:  foldedOwnerStop.Load(),
	})

	// Post-run decision stamping (#221): with the run's verdicts
	// landed in the ledger, fold this run's actions into the turn's
	// shared decision rows — Engaged once any chain run touched the
	// referent, Outcome re-stamped to the chain-final state.
	a.stampDecisionsPostRun(genCtx, call.SessionID, call.RunStamp, runActions)

	// Generate notebook entries asynchronously when notebook is
	// enabled. This runs in the background so the user sees the
	// response immediately. Entries are ready before the next turn
	// (typically 5-30 seconds of user think time). If the user sends
	// the next message before generation completes, the notebook will
	// be one turn stale — preparePrompt handles this by including
	// unprocessed turns as raw.
	if a.notebookEnabled && a.notebook != nil {
		notebookCtx := context.WithoutCancel(ctx)
		notebookSessionID := call.SessionID
		notebookPreTurnCount := preTurnMsgCount
		notebookRunStamp := call.RunStamp
		// Capture the final assistant message ID now — by the time the
		// goroutine lists messages a newer run may have appended, and
		// the tail segment then belongs to that run, not this one.
		var lastAssistantID string
		if currentAssistant != nil {
			lastAssistantID = currentAssistant.ID
		}
		a.spawnDetached(func() {
			// Re-fetch messages to get the current turn's messages
			// (user message + assistant response + tool calls/results).
			allMsgs, err := a.messages.List(notebookCtx, notebookSessionID)
			if err != nil {
				slog.Error("Failed to list messages for notebook generation", "error", err, "session_id", notebookSessionID)
				return
			}
			// Flag tool results superseded by this turn's writes,
			// observed file mutations, re-runs, or age. The flag is
			// metadata only; stub application waits for a boundary
			// move in preparePrompt.
			if a.stubSuperseded {
				a.flagPrunableToolResults(notebookCtx, allMsgs)
			}
			// Generate entries for the segments this run produced that
			// still lack coverage — the open tail plus any mid-run
			// segments whose generation failed. Coverage is per
			// segment, so a covered segment is never re-generated.
			a.generateRunEndSegments(notebookCtx, notebookSessionID, allMsgs, notebookPreTurnCount, lastAssistantID)
			// Under digest mode the turn digest IS the run-end
			// consolidation: the pass digests every finished turn
			// still lacking one — catch-up, not just this run's turn —
			// and the cumulative boundary trigger stays off so the
			// run does not consolidate the same work twice. The
			// mid-run boundary trigger still fires inside
			// detectSegments — it is the only within-turn
			// consolidation.
			if a.priorTurns == priorTurnsDigest {
				a.generateTurnDigests(notebookCtx, notebookSessionID, allMsgs, notebookPreTurnCount, lastAssistantID)
			}
			// Run-end checkpoint fallback: a run that gathered
			// context but never crossed the write boundary (or whose
			// mid-run checkpoint failed) consolidates here.
			if a.notebookCheckpoint && a.priorTurns != priorTurnsDigest {
				registry, regErr := a.segmentRegistry(notebookCtx, notebookSessionID)
				if regErr != nil {
					slog.Warn("Failed to list processed segments for checkpoint", "session_id", notebookSessionID, "error", regErr)
				} else {
					a.generateRunEndCheckpoint(notebookCtx, notebookSessionID, allMsgs, notebookPreTurnCount, notebookRunStamp, registry, lastAssistantID)
				}
			}
		})
	}

	// A turn cut short for compaction with tool calls still pending is
	// continued by a queued follow-up, which replies and fires TurnEnd
	// when it actually finishes.
	continued := overflowRetry
	// A turn that already used its step budget ends here instead of
	// compacting into a continuation that would exceed it.
	stepsTaken := stepsSoFar
	if shouldSummarize && (call.MaxSteps <= 0 || stepsTaken < call.MaxSteps) {
		a.activeRequests.Del(call.SessionID)
		_, summarizeErr := a.runSummarize(genCtx, largeModel, call.SessionID, compactTriggerAuto, "", call.ProviderOptions, call.OnAuthRefresh, true)
		switch {
		case errors.Is(summarizeErr, ErrCompactionBlocked):
			// Uncompacted, the next step would only hit the limit
			// again, so the turn ends here.
			slog.Info("PreCompact hook blocked compaction", "session_id", call.SessionID)
		case summarizeErr != nil:
			return nil, nil, summarizeErr
		// If the agent wasn't done — or a soft-cap abort left no
		// assistant message to check — requeue the call so the
		// compacted session still answers the prompt. The retry flag
		// bounds the soft cap to one compaction per call chain.
		case currentAssistant == nil || len(currentAssistant.ToolCalls()) > 0:
			existing, _ := a.messageQueue.Get(call.SessionID)
			call.resumed = true
			call.softWindowRetried = true
			call.stepsTaken = stepsTaken
			// The continuation is a new message, not the report.
			call.Report = nil
			// The continuation completes a request that started before
			// everything already queued — it is not a new prompt ordered
			// behind them — so it goes to the front.
			a.messageQueue.Set(call.SessionID, append([]SessionAgentCall{call}, existing...))
			continued = true
		}
	}
	// A turn that queued an edge repair is not finished: the retry
	// delivers the corrected response and fires TurnEnd at its own
	// boundary. Reporting finished here would give a channel user the
	// pre-repair answer and a TurnEnd integration the intermediate
	// result — both suppressed on the same decision the finished
	// notification already uses.
	finished := currentAssistant != nil && !continued && !repairQueued

	// Route the finished turn's response back to the channel it came
	// from. Runs before the busy state is released so a follow-up push
	// queued behind this turn cannot overtake its reply. The reply text
	// carries a closing note when the response stopped short, because a
	// channel recipient sees only the text, never the TUI banner.
	if finished {
		a.sendChannelReply(ctx, call, channelReplyText(currentAssistant), completedToolCalls.Copy())
	}

	// Release active request before publishing the notification.
	// TUI handlers poll IsSessionBusy() and only re-evaluate when a
	// tea.Msg arrives, so the cleanup must precede the notify or
	// subscribers see stale busy state at the moment of receipt.
	a.activeRequests.Del(call.SessionID)
	cancel()

	if finished {
		// TurnEnd is the logical-turn boundary: it fires once, on the
		// attempt that actually delivers. TurnStart still fires per
		// attempt — each repair really does start work — so hooks
		// pairing the events see N starts to one end by design.
		a.fireTurnHook(ctx, call, turnEndEvent(nil, currentAssistant))
	}

	// Send notification that agent has finished its turn (skip for
	// nested/non-interactive sessions, and when a gate retry is queued —
	// the session is about to go busy again and the finished→busy flap
	// would flicker the TUI on every attempt).
	if !call.NonInteractive && a.notify != nil && !repairQueued {
		a.notify.Publish(pubsub.CreatedEvent, notify.Notification{
			SessionID:    call.SessionID,
			SessionTitle: currentSession.Title,
			Type:         notify.TypeAgentFinished,
		})
	}

	// Hand off to the next queued prompt (if any) under dispatchMu so
	// the transition from this finished run to the queued run is atomic
	// against a concurrent Cancel. activeRequests for this session was
	// just deleted above, so without the lock there is a window in
	// which the session looks idle and a cancel becomes a no-op that
	// fails to stop the queued prompt. Holding the lock lets us observe
	// a pending cancel recorded against the session and drop the queue
	// instead of running it, and hand a fresh accept reservation to
	// the dequeued call so acceptedRuns stays > 0 across the loop's
	// next dispatch — keeping the session observable to Cancel for
	// the entire transition and closing the dequeue -> re-register
	// window.
	mu := a.sessionMu(call.SessionID)
	mu.Lock()
	queuedMessages, _ := a.messageQueue.Get(call.SessionID)
	if mark, ok := a.cancelMark.Get(call.SessionID); ok && mark > 0 && len(queuedMessages) > 0 {
		// A cancel was recorded for this session (e.g. it arrived while
		// this run was active and follow-ups had been queued). Drop the
		// queued prompts it covers (accept sequence at or below the
		// mark, or untracked); keep any queued after the cancel (higher
		// sequence) so they still run.
		var kept, dropped []SessionAgentCall
		for _, q := range queuedMessages {
			if q.acceptSeq == 0 || q.acceptSeq <= mark {
				dropped = append(dropped, q)
				continue
			}
			kept = append(kept, q)
		}
		queuedMessages = kept
		a.messageQueue.Set(call.SessionID, kept)
		a.settleDroppedCalls(dropped)
	}
	if len(queuedMessages) == 0 {
		// No queued work. Clear the cancel mark only when no accepted
		// run remains in flight that it might still cover; otherwise a
		// sibling prompt (sequence at or below the mark) waiting to
		// enter Run would lose its cancellation. When accepted runs are
		// gone, this also clears a stale mark so it can't catch a
		// future run.
		a.messageQueue.Del(call.SessionID)
		a.acceptedMu.Lock()
		inFlight, _ := a.acceptedRuns.Get(call.SessionID)
		a.acceptedMu.Unlock()
		if inFlight == 0 {
			a.cancelMark.Del(call.SessionID)
		}
		mu.Unlock()
		return result, nil, err
	}
	// There are queued messages: hand the first to the loop's next
	// iteration. Suppress this turn's deferred emit — the queued turn
	// publishes its own RunComplete in its iteration, and the deferred
	// publish here would pair this turn's MessageID/Text with whatever
	// retErr the loop finally returns, a mixed, racing event.
	skipRunComplete = true
	// Decide whether this turn still owes its own terminal RunComplete.
	// Each submitted prompt with a RunID has its own lifecycle, so a turn
	// that is finished and handing off to a *different* queued prompt must
	// publish its own RunComplete here — leaving it to the next turn
	// (which carries a different RunID) would hang a caller waiting on
	// this turn's RunID. The exception is the summarize-continuation path,
	// which re-queues this same call (same RunID) to resume after a
	// summary; in that case the eventual terminal turn for this RunID
	// publishes, so publishing now would double-emit.
	outerOwesRunComplete := call.RunID != ""
	if outerOwesRunComplete {
		for _, q := range queuedMessages {
			if q.RunID == call.RunID {
				outerOwesRunComplete = false
				break
			}
		}
	}
	firstQueuedMessage := queuedMessages[0]
	a.messageQueue.Set(call.SessionID, queuedMessages[1:])
	// Reserve a fresh accept for the dequeued prompt before dropping the
	// lock so acceptedRuns > 0 across the handoff into the next
	// iteration. This closes the window between this dequeue and the
	// next turn registering its activeRequests entry: a cancel arriving
	// in that window now records a pending cancel (acceptedRuns > 0) that
	// the next turn's accepted path observes as cancel-on-entry.
	firstQueuedMessage.Accepted = a.BeginAccepted(call.SessionID)
	mu.Unlock()
	if outerOwesRunComplete {
		complete := notify.RunComplete{SessionID: call.SessionID, RunID: call.RunID}
		if currentAssistant != nil {
			complete.MessageID = currentAssistant.ID
			complete.Text = currentAssistant.JoinedText()
		}
		if ctx.Err() != nil {
			complete.Cancelled = true
		}
		a.publishRunComplete(ctx, call, complete)
	}
	// The handoff loops back through Run rather than nesting — the next
	// iteration's frame replaces this one, so a chain of queued turns
	// pins neither the stack nor this turn's step results.
	return result, &firstQueuedMessage, nil
}

// Summarize compacts the session on the user's request with model, which
// must be the model opts were built for, and adopts the checkpoint it writes.
// It returns ErrCompactionBlocked when a PreCompact hook blocks it.
func (a *sessionAgent) Summarize(ctx context.Context, sessionID string, model Model, instructions string, opts fantasy.ProviderOptions, onAuthRefresh func(context.Context, *fantasy.ProviderError) error) error {
	if a.HasPendingWork(sessionID) {
		return ErrSessionBusy
	}
	_, err := a.runSummarize(ctx, model, sessionID, compactTriggerManual, instructions, opts, onAuthRefresh, true)
	return err
}

// SummarizePreview writes a checkpoint without adopting it. The session keeps
// its full history until ConfirmSummarize, so a preview the user rejects or
// abandons costs the row and nothing else.
func (a *sessionAgent) SummarizePreview(ctx context.Context, sessionID string, model Model, instructions string, opts fantasy.ProviderOptions, onAuthRefresh func(context.Context, *fantasy.ProviderError) error) (compaction.Preview, error) {
	if a.HasPendingWork(sessionID) {
		return compaction.Preview{}, ErrSessionBusy
	}
	return a.runSummarize(ctx, model, sessionID, compactTriggerManual, instructions, opts, onAuthRefresh, false)
}

// withoutAnthropicThinking returns a copy of opts with Anthropic thinking off.
// With its signed thinking stripped, a region cut inside a tool loop would end
// on an assistant turn that thinking requires to open with a thinking block.
func withoutAnthropicThinking(opts fantasy.ProviderOptions) fantasy.ProviderOptions {
	o, ok := opts[anthropic.Name].(*anthropic.ProviderOptions)
	if !ok || o == nil || (o.Thinking == nil && o.Effort == nil) {
		return opts
	}
	off := *o
	off.Thinking, off.Effort = nil, nil
	opts = maps.Clone(opts)
	opts[anthropic.Name] = &off
	return opts
}

// runSummarize compacts the session with largeModel, which must be the model
// opts were built for. Unless commit is set, the checkpoint is written but the
// session does not adopt it.
func (a *sessionAgent) runSummarize(ctx context.Context, largeModel Model, sessionID, trigger, instructions string, opts fantasy.ProviderOptions, onAuthRefresh func(context.Context, *fantasy.ProviderError) error, commit bool) (compaction.Preview, error) {
	systemPromptPrefix := largeModel.SystemPromptPrefix

	a.discardPendingPreview(ctx, sessionID)

	currentSession, err := a.sessions.Get(ctx, sessionID)
	if err != nil {
		return compaction.Preview{}, fmt.Errorf("failed to get session: %w", err)
	}
	msgs, err := a.getSessionMessages(ctx, currentSession)
	if err != nil {
		return compaction.Preview{}, err
	}
	if len(msgs) == 0 {
		// Nothing to summarize.
		return compaction.Preview{}, nil
	}

	if pre := a.hooks.Run(ctx, hooks.Event{Name: hooks.EventPreCompact, SessionID: sessionID, Trigger: trigger}); pre.Blocked() {
		return compaction.Preview{}, fmt.Errorf("%w: %s", ErrCompactionBlocked, pre.Reason)
	}

	// Merge the checkpoint already in context instead of summarizing it a
	// second time, and measure the cut against the live transcript ahead of
	// it.
	previousCheckpoint, body := splitCheckpoint(msgs)

	// Plan against what the model actually sees. Pruning has already trimmed
	// stale tool output from every request, so sizing a tail from the unpruned
	// transcript would budget for a session nobody receives. Indices are
	// unaffected: pruning rewrites messages, it never removes them. The whole
	// session is pruned, checkpoint included, as a turn prunes it, so both
	// agree on whether the window is full enough to prune at all.
	contextWindow := int64(largeModel.CatwalkCfg.ContextWindow)
	sessionView, _ := compaction.Prune(msgs, a.prunePolicy(contextWindow))
	view := sessionView[len(msgs)-len(body):]

	// The system prompt and tool definitions occupy the window without
	// appearing in any message, so a tail sized against the raw window is
	// sized against space that is not there.
	overhead := compaction.Overhead(
		currentSession.PromptTokens,
		compaction.Tokens(previousCheckpoint)+compaction.EstimateAll(view),
		contextWindow,
	)
	usable := compaction.UsableWindow(contextWindow, overhead)
	if usable != contextWindow {
		slog.Debug("Sizing the checkpoint from the usable window",
			"session_id", sessionID,
			"context_window", contextWindow,
			"estimated_overhead", overhead,
			"usable_window", usable,
		)
	}
	cut := compaction.Plan(view, a.compactionPolicy(usable))
	region := body
	if cut.Found {
		// Keep the recent turns verbatim. The next model sees them as written
		// instead of as somebody else's description of them, and this request
		// stops re-sending a tail it is about to discard anyway.
		region = body[:cut.Index]
	}
	if len(region) == 0 {
		return compaction.Preview{}, nil
	}
	// The transcript keeps every word the region had, whatever the model is
	// shown below: the checkpoint sends the model there for what pruning hid.
	fullRegion := region
	// A checkpoint wants the full text, because this is the last moment it is
	// in hand. But a region larger than the request can carry is truncated by
	// some servers rather than rejected, which would write a checkpoint that
	// never saw most of what it replaced; when it cannot fit, summarize what
	// the model was actually shown.
	if limit := compaction.RegionLimit(usable); limit > 0 &&
		compaction.EstimateAll(region) > limit {
		slog.Debug("Summarizing the pruned view because the full region will not fit",
			"session_id", sessionID,
			"region_tokens", compaction.EstimateAll(region),
			"limit", limit,
		)
		region = view[:len(region)]
	}

	// Summarize renders through the full notebook machinery with the
	// session's gate state skipped — the call is one-shot, an
	// over-margin render still has to fit, but it must not move the
	// watermark or trip the latch for renders after it.
	aiMsgs, _ := a.preparePrompt(ctx, region, largeModel.CatwalkCfg.Capabilities.Vision, largeModel.CatwalkCfg.Capabilities.Audio, nil, true)
	// Anthropic binds signed thinking to the system prompt and tools it was
	// written under, and this request has its own prompt and no tools, so it
	// rejects the blocks. Only signed thinking goes: providers such as Kimi
	// require plain reasoning on tool-call turns.
	for i := range aiMsgs {
		aiMsgs[i].Content = slices.DeleteFunc(aiMsgs[i].Content, func(part fantasy.MessagePart) bool {
			return part.GetType() == fantasy.ContentTypeReasoning && anthropic.GetReasoningMetadata(part.Options()) != nil
		})
	}
	aiMsgs = slices.DeleteFunc(aiMsgs, func(msg fantasy.Message) bool { return len(msg.Content) == 0 })

	// Compaction is a visible pause, and a failed one is worse than a silent
	// one, so observers are told when it starts and - always, including on
	// cancel and failure - when the session is usable again. Registered
	// before the other defers so the closing event follows the flush.
	a.publishSummarizing(sessionID, currentSession.Title, false, fmt.Sprintf("Compacting \u00b7 %d Messages", len(region)))
	outcome := "Compaction failed"
	defer func() {
		a.publishSummarizing(sessionID, currentSession.Title, true, outcome)
	}()

	defer func() {
		if flushErr := a.messages.FlushAll(ctx); flushErr != nil {
			slog.Error("Failed to flush pending message updates after summarize", "error", flushErr)
		}
	}()

	genCtx, cancel := context.WithCancel(ctx)
	ac := &activeCancel{cancel: cancel}
	a.activeRequests.Set(sessionID, ac)
	defer a.activeRequests.CompareAndDelete(sessionID, ac)
	defer cancel()

	agent := fantasy.NewAgent(
		largeModel.Model,
		fantasy.WithSystemPrompt(promptOrBuiltin(a.prompts, "summary")),
		fantasy.WithUserAgent(userAgent),
	)
	summaryMessage, err := a.messages.Create(ctx, sessionID, message.CreateMessageParams{
		Role:             message.Assistant,
		Model:            largeModel.ModelCfg.Model,
		ModelName:        a.modelDisplayName(largeModel.ModelCfg),
		Provider:         largeModel.ModelCfg.Provider,
		IsSummaryMessage: true,
	})
	if err != nil {
		return compaction.Preview{}, err
	}

	// Move the text this checkpoint is about to replace out of the context
	// window rather than away from it. Best-effort: when it fails the
	// checkpoint simply carries no pointer.
	transcriptPath := ""
	if path, err := compaction.WriteTranscript(
		a.compactionTranscriptDir(), sessionID, summaryMessage.ID, fullRegion,
	); err != nil {
		slog.Warn("Failed to preserve the pre-checkpoint transcript",
			"session_id", sessionID, "error", err)
	} else {
		transcriptPath = path
	}

	// Memory renders before the prompt is built so it can do two jobs at once:
	// guide the summary, and take part of the room the summary would have had.
	// Its budget is what a checkpoint over this region could occupy, so prose
	// and memory share one allocation and carrying both cannot overflow the
	// window either was sized for.
	appendixBase, _ := compaction.CheckpointOutputBudget(
		int64(largeModel.CatwalkCfg.ContextWindow),
		compaction.EstimateAll(region),
		largeModel.CatwalkCfg.DefaultMaxTokens,
	)
	// Memory keeps a small share of the window that is actually usable rather
	// than everything a checkpoint could have held, so it cannot crowd out the
	// verbatim tail; the share is a percentage because the same session moves
	// between models with very different windows.
	appendixBudget := compaction.RenderBudget(compaction.MemoryBudget(usable, appendixBase))
	appendixText, appendixCount := a.renderedCheckpoint(genCtx, sessionID, appendixBudget)

	// The division of labour is fixed: the model narrates the state of the
	// work and compresses what was never observed, memory carries the decisions
	// that must not drift. Neither can do the other's job - a summary cannot
	// recover a rationale that was never recorded, and a render cannot compress
	// what it never saw - so there is no mode to choose between.
	summaryPromptText := buildSummaryPrompt(currentSession.Todos, instructions, previousCheckpoint, transcriptPath, appendixText)

	// The checkpoint request has to fit the window it is summarizing into.
	// Left unset, the provider applies its own default, and a nearly-full
	// session then fails as too long: the one failure compaction exists to
	// prevent. The estimate omits tool definitions, so it runs a little
	// optimistic rather than a little pessimistic.
	checkpointTokens, tight := compaction.CheckpointOutputBudget(
		int64(largeModel.CatwalkCfg.ContextWindow),
		compaction.EstimateAll(region)+
			compaction.Tokens(promptOrBuiltin(a.prompts, "summary"))+
			compaction.Tokens(systemPromptPrefix)+
			compaction.Tokens(summaryPromptText)+
			compaction.Tokens(appendixText),
		largeModel.CatwalkCfg.DefaultMaxTokens,
	)
	if tight {
		slog.Warn("Very little room left for a session checkpoint",
			"session_id", sessionID,
			"context_window", largeModel.CatwalkCfg.ContextWindow,
			"max_output_tokens", checkpointTokens,
		)
	}

	progress := &compactionProgress{
		replaced: len(region),
		goal:     checkpointTokens,
		last:     time.Now().Add(-progressInterval), // the first delta always reports
	}

	resp, err := agent.Stream(genCtx, fantasy.AgentStreamCall{
		Prompt:          summaryPromptText,
		MaxOutputTokens: &checkpointTokens,
		Messages:        aiMsgs,
		Headers:         sessionHeaders(sessionID, largeModel.SessionAffinityHeader),
		ProviderOptions: withoutAnthropicThinking(opts),
		OnAuthRefresh:   onAuthRefresh,
		ModelProvider: func() fantasy.LanguageModel {
			return largeModel.latest()
		},
		PrepareStep: func(callContext context.Context, options fantasy.PrepareStepFunctionOptions) (_ context.Context, prepared fantasy.PrepareStepResult, err error) {
			prepared.Messages = options.Messages
			if systemPromptPrefix != "" {
				prepared.Messages = append([]fantasy.Message{fantasy.NewSystemMessage(systemPromptPrefix)}, prepared.Messages...)
			}
			if err := a.enforceWindowCap(sessionID, prepared.Messages, prepared.Tools, 0); err != nil {
				return callContext, prepared, err
			}
			return callContext, prepared, nil
		},
		OnReasoningDelta: func(id string, text string) error {
			summaryMessage.AppendReasoningContent(id, text)
			if note := progress.advance(0); note != "" {
				a.publishSummarizing(sessionID, currentSession.Title, false, note)
			}
			return a.messages.Update(genCtx, summaryMessage)
		},
		OnReasoningEnd: func(id string, reasoning fantasy.ReasoningContent) error {
			// Handle anthropic signature.
			if anthropicData, ok := reasoning.ProviderMetadata["anthropic"]; ok {
				if signature, ok := anthropicData.(*anthropic.ReasoningOptionMetadata); ok && signature.Signature != "" {
					summaryMessage.AppendReasoningSignature(id, signature.Signature)
				}
			}
			summaryMessage.FinishThinking(id)
			return a.messages.Update(genCtx, summaryMessage)
		},
		OnTextDelta: func(id, text string) error {
			summaryMessage.AppendContent(text)
			if note := progress.advance(len(text)); note != "" {
				a.publishSummarizing(sessionID, currentSession.Title, false, note)
			}
			return a.messages.Update(genCtx, summaryMessage)
		},
	})
	// The summarize call runs its own fantasy agent — its usage never
	// reaches the caller's AgentResult, so the ledger records it here,
	// including whatever partial usage a failed stream returned.
	a.recordUsage(sessionID, resp)
	if err != nil {
		isCancelErr := errors.Is(err, context.Canceled)
		if isCancelErr {
			// User cancelled summarize we need to remove the summary message.
			outcome = "Compaction canceled"
			deleteErr := a.messages.Delete(ctx, summaryMessage.ID)
			return compaction.Preview{}, deleteErr
		}
		// Mark the summary message as finished with an error so the UI
		// stops spinning.
		summaryMessage.AddFinish(message.FinishReasonError, "Summarization Error", err.Error())
		if updateErr := a.messages.Update(ctx, summaryMessage); updateErr != nil {
			return compaction.Preview{}, updateErr
		}
		return compaction.Preview{}, err
	}

	// In the default mode the appendix follows the summary: it is appended
	// after the model finishes so deterministic text can never interleave with
	// streaming deltas, and it rides inside the checkpoint row, which is what
	// makes recorded memory survive every later compaction.
	if appendixText != "" {
		summaryMessage.AppendContent("\n\n" + appendixText)
	}

	// Say what this checkpoint stands in for and where the displaced text
	// went. The footer is generated rather than model-written so the numbers
	// and the path can be trusted.
	summaryMessage.AppendContent("\n\n" + compaction.Info{
		ReplacedMessages: len(region),
		ReplacedTokens:   compaction.EstimateAll(region),
		KeptMessages:     cut.Kept,
		KeptTokens:       cut.KeptTokens,
		TranscriptPath:   transcriptPath,
		Observed:         appendixCount,
	}.Render())

	// A rendered checkpoint never reached a model, so it has no steps to price
	// and no usage to bill. Either way the session's counters are set below
	// from the request the checkpoint produces, and marked estimated.
	var overrideCost *float64
	if resp != nil {
		for _, step := range resp.Steps {
			setPrismModel(&summaryMessage, extractPrismModel(step.ProviderMetadata))
			summaryMessage.PrismHypercreditSavings, summaryMessage.PrismDollarSavings = extractPrismSavings(step.ProviderMetadata)
			stepCost := a.openrouterCost(step.ProviderMetadata)
			if stepCost != nil {
				newCost := *stepCost
				if overrideCost != nil {
					newCost += *overrideCost
				}
				overrideCost = &newCost
			}
		}
		if hyperCost := a.hyperStepsCost(largeModel, resp.Steps); hyperCost != nil {
			overrideCost = hyperCost
		}

		// A compaction summary that stopped short is the record the session
		// goes on reading from, so record and log why it is incomplete
		// rather than filing it under a clean end_turn. Unknown finishes
		// (providers that never report one) keep the historical end_turn.
		finishReason, finishMessage, finishDetails := turnFinish(largeModel, sessionID, resp.Response.FinishReason)
		if finishReason == message.FinishReasonUnknown {
			finishReason = message.FinishReasonEndTurn
		}
		summaryMessage.AddFinish(finishReason, finishMessage, finishDetails)
	} else {
		summaryMessage.AddFinish(message.FinishReasonEndTurn, "", "")
	}
	err = a.messages.Update(genCtx, summaryMessage)
	if err != nil {
		return compaction.Preview{}, err
	}

	if resp != nil {
		a.updateSessionUsage(largeModel, &currentSession, resp.TotalUsage, overrideCost, false)
	}
	preview := compaction.Preview{
		CheckpointID: summaryMessage.ID,
		Text:         summaryMessage.Content().Text,
		Replaced:     len(region),
		Kept:         cut.Kept,
	}
	if a.ledger != nil && appendixText != "" {
		preview.DecayBudget = appendixBudget
	}
	if cut.Found {
		preview.CutID = cut.MessageID
		// The next request sends this checkpoint plus the turns the cut kept,
		// so count both. Zeroing the prompt counter used to advertise an empty
		// context, which let a session be compacted again before it had done
		// any work.
		preview.PromptTokens = compaction.Tokens(summaryMessage.Content().Text) +
			cut.KeptTokens + overhead
	}

	// A preview stops here. The row is staged for display and tracked so it
	// is removed if the user abandons the preview; hooks, memory decay, and
	// telemetry wait for acceptance.
	if !commit {
		a.pendingPreviews.Set(sessionID, summaryMessage.ID)
		outcome = fmt.Sprintf("Previewed a checkpoint over %d messages", len(region))
		return preview, nil
	}

	applyCheckpointCounters(&currentSession, preview)
	_, err = a.sessions.Save(genCtx, currentSession)
	if err != nil {
		return compaction.Preview{}, err
	}
	a.hooks.Run(ctx, hooks.Event{Name: hooks.EventPostCompact, SessionID: sessionID, Trigger: trigger})

	// Compaction breaks the gate's append-only premise — the latch
	// and its anchors describe pre-compact history, so they reset
	// and the next render re-engages only if still over margin.
	a.clearPressureState(sessionID)

	outcome = fmt.Sprintf("Compacted %d messages, kept %d verbatim", len(region), cut.Kept)
	a.eventSessionCompacted(sessionID, len(region), cut.Kept)

	// Memory decays when a checkpoint lands rather than on every turn: this is
	// the moment that knows the window, and previewing must never mutate what
	// a later checkpoint would be built from.
	a.decayMemory(genCtx, sessionID, preview.CheckpointID, preview.DecayBudget)

	// Release the active request before processing queued messages so that
	// Run() does not see the session as busy.
	a.activeRequests.Del(sessionID)
	cancel()

	// Process any messages that were queued while summarizing — under
	// the per-session dispatch mutex, mirroring runTurn's dequeue tail:
	// a concurrent enqueue or Cancel must not interleave with the pop,
	// and calls covered by a pending cancel drop instead of running.
	mu := a.sessionMu(sessionID)
	mu.Lock()
	queuedMessages, _ := a.messageQueue.Get(sessionID)
	if mark, ok := a.cancelMark.Get(sessionID); ok && mark > 0 && len(queuedMessages) > 0 {
		var kept, drops []SessionAgentCall
		for _, q := range queuedMessages {
			if q.acceptSeq == 0 || q.acceptSeq <= mark {
				if q.RunID != "" {
					drops = append(drops, q)
				}
				continue
			}
			kept = append(kept, q)
		}
		queuedMessages = kept
		a.messageQueue.Set(sessionID, kept)
		a.settleDroppedCalls(drops)
	}
	if len(queuedMessages) == 0 {
		a.messageQueue.Del(sessionID)
		a.acceptedMu.Lock()
		inFlight, _ := a.acceptedRuns.Get(sessionID)
		a.acceptedMu.Unlock()
		if inFlight == 0 {
			a.cancelMark.Del(sessionID)
		}
		mu.Unlock()
		return compaction.Preview{}, nil
	}
	firstQueuedMessage := queuedMessages[0]
	a.messageQueue.Set(sessionID, queuedMessages[1:])
	// The accept reservation spans the dequeue -> re-register gap
	// so the handoff never reads as idle — the same coverage
	// runTurn gives its queued prompts.
	firstQueuedMessage.Accepted = a.BeginAccepted(sessionID)
	mu.Unlock()
	_, qErr := a.Run(ctx, firstQueuedMessage)
	return compaction.Preview{}, qErr
}

// applyCheckpointCounters writes the session counters a checkpoint implies.
// Both commit paths go through it so the adopted figure cannot disagree with
// the one the preview showed.
//
// The prompt counter is the size of the request the session is about to make:
// the checkpoint, the turns the cut kept, and the measured overhead. The
// completion counter is then zero by necessity rather than neglect — the
// checkpoint is the session's last message and already sits inside that prompt.
// The summarizer's own output used to be recorded here as well, and because
// every readout (the header percentage, the sidebar context line, `crush
// session`) adds the two counters together, a compaction that freed most of the
// window appeared to free almost none of it until the next provider report
// overwrote the pair.
//
// Usage is flagged estimated because the figure describes a request that has not
// been made, whatever the summarizer's provider reported about its own call.
// The undo path already re-estimates the same way and marks it.
func applyCheckpointCounters(current *session.Session, preview compaction.Preview) {
	if current.SummaryMessageID != preview.CheckpointID {
		current.PrevSummaryMessageID = current.SummaryMessageID
		current.PrevSummaryCutMessageID = current.SummaryCutMessageID
	}
	current.SummaryMessageID = preview.CheckpointID
	current.SummaryCutMessageID = preview.CutID
	current.PromptTokens = preview.PromptTokens
	current.CompletionTokens = 0
	current.EstimatedUsage = true
}

func (a *sessionAgent) decayMemory(ctx context.Context, sessionID, checkpointID string, budget compaction.RenderBudget) {
	if a.ledger == nil || budget <= 0 {
		return
	}
	if retired, err := a.ledger.Decay(ctx, sessionID, checkpointID, budget); err != nil {
		slog.Warn("Memory decay failed", "session_id", sessionID, "error", err)
	} else if retired > 0 {
		slog.Debug("Memory decayed", "session_id", sessionID, "entries", retired)
	}
}

func (a *sessionAgent) clearPendingPreview(sessionID, checkpointID string) {
	if a.pendingPreviews == nil {
		return
	}
	if cur, ok := a.pendingPreviews.Get(sessionID); ok && cur == checkpointID {
		a.pendingPreviews.Del(sessionID)
	}
}

func (a *sessionAgent) discardPendingPreview(ctx context.Context, sessionID string) {
	if a.pendingPreviews == nil {
		return
	}
	checkpointID, ok := a.pendingPreviews.Take(sessionID)
	if !ok || checkpointID == "" {
		return
	}
	if err := a.messages.Delete(ctx, checkpointID); err != nil {
		slog.Debug("Failed to clean up abandoned preview checkpoint", "session_id", sessionID, "checkpoint_id", checkpointID, "error", err)
	}
}

// ConfirmSummarize adopts a previewed checkpoint, which is the moment the
// session's older turns stop being sent.
func (a *sessionAgent) ConfirmSummarize(ctx context.Context, sessionID string, preview compaction.Preview) error {
	if preview.CheckpointID == "" {
		return errors.New("nothing to accept")
	}
	currentSession, err := a.sessions.Get(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("failed to get session: %w", err)
	}
	if _, err := a.messages.Get(ctx, preview.CheckpointID); err != nil {
		return fmt.Errorf("the previewed checkpoint is gone: %w", err)
	}

	applyCheckpointCounters(&currentSession, preview)
	if _, err := a.sessions.Save(ctx, currentSession); err != nil {
		return fmt.Errorf("failed to save session: %w", err)
	}
	a.clearPendingPreview(sessionID, preview.CheckpointID)

	a.hooks.Run(ctx, hooks.Event{Name: hooks.EventPostCompact, SessionID: sessionID, Trigger: compactTriggerManual})
	a.eventSessionCompacted(sessionID, preview.Replaced, preview.Kept)
	a.decayMemory(ctx, sessionID, preview.CheckpointID, preview.DecayBudget)
	slog.Info("Adopted a previewed checkpoint", "session_id", sessionID,
		"replaced", preview.Replaced, "kept", preview.Kept)
	return nil
}

// DiscardSummarize throws away a previewed checkpoint. It refuses a checkpoint
// the session already points at, since deleting that would silently send the
// whole raw history again.
func (a *sessionAgent) DiscardSummarize(ctx context.Context, sessionID, checkpointID string) error {
	if checkpointID == "" {
		return errors.New("nothing to discard")
	}
	currentSession, err := a.sessions.Get(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("failed to get session: %w", err)
	}
	if checkpointID == currentSession.SummaryMessageID || checkpointID == currentSession.PrevSummaryMessageID {
		return errors.New("the checkpoint is already in use and cannot be discarded")
	}
	a.clearPendingPreview(sessionID, checkpointID)
	if err := a.messages.Delete(ctx, checkpointID); err != nil {
		return fmt.Errorf("failed to discard the previewed checkpoint: %w", err)
	}
	return nil
}

func (a *sessionAgent) getCacheControlOptions() fantasy.ProviderOptions {
	if t, _ := strconv.ParseBool(os.Getenv("CRUSH_DISABLE_ANTHROPIC_CACHE")); t {
		return fantasy.ProviderOptions{}
	}
	return fantasy.ProviderOptions{
		anthropic.Name: &anthropic.ProviderCacheControlOptions{
			CacheControl: anthropic.CacheControl{Type: "ephemeral"},
		},
		bedrock.Name: &anthropic.ProviderCacheControlOptions{
			CacheControl: anthropic.CacheControl{Type: "ephemeral"},
		},
		vercel.Name: &anthropic.ProviderCacheControlOptions{
			CacheControl: anthropic.CacheControl{Type: "ephemeral"},
		},
	}
}

// markLastToolForCache puts the cache marker on the last tool of a
// request-local copy. The tool objects are shared across sessions and
// steps, so setting it on them would leave stale markers behind once the
// last tool changes, pushing requests past Anthropic's 4-marker limit.
func markLastToolForCache(tools []fantasy.AgentTool, opts fantasy.ProviderOptions) []fantasy.AgentTool {
	if len(tools) == 0 {
		return tools
	}
	marked := slices.Clone(tools)
	marked[len(marked)-1] = &cacheMarkedTool{AgentTool: tools[len(tools)-1], opts: opts}
	return marked
}

type cacheMarkedTool struct {
	fantasy.AgentTool
	opts fantasy.ProviderOptions
}

func (t *cacheMarkedTool) ProviderOptions() fantasy.ProviderOptions {
	return t.opts
}

func (t *cacheMarkedTool) SetProviderOptions(opts fantasy.ProviderOptions) {
	t.opts = opts
}

// sessionHeaders returns the HTTP headers we use for cache affinity on
// every LLM request for a given session: x-session-id and
// x-session-affinity always, plus the provider's session_affinity_header
// when it names one, so a gateway that routes on its own header (LiteLLM,
// OpenCode) pins the session too.
//
// We use the session hash instead of the raw UUID so the header value is
// deterministic and opaque. Every header carries the same hash.
func sessionHeaders(sessionID string, affinityHeaders ...string) map[string]string {
	hash := session.HashID(sessionID)
	headers := map[string]string{
		"x-session-id":       hash,
		"x-session-affinity": hash,
	}
	for _, header := range affinityHeaders {
		if header == "" {
			continue
		}
		duplicate := false
		for existing := range headers {
			if strings.EqualFold(existing, header) {
				duplicate = true
				break
			}
		}
		if !duplicate {
			headers[header] = hash
		}
	}
	return headers
}

// hideAttachmentSecrets returns attachments with the secrets in the text
// ones hidden, leaving the caller's slice alone.
func hideAttachmentSecrets(ctx context.Context, attachments []message.Attachment) []message.Attachment {
	out := slices.Clone(attachments)
	for i, a := range out {
		if a.IsText() {
			out[i].Content = []byte(redact.Secrets(ctx, string(a.Content)))
		}
	}
	return out
}

func (a *sessionAgent) createUserMessage(ctx context.Context, call SessionAgentCall, modelContext string) (message.Message, error) {
	if call.Report != nil {
		return a.messages.Create(ctx, call.SessionID, message.CreateMessageParams{
			Role:  message.User,
			Parts: []message.ContentPart{*call.Report},
		})
	}
	parts := []message.ContentPart{message.TextContent{Text: call.modelPrompt(), Hidden: call.HiddenUserMessage, Context: modelContext}}
	var attachmentParts []message.ContentPart
	for _, attachment := range call.Attachments {
		attachmentParts = append(attachmentParts, message.BinaryContent{Path: attachment.FilePath, MIMEType: attachment.MimeType, Data: attachment.Content})
	}
	parts = append(parts, attachmentParts...)
	msg, err := a.messages.Create(ctx, call.SessionID, message.CreateMessageParams{
		Role:  message.User,
		Parts: parts,
	})
	if err != nil {
		return message.Message{}, fmt.Errorf("failed to create user message: %w", err)
	}
	return msg, nil
}

// skipPressureGate marks a one-shot render outside a run's render
// lifecycle — Summarize is the only such caller. It keeps the render
// machinery on (an over-margin summarize call still has to fit) but
// never consults or writes the session's gate state, so a /compact
// can't move the watermark or trip the latch for renders after it.
// Run-path callers always pass false — including verbatim mode, whose
// nil collapse must NOT skip the gate: the gate covers boundary and
// prefix churn in every mode, not just collapse.

// todoReminder returns the system reminder that nudges the main agent
// toward the todos tool. It is nil once the session has todos, since the
// reminder would then be false, and for sub-agents, which have no list.
func (a *sessionAgent) todoReminder(todos []session.PlanItem) []fantasy.Message {
	if a.isSubAgent || len(todos) > 0 {
		return nil
	}
	return []fantasy.Message{fantasy.NewUserMessage(
		fmt.Sprintf(
			"<system_reminder>%s</system_reminder>",
			`This is a reminder that your todo list is currently empty. DO NOT mention this to the user explicitly because they are already aware.
If you are working on tasks that would benefit from a todo list please use the "todos" tool to create one.
If not, please feel free to ignore. Again do not mention this message to the user.`,
		),
	)}
}

func (a *sessionAgent) preparePrompt(ctx context.Context, msgs []message.Message, supportsImages, supportsAudio bool, collapse *turnCollapse, skipPressureGate bool, attachments ...message.Attachment) ([]fantasy.Message, []fantasy.FilePart) {
	var history []fantasy.Message

	// When notebook is enabled, split messages into notebook (closed
	// segments with committed coverage) and raw (the open segment plus
	// trailing closed segments within the token budget). The notebook
	// entries are injected as a system message before the raw history.
	// detectSegments runs here so the same pass serves the Run-start
	// build and the per-step rebuild in PrepareStep — one boundary
	// implementation, two call sites.
	notebookEnabled := a.notebookEnabled && a.notebook != nil

	// Turn collapse and superseded stubs only render recall pointers —
	// gate them on the live tool set, not just the build-time flags, so
	// a runtime disabled_tools: [recall] can't leave dead pointers.
	// Caveat: the model sees the run-start tool snapshot (agentTools in
	// Run), while this reads the mutable set — a mid-run palette swap
	// diverges for the rest of the run. Removal fails safe (verbatim);
	// addition can emit pointers to a not-yet-offered tool until the
	// next run, matching the breadcrumb's live gate.
	recallLive := a.hasTool(notebooktool.RecallToolName)

	var rawMsgs []message.Message
	boundary := 0
	// prefixFailed marks an engaged render whose notebook prefix
	// could not be built — the boundary rolled back to verbatim, so
	// turn collapse must not fire on the covered span either.
	prefixFailed := false
	// rawStart is the msgs index rawMsgs[0] came from — the coverage
	// boundary or a later summary floor. collapsedTurn needs it to
	// keep its absolute turn lookup aligned.
	rawStart := 0
	if notebookEnabled {
		budget := a.rawTokenBudget
		if budget <= 0 {
			budget = notebook.DefaultRawTokenBudget
		}
		sessionID := sessionIDFromMessages(msgs)
		// Coverage accrual runs in every regime — detection is the
		// generation driver, and boundary eviction itself requires
		// processed segments (an unprocessed one pulls the boundary
		// back), so a gate that skipped detection would find nothing
		// to activate when pressure arrived.
		segs, processed := a.detectSegments(ctx, sessionID, msgs)
		// The pressure gate covers only the render path. With the
		// flag off the machinery runs unconditionally — the pre-gate
		// behavior — and with no measured headroom to prove (unknown
		// window, no usage yet) it stays on: deactivating a safety
		// mechanism needs positive evidence of comfort. One-shot
		// renders skip the gate outright (see the signature comment):
		// machinery on, session state untouched.
		engaged := skipPressureGate || !a.pressureGate || a.pressureEngaged(sessionID, msgs)
		// Count before this render refreshes the injected-file set —
		// the join target is the files the LAST render injected. Runs
		// in both regimes: the disengaged branch's seeds can inject
		// too.
		a.countNotebookReViews(sessionID, msgs)
		if engaged {
			boundary = findSegmentBoundaryByTokenBudget(msgs, budget, segs, processed)
		}
		// Resolve the collapsible-turn set on this pipeline's
		// first render holding coverage, then freeze it: a
		// mid-run coverage commit must not flip a turn from raw
		// to stub mid-window. The len guard keeps a
		// pressure-before-coverage render from freezing an
		// empty set — collapse would otherwise stay locked
		// out for the run no matter what later commits.
		// Summarize mode's render payload freezes with it —
		// same rule for mid-run entry commits, and one entry
		// query per run rather than per render. The fold arm
		// (#445) widens the gate past engaged — its savings are
		// steady-state, not overflow insurance — and quantizes
		// the frontier to whole foldChunkTurns chunks so the
		// folded prefix stays byte-stable between frontier
		// moves; a per-turn frontier is the masking variant
		// whose cache hit ReFold measured collapsing.
		if collapse != nil && collapse.Set == nil && (engaged || a.foldTurns) {
			frontier := collapse.Before
			if a.foldTurns {
				frontier = foldFrontier(frontier)
			}
			if covered := coveredPriorTurns(segs, processed, frontier); len(covered) > 0 {
				collapse.Set = covered
				if a.priorTurns == priorTurnsSummarize {
					// minTurn is the turn AT the boundary —
					// turns fully below the raw-window floor
					// never emit a summary, so their entries
					// are not worth joining. messageTurns
					// numbering, not a raw user-message
					// count: a straddled turn keeps its
					// entries.
					var minTurn int64
					if mts := messageTurns(msgs); len(mts) > 0 {
						if boundary < len(mts) {
							minTurn = mts[boundary]
						} else {
							minTurn = mts[len(mts)-1] + 1
						}
					}
					var ok bool
					collapse.summaries, ok = a.turnSummaries(ctx, sessionID, collapse.Set, minTurn)
					if !ok && a.stubStats != nil {
						// A failed fetch renders verbatim —
						// mark it so a control-shaped prompt
						// can't pass as a summarize sample in
						// telemetry.
						a.stubStats.Update(sessionID, func(s *stubStats) { s.SummaryFetchFailed = true })
					}
				}
			}
		}
		// The segment-grain fold (#509) recomputes EVERY render —
		// segments close and cover mid-run, so freezing a Set like
		// the turn path would freeze the just-seeded first chunk.
		// Frontier quantization is what preserves prefix stability:
		// the set only moves in foldChunkTurns-sized steps.
		// Summarize mode is turn-grained by construction — a
		// segment has no summary shape, so it stays out of the
		// fold.
		if collapse != nil && a.foldSegments && a.priorTurns != priorTurnsSummarize {
			collapse.segs = segs
			collapse.SegSet = coveredFoldSegments(segs, processed, collapse.Before)
		}
		if engaged {
			prefix, perr := a.notebookPrefix(ctx, sessionID, msgs, boundary, boundarySegmentKey(segs, boundary), segs, collapse)
			history = append(history, prefix...)
			if perr != nil {
				// The prefix is the only render of the covered
				// span — with no replacement, evicting at the
				// boundary would drop that history from the
				// prompt entirely. Both failure shapes land here:
				// the read error and the empty render (processed
				// segments with no entries to stand in for them).
				// Roll back to a verbatim tail and skip stub
				// bookkeeping: nothing was evicted, nothing should
				// promote.
				boundary = 0
				prefixFailed = true
				if a.stubStats != nil {
					a.stubStats.Update(sessionID, func(s *stubStats) { s.PrefixFetchFailed = true })
				}
			}
			if perr == nil && sessionID != "" {
				if last, ok := a.stubBoundary.Get(sessionID); !ok || last != boundary {
					moved := ok
					persisted := true
					if a.stubSuperseded && recallLive {
						// Boundary moves already invalidate the
						// prompt-cache prefix, so pending
						// superseded flags promote to stubs only
						// here — never mid-window. Without
						// recall the stubs can't render anyway,
						// so promotion waits rather than
						// persisting marks and stats the model
						// never sees.
						promoteCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
						persisted = a.promoteSupersededStubs(promoteCtx, msgs, boundary, segs)
						cancel()
					}
					// Only record the boundary when persistence
					// succeeded; otherwise the next render
					// would flip back to verbatim and promotion
					// would never retry.
					if persisted {
						a.stubBoundary.Set(sessionID, boundary)
						if moved {
							a.noteBoundaryAdvance(sessionID)
						}
					}
				}
			}
		} else {
			// Below the margin the render is verbatim — but the
			// prefix path still runs at boundary 0 for the two
			// non-pressure cases it serves: hydration seeds
			// (session seeding) and auto-inject (the user named
			// a file with committed entries).
			prefix, _ := a.notebookPrefix(ctx, sessionID, msgs, 0, segmentKey{}, segs, collapse)
			history = append(history, prefix...)
		}
		rawStart = boundary
		if summaryIdx := lastSummaryIndex(msgs); summaryIdx > rawStart {
			// A stored summary is a hard render floor: /summarize
			// must actually shrink the render. The list stays
			// absolute for indexing — only the rendered tail
			// moves. Once coverage passes the summary the
			// machinery owns the span and the floor goes quiet.
			rawStart = summaryIdx
		}
		rawMsgs = msgs[rawStart:]
		if len(rawMsgs) > 0 && rawMsgs[0].IsSummaryMessage {
			// Providers need a user-role head on the rendered
			// tail — the same flip the non-notebook summary
			// path applies. Clone so the stored role survives.
			rawMsgs = slices.Clone(rawMsgs)
			rawMsgs[0].Role = message.User
		}
	} else {
		rawMsgs = msgs
	}

	// Per-message turn numbers are absolute over the full stored list —
	// rawMsgs can begin mid-turn, so numbering the slice would mislabel
	// turns against the registry.
	var turns []int64
	var segOrd []int
	// Stub/digest renders print recall pointers, so they collapse only
	// when recall is live; summarize renders the entries themselves
	// and needs no recall tool. The two fold grains gate
	// independently: a single-turn run carries a nil-or-empty Set
	// but a live SegSet (#509) — the grains are disjoint by
	// construction (Set covers prior turns, SegSet the open one).
	setLive := collapse != nil && len(collapse.Set) > 0 && !prefixFailed && (recallLive || a.priorTurns == priorTurnsSummarize)
	segLive := collapse != nil && len(collapse.SegSet) > 0 && !prefixFailed && recallLive
	if collapse != nil && (setLive || segLive) {
		turns = messageTurns(msgs)
	}
	if segLive {
		segOrd = segmentOrdinals(collapse.segs, len(msgs))
	}
	collapsedAt := func(i int) (turn, seg int64, ok bool) {
		mi := rawStart + i
		if segOrd != nil {
			// segmentOrdinals aliases uncovered indexes to 0 —
			// the span check is the containment answer.
			if si := segOrd[mi]; si < len(collapse.segs) {
				if s := collapse.segs[si]; s.start <= mi && mi < s.end && collapse.SegSet[s.key()] {
					return s.turn, s.number, true
				}
			}
		}
		if turns == nil {
			return 0, -1, false
		}
		t := turns[mi]
		if a.priorTurns == priorTurnsSummarize {
			// The entry-joined set is the render gate — a covered turn
			// with no entries stays verbatim rather than collapsing to
			// an empty summary.
			_, ok := collapse.summaries[t]
			return t, -1, ok
		}
		return t, -1, collapse.Set[t]
	}

	// Collect all tool call IDs present in assistant messages, then index
	// every tool result by its call ID. Tool results are re-emitted right
	// after the assistant message that requested them instead of at their
	// stored position: messages can be written to a session concurrently
	// (e.g. resuming while a tool is still running), which interleaves
	// user messages between a tool call and its result. LLM APIs require
	// every tool call to be followed by its results before any other
	// message, and strict-adjacency providers (e.g. Kimi, DeepSeek) reject
	// the request otherwise, permanently locking the session.
	//
	// Both maps cover only rawMsgs: pre-boundary messages never render,
	// and a turn boundary cannot split a call from its result. Repeated
	// call IDs are renamed here so the maps key the IDs that render.
	rawMsgs = uniqueToolCallIDs(rawMsgs)
	callNames := make(map[string]string)
	exemptCalls := make(map[string]bool)
	// callDropped marks the calls this render drops. Summarize mode
	// may drop a result only when its call drops with it — a result
	// can land in a collapsed turn while its call sits in a verbatim
	// one (a user message can interleave between call and result on
	// resume), and dropping it there would strand a tool_use that
	// providers hard-reject on every remaining render.
	var callDropped map[string]bool
	if a.priorTurns == priorTurnsSummarize {
		callDropped = make(map[string]bool)
	}
	for i, m := range rawMsgs {
		if m.Role != message.Assistant {
			continue
		}
		for _, tc := range m.ToolCalls() {
			callNames[tc.ID] = tc.Name
			exemptCalls[tc.ID] = callIsExempt(tc)
			if callDropped != nil {
				_, _, collapsing := collapsedAt(i)
				callDropped[tc.ID] = collapsing && tc.Name != tools.QuestionToolName
			}
		}
	}
	var stubs stubReport
	var collapsedResults int
	collapsedEvents := make(map[int64]int)
	collapsedSegs := make(map[segmentKey]int)
	toolResultsByCall := make(map[string]fantasy.ToolResultPart)
	for i, m := range rawMsgs {
		if m.Role != message.Tool {
			continue
		}
		if turn, seg, yes := collapsedAt(i); yes {
			// Turn collapse is evaluated before other stub kinds —
			// inside a collapsed turn they are irrelevant. Summarize
			// drops non-question results outright — their calls leave
			// the prompt too, so nothing dangles. A segment-grain
			// fold has no digest or summary shape — its stub label
			// names the segment under the stub contract.
			var n int
			if a.priorTurns == priorTurnsSummarize {
				m, n = summarizeToolMessageForTurn(m, callNames, callDropped)
			} else {
				mode := a.priorTurns
				if seg >= 0 {
					mode = priorTurnsStub
				}
				m, n = collapseToolMessageForTurn(m, foldLabel(turn, seg), mode, exemptCalls, callNames)
				if n > 0 && seg >= 0 {
					collapsedSegs[segmentKey{turn: turn, segment: seg}] += n
				}
			}
			collapsedResults += n
		} else if a.stubSuperseded && recallLive {
			// Substitute stubs before indexing so the emitted result
			// parts carry the stub text, not the stored original.
			var count int
			var saved int64
			m, count, saved = applySupersededStubs(m)
			stubs.results += count
			stubs.savedBytes += saved
		}
		for _, aiMsg := range m.ToAIMessage() {
			for _, part := range aiMsg.Content {
				tr, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part)
				if !ok {
					// Tool-role ToAIMessage only emits ToolResultParts today;
					// log so unexpected parts do not vanish silently.
					slog.Warn(
						"Dropping unexpected non-tool-result part from tool message",
						"part_type", fmt.Sprintf("%T", part),
					)
					continue
				}
				if _, known := callNames[tr.ToolCallID]; !known {
					slog.Warn(
						"Dropping orphaned tool result with no matching tool call",
						"tool_call_id", tr.ToolCallID,
					)
					continue
				}
				// One result per call: a real result beats an error, since the
				// usual duplicate is a premature "interrupted" then the output.
				if kept, seen := toolResultsByCall[tr.ToolCallID]; seen {
					_, keptIsError := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentError](kept.Output)
					slog.Warn("Dropping duplicate tool result", "session_id", m.SessionID,
						"tool_call_id", tr.ToolCallID, "kept_later", keptIsError)
					if !keptIsError {
						continue
					}
				}
				toolResultsByCall[tr.ToolCallID] = tr
			}
		}
	}

	summarized := make(map[int64]bool)
	for i, m := range rawMsgs {
		if turn, seg, yes := collapsedAt(i); yes {
			if a.priorTurns == priorTurnsSummarize && m.Role != message.User && !summarized[turn] {
				// The summary stands where the turn's executable span
				// began — the first rendered message of a collapsed
				// turn, which can be mid-turn when the boundary
				// straddles it. User prompts render verbatim ahead of
				// it. Emitting counts the turn as collapsed even when
				// nothing dropped.
				summarized[turn] = true
				history = append(history, fantasy.Message{
					Role:    fantasy.MessageRoleAssistant,
					Content: []fantasy.MessagePart{fantasy.TextPart{Text: collapse.summaries[turn]}},
				})
				collapsedEvents[turn] += 0
			}
			if m.Role == message.Assistant {
				// Reasoning strips to presence with the turn and
				// calls leave under summarize (stub mutates their
				// inputs); the emptiness checks below must see the
				// stripped copy.
				var n int
				if a.priorTurns == priorTurnsSummarize {
					m, n = summarizeAssistantForTurn(m)
					collapsedEvents[turn] += n
				} else {
					// Segment folds carry stub labels — a
					// segment has no digest shape to point at.
					mode := a.priorTurns
					if seg >= 0 {
						mode = priorTurnsStub
					}
					m, n = collapseAssistantForTurn(m, foldLabel(turn, seg), mode)
					// A covered span whose calls are all exempt renders
					// verbatim — it must not count as collapsed.
					if n > 0 {
						if seg >= 0 {
							collapsedSegs[segmentKey{turn: turn, segment: seg}] += n
						} else {
							collapsedEvents[turn] += n
						}
					}
				}
			}
		}
		if len(m.Parts) == 0 {
			continue
		}
		// Assistant message without content or tool calls (cancelled before it returned anything).
		if m.Role == message.Assistant && len(m.ToolCalls()) == 0 && m.Content().Text == "" && m.ReasoningContent().String() == "" {
			continue
		}
		// Tool results are emitted right after their assistant message.
		if m.Role == message.Tool {
			continue
		}
		aiMsgs := m.ToAIMessage()
		if !supportsImages {
			for i := range aiMsgs {
				if aiMsgs[i].Role == fantasy.MessageRoleUser {
					aiMsgs[i].Content = filterFileParts(aiMsgs[i].Content)
				}
			}
		}
		history = append(history, aiMsgs...)

		if m.Role == message.Assistant && len(m.ToolCalls()) > 0 {
			history = append(history, toolResultsForCalls(m, toolResultsByCall))
		}
	}

	var files []fantasy.FilePart
	for _, attachment := range attachments {
		if attachment.IsText() {
			continue
		}
		if attachment.IsAudio() {
			if !supportsAudio {
				continue
			}
		} else if !supportsImages {
			continue
		}
		files = append(files, fantasy.FilePart{
			Filename:  attachment.FileName,
			Data:      attachment.Content,
			MediaType: attachment.MimeType,
		})
	}

	if stubs.results > 0 {
		slog.Debug("Tool result stubs in prompt",
			"session_id", sessionIDFromMessages(msgs),
			"stubbed_results", stubs.results,
			"stubbed_saved_bytes", stubs.savedBytes,
		)
	}
	if (len(collapsedEvents) > 0 || len(collapsedSegs) > 0) && collapse != nil {
		sessionID := sessionIDFromMessages(msgs)
		a.recordCollapsedTurns(ctx, sessionID, collapsedEvents)
		a.recordCollapsedSegments(sessionID, collapsedSegs)
		slog.Debug("Prior-turn tool pairs collapsed in prompt",
			"session_id", sessionID,
			"collapsed_turns", len(collapsedEvents),
			"collapsed_segments", len(collapsedSegs),
			"collapsed_results", collapsedResults,
		)
	}

	return history, files
}

// notebookRelevanceRefs gathers "file:basename" refs from the latest
// user message in the raw window and from the session's active
// (pending/in-progress) todos. If the session lookup fails, the user
// message alone is used.
func notebookRelevanceRefs(ctx context.Context, sessions session.Service, sessionID string, rawMsgs []message.Message) []string {
	var refs []string
	seen := map[string]bool{}
	add := func(text string) {
		for _, ref := range extractExplicitFilePaths(text) {
			if !seen[ref] {
				seen[ref] = true
				refs = append(refs, ref)
			}
		}
	}
	for i := len(rawMsgs) - 1; i >= 0; i-- {
		if isRealUserMsg(rawMsgs[i]) {
			add(rawMsgs[i].Content().Text)
			break
		}
	}
	if sess, err := sessions.Get(ctx, sessionID); err == nil {
		for _, todo := range sess.Todos {
			if todo.Status == session.PlanItemPending || todo.Status == session.PlanItemInProgress {
				add(todo.Content)
			}
		}
	}
	return refs
}

// fullPathRegex matches file paths with at least one separator.
// Does NOT match bare filenames like "auth.go" — too many false positives.
var fullPathRegex = regexp.MustCompile(`(?:^|\s)((?:\./)?(?:[a-zA-Z0-9_-]+/)+[a-zA-Z0-9_][a-zA-Z0-9_.-]*)`)

// extractExplicitFilePaths finds file paths in the user's message
// and returns them as "file:" refs for notebook lookup — the path as
// written (unambiguous under the working dir) plus its basename, which
// still matches entries that carry basename-only tags. Trailing
// punctuation (e.g., periods, commas) is stripped so
// "internal/auth.go." produces "file:internal/auth.go" and
// "file:auth.go".
func extractExplicitFilePaths(msg string) []string {
	var refs []string
	matches := fullPathRegex.FindAllStringSubmatch(msg, -1)
	seen := make(map[string]bool)
	for _, m := range matches {
		path := strings.TrimPrefix(m[1], "./")
		path = strings.TrimRight(path, ".,;:")
		basename := path
		if idx := strings.LastIndex(path, "/"); idx >= 0 {
			basename = path[idx+1:]
		}
		if basename == "" {
			continue
		}
		for _, ref := range []string{"file:" + path, "file:" + basename} {
			if !seen[ref] {
				seen[ref] = true
				refs = append(refs, ref)
			}
		}
	}
	return refs
}

// maybeAutoInject searches the notebook for entries matching file
// paths mentioned in the latest user message. If any compressed
// entries are found, it returns a system message with their full
// text so the model has the original detail without needing to call
// recall. Returns nil if no entries are found or auto-inject is off.
// injectedFiles, when non-nil, collects the file: basenames this call
// injected so re-view counting sees them as covered. digested holds
// the turns whose granularity:turn digest rendered in this prefix —
// their same-turn non-checkpoint candidates drop here too so a
// digested turn's entries never double into the prompt.
func (a *sessionAgent) maybeAutoInject(ctx context.Context, msgs []message.Message, sessionID string, bKey segmentKey, injectedFiles map[string]bool, digested map[int64]bool) *fantasy.Message {
	if a.notebook == nil || len(msgs) == 0 {
		return nil
	}
	// Find the latest user message text.
	var userText string
	for i := len(msgs) - 1; i >= 0; i-- {
		if isRealUserMsg(msgs[i]) {
			userText = msgs[i].Content().Text
			break
		}
	}
	if userText == "" {
		return nil
	}
	refs := extractExplicitFilePaths(userText)
	if len(refs) == 0 {
		return nil
	}

	// Gather all entries matching the refs, deduplicated. Candidates
	// from a digest-rendered turn drop first — the digest stands in
	// for them — then superseded reads drop: injecting a stale
	// pre-edit snapshot would reintroduce the phantom-state hazard
	// stubbing exists to remove. The superseding edit must be in the
	// set for the check to see it, so compression/coverage filters
	// apply only afterwards.
	seen := make(map[string]bool)
	var tagged []notebook.Entry
	for _, tag := range refs {
		entries, err := a.notebook.SearchByTag(ctx, sessionID, tag)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if seen[e.ID] {
				continue
			}
			seen[e.ID] = true
			tagged = append(tagged, e)
		}
	}
	tagged = slices.DeleteFunc(tagged, func(e notebook.Entry) bool {
		return digested[e.TurnNumber] && e.EventType != notebook.EventCheckpoint
	})
	tagged = dropSupersededReads(tagged)

	var sb strings.Builder
	sb.WriteString("<notebook_auto_inject>\n")
	injected := 0
	for _, e := range tagged {
		// Only inject entries that have been compressed (level > 0)
		// — uncompressed entries are already in the notebook message
		// at full detail. The coverage compare is segment-keyed so an
		// entry from the boundary's own segment does not double into
		// both prefix and raw. Checkpoints never inject: the live one
		// is compression-exempt (level 0, already skipped), and a
		// compressed checkpoint is a superseded position — injecting
		// it on a file: mention would restate stale facts.
		if e.CompressionLevel == 0 || e.EventType == notebook.EventCheckpoint || e.TurnNumber > bKey.turn || (e.TurnNumber == bKey.turn && e.SegmentNumber >= bKey.segment) {
			continue
		}
		text := e.EntryTextFull
		if text == "" {
			text = e.EntryText
		}
		fmt.Fprintf(&sb, "## Turn %d.%d — %s\n", e.TurnNumber, e.EventNumber, e.Title)
		sb.WriteString(text)
		for _, tag := range e.Tags {
			if base, ok := strings.CutPrefix(tag, "file:"); ok && injectedFiles != nil {
				injectedFiles[base] = true
			}
		}
		if len(e.Tags) > 0 {
			sb.WriteString("\nTags: ")
			sb.WriteString(strings.Join(e.Tags, " "))
		}
		sb.WriteString("\n\n---\n\n")
		injected++
		if injected >= 2 {
			break
		}
	}
	if injected == 0 {
		return nil
	}
	sb.WriteString("</notebook_auto_inject>")
	msg := fantasy.NewSystemMessage(sb.String())
	return &msg
}

// countNotebookReViews joins new view/read tool calls against the
// files the previous prefix render injected and the set of stubbed
// read paths — the sufficiency signals for entry quality. Only calls
// past the session's scan high-water mark count, so each call counts
// once; calls first seen unfinished are remembered by ID and counted
// when a later scan finds them finished. The first sight of a session
// initializes the mark without counting — pre-resume history is not
// re-view pressure.
func (a *sessionAgent) countNotebookReViews(sessionID string, msgs []message.Message) {
	if a.nbStats == nil || a.nbScanIdx == nil || a.nbPendingReads == nil || sessionID == "" {
		return
	}
	last, ok := a.nbScanIdx.Get(sessionID)
	if !ok {
		a.nbScanIdx.Set(sessionID, len(msgs))
		return
	}
	if last > len(msgs) {
		last = 0
	}

	// Resolve pending calls first: a view seen Finished=false at
	// index i stays countable when it completes, even though the
	// cursor moved past i. Paths are carried raw — the injected join
	// wants the basename, the stubbed join the resolved full path.
	pending, _ := a.nbPendingReads.Get(sessionID)
	if pending == nil {
		pending = map[string]string{}
	}
	var newCalls []string // Raw read paths of re-viewed files.
	if len(pending) > 0 {
		for _, m := range msgs {
			if m.Role != message.Assistant {
				continue
			}
			for _, tc := range m.ToolCalls() {
				if p, wasPending := pending[tc.ID]; wasPending && tc.Finished {
					newCalls = append(newCalls, p)
					delete(pending, tc.ID)
				}
			}
		}
	}
	for i := last; i < len(msgs); i++ {
		m := msgs[i]
		if m.Role != message.Assistant {
			continue
		}
		for _, tc := range m.ToolCalls() {
			p := tools.ToolCallFilePath(tc.Input)
			switch {
			case !tools.ReadToolNames[tc.Name] || p == "":
				// Not a read call, or no path to join against later.
			case tc.Finished:
				newCalls = append(newCalls, p)
			default:
				pending[tc.ID] = p
			}
		}
	}
	a.nbScanIdx.Set(sessionID, len(msgs))
	// Persist once — Del drops the drained map so an empty pending
	// set doesn't linger for the session's lifetime.
	if len(pending) > 0 {
		a.nbPendingReads.Set(sessionID, pending)
	} else {
		a.nbPendingReads.Del(sessionID)
	}
	if len(newCalls) == 0 {
		return
	}

	// Files the last render injected — empty when nothing rendered.
	var injected map[string]bool
	if a.prefixCache != nil {
		if c, ok := a.prefixCache.Get(sessionID); ok {
			injected = c.files
		}
	}
	// Read paths whose stored result carries an applied stub — the
	// stub is what the model saw, so re-reading the file is pressure
	// the stub track expects.
	stubbed := make(map[string]bool)
	for _, m := range msgs {
		if m.Role != message.Tool {
			continue
		}
		for _, tr := range m.ToolResults() {
			if tr.Superseded != nil && tr.Superseded.Applied && tr.Superseded.Path != "" {
				stubbed[normalizedPath(a.resolveReadPath(tr.Superseded.Path))] = true
			}
		}
	}
	var covered, stubbedN int
	for _, p := range newCalls {
		if p == "" {
			continue
		}
		if injected[filepath.Base(p)] {
			covered++
		}
		if stubbed[normalizedPath(a.resolveReadPath(p))] {
			stubbedN++
		}
	}
	a.nbStats.Update(sessionID, func(s *notebook.Stats) {
		s.CoveredReViews += covered
		s.StubReViews += stubbedN
	})
}

// filterDisabledMCPTools removes tools from MCP servers disabled via the
// "Toggle MCPs" dialog. The override set is repository-scoped and shared
// by every session in the repository, including subagent sessions.
// Connections are process-global and left untouched; only the tool list
// changes.
func (a *sessionAgent) filterDisabledMCPTools(ctx context.Context, toolList []fantasy.AgentTool) []fantasy.AgentTool {
	disabledServers, err := a.sessions.MCPDisabledServers(ctx)
	if err != nil {
		slog.Error("Failed to list disabled MCP servers", "error", err)
		return toolList
	}
	if len(disabledServers) == 0 {
		return toolList
	}
	disabled := make(map[string]struct{}, len(disabledServers))
	for _, name := range disabledServers {
		disabled[name] = struct{}{}
	}
	filtered := make([]fantasy.AgentTool, 0, len(toolList))
	for _, t := range toolList {
		if mcpTool, ok := t.(*tools.Tool); ok {
			if _, off := disabled[mcpTool.MCP()]; off {
				continue
			}
		}
		filtered = append(filtered, t)
	}
	return filtered
}

// filterFileParts removes fantasy.FilePart entries from a slice of message
// parts. Used to strip image attachments from historical user messages when
// the current model does not support them.
func filterFileParts(parts []fantasy.MessagePart) []fantasy.MessagePart {
	filtered := make([]fantasy.MessagePart, 0, len(parts))
	for _, part := range parts {
		if _, ok := fantasy.AsMessagePart[fantasy.FilePart](part); ok {
			continue
		}
		filtered = append(filtered, part)
	}
	return filtered
}

func (a *sessionAgent) getSessionMessages(ctx context.Context, session session.Session) ([]message.Message, error) {
	var msgs []message.Message
	var err error
	// Read only the tail a compacted session actually sends. The full
	// transcript can be tens of megabytes on the single shared connection.
	//
	// A checkpoint that kept turns verbatim sits after them in creation order
	// but must be sent before them, so the boundary read is the cut and the
	// checkpoint is moved back to the front afterwards.
	boundaryID := session.SummaryMessageID
	if session.SummaryCutMessageID != "" {
		boundaryID = session.SummaryCutMessageID
	}
	if a.notebookEnabled {
		// Notebook mode needs the full transcript so that turn numbers
		// and pre-turn message counts remain absolute — ListFromSummary's
		// tail would make preTurnMsgCount tail-relative while notebook
		// entry TurnNumbers and ProcessedSegment keys stay absolute.
		msgs, err = a.messages.List(ctx, session.ID)
	} else {
		msgs, err = a.messages.ListFromSummary(ctx, session.ID, boundaryID)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to list messages: %w", err)
	}
	if boundaryID == "" {
		return filterInactiveSummaries(msgs, ""), nil
	}

	// Notebook mode renders the full transcript through the notebook
	// machinery instead of truncating at a summary boundary.
	if a.notebookEnabled {
		return msgs, nil
	}

	summaryIndex, cutIndex := -1, -1
	for i, msg := range msgs {
		switch msg.ID {
		case session.SummaryMessageID:
			summaryIndex = i
		case session.SummaryCutMessageID:
			cutIndex = i
		}
	}

	if session.SummaryCutMessageID == "" {
		if summaryIndex != -1 {
			msgs = filterInactiveSummaries(msgs[summaryIndex:], session.SummaryMessageID)
			msgs[0].Role = message.User
			return msgs, nil
		}
		return filterInactiveSummaries(msgs, ""), nil
	}

	if summaryIndex == -1 || cutIndex == -1 {
		// A dangling checkpoint or cut must not silently erase history.
		all, err := a.messages.List(ctx, session.ID)
		if err != nil {
			return nil, err
		}
		return filterInactiveSummaries(all, session.SummaryMessageID), nil
	}

	// The checkpoint is presented as the user turn carrying it, which is how
	// every earlier summary was shown to the model.
	checkpoint := msgs[summaryIndex]
	checkpoint.Role = message.User
	view := make([]message.Message, 0, len(msgs))
	view = append(view, checkpoint)
	for i, msg := range msgs {
		if i < cutIndex || i == summaryIndex || msg.IsSummaryMessage {
			continue
		}
		view = append(view, msg)
	}
	return view, nil
}

// filterInactiveSummaries drops summary rows that are not the session's active
// checkpoint (such as abandoned previews or superseded checkpoints) so they
// are never sent to the model.
func filterInactiveSummaries(msgs []message.Message, activeSummaryID string) []message.Message {
	out := make([]message.Message, 0, len(msgs))
	for _, msg := range msgs {
		if msg.IsSummaryMessage && msg.ID != activeSummaryID {
			continue
		}
		out = append(out, msg)
	}
	return out
}

// RestoreSummarize undoes the session's most recent compaction.
//
// A checkpoint never deletes the text it replaced, so undo is a pointer write
// rather than a recovery: when a previous checkpoint exists it is restored,
// otherwise the full transcript comes back. The undone checkpoint row goes
// away and the prompt counter is re-estimated from the restored view.
func (a *sessionAgent) RestoreSummarize(ctx context.Context, sessionID string) error {
	if a.HasPendingWork(sessionID) {
		return ErrSessionBusy
	}
	currentSession, err := a.sessions.Get(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("failed to get session: %w", err)
	}
	checkpointID := currentSession.SummaryMessageID
	if checkpointID == "" {
		return errors.New("this session has no compaction to undo")
	}

	if err := a.messages.Delete(ctx, checkpointID); err != nil {
		return fmt.Errorf("failed to remove the checkpoint: %w", err)
	}
	if a.ledger != nil {
		if _, err := a.ledger.UndoDecay(ctx, sessionID, checkpointID); err != nil {
			return fmt.Errorf("failed to restore decayed memory: %w", err)
		}
	}

	prevID := currentSession.PrevSummaryMessageID
	prevCutID := currentSession.PrevSummaryCutMessageID
	if prevID != "" {
		if _, err := a.messages.Get(ctx, prevID); err != nil {
			prevID = ""
			prevCutID = ""
		}
	}

	currentSession.SummaryMessageID = prevID
	currentSession.SummaryCutMessageID = prevCutID
	currentSession.PrevSummaryMessageID = ""
	currentSession.PrevSummaryCutMessageID = ""

	msgs, err := a.getSessionMessages(ctx, currentSession)
	if err != nil {
		return fmt.Errorf("failed to list messages: %w", err)
	}

	currentSession.PromptTokens = compaction.EstimateAll(msgs)
	currentSession.CompletionTokens = 0
	currentSession.EstimatedUsage = true
	if _, err := a.sessions.Save(ctx, currentSession); err != nil {
		return fmt.Errorf("failed to save session: %w", err)
	}

	slog.Info("Restored a session from its checkpoint",
		"session_id", sessionID, "messages", len(msgs))
	return nil
}

// splitCheckpoint separates a checkpoint already in the session view from the
// live transcript ahead of it.
func splitCheckpoint(msgs []message.Message) (previous string, body []message.Message) {
	if len(msgs) > 0 && msgs[0].IsSummaryMessage {
		return compaction.Body(msgs[0].Content().Text), msgs[1:]
	}
	return "", msgs
}

// publishSummarizing tells observers that a session is being compacted, and
// again when it is not. Without the closing event a compaction that fails or
// is canceled leaves observers showing "summarizing" indefinitely.
// progressInterval is how often a streaming compaction is allowed to say
// something. Checkpoint deltas arrive many times a second, and a status line
// that fast reads as noise and costs a wire event each.
const progressInterval = 750 * time.Millisecond

// compactionProgress reports how much of a checkpoint has arrived, in the
// units the budget was set in. Reasoning models spend a long moment thinking
// before the first token of the checkpoint exists, so the report names that
// phase rather than claiming zero progress on a job that is clearly running.
type compactionProgress struct {
	replaced int
	goal     int64
	written  int64
	last     time.Time
}

func (p *compactionProgress) advance(n int) string {
	p.written += int64(n)
	if time.Since(p.last) < progressInterval {
		return ""
	}
	p.last = time.Now()
	if p.written == 0 {
		return fmt.Sprintf("Compacting \u00b7 %d Messages \u00b7 Thinking\u2026", p.replaced)
	}
	return fmt.Sprintf(
		"Compacting \u00b7 %d Messages \u00b7 Checkpoint %s/%s Tokens",
		p.replaced,
		humanTokens(compaction.TokensForChars(p.written)),
		humanTokens(p.goal),
	)
}

func humanTokens(n int64) string {
	if n < 1000 {
		return strconv.FormatInt(n, 10)
	}
	// Upper case, to match the context meter: the same number should never
	// appear two ways on one screen.
	return strings.Replace(fmt.Sprintf("%.1fK", float64(n)/1000), ".0K", "K", 1)
}

func (a *sessionAgent) publishSummarizing(sessionID, title string, done bool, progress string) {
	if a.notify == nil {
		return
	}
	a.notify.Publish(pubsub.CreatedEvent, notify.Notification{
		SessionID:    sessionID,
		SessionTitle: title,
		Type:         notify.TypeSummarizing,
		Done:         done,
		Progress:     progress,
	})
}

// compactionOptions returns the configured compaction options, or nil when
// the agent has no config store.
func (a *sessionAgent) compactionOptions() *config.CompactionOptions {
	if a.cfg == nil {
		return nil
	}
	cfg := a.cfg.Config()
	if cfg == nil || cfg.Options == nil {
		return nil
	}
	return cfg.Options.Compaction
}

// compactionPolicy is the checkpoint policy in force for a model with the
// given context window. The window is a caller argument rather than agent
// state because an agent's model can change underneath it.
func (a *sessionAgent) compactionPolicy(contextWindow int64) compaction.Policy {
	var configured int64
	if opts := a.compactionOptions(); opts != nil {
		configured = int64(opts.TailTokens)
	}
	p := compaction.DefaultPolicy
	p.KeepRecentTokens = compaction.TailBudget(contextWindow, configured)
	return p
}

// prunePolicy is the tool-output pruning policy in force for a model with the
// given context window. Pruning is enabled unless the config says otherwise,
// matching other tri-state options.
func (a *sessionAgent) prunePolicy(contextWindow int64) compaction.PrunePolicy {
	var configuredTail int64
	if opts := a.compactionOptions(); opts != nil {
		configuredTail = int64(opts.TailTokens)
	}

	p := compaction.PrunePolicyForWindow(contextWindow, configuredTail)
	if opts := a.compactionOptions(); opts != nil && opts.PruneToolResults != nil {
		p.Disabled = !*opts.PruneToolResults
	}
	return p
}

// compactionTranscriptDir is where displaced transcript regions are kept, or
// "" when the session has no data directory to keep them in.
func (a *sessionAgent) compactionTranscriptDir() string {
	if a.cfg == nil {
		return ""
	}
	cfg := a.cfg.Config()
	if cfg == nil || cfg.Options == nil {
		return ""
	}
	return compaction.TranscriptDir(cfg.Options.DataDirectory)
}

// lastSummaryIndex returns the index of the newest successfully
// committed summary message — the /summarize render floor — or -1
// when none exists. Only committed summaries count: Summarize writes
// the IsSummaryMessage record before generation, so a failed or
// interrupted call leaves a record that must not evict the raw
// history it was meant to compress.
func lastSummaryIndex(msgs []message.Message) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		if summaryCommitted(msgs[i]) {
			return i
		}
	}
	return -1
}

// summaryCommitted reports whether a summary-flagged message carries
// a finished, non-error generation. The end_turn check is strict —
// the only success write the summarize path produces — so error,
// cancelled, filtered, truncated, and unfinished records all stay
// visible to the render as ordinary history rather than flooring it.
func summaryCommitted(m message.Message) bool {
	if !m.IsSummaryMessage {
		return false
	}
	for _, part := range m.Parts {
		if f, ok := part.(message.Finish); ok {
			return f.Reason == message.FinishReasonEndTurn
		}
	}
	return false
}

// countUserMessages counts the number of user messages in the slice.
// Each user message starts a new turn — harness-persisted user-role
// rows (repair prompts, bang-shell outputs, subagent reports, the
// rewritten summary) are inside a turn, not boundaries (#458).
func countUserMessages(msgs []message.Message) int {
	count := 0
	for _, msg := range msgs {
		if isRealUserMsg(msg) {
			count++
		}
	}
	return count
}

// hasSubstantiveUserMessage reports whether any user message in msgs
// contains text that can carry context — explicit paths or more than a
// couple of words, where word count is measured in runes for scripts
// that don't use spaces so a short unspaced message still counts. A
// bare greeting or acknowledgement ("hi", "ok thanks") does not
// suppress downstream context checks.
func hasSubstantiveUserMessage(msgs []message.Message) bool {
	for _, msg := range msgs {
		if !isRealUserMsg(msg) {
			continue
		}
		for _, part := range msg.Parts {
			tc, ok := part.(message.TextContent)
			if !ok || tc.Text == "" {
				continue
			}
			// Three words is substance at any length; the rune clause
			// exists for unspaced scripts and requires non-ASCII so a
			// two-word English aside ("sounds good!") stays cheap.
			hasNonASCII := strings.IndexFunc(tc.Text,
				func(r rune) bool { return r > unicode.MaxASCII }) >= 0
			if len(extractExplicitFilePaths(tc.Text)) > 0 ||
				len(strings.Fields(tc.Text)) >= 3 ||
				(hasNonASCII && utf8.RuneCountInString(tc.Text) >= 12) {
				return true
			}
		}
	}
	return false
}

// titleProviderOptions returns the provider_options the user configured for
// model, so a title call honors them (e.g. turning thinking off) without
// picking up the reasoning settings a normal run adds. Nil when the agent
// has no config store.
func (a *sessionAgent) titleProviderOptions(model Model) fantasy.ProviderOptions {
	if a.cfg == nil {
		return nil
	}
	cfg := a.cfg.Config()
	if cfg == nil {
		return nil
	}
	providerCfg, _ := cfg.Providers.Get(model.ModelCfg.Provider)
	return userProviderOptions(model, providerCfg)
}

// GenerateTitle generates a session title based on the initial prompt.
func (a *sessionAgent) GenerateTitle(ctx context.Context, sessionID string, userPrompt string) {
	ctx, endTitle := a.titles.begin(ctx)
	defer endTitle()
	a.generateTitle(ctx, sessionID, userPrompt)
}

// generateTitle is GenerateTitle without tracking, for callers that
// register with a.titles themselves.
func (a *sessionAgent) generateTitle(ctx context.Context, sessionID string, userPrompt string) {
	if userPrompt == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, titleTimeout)
	defer cancel()

	// Ensure the session always gets a title even if every path below
	// fails or the context is cancelled before we finish.
	var titleSaved bool
	defer func() {
		if !titleSaved {
			// WithoutCancel also drops the title timeout's deadline.
			fallbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := a.sessions.Rename(fallbackCtx, sessionID, DefaultSessionName); err != nil {
				slog.Error("Failed to save fallback session title", "error", err)
			}
		}
	}()

	models := a.models(sessionID)
	smallModel, largeModel := models.Small, models.Large
	// The prefix of whichever model is being tried.
	var systemPromptPrefix string
	titlePrompt := promptOrBuiltin(a.prompts, "title")

	newAgent := func(m fantasy.LanguageModel, p string, tok int64) fantasy.Agent {
		return fantasy.NewAgent(
			m,
			fantasy.WithSystemPrompt(p+"\n /no_think"),
			fantasy.WithMaxOutputTokens(tok),
			fantasy.WithUserAgent(userAgent),
		)
	}

	streamCall := fantasy.AgentStreamCall{
		Prompt:  fmt.Sprintf("Generate a concise title for the following content:\n\n%s\n <think>\n\n</think>", userPrompt),
		Headers: sessionHeaders(sessionID, smallModel.SessionAffinityHeader, largeModel.SessionAffinityHeader),
		PrepareStep: func(callCtx context.Context, opts fantasy.PrepareStepFunctionOptions) (_ context.Context, prepared fantasy.PrepareStepResult, err error) {
			prepared.Messages = opts.Messages
			if systemPromptPrefix != "" {
				prepared.Messages = append([]fantasy.Message{
					fantasy.NewSystemMessage(systemPromptPrefix),
				}, prepared.Messages...)
			}
			return callCtx, prepared, nil
		},
	}

	type modelAttempt struct {
		name  string
		model Model
	}
	attempts := []modelAttempt{
		{"small", smallModel},
		{"large", largeModel},
	}

	var resp *fantasy.AgentResult
	var err error
	var model Model
	var success bool
	for _, attempt := range attempts {
		tok := int64(40)
		if attempt.model.CatwalkCfg.CanReason() {
			tok = attempt.model.CatwalkCfg.DefaultMaxTokens
		}
		systemPromptPrefix = attempt.model.SystemPromptPrefix
		agent := newAgent(attempt.model.Model, titlePrompt, tok)
		// The small and large models may sit on different providers, so
		// each attempt carries its own provider's session headers and
		// provider options.
		call := streamCall
		call.Headers = sessionHeaders(sessionID, attempt.model.SessionAffinityHeader)
		call.ProviderOptions = a.titleProviderOptions(attempt.model)
		resp, err = agent.Stream(ctx, call)
		// Title generation is a real model call; count every
		// attempt's usage — failed attempts burned tokens too.
		a.recordUsage(sessionID, resp)
		if err == nil && resp.Response.FinishReason != fantasy.FinishReasonLength {
			model = attempt.model
			slog.Debug("Generated title with " + attempt.name + " model")
			success = true
			break
		}
		if err != nil {
			slog.Error("Error generating title with "+attempt.name+" model; trying next", "err", err)
		} else {
			slog.Error("Title generation hit token limit with " + attempt.name + " model; trying next")
		}
	}
	if !success {
		// The deferred fallback will save the default session name.
		return
	}

	// Clean up title.
	var title string
	title = strings.ReplaceAll(resp.Response.Content.Text(), "\n", " ")

	// Remove thinking tags if present.
	title = thinkTagRegex.ReplaceAllString(title, "")
	title = orphanThinkTagRegex.ReplaceAllString(title, "")

	title = strings.TrimSpace(title)
	if title == "" {
		// LLM returned empty content. Use the prompt itself as a
		// fallback title, truncated to 50 chars, before resorting to
		// the generic default.
		fallback := strings.ReplaceAll(userPrompt, "\n", " ")
		fallback = strings.TrimSpace(fallback)
		if len(fallback) > 50 {
			fallback = ansi.Truncate(fallback, 50, "…")
		}
		title = cmp.Or(fallback, DefaultSessionName)
	}

	// Calculate usage and cost.
	var overrideCost *float64
	for _, step := range resp.Steps {
		stepCost := a.openrouterCost(step.ProviderMetadata)
		if stepCost != nil {
			newCost := *stepCost
			if overrideCost != nil {
				newCost += *overrideCost
			}
			overrideCost = &newCost
		}
	}
	if hyperCost := a.hyperStepsCost(model, resp.Steps); hyperCost != nil {
		overrideCost = hyperCost
	}

	cost := usageCost(model.CatwalkCfg.Pricing, resp.TotalUsage)

	// Use override cost if available (e.g., from OpenRouter or Hyper Prism).
	if overrideCost != nil {
		cost = *overrideCost
	}

	// Skip cost accumulation
	if model.FlatRate {
		cost = 0
	}

	promptTokens := normalizedPromptTokens(resp.TotalUsage)
	completionTokens := resp.TotalUsage.OutputTokens

	// Atomically update only title and usage fields to avoid overriding other
	// concurrent session updates.
	saveErr := a.sessions.UpdateTitleAndUsage(ctx, sessionID, title, promptTokens, completionTokens, cost)
	if saveErr != nil {
		slog.Error("Failed to save session title and usage", "error", saveErr)
		return
	}
	titleSaved = true
}

func (a *sessionAgent) openrouterCost(metadata fantasy.ProviderMetadata) *float64 {
	openrouterMetadata, ok := metadata[openrouter.Name]
	if !ok {
		return nil
	}

	opts, ok := openrouterMetadata.(*openrouter.ProviderMetadata)
	if !ok {
		return nil
	}
	return &opts.Usage.Cost
}

// prismModel describes the model that actually served a turn, as reported
// by the Hyper Prism model router headers. The zero value means the turn
// was not routed through a Prism model.
type prismModel struct {
	ID         string
	Name       string
	EffortID   string
	EffortName string
}

// setPrismModel copies the routed model and reasoning effort reported by
// the Prism headers onto the message.
func setPrismModel(msg *message.Message, prism prismModel) {
	msg.PrismModelID = prism.ID
	msg.PrismModelName = prism.Name
	msg.PrismModelEffortID = prism.EffortID
	msg.PrismModelEffortName = prism.EffortName
}

// extractPrismModel returns the ID, name, and reasoning effort of the model
// that actually served the turn, as reported by the Hyper Prism model
// router headers, or zero values when the turn was not routed through a
// Prism model. The effort fields are empty whenever the router did not
// report them, even when the model ID and name are present.
func extractPrismModel(metadata fantasy.ProviderMetadata) prismModel {
	openaiMeta, ok := metadata[openai.Name]
	if !ok {
		return prismModel{}
	}
	pm, ok := openaiMeta.(*openai.ProviderMetadata)
	if !ok {
		return prismModel{}
	}
	var prism prismModel
	_ = pm.ExtraField(hyper.PrismModelIDField, &prism.ID)
	_ = pm.ExtraField(hyper.PrismModelNameField, &prism.Name)
	_ = pm.ExtraField(hyper.PrismModelEffortIDField, &prism.EffortID)
	_ = pm.ExtraField(hyper.PrismModelEffortNameField, &prism.EffortName)
	return prism
}

// modelDisplayName resolves the display name of a model from the
// current config, falling back to the model ID when no entry exists or
// the entry has no name. The result is persisted on assistant messages
// so the UI keeps showing a meaningful name after the model is renamed
// or removed from the config.
func (a *sessionAgent) modelDisplayName(model config.SelectedModel) string {
	if a.cfg != nil {
		if cfg := a.cfg.Config(); cfg != nil {
			if m := cfg.GetModel(model.Provider, model.Model); m != nil && m.Name != "" {
				return m.Name
			}
		}
	}
	return model.Model
}

func (a *sessionAgent) modelForStepCost(model Model, metadata fantasy.ProviderMetadata) Model {
	if model.ModelCfg.Provider != hyper.Name || a.cfg == nil {
		return model
	}
	routedModelID := extractPrismModel(metadata).ID
	if routedModelID == "" {
		return model
	}
	cfg := a.cfg.Config()
	if cfg == nil {
		return model
	}
	routedModel := cfg.GetModel(hyper.Name, routedModelID)
	if routedModel == nil {
		return model
	}
	model.CatwalkCfg = *routedModel
	return model
}

func (a *sessionAgent) hyperStepsCost(model Model, steps []fantasy.StepResult) *float64 {
	if model.ModelCfg.Provider != hyper.Name || len(steps) == 0 {
		return nil
	}
	var cost float64
	for _, step := range steps {
		pricingModel := a.modelForStepCost(model, step.ProviderMetadata)
		cost += usageCost(pricingModel.CatwalkCfg.Pricing, step.Usage)
	}
	return &cost
}

// extractPrismSavings returns the hypercredit and dollar savings from
// routing the turn through the Hyper Prism model router, as reported by
// its savings trailers, or nil when not reported or malformed.
func extractPrismSavings(metadata fantasy.ProviderMetadata) (hypercredits, dollars *float64) {
	openaiMeta, ok := metadata[openai.Name]
	if !ok {
		return nil, nil
	}
	pm, ok := openaiMeta.(*openai.ProviderMetadata)
	if !ok {
		return nil, nil
	}
	return extraFieldFloat(pm, hyper.PrismHypercreditSavingsField), extraFieldFloat(pm, hyper.PrismDollarSavingsField)
}

func extraFieldFloat(pm *openai.ProviderMetadata, key string) *float64 {
	var value string
	if !pm.ExtraField(key, &value) {
		return nil
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil {
		slog.Warn("Could not parse Prism savings", "key", key, "value", value, "error", err)
		return nil
	}
	return &parsed
}

func usageCost(pricing catwalk.Pricing, usage fantasy.Usage) float64 {
	return pricing.CacheCreate/1e6*float64(usage.CacheCreationTokens) +
		pricing.CacheHit/1e6*float64(usage.CacheReadTokens) +
		pricing.Input/1e6*float64(usage.InputTokens) +
		pricing.Output/1e6*float64(usage.OutputTokens)
}

func (a *sessionAgent) updateSessionUsage(model Model, session *session.Session, usage fantasy.Usage, overrideCost *float64, estimated bool) {
	if !usageIsZero(usage) {
		session.EstimatedUsage = estimated
	}

	cost := usageCost(model.CatwalkCfg.Pricing, usage)

	if !estimated {
		a.eventTokensUsed(session.ID, model, usage, cost)
	}

	if estimated {
		cost = 0
	} else {
		// Use override cost if available (e.g., from OpenRouter).
		if overrideCost != nil {
			cost = *overrideCost
		}

		// Skip cost accumulation
		if model.FlatRate {
			cost = 0
		}
	}

	session.Cost += cost
	updateSessionTokenCounters(session, usage)
}

// contextTokens returns the size of the prompt the provider processed for
// a step. Providers with prompt caching (Anthropic, Bedrock, Vercel) report
// the prompt as three disjoint buckets: tokens served from cache, tokens
// newly written to the cache, and the uncached remainder. All three occupy
// the context window, so all three count. Providers without cache writes
// leave CacheCreationTokens at zero, and the OpenAI-style providers already
// subtract cached tokens from InputTokens, so nothing is counted twice.
func updateSessionTokenCounters(session *session.Session, usage fantasy.Usage) {
	if usage.OutputTokens != 0 {
		session.CompletionTokens = usage.OutputTokens
	}
	if promptTokens := normalizedPromptTokens(usage); promptTokens != 0 {
		session.PromptTokens = promptTokens
	}
}

func (a *sessionAgent) Cancel(sessionID string) {
	// Serialize against the dispatch handoff in Run so the accepted ->
	// (cancel-on-entry | queued | active) transition is atomic against
	// this cancel. Every cancel observes at least one of: an active
	// request, an accepted run (recorded as a pending cancel), or a
	// queue entry it then clears. If none of those hold, an idle Escape
	// is a true no-op and must not poison the next prompt.
	mu := a.sessionMu(sessionID)
	mu.Lock()
	defer mu.Unlock()

	// Cancel regular requests. Don't use Take() here - we need the entry to
	// remain in activeRequests so IsBusy() returns true until the goroutine
	// fully completes (including error handling that may access the DB).
	// The defer in processRequest will clean up the entry.
	if ac, ok := a.activeRequests.Get(sessionID); ok && ac != nil {
		slog.Debug("Request cancellation initiated", "session_id", sessionID)
		ac.cancel()
	}

	// Record a pending cancel only when a dispatched-but-not-yet-active
	// run exists. This catches runs still in the goroutine scheduler or
	// about to enter Run's busy-queue branch, while leaving an idle
	// session untouched. Active and accepted are not mutually exclusive:
	// when a run is active and a follow-up has been accepted, both the
	// cancel above and this pending record fire.
	//
	// Raise the session's cancel mark to the latest accept sequence
	// assigned so far. Every prompt currently accepted-but-not-yet-
	// active has a sequence at or below that value, so one cancel covers
	// all of them; a prompt accepted after this cancel gets a strictly
	// higher sequence and is never poisoned. Using max keeps repeated
	// cancels idempotent while the same prompts are in flight and lets a
	// later cancel extend coverage to prompts accepted since.
	a.acceptedMu.Lock()
	count, ok := a.acceptedRuns.Get(sessionID)
	mark := a.acceptSeqGen
	a.acceptedMu.Unlock()
	if ok && count > 0 {
		slog.Debug("Recording cancel mark for accepted runs", "session_id", sessionID, "count", count, "mark", mark)
		existing, _ := a.cancelMark.Get(sessionID)
		a.cancelMark.Set(sessionID, max(existing, mark))
	}

	if a.QueuedPrompts(sessionID) > 0 {
		slog.Debug("Clearing queued prompts", "session_id", sessionID)
		a.clearQueueAndNotify(sessionID)
	}
}

func (a *sessionAgent) ClearQueue(sessionID string) {
	if a.QueuedPrompts(sessionID) > 0 {
		slog.Debug("Clearing queued prompts", "session_id", sessionID)
		a.clearQueueAndNotify(sessionID)
	}
}

// AddNote keeps text for the session's next prompt, which the agent reads
// with it. Nothing runs and nothing is shown in the chat.
func (a *sessionAgent) AddNote(sessionID, text string) {
	if text == "" {
		return
	}
	existing, _ := a.notes.Get(sessionID)
	a.notes.Set(sessionID, append(existing, text))
}

// takeNotes returns and forgets the session's notes, for the prompt about to run.
func (a *sessionAgent) takeNotes(sessionID string) []string {
	notes, _ := a.notes.Get(sessionID)
	a.notes.Del(sessionID)
	return notes
}

// CancelAll cancels every run and waits, up to 5s in total, for the runs
// and any in-flight title generation to finish writing.
func (a *sessionAgent) CancelAll() {
	deadline := time.Now().Add(5 * time.Second)
	if a.IsBusy() {
		for key := range a.activeRequests.Seq2() {
			a.Cancel(key) // key is sessionID
		}
		// Accepted-but-not-yet-registered runs get the mark too — the
		// pending cancel produces a cancel-on-entry at dispatch.
		for sessionID := range a.acceptedRuns.Seq2() {
			a.Cancel(sessionID)
		}
		// Queue-only sessions get no Cancel — drop their queued prompts or
		// IsBusy (which counts them) would spin this loop to its timeout.
		for sessionID := range a.messageQueue.Seq2() {
			mu := a.sessionMu(sessionID)
			mu.Lock()
			a.clearQueueAndNotify(sessionID)
			mu.Unlock()
		}
		// Cancelled runs unwind in milliseconds; poll finely so quit is quick.
		for a.IsBusy() {
			if time.Now().After(deadline) {
				slog.Warn("Gave up waiting for agent runs to cancel; their final state may not be recorded")
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	a.titles.shutdown() // Don't wait on the model; stopped titles save a fallback.
	if !a.titles.wait(time.Until(deadline)) {
		slog.Warn("Gave up waiting for session title generation to finish")
	}
	if a.pendingPreviews != nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		for sessionID := range a.pendingPreviews.Seq2() {
			a.discardPendingPreview(cleanupCtx, sessionID)
		}
	}
}

// IsBusy reports whether any session has an active or accepted run.
func (a *sessionAgent) IsBusy() bool {
	for ac := range a.activeRequests.Seq() {
		if ac != nil {
			return true
		}
	}
	// A queued prompt not yet promoted to an active request still
	// counts — tearing down in that window would silently drop it.
	for calls := range a.messageQueue.Seq() {
		if len(calls) > 0 {
			return true
		}
	}
	// Dispatched-but-not-yet-active runs are tracked only by
	// acceptedRuns between BeginAccepted and their activeRequests
	// registration — the same signal Cancel relies on for that window.
	for n := range a.acceptedRuns.Seq() {
		if n > 0 {
			return true
		}
	}
	return false
}

// HasActiveTurn ignores accepts so Run, holding its own, doesn't queue behind itself.
func (a *sessionAgent) HasActiveTurn(sessionID string) bool {
	_, busy := a.activeRequests.Get(sessionID)
	return busy
}

// HasPendingWork reports whether sessionID has an active or accepted run.
func (a *sessionAgent) HasPendingWork(sessionID string) bool {
	if a.HasActiveTurn(sessionID) {
		return true
	}
	accepted, _ := a.acceptedRuns.Get(sessionID)
	return accepted > 0
}

func (a *sessionAgent) QueuedPrompts(sessionID string) int {
	l, ok := a.messageQueue.Get(sessionID)
	if !ok {
		return 0
	}
	return len(l)
}

// QueuedPromptsList returns the queued prompts a user sees. Hidden
// continuations are left out, as they are in the transcript, though
// QueuedPrompts still counts them.
func (a *sessionAgent) QueuedPromptsList(sessionID string) []string {
	l, ok := a.messageQueue.Get(sessionID)
	if !ok {
		return nil
	}
	prompts := make([]string, 0, len(l))
	for _, call := range l {
		if !call.HiddenUserMessage {
			prompts = append(prompts, call.Prompt)
		}
	}
	return prompts
}

func (a *sessionAgent) SetTools(tools []fantasy.AgentTool) {
	a.tools.SetSlice(tools)
}

func (a *sessionAgent) SetSystemPrompt(systemPrompt prompt.BuiltPrompt) {
	a.systemPrompt.Set(systemPrompt.Text)
	a.promptSections.SetSlice(systemPrompt.Sections)
}

func (a *sessionAgent) Model() Model {
	// No session context here — the shared selection is reported;
	// session overrides only engage per run via models(sessionID).
	return a.models("").Large
}

// toolResultMaxContentBytes is the universal write-time cap on a
// single tool result's text content. Per-tool caps (e.g. bash
// MaxOutputLength) are tighter; this is the seatbelt for tools
// without one — MCP, LSP, job_output, and anything added later. The
// cut is destructive at the message level (nothing stores the
// untruncated original), so the marker points recovery at the live
// source — re-run or re-view — not result: recall.
const toolResultMaxContentBytes = 50_000

// convertToToolResult converts a fantasy tool result to a message tool result.
func (a *sessionAgent) convertToToolResult(result fantasy.ToolResultContent) message.ToolResult {
	baseResult := message.ToolResult{
		ToolCallID: result.ToolCallID,
		Name:       result.ToolName,
		Metadata:   result.ClientMetadata,
	}
	var metadata struct {
		Outcome message.ToolResultOutcome `json:"outcome"`
	}
	_ = json.Unmarshal([]byte(result.ClientMetadata), &metadata)
	baseResult.Outcome = metadata.Outcome

	switch result.Result.GetType() {
	case fantasy.ToolResultContentTypeText:
		if r, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](result.Result); ok {
			baseResult.Content = r.Text
		}
	case fantasy.ToolResultContentTypeError:
		if r, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentError](result.Result); ok {
			baseResult.Content = r.Error.Error()
			baseResult.IsError = true
		}
	case fantasy.ToolResultContentTypeMedia:
		if r, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](result.Result); ok {
			switch {
			case r.Data == "":
				slog.Warn("Tool returned media with no data, storing a note instead",
					"tool", result.ToolName, "tool_call_id", result.ToolCallID)
				baseResult.Content = emptyMediaText(r.Text)
			case !stringext.IsValidBase64(r.Data):
				slog.Warn(
					"Tool returned media with invalid base64 data, discarding image",
					"tool", result.ToolName,
					"tool_call_id", result.ToolCallID,
				)
				baseResult.Content = "Tool returned image data with invalid encoding"
				baseResult.IsError = true
			default:
				content := r.Text
				if content == "" {
					content = fmt.Sprintf("Loaded %s content", r.MediaType)
				}
				baseResult.Content = content
				baseResult.Data = r.Data
				baseResult.MIMEType = r.MediaType
			}
		}
	}

	if len(baseResult.Content) > toolResultMaxContentBytes {
		baseResult.Content = tools.TruncateHeadTail(baseResult.Content, toolResultMaxContentBytes, tools.TruncatedAtCapture)
	}

	return baseResult
}

// workaroundProviderMediaLimitations converts media content in tool results to
// user messages for providers that don't natively support images in tool results.
//
// Problem: OpenAI, Google, OpenRouter, and other OpenAI-compatible providers
// don't support sending images/media in tool result messages - they only accept
// text in tool results. However, they DO support images in user messages.
//
// If we send media in tool results to these providers, the API returns an error.
//
// Solution: For these providers, we:
//  1. Replace the media in the tool result with a text placeholder
//  2. Inject a user message immediately after with the image as a file attachment
//  3. This maintains the tool execution flow while working around API limitations
//
// Anthropic and Bedrock support images natively in tool results, so we skip
// this workaround for them.
//
// Example transformation:
//
//	BEFORE: [tool result: image data]
//	AFTER:  [tool result: "Image loaded - see attached"], [user: image attachment]
func (a *sessionAgent) workaroundProviderMediaLimitations(messages []fantasy.Message, largeModel Model) []fantasy.Message {
	providerSupportsMedia := largeModel.ModelCfg.Provider == string(catwalk.InferenceProviderAnthropic) ||
		largeModel.ModelCfg.Provider == string(catwalk.InferenceProviderBedrock) ||
		largeModel.ModelCfg.Provider == string(catwalk.InferenceProviderBedrockEurope)

	if providerSupportsMedia {
		return messages
	}

	supportsImages := largeModel.CatwalkCfg.Capabilities.Vision

	convertedMessages := make([]fantasy.Message, 0, len(messages))

	for _, msg := range messages {
		if msg.Role != fantasy.MessageRoleTool {
			convertedMessages = append(convertedMessages, msg)
			continue
		}

		textParts := make([]fantasy.MessagePart, 0, len(msg.Content))
		var mediaFiles []fantasy.FilePart

		for _, part := range msg.Content {
			toolResult, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part)
			if !ok {
				textParts = append(textParts, part)
				continue
			}

			if media, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](toolResult.Output); ok {
				if !supportsImages {
					// Model cannot process images. Replace with a text
					// placeholder and skip creating a synthetic user
					// message with FilePart, which would brick the
					// session on text-only models.
					textParts = append(textParts, fantasy.ToolResultPart{
						ToolCallID: toolResult.ToolCallID,
						Output: fantasy.ToolResultOutputContentText{
							Text: "[Image/media content not supported by this model]",
						},
						ProviderOptions: toolResult.ProviderOptions,
					})
					continue
				}

				decoded, err := base64.StdEncoding.DecodeString(media.Data)
				if err != nil {
					slog.Warn("Failed to decode media data", "error", err)
					textParts = append(textParts, part)
					continue
				}

				mediaFiles = append(mediaFiles, fantasy.FilePart{
					Data:      decoded,
					MediaType: media.MediaType,
					Filename:  fmt.Sprintf("tool-result-%s", toolResult.ToolCallID),
				})

				textParts = append(textParts, fantasy.ToolResultPart{
					ToolCallID: toolResult.ToolCallID,
					Output: fantasy.ToolResultOutputContentText{
						Text: "[Image/media content loaded - see attached file]",
					},
					ProviderOptions: toolResult.ProviderOptions,
				})
			} else {
				textParts = append(textParts, part)
			}
		}

		convertedMessages = append(convertedMessages, fantasy.Message{
			Role:    fantasy.MessageRoleTool,
			Content: textParts,
		})

		if len(mediaFiles) > 0 {
			convertedMessages = append(convertedMessages, fantasy.NewUserMessage(
				"Here is the media content from the tool result:",
				mediaFiles...,
			))
		}
	}

	return convertedMessages
}

// buildSummaryPrompt constructs the prompt text for session summarization.
func buildSummaryPrompt(todos []session.PlanItem, instructions, previousCheckpoint, transcriptPath, durableMemory string) string {
	var sb strings.Builder
	sb.WriteString("Write the checkpoint for the conversation above.")

	if durableMemory != "" {
		sb.WriteString("\n\n<recorded_memory>\n")
		sb.WriteString(durableMemory)
		sb.WriteString("\n</recorded_memory>\n\n")
		sb.WriteString("The entries above were recorded as the session happened and are attached to this checkpoint verbatim, so do not restate them. ")
		sb.WriteString("Use them as the ground truth for decisions and constraints: narrate the current state of the work, the order it happened in, and what the conversation did that the recorded memory does not already carry. ")
		sb.WriteString("If the conversation above contradicts a recorded entry, say so explicitly rather than quietly following either. ")
	}

	if instructions != "" {
		sb.WriteString("\n\n<instructions>\n")
		sb.WriteString(instructions)
		sb.WriteString("\n</instructions>\n\n")
		sb.WriteString("The user asked that this checkpoint emphasize the above. ")
		sb.WriteString("It changes what to foreground, not what to preserve: every constraint the user stated and every rejected approach still have to survive. ")
	}

	if previousCheckpoint != "" {
		sb.WriteString("\n\n<previous_checkpoint>\n")
		sb.WriteString(previousCheckpoint)
		sb.WriteString("\n</previous_checkpoint>\n\n")
		sb.WriteString("A model earlier in this session wrote the checkpoint above, and the messages it replaced are gone. ")
		sb.WriteString("Carry forward everything in it that still matters, correct anything the conversation above contradicts, and drop only what has clearly been settled. ")
		sb.WriteString("Do not compress it into a shorter restatement.")
	}

	if len(todos) > 0 {
		sb.WriteString("\n\n## Current Todo List\n\n")
		keyByID := session.PlanKeyByID(todos)
		for _, t := range todos {
			sb.WriteString(session.FormatPlanItemLine(t, keyByID) + "\n")
		}
		sb.WriteString("\nInclude these tasks and their statuses in your summary. ")
		sb.WriteString("Instruct the resuming assistant to use the `todos` tool to continue tracking progress on these tasks.")
	}

	if transcriptPath != "" {
		sb.WriteString("\n\nThe full text of the conversation being replaced is saved at:\n\n")
		sb.WriteString(transcriptPath)
		sb.WriteString("\n\nDo not copy that transcript into the checkpoint. Record its path so the next model can look something up verbatim, and prefer keeping exact identifiers, error strings, and file paths over paraphrasing them.")
	}

	return sb.String()
}

func providerRetryLogFields(err *fantasy.ProviderError, delay time.Duration) []any {
	fields := []any{
		"retry_delay", delay.String(),
	}
	if err == nil {
		return fields
	}
	fields = append(fields, "status_code", err.StatusCode)
	if err.Title != "" {
		fields = append(fields, "title", err.Title)
	}
	if err.Message != "" {
		fields = append(fields, "message", err.Message)
	}
	return fields
}

// sanitizeToolInput validates tool call JSON from the provider.
// Malformed input is replaced with an empty object to prevent
// stuck conversations from truncated or malformed model output.
// The second return value indicates whether sanitization occurred.
func sanitizeToolInput(toolName, toolCallID, input string) (string, bool) {
	if !json.Valid([]byte(input)) {
		slog.Warn(
			"Malformed tool call JSON from provider, replacing with empty object",
			"tool", toolName,
			"id", toolCallID,
			"input_len", len(input),
		)
		return "{}", true
	}
	return input, false
}

// signInAgainMessage tells the user how to replace a credential the provider
// refused after a refresh.
func signInAgainMessage(m Model) string {
	name := cmp.Or(m.ProviderName, m.ModelCfg.Provider)
	return fmt.Sprintf("Please sign in to %s again. You can also run \"crush login %s --force\".",
		name, m.ModelCfg.Provider)
}

// storeReasoningMetadata saves the provider data a finished reasoning block
// needs to be replayed on later requests.
func storeReasoningMetadata(msg *message.Message, id string, reasoning fantasy.ReasoningContent) {
	if anthropicData, ok := reasoning.ProviderMetadata[anthropic.Name]; ok {
		if meta, ok := anthropicData.(*anthropic.ReasoningOptionMetadata); ok {
			if meta.Signature != "" {
				msg.AppendReasoningSignature(id, meta.Signature)
			}
			if meta.RedactedData != "" {
				msg.AppendRedactedReasoning(id, meta.RedactedData)
			}
		}
	}
	if googleData, ok := reasoning.ProviderMetadata[google.Name]; ok {
		if meta, ok := googleData.(*google.ReasoningMetadata); ok {
			msg.AppendThoughtSignature(id, meta.Signature, meta.ToolID)
		}
	}
	if openaiData, ok := reasoning.ProviderMetadata[openai.Name]; ok {
		if meta, ok := openaiData.(*openai.ResponsesReasoningMetadata); ok {
			msg.SetReasoningResponsesData(id, meta)
		}
	}
}
