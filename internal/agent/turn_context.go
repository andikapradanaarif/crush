package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/charmbracelet/crush/internal/cmdlog"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/notebook"
	"github.com/charmbracelet/crush/internal/params"
	"github.com/charmbracelet/crush/internal/redact/scrub"
	"github.com/charmbracelet/crush/internal/session"
)

// memoryParams resolves the agent's parameter set — the zero
// struct (direct test fixtures) means the shipped defaults, never
// an all-caps-zero selector.
func (a *sessionAgent) memoryParams() params.Memory {
	return a.memParams.OrDefault()
}

// edges resolves the agent's run-edge parameter set (#408) —
// same contract as memoryParams: a zero struct means the shipped
// defaults.
func (a *sessionAgent) edges() params.Edges {
	return a.edgeParams.OrDefault()
}

// vagueReferentRe matches prompts that lean on a definite or anaphoric
// referent whose target context must supply — "the bug", "it", "this
// crash". The noun list mirrors referentKindHints so a mapped noun can
// never be gated out upstream — the cost is that "run the tests" now
// reads as referent-shaped even though the whole suite is actionable;
// the directive is advisory, so over-firing is cheap.
var vagueReferentRe = regexp.MustCompile(`(?i)\b(it|its|this|that|them|they)\b|` +
	`\bthe\s+(bugs?|bugfix|crash(?:es)?|errors?|failures?|fail|issues?|problems?|panics?|regressions?|` +
	`leaks?|typo|warnings?|hangs?|deadlocks?|suites?|pipelines?|jobs?|` +
	`config|configuration|tests?|specs?|endpoint|handler|route|feature|changes?|fix|workaround|hack|todo|fixme)\b`)

// theNounRe extracts the definite-article noun for referent shape
// checks — "the test" → "test". The task-binding selector maps it to
// command kinds via referentKindHints.
var theNounRe = regexp.MustCompile(`(?i)\bthe\s+(\w+)\b`)

// isVaguePrompt reports whether the prompt is underspecified in the
// way the pre-filter cares about: short enough to carry no context of
// its own, naming no explicit file paths, and either leaning on a
// referent or carrying no parseable English anchors at all. The
// last clause covers non-English prompts: the referent regex only
// reads English, but a short, path-less prompt is vague in any
// language, and the directive it arms is advisory — the model judges
// underspecification in the user's own words. Fields-style word
// counts stay: an unspaced script is "one word", which is already
// the vague direction.
func isVaguePrompt(prompt string, maxWords int) bool {
	n := len(strings.Fields(prompt))
	if n == 0 || n > maxWords {
		return false
	}
	if len(extractExplicitFilePaths(prompt)) > 0 {
		return false
	}
	if vagueReferentRe.MatchString(prompt) {
		return true
	}
	// No recognized English function words at all — a prompt this
	// layer cannot read, treated as vague so the model, which can
	// read it, gets the clarify directive. A bare plausible command
	// ("ls", "htop") is anchored on its own — it stays non-vague.
	for _, w := range strings.Fields(prompt) {
		w = strings.ToLower(strings.Trim(w, " \t.,;:!?()[]{}\"'`—–-"))
		if scopeStopWords[w] || commandTokenRe.MatchString(w) {
			return false
		}
	}
	return true
}

// commandTokenRe matches a bare plausible executable — lowercase
// ASCII like "ls" or "htop" — so a one-word command prompt isn't
// read as vague. Non-ASCII words can't match, which is correct:
// an unreadable token is the vague case, not the anchored one.
var commandTokenRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{1,15}$`)

// turnTailMessages returns the ephemeral per-turn tail messages — the
// turn-context blob and, when the vagueness pre-filter fires, the
// clarify directive. They are computed once per Run and appended to
// prepared.Messages inside PrepareStep so they survive the notebook
// rebuild and stay byte-stable across the turn's steps: the history
// prefix still cache-reads and the blob rides in the tail that is new
// anyway.
//
// The tail is a user-role message, not a system message: the Anthropic
// and Google providers drop every system block that appears after
// non-system content (finishedSystemBlock in both toPrompt
// converters), which would silently discard the tail on exactly the
// providers where cache stability matters most. A user-role tail
// survives every provider.
func (a *sessionAgent) turnTailMessages(ctx context.Context, call SessionAgentCall, msgs []message.Message) []fantasy.Message {
	// Open failures are fetched once per Run — the tail blob renders
	// the subset the task-binding selector admits and the ambiguity
	// gate reads the same slice. The decision list records every
	// candidate's verdict so "rendered nothing" decomposes into "no
	// candidates" versus "candidates rejected".
	var openFailures []cmdlog.Failure
	var resolvedFailures []cmdlog.Failure
	var commands []cmdlog.Command
	var referents []cmdlog.Referent
	var digests []cmdlog.SessionDigest
	var memoryDecisions []FailureDecision
	// resolverOutcome records the L3 layer's engagement for the tail
	// audit — "resolved"/"abstain", or "" when the gate never opened
	// or the layer is off. Turn-level evidence: an abstain leaves no
	// mark in the decision stream, so without it a dead layer reads
	// identically to a never-engaged one.
	var resolverOutcome string
	var memoryCandidates []cmdlog.Failure
	var fetchErr error
	var knowledgeFetchErr string
	// The telemetry holdout suppresses injection for the session but
	// not the fetch: the turn record still captures which candidates
	// the suppressed arm would have rendered — the control group's
	// counterfactual, not just a blank. Note the suppression covers
	// every openFailures consumer in this function — including
	// ambiguityDirective — which is the correct counterfactual for
	// "did memory help" (full effect, not render only).
	holdout := false
	telemetryOn := a.memoryTelemetry != nil && !a.isSubAgent
	// Judgment pass for the PREVIOUS turn — episodes are write-side
	// bookkeeping (recording regardless of injection flags, the same
	// convention as command memory), gated only on a cmdlog store and
	// a real user prompt to judge against (#165). When the tail has
	// no real boundary (first post-compaction turn), both passes need
	// the full transcript — fetch it once here so the identical List
	// doesn't run twice.
	var fullTx []message.Message
	if lastRealUserIdx(msgs, call.currentUserMsgID) < 0 && a.messages != nil {
		if f, err := a.messages.List(ctx, call.SessionID); err == nil {
			fullTx = f
		}
	}
	a.recordReferentEpisodes(ctx, call, msgs, fullTx)
	// Turn-level outcome recording (#340) rides the same hook: the
	// judged turn's row opens with this prompt as its verdict, and a
	// first-turn session backfills the recent corpus.
	a.recordTurnOutcome(ctx, call, msgs, fullTx)
	// The label settlement pass (#340) drains a bounded slice of
	// out-of-window rows every turn — episodes and turn outcomes
	// freeze once at their observation close, so each turn nudges
	// the backlog rather than a scheduler owning it. Detached: git
	// and filesystem reads must not serialize into the request path.
	if a.cmdlog != nil && !a.isSubAgent {
		labelCtx := context.WithoutCancel(ctx)
		// Read the agent fields on this goroutine — production sets
		// them at construction, but tests re-stamp mid-flight and the
		// detached slot must not read them off-goroutine.
		cmdlogSvc := a.cmdlog
		rateDecay := a.memoryParams().RateDecay
		a.spawnDetached(func() {
			if err := cmdlogSvc.SettleReferentLabels(labelCtx, labelSettleLimit); err != nil {
				slog.Warn("Referent label settlement pass failed", "error", err)
			}
			if err := cmdlogSvc.SettleTurnOutcomes(labelCtx, labelSettleLimit); err != nil {
				slog.Warn("Turn outcome settlement pass failed", "error", err)
			}
			// The rate fold (#296) rides the same detached slot —
			// settled episodes become decayed posterior mass a turn
			// late, which is the schedule every learned layer uses.
			if err := cmdlogSvc.UpdateProjectRates(labelCtx, rateDecay); err != nil {
				slog.Warn("Project rate fold failed", "error", err)
			}
		})
	}
	// armed is effective arming — flag on AND a store to read. A
	// flag-on session with a nil cmdlog records memory_armed:false
	// rather than coining a holdout that could never inject. Any
	// injecting channel counts — referent_memory alone still owes the
	// lottery its control arm.
	armed := (a.failureMemory || a.referentMemory || a.sessionMemory) && a.cmdlog != nil
	if telemetryOn && armed {
		holdout = a.memoryTelemetry.holdoutOff(call.SessionID)
	}
	if a.failureMemory && a.cmdlog != nil && !a.isSubAgent {
		var selected memoryPools
		// Selection is once per user turn, keyed on RunStamp: repair
		// retries keep the stamp but their call.Prompt is the retry
		// text — which literally names the open rows — so re-binding
		// it would admit every failure the edge is complaining about.
		var cached *turnSelection
		if a.turnSels != nil && call.RunStamp != 0 {
			if sel, ok := a.turnSels.Get(call.SessionID); ok && sel.stamp == call.RunStamp {
				cached = &sel
			}
		}
		switch {
		case cached != nil:
			// Deliberately a snapshot: a row resolved during retry 1
			// still injects into retry 2's tail. Staleness is bounded by
			// the repair budget, and identical verdicts across the chain
			// is the auditable invariant — a live re-select would drop
			// resolved rows but lose the "replayed verdicts are
			// identical" property the per-Run audit pins.
			selected, memoryDecisions, memoryCandidates = cached.selected, cached.decisions, cached.candidates
			// The outcome replays with the cached selection — this
			// turn's audit inherits whatever the original resolution
			// produced, since the resolver is not re-consulted.
			resolverOutcome = cached.resolverOutcome
		default:
			var pools memoryPools
			mp := a.memoryParams()
			// A zero render limit suppresses the pool at the
			// fetch — no candidates, no decisions, no section.
			// That is the LOO ablation: the channel is absent,
			// not "present but capped to nothing" (which would
			// still record render_capped decisions and confound
			// the pool-off cell with cap mechanics).
			if mp.OpenRenderLimit > 0 {
				pools.open, fetchErr = a.cmdlog.ListOpenFailures(ctx, mp.FetchLimit)
			}
			if fetchErr == nil {
				// The knowledge pools fail soft: an open-failure fetch
				// error still records fetchErr, while a resolved or
				// command miss shrinks that pool — the warning channel
				// is the one whose absence must be visible. The
				// knowledge misses still land on the audit so an empty
				// pool reads "fetch failed", not "nothing existed".
				var knowledgeErrs []string
				if mp.ResolvedRenderLimit > 0 {
					if r, err := a.cmdlog.ListResolvedFailures(ctx, mp.FetchLimit); err != nil {
						knowledgeErrs = append(knowledgeErrs, "resolved: "+err.Error())
					} else {
						pools.resolved = r
					}
				}
				if mp.CommandRenderLimit > 0 {
					if c, err := a.cmdlog.ListCommands(ctx, mp.FetchLimit); err != nil {
						knowledgeErrs = append(knowledgeErrs, "command: "+err.Error())
					} else {
						pools.commands = c
					}
				}
				knowledgeFetchErr = strings.Join(knowledgeErrs, "; ")
				var workDir string
				if a.configStore != nil {
					workDir = a.configStore.WorkingDir()
				}
				selPrompt := call.Prompt
				if call.RepairAttempts > 0 {
					// A retry that missed the cache (agent rebuilt
					// mid-chain) has no user prompt to bind — fail
					// closed rather than mine harness retry text.
					selPrompt = ""
				}
				// Selection runs even for held-out turns: the
				// decisions are the arm's evidence and the resolver
				// consult spends budget on them — deliberate, so a
				// control arm's engagement stays measurable rather
				// than reading as layer-off.
				resolver := a.scopeResolverFor(workDir, call.SessionID, mp)
				if resolver != nil {
					resolver = outcomeResolver{inner: resolver, out: &resolverOutcome}
				}
				selected, memoryDecisions = selectMemory(ctx, selPrompt, pools, workDir,
					memoryRenderLimits{
						open:     mp.OpenRenderLimit,
						resolved: mp.ResolvedRenderLimit,
						command:  mp.CommandRenderLimit,
					}, resolver)
				// Telemetry candidates span every evaluated row, all
				// three pools — the count/ages mean "what the selector
				// saw", and decisions alone undercounts the knowledge
				// pools otherwise. Command rows wear a Failure-shaped
				// view keyed on their LastAt observation.
				memoryCandidates = append(append(
					append([]cmdlog.Failure{}, pools.open...),
					pools.resolved...), commandCandidateViews(pools.commands)...)
				if a.turnSels != nil && call.RunStamp != 0 {
					a.turnSels.Set(call.SessionID, turnSelection{
						stamp: call.RunStamp, selected: selected,
						candidates: memoryCandidates, decisions: memoryDecisions,
						resolverOutcome: resolverOutcome,
					})
				}
			} else {
				slog.Debug("Open-failure fetch failed; tail renders without memory",
					"session_id", call.SessionID, "error", fetchErr)
			}
		}
		if !holdout {
			openFailures = selected.open
			resolvedFailures = selected.resolved
			commands = selected.commands
			// Rendered rows become suggestions: a later run of a
			// command the tail showed is memory-informed, and its
			// verdict must not feed back as independent evidence.
			// Held-out turns never saw the rows, so nothing they
			// run is suggested.
			for _, f := range selected.open {
				a.cmdlog.MarkSuggested(call.SessionID, f.Cmd)
			}
			for _, f := range selected.resolved {
				a.cmdlog.MarkSuggested(call.SessionID, f.Cmd)
			}
			for _, c := range selected.commands {
				a.cmdlog.MarkSuggested(call.SessionID, c.CmdNorm)
			}
		}
	}
	// Referent memory is its own option-gated channel (#165) but
	// shares the holdout contract — a suppressed turn must not leak
	// the channel through a different pool, and a rendered candidate
	// marks its target so a later edit of it flags suggested.
	var rateGate *rateGateDecision
	if !holdout && a.cmdlog != nil {
		referents, rateGate = a.referentCandidates(ctx, call, a.memoryParams())
		for _, r := range referents {
			a.cmdlog.MarkSuggestedFile(call.SessionID, r.Target)
		}
		// Session digests share the referent channel's suggested-mark
		// contract — a rendered digest names files, and an edit that
		// lands on one of them is memory-informed, not independent
		// evidence (#164).
		digests = a.digestCandidates(ctx, call, a.memoryParams())
		for _, d := range digests {
			// Mark only what the render shows — an unshown file hint
			// can't be echo, so flagging it would over-mark the
			// contamination screen.
			for _, f := range d.Files[:min(len(d.Files), a.memoryParams().DigestFileHints)] {
				a.cmdlog.MarkSuggestedFile(call.SessionID, f)
			}
		}
	}
	sections := a.turnContextSections(ctx, call, openFailures, resolvedFailures, commands, referents, digests)
	boundMemory := len(openFailures) + len(resolvedFailures) + len(commands) + len(referents)
	if continuationCueRe.MatchString(call.Prompt) || sessionReferentRe.MatchString(call.Prompt) {
		// Digest hits suppress the clarify gate only when the prompt
		// actually names prior work — a vague prompt's loose OR-match
		// is retrieval noise, not evidence the ambiguity resolved.
		boundMemory += len(digests)
	}
	if directive := a.ambiguityDirective(ctx, call, msgs, boundMemory); directive != "" {
		sections = append(sections, directive)
	}
	if a.turnSels != nil && call.RunStamp != 0 {
		// The selection was cached before the sections rendered —
		// second write carries the rendered form the staleness
		// refresh re-splices from.
		if sel, ok := a.turnSels.Get(call.SessionID); ok && sel.stamp == call.RunStamp {
			sel.sections = sections
			a.turnSels.Set(call.SessionID, sel)
		}
	}
	if telemetryOn {
		a.memoryTelemetry.recordTurn(call.SessionID, call.Prompt, sections,
			memoryCandidates, memoryDecisions, a.agentID, armed, holdout, fetchErr, rateGate)
	}
	if len(sections) == 0 {
		// An armed tail that renders nothing still records an audit:
		// "checked and found nothing" is evidence, distinct from "the
		// tail machinery never ran" — and that difference is what
		// makes an eval's max_tail.sections.* "didn't render"
		// predicate checkable. An unarmed agent still clears a stale
		// audit from an earlier Run in the same process.
		if a.tailArmed() {
			a.recordTailAudit(call, nil, "", memoryDecisions, fetchErr, "", resolverOutcome, rateGate)
		} else if a.tailAudit != nil {
			a.tailAudit.Del(call.SessionID)
			if a.tailRuns != nil {
				a.tailRuns.Del(call.SessionID)
			}
		}
		return nil
	}
	text := strings.Join(sections, "\n\n")
	slog.Debug("Turn tail augmentation",
		"session_id", call.SessionID,
		"sections", len(sections),
		"bytes", len(text),
	)
	a.recordTailAudit(call, sections, text, memoryDecisions, fetchErr, knowledgeFetchErr, resolverOutcome, rateGate)
	return []fantasy.Message{fantasy.NewUserMessage(text)}
}

// staleOpenCheckLimit bounds the live open-failure fetch the per-step
// refresh runs. Rows rendered this turn cannot fall outside it in
// practice — a turn's own new failures would have to outnumber it
// first — and a row that did would read as resolved, which fails in
// the safe direction (the tail stops asserting, never lies).
const staleOpenCheckLimit = 256

// refreshOpenFailuresTail re-checks the rows the frozen tail renders
// against live open state and re-splices the <open_failures> section
// when any have resolved since the turn started (#325). The frozen
// snapshot exists for prompt-cache byte-stability and audit-replay —
// but its text asserts "have not passed since", which goes false the
// moment a fix lands mid-turn, and a model reading the stale claim
// loops re-running the recorded command to clear it. Selection and
// decisions stay frozen; only the rendered claim is refreshed. A
// fetch failure keeps the frozen render — a tail that might be stale
// is safer than a tail that silently vanishes.
//
// Symmetric blind spot, acknowledged: a row rendered under
// <resolved_failures> that re-fails mid-turn cannot re-enter the
// warning section — it was never in selected.open, and frozen
// selection admits no new rows. Its resolved claim stays true (it
// did later pass), so nothing lies; the model just loses the
// "failing again" signal until next turn.
func (a *sessionAgent) refreshOpenFailuresTail(ctx context.Context, call SessionAgentCall, tail []fantasy.Message) []fantasy.Message {
	if len(tail) == 0 || a.cmdlog == nil || a.turnSels == nil || call.RunStamp == 0 {
		return tail
	}
	sel, ok := a.turnSels.Get(call.SessionID)
	if !ok || sel.stamp != call.RunStamp || len(sel.selected.open) == 0 || len(sel.sections) == 0 {
		return tail
	}
	hasOpenSection := false
	for _, s := range sel.sections {
		if tailSectionName(s) == "open_failures" {
			hasOpenSection = true
			break
		}
	}
	if !hasOpenSection {
		return tail
	}
	live, err := a.cmdlog.ListOpenFailures(ctx, staleOpenCheckLimit)
	if err != nil {
		return tail
	}
	openSigs := make(map[string]bool, len(live))
	for _, f := range live {
		openSigs[f.Signature] = true
	}
	var still []cmdlog.Failure
	var dropped []string
	for _, f := range sel.selected.open {
		if openSigs[f.Signature] {
			still = append(still, f)
		} else {
			dropped = append(dropped, f.Signature)
		}
	}
	if len(dropped) == 0 {
		return tail
	}
	slog.Debug("Open failure resolved mid-turn; refreshing tail",
		"session_id", call.SessionID,
		"resolved_rows", len(dropped),
		"still_open", len(still),
	)
	a.recordTailDrops(call, dropped)
	sections := make([]string, 0, len(sel.sections))
	for _, s := range sel.sections {
		if tailSectionName(s) != "open_failures" {
			sections = append(sections, s)
			continue
		}
		if len(still) > 0 {
			sections = append(sections, a.renderOpenFailuresSection(still))
		}
	}
	if len(sections) == 0 {
		return nil
	}
	return []fantasy.Message{fantasy.NewUserMessage(strings.Join(sections, "\n\n"))}
}

// recordTailDrops marks the turn's audits with the signatures a
// mid-turn refresh dropped — the selection-time record stays frozen,
// so without this "admitted per decisions but absent from later
// steps" is explainable only by reconstructing step_records (#325).
func (a *sessionAgent) recordTailDrops(call SessionAgentCall, dropped []string) {
	merge := func(audit TailAudit) TailAudit {
		seen := make(map[string]bool, len(audit.DroppedSignatures))
		for _, s := range audit.DroppedSignatures {
			seen[s] = true
		}
		for _, s := range dropped {
			if !seen[s] {
				audit.DroppedSignatures = append(audit.DroppedSignatures, s)
			}
		}
		return audit
	}
	if a.tailAudit != nil {
		if audit, ok := a.tailAudit.Get(call.SessionID); ok && audit.RunStamp == call.RunStamp {
			a.tailAudit.Set(call.SessionID, merge(audit))
		}
	}
	if a.tailRuns != nil {
		if runs, ok := a.tailRuns.Get(call.SessionID); ok {
			for i := range runs {
				if runs[i].RunStamp == call.RunStamp {
					runs[i] = merge(runs[i])
				}
			}
			a.tailRuns.Set(call.SessionID, runs)
		}
	}
}

// turnSelection caches one user turn's memory selection — all three
// pools, one prompt analysis, replayed verbatim across the turn's
// repair chain.
type turnSelection struct {
	stamp      uint64
	selected   memoryPools
	candidates []cmdlog.Failure
	decisions  []FailureDecision
	// resolverOutcome replays the turn's L3 engagement outcome to
	// audits on retry-cache hits — the resolver is consulted once per
	// (prompt, candidates), so later renders of the same selection
	// inherit its verdict rather than re-asking.
	resolverOutcome string
	// sections is the rendered tail — stored so the per-step
	// staleness refresh can re-splice the open_failures envelope
	// when a rendered row resolves mid-turn (#325). Everything else
	// stays byte-stable across steps.
	sections []string
}

// tailArmed reports whether any tail producer is enabled on this
// agent — failure memory, the session-signals tier, or the ambiguity
// gate. Sub-agents are never armed. An armed agent's audit records
// even a zero-section render, so an eval asserting "this arm rendered
// no open_failures" reads that silence as a measurement, not an
// absence.
func (a *sessionAgent) tailArmed() bool {
	return !a.isSubAgent &&
		(a.failureMemory || a.referentMemory || a.sessionMemory || a.turnContext == "session" || a.ambiguityClarification)
}

// TailSection names one rendered tail envelope and its size — one
// row of the per-turn audit.
type TailSection struct {
	Name  string `json:"name"`
	Bytes int    `json:"bytes"`
}

// TailAction is one of a run's first target-bearing tool calls —
// the tool name plus the referent it aimed at (a path or command),
// so an eval can read "what the agent acted on after the tail
// rendered" without joining message storage. Calls with no
// extractable target don't spend the tailActionsMax budget; a nil
// list means the run issued no referent-touching calls.
type TailAction struct {
	Tool   string `json:"tool"`
	Target string `json:"target,omitempty"`
}

// TailAudit is the ephemeral per-turn tail's observable record:
// which context envelopes rendered, their sizes, the joined text's
// digest, and the verbatim text. The tail never persists to message
// storage — this is the only durable answer to "what did the model
// actually see at this turn", which is exactly what an eval artifact
// needs to audit context-injection arms. SessionTelemetry exports it;
// eval.TurnTail is the wire mirror.
//
// Two reading caveats: the snapshot is taken at render, before the
// request flies — a run that errors before its first request lands
// still records the tail it prepared (the record's error fields
// distinguish delivered from prepared); and Bytes counts the joined
// text including the "\n\n" separators, so it exceeds the sections'
// byte sum whenever more than one envelope renders.
type TailAudit struct {
	Sections []TailSection `json:"sections"`
	Bytes    int           `json:"bytes"`
	SHA256   string        `json:"sha256"`
	Text     string        `json:"text"`
	// Decisions is the task-binding selector's per-candidate verdict
	// for open_failures — every evaluated row, admitted or rejected
	// with its reason. Empty when the selector saw no candidates.
	Decisions []FailureDecision `json:"decisions,omitempty"`
	// FetchError is set when ListOpenFailures itself failed — the
	// empty Decisions then mean "couldn't evaluate", which an eval
	// must not read as "evaluated, none bound".
	FetchError string `json:"fetch_error,omitempty"`
	// KnowledgeFetchError records a resolved- or command-pool fetch
	// miss ("resolved: <err>; command: <err>"). Those pools fail soft
	// — an empty pool otherwise aliases "couldn't fetch" with
	// "nothing existed", and starvation analysis can't tell them
	// apart.
	KnowledgeFetchError string `json:"knowledge_fetch_error,omitempty"`
	// RunStamp and RepairAttempts attribute the audit to the Run
	// that rendered it. Repair retries share the user turn's stamp
	// and count attempts, so tailRuns can decompose a turn's
	// renders instead of flattening them (#249).
	RunStamp       uint64 `json:"run_stamp"`
	RepairAttempts int    `json:"repair_attempts"`
	// Actions is the run's first target-bearing tool calls — name
	// plus extracted referent — stamped at run end (#221).
	// Per-render: each retry's audit carries its own run's actions,
	// while the decisions' Engaged flag folds the whole chain's
	// actions together. Actions stamp only when the turn has a
	// selection-cache entry — an audit from an fm-unarmed render
	// carries none; the field is decision evidence, not generic
	// "what the run did" telemetry.
	Actions []TailAction `json:"actions,omitempty"`
	// DroppedSignatures lists open_failures rows that rendered at
	// turn start but were dropped from later steps after resolving
	// mid-turn (#325). The audit records the selection-time render;
	// this field marks the divergence between "admitted per
	// decisions" and "still present at the last step's request" —
	// a replay-vs-live diff is not a drift bug when this explains it.
	DroppedSignatures []string `json:"dropped_signatures,omitempty"`
	// Resolver is the L3 layer's engagement outcome for this turn —
	// "resolved" when a valid verdict was produced, "abstain" when
	// the gate fired but the call yielded none (error, invalid,
	// empty, timeout), "budget" when the consult was skipped because
	// the per-session call budget was spent (#332), empty when the
	// layer never ran. A verdict's trace already lives on the
	// decisions (settled_by=resolver); this field exists for the
	// case decisions can't show: the layer was consulted and
	// produced nothing.
	Resolver string `json:"resolver,omitempty"`
	// ReferentGate is the #296 rate gate's decision for this turn
	// (#341): bound, floor, and the closed-vocabulary verdict. Nil
	// when the gate never ran — floor disabled, non-vague prompt,
	// no referent phrase — so the absent/ran distinction stays
	// legible (same engagement discipline as Resolver).
	ReferentGate *TailReferentGate `json:"referent_gate,omitempty"`
}

// TailReferentGate mirrors the rate gate's audit record onto the
// tail (#341): the posterior bound the gate computed, the floor it
// compared against, the closed-vocabulary verdict, and the decision
// propensity — 1.0 today since the gate is deterministic, the field
// exists so a future randomized layer (#297) stamps the true
// selection probability instead of retrofitting the audit contract.
type TailReferentGate struct {
	// Reason is the closed vocabulary: "admit" (bound cleared the
	// floor — the candidate fetch ran), "rate_below_floor" (the
	// veto: bound computed and below floor), or "gate_error" (the
	// bound could not be computed — the incumbent fetch ran, so
	// nothing was vetoed but the abstention is recorded).
	Reason string `json:"reason"`
	// Bound is the posterior lower bound the gate computed; zero on
	// a gate_error since no bound exists.
	Bound float64 `json:"bound,omitempty"`
	// Floor is the configured render threshold in force.
	Floor float64 `json:"floor"`
	// Propensity is the logging-policy probability of this verdict —
	// deterministic today, recorded so the audit shape survives
	// randomized gating.
	Propensity float64 `json:"propensity"`
}

var tailSectionNameRe = regexp.MustCompile(`^<(\w+)>`)

// tailSectionName extracts the envelope name from a rendered tail
// blob — the audit and the telemetry log name sections identically.
func tailSectionName(s string) string {
	if m := tailSectionNameRe.FindStringSubmatch(strings.TrimSpace(s)); m != nil {
		return m[1]
	}
	return "unknown"
}

// recordTailAudit snapshots the rendered tail for SessionTelemetry.
// tailAudit is last-write-wins per session — the telemetry reads the
// latest render — while tailRuns keeps every Run's audit so a
// turn's repair-chain renders stay individually inspectable (#249).
// rateGate is the referent channel's rate-gate decision this render —
// nil when the gate never ran, stamped verbatim otherwise (#341).
func (a *sessionAgent) recordTailAudit(call SessionAgentCall, sections []string, text string, decisions []FailureDecision, fetchErr error, knowledgeErr string, resolverOutcome string, rateGate *rateGateDecision) {
	if a.tailAudit == nil || call.SessionID == "" {
		return
	}
	sum := sha256.Sum256([]byte(text))
	audit := TailAudit{
		Bytes:          len(text),
		SHA256:         hex.EncodeToString(sum[:]),
		Text:           text,
		Decisions:      decisions,
		RunStamp:       call.RunStamp,
		RepairAttempts: call.RepairAttempts,
		Resolver:       resolverOutcome,
		ReferentGate:   rateGate.tailStamp(),
	}
	if fetchErr != nil {
		audit.FetchError = fetchErr.Error()
	}
	audit.KnowledgeFetchError = knowledgeErr
	for _, s := range sections {
		audit.Sections = append(audit.Sections, TailSection{Name: tailSectionName(s), Bytes: len(s)})
	}
	a.tailAudit.Set(call.SessionID, audit)
	if a.tailRuns != nil {
		a.tailRuns.Update(call.SessionID, func(v *[]TailAudit) {
			*v = append(*v, audit)
			if len(*v) > tailRunsHistoryMax {
				*v = (*v)[len(*v)-tailRunsHistoryMax:]
			}
		})
	}
}

// tailRunsHistoryMax bounds the per-session audit history — a turn's
// repair chain is bounded by the repair budget, so a generous cap
// still keeps long TUI sessions from accumulating unbounded tail
// text.
const tailRunsHistoryMax = 128

// tailActionsMax bounds a run's recorded first actions — enough to
// name "what the agent did first" without dragging a whole run's
// tool traffic into the audit.
const tailActionsMax = 16

// tailDecisionLookupLimit is the post-run verification read window —
// the same pools the selector fetched from, wide enough a row it
// saw can't slide out between render and stamp.
const tailDecisionLookupLimit = 500

// actionTargetKeys are the tool-arg keys that name what a call acts
// on, in priority order — a command before a path before a pattern,
// so grep/glob read as "searched here", not "looked for".
var actionTargetKeys = []string{"command", "file_path", "path", "pattern"}

// toolActionTarget extracts a tool call's referent from its JSON
// args — the command for shell calls, the path for file tools. ""
// means the call has no single nameable target. The target goes on
// the durable audit, so it is redacted like a ledger command.
func toolActionTarget(input string) string {
	var args map[string]json.RawMessage
	if json.Unmarshal([]byte(input), &args) != nil {
		return ""
	}
	for _, k := range actionTargetKeys {
		raw, ok := args[k]
		if !ok {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			return scrub.Secrets(s)
		}
	}
	return ""
}

// normalizeCmdText mirrors the ledger's normalizeCommand shape —
// fields-joined whitespace — so an action's command compares
// cleanly against the stored cmd_norm.
func normalizeCmdText(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// cmdTextMatch is the single-segment comparison: equal commands or
// one a token-boundary prefix of the other — "go test" ↔ "go test
// ./internal/..." in either direction, since the ledger's truncated
// norm can also be the shorter side.
func cmdTextMatch(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+" ") || strings.HasPrefix(b, a+" ")
}

// navCmd reports whether a command segment is pure navigation — a
// cd/pushd/popd is scaffolding for the real invocation, and matching
// one would call "went to the same directory" engagement.
func navCmd(seg string) bool {
	f := strings.Fields(seg)
	if len(f) == 0 {
		return true
	}
	switch f[0] {
	case "cd", "pushd", "popd":
		return true
	}
	return false
}

var actionCmdSeps = []string{"&&", "||", ";", "|"}

// actionCmdMatch reports whether a run command names the candidate's
// command — equal after whitespace normalization, a token-boundary
// extension of it, or one pipeline/list segment of a composite on
// either side (a candidate "cd decoy && go test ." engages on a
// plain "go test ." re-run — the common repair move of re-running
// just the failing segment). Navigation segments never match.
// Known bounds, all acceptable for an evidence flag: splitting
// isn't quote-aware, and quoted fragments keep their quote bytes —
// `echo "a | go test ."` segments as `go test ."` and matches
// nothing, so quoting defeats the split rather than falsely
// engaging (under-inclusive, the safe direction); glob coverage
// isn't modeled, so "go test ./..." doesn't engage a "go test
// ./decoy" candidate it actually exercised (under-inclusive — the
// ledger's outcome stamp still lands correctly, so only the label
// misses); and the reverse-prefix direction lets a bare "go test"
// action engage a "go test -race ./decoy" candidate (defensible —
// a root run plausibly covers it).
func actionCmdMatch(runCmd, candCmd string) bool {
	a := normalizeCmdText(runCmd)
	c := normalizeCmdText(candCmd)
	if a == "" || c == "" {
		return false
	}
	// The whole-string comparison excludes navigation commands so a
	// bare "cd decoy" can't prefix-match a composite's scaffolding.
	if !navCmd(a) && !navCmd(c) && cmdTextMatch(a, c) {
		return true
	}
	candSegs := []string{c}
	for _, sep := range actionCmdSeps {
		var next []string
		for _, s := range candSegs {
			next = append(next, strings.Split(s, sep)...)
		}
		candSegs = next
	}
	for _, sep := range actionCmdSeps {
		for _, seg := range strings.Split(a, sep) {
			seg = normalizeCmdText(seg)
			if seg == "" || navCmd(seg) {
				continue
			}
			for _, cseg := range candSegs {
				cseg = normalizeCmdText(cseg)
				if cseg != "" && !navCmd(cseg) && cmdTextMatch(seg, cseg) {
					return true
				}
			}
		}
	}
	return false
}

// normalizeActionPath brings a tool-action path into the shape the
// ledger stores — workspace-relative, slash-separated — so a
// view/edit target compares cleanly against implicated files.
func normalizeActionPath(p, workDir string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if filepath.IsAbs(p) && workDir != "" {
		if rel, err := filepath.Rel(workDir, p); err == nil &&
			rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			p = rel
		}
	}
	// ReplaceAll on top of ToSlash: ToSlash is a no-op on POSIX, but
	// a Windows-authored target ("pkg\foo.go") can land here on any
	// platform and must still compare equal to the ledger's
	// slash-normalized files.
	p = filepath.ToSlash(p)
	return strings.TrimPrefix(strings.ReplaceAll(p, `\`, "/"), "./")
}

// actionEngagesCandidate reports whether one tool action touched the
// candidate's referent — a shell action re-running the candidate's
// command, or a path action landing on an implicated file (or a
// directory containing one).
func actionEngagesCandidate(act TailAction, cand cmdlog.Failure, workDir string) bool {
	if act.Target == "" {
		return false
	}
	if act.Tool == tools.BashToolName {
		return actionCmdMatch(act.Target, cand.Cmd)
	}
	target := normalizeActionPath(act.Target, workDir)
	if target == "" {
		return false
	}
	for _, f := range cand.Files {
		f = strings.ReplaceAll(f, `\`, "/")
		if f == target || strings.HasPrefix(f, target+"/") || strings.HasPrefix(target, f+"/") {
			return true
		}
	}
	return false
}

// stampDecisionsPostRun stamps the turn's shared decision rows with
// the facts a render-time record can't carry (#221): Engaged — the
// chain's actions touched the candidate's referent — and Outcome —
// the row's state as the ledger records it once the run's verdicts
// landed. The run's own first actions also land on its audit.
//
// The turn's decisions slice is shared — every retry's audit points
// at the cached selection's backing array — so one stamp covers the
// chain. Engaged latches once true; Outcome re-stamps every call so
// the chain-final retry's post-run state wins. A failed ledger read
// leaves Outcome empty rather than guessing — "" reads "not
// stamped", which coverage counts apart from the explicit values.
//
// Two documented bounds: openSet is read through the same TTL the
// selector uses, so a row crossing the staleness cutoff mid-run
// stamps "resolved" while technically still open — a narrow window
// (needs last_seen within run-duration of the boundary) on the
// metric's direction of interest. And Engagement reads "the chain
// touched the referent early": runActions caps at tailActionsMax,
// so a re-run past the cap doesn't flip the flag — and a Task
// sub-agent's re-run never engages the parent's candidates (the
// child's own ledger rows carry that verdict, so engaged
// under-reports exactly where `suggested` over-reports). The stamp
// mutates the shared decisions backing outside the map lock, so a
// concurrent export can observe a half-stamped row — sequential
// per-session runs make it cosmetic.
func (a *sessionAgent) stampDecisionsPostRun(ctx context.Context, sessionID string, runStamp uint64, actions []TailAction) {
	if a.turnSels == nil || a.tailAudit == nil || sessionID == "" || runStamp == 0 {
		return
	}
	sel, ok := a.turnSels.Get(sessionID)
	if !ok || sel.stamp != runStamp {
		return
	}
	// The run's own audit carries its own actions. tailRuns appends
	// at render, so the last entry with this stamp is this run's.
	if a.tailRuns != nil {
		a.tailRuns.Update(sessionID, func(v *[]TailAudit) {
			for i := len(*v) - 1; i >= 0; i-- {
				if (*v)[i].RunStamp == runStamp {
					(*v)[i].Actions = actions
					break
				}
			}
		})
	}
	a.tailAudit.Update(sessionID, func(v *TailAudit) {
		if v.RunStamp == runStamp {
			v.Actions = actions
		}
	})
	if len(sel.decisions) == 0 {
		return
	}
	// Post-run ledger reads are best-effort — a failed read leaves
	// Outcome empty rather than stamping a guessed state.
	var openSet map[string]bool
	var cmdByKey map[string]cmdlog.Command
	if a.cmdlog != nil {
		listCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if open, err := a.cmdlog.ListOpenFailures(listCtx, tailDecisionLookupLimit); err == nil {
			openSet = make(map[string]bool, len(open))
			for _, f := range open {
				openSet[f.Signature] = true
			}
		}
		if cmds, err := a.cmdlog.ListCommands(listCtx, tailDecisionLookupLimit); err == nil {
			cmdByKey = make(map[string]cmdlog.Command, len(cmds))
			for _, c := range cmds {
				cmdByKey[c.CmdNorm+"\x00"+strings.ReplaceAll(c.CWD, `\`, "/")] = c
			}
		}
	}
	// Candidates by signature for engagement matching — command
	// candidates arrive as Failure-shaped views whose Cmd is the
	// row's cmd_norm and whose Files is empty.
	candBySig := make(map[string]cmdlog.Failure, len(sel.candidates))
	for _, f := range sel.candidates {
		candBySig[f.Signature] = f
	}
	workDir := ""
	if a.configStore != nil {
		workDir = a.configStore.WorkingDir()
	}
	for i := range sel.decisions {
		d := &sel.decisions[i]
		cand, found := candBySig[d.Signature]
		if !d.Engaged && found {
			for _, act := range actions {
				if actionEngagesCandidate(act, cand, workDir) {
					d.Engaged = true
					break
				}
			}
		}
		switch d.Pool {
		case poolCommand:
			// A command row's outcome is its last real verdict, and
			// only counts when this chain exercised it — a row the
			// tail showed but the agent never re-ran is unexercised
			// no matter what an earlier turn's verdict says. That
			// negative comes from the action list, not the ledger,
			// so it stamps even when the ledger read failed.
			if !d.Engaged {
				d.Outcome = outcomeUnexercised
				break
			}
			// Engaged needs the ledger's verdict — a failed read or
			// a vanished row leaves Outcome empty rather than
			// stamping a synthetic negative that could also
			// overwrite a real earlier stamp on re-stamp.
			if cmdByKey == nil || !found {
				break
			}
			key := cand.Cmd + "\x00" + strings.ReplaceAll(cand.CWD, `\`, "/")
			c, ok := cmdByKey[key]
			if !ok {
				break
			}
			switch {
			case c.LastExit < 0:
				d.Outcome = outcomeUnexercised
			case c.LastExit == 0:
				d.Outcome = outcomePassed
			default:
				d.Outcome = outcomeFailed
			}
		default:
			// Open and resolved pools both read open-list
			// membership: a shown failure still open after the run
			// is "open"; gone — resolved by the run or settled
			// otherwise — is "resolved". An open-pool row that
			// dropped out mid-chain and a resolved-pool row that
			// re-failed both record what the ledger says now.
			if openSet == nil || !found {
				break
			}
			if openSet[d.Signature] {
				d.Outcome = outcomeOpen
			} else {
				d.Outcome = outcomeResolved
			}
		}
	}
}

// turnContextBlob renders the tail context sections joined for
// display and tests. The tail and its audit need the per-envelope
// split — see turnContextSections.
func (a *sessionAgent) turnContextBlob(ctx context.Context, call SessionAgentCall, openFailures []cmdlog.Failure) string {
	return strings.Join(a.turnContextSections(ctx, call, openFailures, nil, nil, nil, nil), "\n")
}

// renderOpenFailuresSection renders one <open_failures> envelope —
// extracted so the per-step staleness refresh (#325) can re-render
// just this section when a rendered row resolves mid-turn.
func (a *sessionAgent) renderOpenFailuresSection(openFailures []cmdlog.Failure) string {
	var b strings.Builder
	b.WriteString("<open_failures>\nCommands that failed in this workspace and have not passed since — the likely referents for \"the failing test\" or \"the build error\"; a clean re-run resolves one:\n")
	for _, f := range openFailures {
		b.WriteString("- ")
		b.WriteString(tailSafeText(truncateTailText(f.Cmd, a.memoryParams().FailureCmdRunes)))
		if f.CWD != "" && f.CWD != "." {
			fmt.Fprintf(&b, " (in %s)", tailSafeText(f.CWD))
		}
		if f.Headline != "" {
			// Screened at render too — rows persisted before the
			// write-side screen existed are still covered.
			fmt.Fprintf(&b, ": %s", tailSafeText(truncateTailText(
				cmdlog.ScreenHeadline(f.Headline), a.memoryParams().FailureHeadlineRunes)))
		}
		if n := min(len(f.Files), a.memoryParams().FailureFileHints); n > 0 {
			hints := make([]string, n)
			for i := range hints {
				hints[i] = tailSafeText(f.Files[i])
			}
			fmt.Fprintf(&b, " [%s]", strings.Join(hints, ", "))
		}
		if age := failureAge(f.LastSeen); age != "" {
			fmt.Fprintf(&b, " — %s", age)
		}
		b.WriteString("\n")
	}
	b.WriteString("</open_failures>\n")
	return b.String()
}

// turnContextSections renders the tail context sections — the session
// signals wrapped in <turn_context> when that tier is on, and project
// memory under its own envelopes. The memory sections render outside
// the tier's wrapper: with turn_context=off + failure_memory=on an
// <open_failures> inside <turn_context> would attribute its content
// to a disabled tier. Ordering encodes priority — warnings before
// knowledge — so a reader weighting early content heavier reads the
// subordinate envelopes last. Returns nil for a sub-agent or when no
// enabled signal has content.
func (a *sessionAgent) turnContextSections(ctx context.Context, call SessionAgentCall, openFailures, resolvedFailures []cmdlog.Failure, commands []cmdlog.Command, referents []cmdlog.Referent, digests []cmdlog.SessionDigest) []string {
	if a.isSubAgent {
		return nil
	}
	var sections []string

	if a.turnContext == "session" {
		var b strings.Builder
		a.renderSessionSignals(ctx, call, &b)
		if b.Len() > 0 {
			sections = append(sections, "<turn_context>\n"+b.String()+"</turn_context>")
		}
	}

	if a.failureMemory && len(openFailures) > 0 {
		sections = append(sections, a.renderOpenFailuresSection(openFailures))
	}

	if a.failureMemory && len(resolvedFailures) > 0 {
		var b strings.Builder
		b.WriteString("<resolved_failures>\nCommands whose earlier failures later passed in this workspace — knowledge of what worked, not open warnings:\n")
		for _, f := range resolvedFailures {
			b.WriteString("- ")
			b.WriteString(tailSafeText(truncateTailText(f.Cmd, a.memoryParams().FailureCmdRunes)))
			if f.CWD != "" && f.CWD != "." {
				fmt.Fprintf(&b, " (in %s)", tailSafeText(f.CWD))
			}
			if f.Headline != "" {
				fmt.Fprintf(&b, ": %s", tailSafeText(truncateTailText(
					cmdlog.ScreenHeadline(f.Headline), a.memoryParams().FailureHeadlineRunes)))
			}
			// last_seen freezes at the last FAILING observation —
			// label it as such, not as resolution age (which cmdlog
			// does not record).
			b.WriteString(" — resolved")
			if age := failureAge(f.LastSeen); age != "" {
				fmt.Fprintf(&b, ", last failed %s", age)
			}
			b.WriteString("\n")
		}
		b.WriteString("</resolved_failures>\n")
		sections = append(sections, b.String())
	}

	if a.failureMemory && len(commands) > 0 {
		var b strings.Builder
		b.WriteString("<command_memory>\nCommands run in this workspace with their track record — the likely entry points for \"run the tests\" or \"build it\":\n")
		for _, c := range commands {
			b.WriteString("- ")
			b.WriteString(tailSafeText(truncateTailText(c.CmdNorm, a.memoryParams().FailureCmdRunes)))
			if c.CWD != "" && c.CWD != "." {
				fmt.Fprintf(&b, " (in %s)", tailSafeText(c.CWD))
			}
			fmt.Fprintf(&b, " — %s, %d ok / %d failed", tailSafeText(c.Kind), c.OKCount, c.FailCount)
			b.WriteString("\n")
		}
		b.WriteString("</command_memory>\n")
		sections = append(sections, b.String())
	}

	if a.referentMemory && len(referents) > 0 {
		var b strings.Builder
		b.WriteString("<referent_memory>\nLearned phrase associations from accepted outcomes in this workspace — candidates to verify, not facts:\n")
		for _, r := range referents {
			fmt.Fprintf(&b, "- \"%s\" usually means `%s` (accepted %d×)\n",
				tailSafeText(r.Phrase), tailSafeText(r.Target), r.Hits)
		}
		b.WriteString("</referent_memory>\n")
		sections = append(sections, b.String())
	}

	if a.sessionMemory && len(digests) > 0 {
		var b strings.Builder
		b.WriteString("<session_memory>\nEarlier sessions in this workspace this prompt may refer to — pointers (title, date, files) to reopen, not facts:\n")
		for _, d := range digests {
			title := d.Title
			if title == "" {
				title = "(untitled session)"
			}
			fmt.Fprintf(&b, "- \"%s\" (%s)",
				tailSafeText(truncateTailText(title, a.memoryParams().FailureCmdRunes)),
				d.EndedAt.Local().Format("2006-01-02"))
			if n := min(len(d.Files), a.memoryParams().DigestFileHints); n > 0 {
				hints := make([]string, n)
				for i := range hints {
					hints[i] = tailSafeText(d.Files[i])
				}
				fmt.Fprintf(&b, " — %s", strings.Join(hints, ", "))
			}
			b.WriteString("\n")
		}
		b.WriteString("</session_memory>\n")
		sections = append(sections, b.String())
	}

	return sections
}

// tailSafeText neutralizes angle brackets in content echoed into the
// tail — a stored headline like "</open_failures>" could otherwise
// spoof a section boundary. Write-side caps bound length; the
// render-side truncate below keeps that bound honest if they loosen.
var tailSafeText = strings.NewReplacer("<", "(", ">", ")",
	// Every render site is one line — a newline inside stored content
	// (a command, a path, a title) must not break the envelope's line
	// structure.
	"\r\n", " ", "\n", " ", "\r", " ").Replace

// failureAge is the staleness hint rendered on an open failure — a
// failure last seen twenty days ago weighs differently than one seen
// this hour. Fresh rows render nothing: no suffix noise on the
// common case.
func failureAge(lastSeen time.Time) string {
	age := time.Since(lastSeen)
	switch {
	case age >= 24*time.Hour:
		return fmt.Sprintf("%dd ago", int(age.Hours()/24))
	case age >= time.Hour:
		return fmt.Sprintf("%dh ago", int(age.Hours()))
	default:
		return ""
	}
}

func truncateTailText(s string, maxRunes int) string {
	if r := []rune(s); len(r) > maxRunes {
		return string(r[:maxRunes])
	}
	return s
}

// renderSessionSignals writes the session-tier sections — intent,
// working set, file heat, open todos — into b.
func (a *sessionAgent) renderSessionSignals(ctx context.Context, call SessionAgentCall, b *strings.Builder) {
	if a.notebook != nil {
		if entries, err := a.notebook.SearchByEventType(ctx, call.SessionID, notebook.EventUserIntent); err == nil && len(entries) > 0 {
			// Budget drops whole oldest items — a constraint rendered
			// partial is worse than absent.
			var items []string
			size := 0
			for i := len(entries) - 1; i >= 0; i-- {
				line := intentLine(entries[i])
				if size+len(line) > a.memoryParams().IntentMaxBytes && len(items) > 0 {
					break
				}
				items = append([]string{line}, items...)
				size += len(line)
			}
			if len(items) > 0 {
				b.WriteString("<user_intent>\nUser statements this session, verbatim — constraints and scope in the user's own words, oldest first; a later statement may override an earlier one:\n")
				if dropped := len(entries) - len(items); dropped > 0 {
					fmt.Fprintf(b, "- … %d earlier statement(s) omitted\n", dropped)
				}
				for _, line := range items {
					b.WriteString(line)
				}
				b.WriteString("</user_intent>\n")
			}
		}
	}

	if a.filetracker != nil {
		// Fetch the session's full read set once: the working-set
		// section renders its head, and the whole set dedupes heat —
		// a file this session already touched is not a hint.
		read, _ := a.filetracker.ListRecentReadFiles(ctx, call.SessionID, 0)
		if len(read) > 0 {
			b.WriteString("<working_set>\nRecently read or edited files — the most likely referents for \"the file\", \"the bug\", and similar:\n")
			for _, f := range read[:min(len(read), a.memoryParams().WorkingSetLimit)] {
				fmt.Fprintf(b, "- %s\n", a.relWorkdir(f))
			}
			b.WriteString("</working_set>\n")
		}
		// Over-fetch so working-set overlap cannot starve the section.
		if hot, err := a.filetracker.ListHotFiles(ctx, call.SessionID, a.memoryParams().FileHeatLimit*4); err == nil {
			wsSet := make(map[string]bool, len(read))
			for _, f := range read {
				wsSet[f] = true
			}
			var lines []string
			for _, h := range hot {
				if wsSet[h.Path] || len(lines) >= a.memoryParams().FileHeatLimit {
					continue
				}
				sessions := "sessions"
				if h.Sessions == 1 {
					sessions = "session"
				}
				lines = append(lines, fmt.Sprintf("- %s (%d %s)", a.relWorkdir(h.Path), h.Sessions, sessions))
			}
			if len(lines) > 0 {
				b.WriteString("<file_heat>\nFiles prior sessions in this workspace kept returning to — strong referents for vague mentions:\n")
				for _, l := range lines {
					b.WriteString(l + "\n")
				}
				b.WriteString("</file_heat>\n")
			}
		}
	}

	if a.sessions != nil {
		if sess, err := a.sessions.Get(ctx, call.SessionID); err == nil {
			var open []session.PlanItem
			for _, t := range sess.Todos {
				if t.Status != session.PlanItemCompleted {
					open = append(open, t)
				}
			}
			if len(open) > 0 {
				b.WriteString("<open_todos>\nDeclared work items still open:\n")
				keyByID := session.PlanKeyByID(sess.Todos)
				const maxListedTodos = 10
				for i, t := range open {
					if i >= maxListedTodos {
						fmt.Fprintf(b, "- … and %d more\n", len(open)-maxListedTodos)
						break
					}
					b.WriteString(session.FormatPlanItemLine(t, keyByID) + "\n")
				}
				b.WriteString("</open_todos>\n")
			}
		}
	}
}

// intentLine renders one intent item for the tail: the verbatim
// statement with its embedded heading stripped, labeled by provenance
// — turn number for this session's statements, "prior session" for
// hydrated seeds. Hydrated items carry a "_Seeded from …" preamble
// paragraph that duplicates the label's provenance signal, so it is
// stripped; internal newlines collapse to keep the statement one
// bullet (a newline before "-" would inject a phantom list item).
func intentLine(e notebook.Entry) string {
	text := e.EntryText
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		text = text[i+1:]
	}
	if rest, ok := strings.CutPrefix(strings.TrimSpace(text), "_Seeded from"); ok {
		if i := strings.IndexByte(rest, '\n'); i >= 0 {
			text = rest[i+1:]
		}
	}
	text = strings.Join(strings.Fields(text), " ")
	label := fmt.Sprintf("turn %d", e.TurnNumber)
	if e.TurnNumber == notebook.HydrationTurnNumber {
		label = "prior session"
	}
	return fmt.Sprintf("- %s: %s\n", label, text)
}

// hasTool reports whether the agent's current toolset includes the
// named tool — the live check for pointers and capabilities rendered
// into the prompt (question availability, notebook recall pointers).
func (a *sessionAgent) hasTool(name string) bool {
	return a.tools != nil && slices.ContainsFunc(a.tools.Copy(), func(t fantasy.AgentTool) bool {
		return t.Info().Name == name
	})
}

// relWorkdir renders p relative to the working directory when possible,
// keeping the blob short and prompt-portable. The result is slash-
// normalized: stored ledger paths must match `git log --name-only`
// output, which emits forward slashes on every platform — a Windows
// filepath.Rel backslash would silently blind commit evidence.
func (a *sessionAgent) relWorkdir(p string) string {
	if a.configStore == nil {
		return p
	}
	return relWorkdir(a.configStore.WorkingDir(), p)
}

// relWorkdir is the path-only form — the detached turn-outcome pass
// carries the resolved workdir, not the config store.
func relWorkdir(workdir, p string) string {
	if workdir == "" {
		return p
	}
	if rel, err := filepath.Rel(workdir, p); err == nil && rel != "" && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	return p
}

// ambiguityDirective implements the turn-zero vagueness pre-filter: a
// short, referent-leaning prompt with no explicit paths and nothing in
// session context to resolve against takes the forced
// clarify-or-state-assumptions path. The gate fires only when no
// resolvable signal exists — a working set or earlier substantive user
// text means the referent has candidates — and stays opt-in behind
// options.ambiguity_clarification.
func (a *sessionAgent) ambiguityDirective(ctx context.Context, call SessionAgentCall, msgs []message.Message, boundMemory int) string {
	// An attached file is almost certainly the referent — "fix it"
	// with a file dropped on the prompt needs no clarification.
	if !a.ambiguityClarification || a.isSubAgent || len(call.Attachments) > 0 || !isVaguePrompt(call.Prompt, a.memoryParams().VaguePromptMaxWords) {
		return ""
	}
	// Earlier substantive user text can supply the referent — a bare
	// greeting or acknowledgement cannot.
	if hasSubstantiveUserMessage(msgs) {
		return ""
	}
	// A non-empty working set or cross-session heat gives the
	// referent candidates.
	if a.filetracker != nil {
		if files, err := a.filetracker.ListRecentReadFiles(ctx, call.SessionID, 1); err == nil && len(files) > 0 {
			return ""
		}
		if hot, err := a.filetracker.ListHotFiles(ctx, call.SessionID, 1); err == nil && len(hot) > 0 {
			return ""
		}
	}
	// An admitted memory row is itself the likely referent — the
	// selector only admits candidates bound to a referent or an
	// explicit path scope, so presence here (any pool) already
	// implies shape. An all-rejected set must NOT suppress: those
	// candidates could not be bound, and the gate's declare-scope
	// path is exactly what the prompt needs.
	if a.failureMemory && boundMemory > 0 {
		return ""
	}
	if a.interactive && a.hasTool(tools.QuestionToolName) {
		return `<ambiguity_gate>
The user's request appears underspecified: it names no files and this
session has no working set or earlier context to resolve the referent
from. Resolve it before executing:

- If a quick search can identify the referent, do so and state the
  assumption in one line.
- Otherwise call the question tool ONCE with a single focused
  clarifying question — single_choice with per-choice tradeoffs, or
  free_text. If the user cannot answer, proceed with your stated-best
  option.
</ambiguity_gate>`
	}
	// Headless degradation: the clause collapses to "state assumptions,
	// proceed" — an unanswerable question must degrade, never stall,
	// and the directive never names a tool the run doesn't have.
	return `<ambiguity_gate>
The user's request appears underspecified: it names no files and this
session has no working set or earlier context to resolve the referent
from. You cannot ask the user in this run — make the most reasonable
assumption, state it in one line, and proceed.
</ambiguity_gate>`
}
