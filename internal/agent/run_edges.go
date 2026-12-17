package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/charmbracelet/crush/internal/cmdlog"
	"github.com/charmbracelet/crush/internal/db"
	"github.com/charmbracelet/crush/internal/index"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/notebook"
	"github.com/charmbracelet/crush/internal/redact"
	"github.com/charmbracelet/crush/internal/toolclass"
)

// The shared repair-turn budget lives in params.Edges (#408) —
// MaxRepairAttempts bounds the harness-initiated follow-up turns
// permitted after the original turn. Every firing edge draws from
// this one counter — unbudgeted escalation is nagging. The loop
// detector is not a second bound: it resets per Run and sees a
// different signature each retry anyway.

// edgeOutcome is the recorded per-boundary result of one edge's
// evaluation — the edge_firings.outcome enum. A boundary with no row
// for an edge means clean, which stays distinguishable precisely
// because the non-firing outcomes (gated, suppressed, cleared,
// cancelled) are still recorded.
type edgeOutcome string

const (
	// edgeOutcomeFired means the trigger's prompt made the enqueued
	// retry — the marker stamp for once-per-crossing suppression
	// attaches only to this outcome.
	edgeOutcomeFired edgeOutcome = "fired"
	// edgeOutcomeSuppressed means the predicate held but a once-per-
	// crossing marker suppressed the firing.
	edgeOutcomeSuppressed edgeOutcome = "suppressed"
	// edgeOutcomeExhausted means the trigger fired at a boundary whose
	// repair budget was already spent — its note rendered instead of a
	// retry.
	edgeOutcomeExhausted edgeOutcome = "exhausted"
	// edgeOutcomeDegraded means the trigger escalated on a run that
	// can't ask the user — the resolve-side blocker report or logged
	// assumption is the terminal signal.
	edgeOutcomeDegraded edgeOutcome = "headless-degraded"
	// edgeOutcomeGated means the predicate held but the feature flag is
	// off — the flag gates acting, not measuring.
	edgeOutcomeGated edgeOutcome = "gated"
	// edgeOutcomeDeferred means the trigger lost the boundary's single
	// prompt slot to an escalation-family winner. Session-state
	// triggers ride the retry clone's deferred carrier to the next
	// boundary; step-bound losers record deferred and are dropped —
	// the escalate run's steps can't carry their evidence.
	edgeOutcomeDeferred edgeOutcome = "deferred"
	// edgeOutcomeCleared means the scan produced a trigger but resolve
	// dropped t.fire — a pending→clean verification — or a deferred
	// trigger's session-state evidence cleared during the escalation
	// turn.
	edgeOutcomeCleared edgeOutcome = "cleared"
	// edgeOutcomeCancelled covers the mid-scan-loop ctx.Err() case
	// (rows are written for every edge the loop didn't reach) and a
	// carried trigger landing on a StopTurn-ended boundary, where the
	// carrier can't take a retry slot.
	edgeOutcomeCancelled edgeOutcome = "cancelled"
	// edgeOutcomeOwnerStop means the boundary's initiating prompt was
	// an explicit owner stop command — edges scan for telemetry but
	// no trigger may enqueue a retry: a resume edge would restart
	// work the owner just halted.
	edgeOutcomeOwnerStop edgeOutcome = "owner-stop"
)

// edgeFamily splits prompt contention: an escalation-family prompt wins
// the boundary's single retry slot outright and every other trigger
// defers. It lives on the trigger, not the edge — the stall edge's
// replan branch is retry-family (a model-directed turn that fires
// headless) while its escalate branch is escalation-family.
type edgeFamily int

const (
	edgeFamilyRetry edgeFamily = iota
	edgeFamilyEscalate
)

// EdgeFiringStore is the narrow sqlc handle the run-edge seam writes
// firing rows and reads absolute turn ordinals through — *db.Queries
// satisfies it. Firings are harness telemetry, not notebook concepts,
// so the handle is threaded directly instead of riding a service.
type EdgeFiringStore interface {
	InsertEdgeFiring(ctx context.Context, arg db.InsertEdgeFiringParams) (int64, error)
	CountUserMessagesBySession(ctx context.Context, sessionID string) (int64, error)
}

// edgeInput is the finished-run state every edge's scan inspects. It is
// assembled once at the run boundary — after Stream returns, before the
// queue dequeues.
type edgeInput struct {
	result           *fantasy.AgentResult
	currentAssistant *message.Message
	// stalled records that the run ended because the loop detector's
	// StopWhen fired — the signature repetition signal the edge layer
	// turns into a replan/escalation turn instead of a silent stop.
	stalled bool
	// verifyLoop records that the run ended because the post-write
	// verify-streak detector's StopWhen fired — the write-then-
	// reverifying-forever signature (#329) that the identical-call
	// detector and the write-less burn-watch both miss.
	verifyLoop bool
	// turnSeq is the absolute ordinal of the run's initiating user
	// message among all user messages — the edge_firings key column.
	// Repair retries persist their prompts as user messages, so each
	// attempt's boundary gets a distinct ordinal.
	turnSeq int64
	// startedAt is when the run began — the reconcile edge compares
	// failure rows' FirstSeen against it to distinguish rows this run
	// introduced from pre-existing ones it re-observed.
	startedAt time.Time
	// foldedOwnerStop records that a queued owner message folded into
	// this run's context was a bare stop command. The worker saw it
	// and ended, so the boundary must not enqueue a repair behind the
	// stop's back — the initiating call.Prompt can't see folded text.
	foldedOwnerStop bool
}

// edgeTrigger is one edge's scan output: the evidence a retry prompt or
// exhaustion note renders from. The verification edge fills the check
// fields, the todos edge fills plan, the stall edge fills assistant and
// report, and fire marks whether the edge still wants a repair turn
// after resolve ran.
type edgeTrigger struct {
	failed    []gateCheckOutcome
	pending   []gateCheckOutcome
	observed  []observedBash
	plan      []planVerdict
	assistant *message.Message
	report    string
	// openFailures is the reconcile edge's evidence — the failure
	// rows this session last ran and last failed that are still open
	// at run end.
	openFailures []cmdlog.Failure
	fire         bool
	// family decides prompt contention between firing triggers; the
	// zero value is retry.
	family edgeFamily
	// variant disambiguates branches of one edge in the firing record
	// — the stall edge records replan vs escalate.
	variant string
	// hint is the scan-level outcome when the predicate held but the
	// edge can't or shouldn't act: gated and suppressed record the row
	// and skip resolve entirely; degraded still runs resolve (the
	// blocker-report/assumption append is the degrade path's work).
	hint edgeOutcome
	// detail is the trigger_detail column — compact structured
	// evidence for the firing record.
	detail string
	// sessionState marks evidence that re-scans from session state
	// rather than the finished run's steps — a deferred trigger whose
	// session-state evidence cleared during the escalation turn
	// records cleared instead of standing for a retry slot.
	sessionState bool
	// commit runs only when the trigger's prompt actually lands on
	// the enqueued retry — the reconcile edge's once-per-epoch mark
	// lives here so a deferred, exhausted, or cancelled firing
	// leaves its rows unseen and re-fires at the next boundary.
	// Suppression bounds reminders delivered, not verdicts recorded.
	commit func()
	// steps/inputTokens stash step-bound run evidence for resolve and
	// prompt rendering — resolve doesn't receive edgeInput.
	steps       []fantasy.StepResult
	inputTokens int64
	// writeSet is the run's write-class call targets — scanned from
	// the steps because filetracker records writes as reads and bash
	// mutations bypass it entirely.
	writeSet []string
	// checkpoint/mapSlice are the stall replan's re-orientation
	// payload — the latest notebook checkpoint and a project-index
	// slice over the touched dirs, pulled in resolve.
	checkpoint string
	mapSlice   string
	// goal is the escalation handoff's task line — the last
	// real-user prompt on the stored transcript, never the repair
	// prompt driving the escalate turn itself. Pulled in resolve
	// (#444).
	goal string
	// lastCheck is the last verdict-bearing check the run observed
	// — the verify-loop's kept-failing check, or whatever verdict
	// the run last produced before tripping. Nil when no check ran.
	lastCheck *observedBash
	// checkFallback is a decorator-minted check outcome (write-tool
	// verification metadata) used when no bash verdict exists — a
	// verify-loop that tripped on a decorator-run check.
	checkFallback *gateCheckOutcome
	// reviewBase is the git baseline the run started from, propagated
	// from the call — the fresh-review edge diffs against it so owner
	// edits and mid-turn commits stay separable from the agent's work.
	reviewBase *freshReviewState
}

// deferredTrigger is a firing trigger that lost its boundary's prompt
// slot to an escalation-family winner. It rides the retry clone's
// deferred field and merges back at the next boundary — prompt section
// if a retry slot is free, exhaustion note if the budget ran out,
// terminal note if the boundary ended on StopTurn.
type deferredTrigger struct {
	edge    runEdge
	trigger *edgeTrigger
}

// contender is a firing trigger awaiting its recorded outcome — fresh
// from scan or merged back from the deferred carrier.
type contender struct {
	edge     runEdge
	t        *edgeTrigger
	prompted bool
}

// A runEdge is a deterministic transition evaluated at the run boundary.
// scan inspects the finished run and returns a trigger candidate, or nil
// when the edge cannot apply — a non-nil trigger with a gated or
// suppressed hint records the would-have-fired verdict without acting.
// resolve performs the edge's deterministic work — running checks,
// persisting outcomes — and runs even when the trigger will not produce
// a retry (resolved evidence must land regardless); it may clear t.fire
// when resolution shows nothing to repair. prompt renders the
// retry-prompt section; note renders the budget-exhausted terminal line.
type runEdge struct {
	name    string
	scan    func(ctx context.Context, call SessionAgentCall, in edgeInput) *edgeTrigger
	resolve func(ctx context.Context, call SessionAgentCall, t *edgeTrigger)
	prompt  func(t *edgeTrigger) string
	note    func(t *edgeTrigger, attempts int) string
}

// runEdgeSet is the evaluated order: verification and todos are the
// original gate halves; stall converts a loop-detector stop into a
// replan-or-escalate turn; verify-loop does the same for a post-write
// verify-streak stop; burn-watch is the write-less spend tripwire;
// reconcile flags failure rows the run observed still open.
// All firing retry-family edges merge into ONE retry prompt — two edges
// each enqueueing a turn would double every repair. Escalation-family
// triggers win the slot outright and the rest defer.
//
// The order is load-bearing: verification resolves before todos
// scans. scanTodosEdge reads check verdicts from STORED tool-result
// metadata — final state, not the mark-time snapshot — which is only
// true because resolveVerificationEdge runs pending checks and
// FlushAlls their outcomes first. Reordering or parallelizing the
// set would make every pending check read as "has not resolved" and
// false-block evidence-bound items. The escalation-family first-wins
// rule is also order-sensitive: first in this order takes the slot.
func (a *sessionAgent) runEdgeSet() []runEdge {
	set := []runEdge{
		{
			name:    "verification",
			scan:    a.scanVerificationEdge,
			resolve: a.resolveVerificationEdge,
			prompt:  a.verificationRetrySection,
			note:    verificationExhaustNote,
		},
		{
			name:   "todos",
			scan:   a.scanTodosEdge,
			prompt: todosRetrySection,
			note:   todosExhaustNote,
		},
		{
			name:    "stall",
			scan:    a.scanStallEdge,
			resolve: a.resolveStallEdge,
			prompt:  stallPromptSection,
			note:    stallExhaustNote,
		},
		{
			name:    "verify-loop",
			scan:    a.scanVerifyLoopEdge,
			resolve: a.resolveVerifyLoopEdge,
			prompt:  verifyLoopPromptSection,
			note:    verifyLoopExhaustNote,
		},
		{
			name:    "burn-watch",
			scan:    a.scanBurnWatchEdge,
			resolve: a.resolveBurnWatchEdge,
			prompt:  burnWatchRetrySection,
			note:    burnWatchExhaustNote,
		},
		{
			// Reconcile runs late so its open-failure join observes
			// memory state after verification's resolve — a pending
			// check that passes writes through cmdlog and resolves
			// the row before the edge reads it.
			name:   "reconcile",
			scan:   a.scanReconcileEdge,
			prompt: reconcileRetrySection,
			note:   reconcileExhaustNote,
		},
		{
			// Fresh-review runs last: it judges the would-be-final
			// state — task, diff, check output — so it must see the
			// workspace after every other edge's resolve, and its
			// findings merge harmlessly into whatever repair turn
			// the boundary produces.
			name:    "fresh-review",
			scan:    a.scanFreshReviewEdge,
			resolve: a.resolveFreshReviewEdge,
			prompt:  freshReviewPromptSection,
			note:    freshReviewExhaustNote,
		},
	}
	// Per-edge enable flags (#408): a disabled edge still scans —
	// the flag gates firing, not measuring — so a trigger it would
	// have fired records gated, the same verdict the feature-flag
	// paths already produce (and, like them, resolve is skipped).
	edges := a.edges()
	for i, edge := range set {
		if edges.EdgeEnabled(edge.name) {
			continue
		}
		scan := edge.scan
		set[i].scan = func(ctx context.Context, call SessionAgentCall, in edgeInput) *edgeTrigger {
			t := scan(ctx, call, in)
			if t != nil && t.fire {
				t.fire = false
				t.hint = edgeOutcomeGated
			}
			return t
		}
	}
	return set
}

// runEdges evaluates every edge at the run boundary. Firing edges merge
// their evidence into one budgeted retry call, prepended ahead of queued
// prompts; every evaluated edge records an edge_firings row so "no row"
// keeps meaning "clean". Returns true when a retry was queued so the
// caller can suppress the finished notification, plus the call with its
// boundary mutations applied — burnWatched cleared on a writing run and
// the deferred carrier consumed — so a summarize-continue requeue of the
// same call doesn't carry stale edge state.
func (a *sessionAgent) runEdges(ctx context.Context, call SessionAgentCall, in edgeInput) (bool, SessionAgentCall) {
	if a.configStore == nil || in.result == nil || len(in.result.Steps) == 0 {
		// The entry guard skips scanning entirely — a carried trigger
		// landing here still deserves its cancelled row rather than
		// dying silently, and the carrier is consumed: a requeued
		// call must not re-merge a trigger already recorded dead.
		for _, d := range call.deferred {
			a.recordEdgeFiring(ctx, call, in, d.edge.name, d.trigger, edgeOutcomeCancelled)
		}
		call.deferred = nil
		return false, call
	}
	// A mutating call in the just-finished run resets the write-less
	// streak the burn-watch marker suppresses — the marker lives on
	// the call, so clearing it here keeps the clone unstamped.
	if call.burnWatched && runHasMutatingCall(in.result.Steps) {
		call.burnWatched = false
	}

	edges := a.runEdgeSet()
	clean := cleanStop(in)

	// Carried triggers merge back before any scan short-circuits,
	// keyed by edge so a fresh trigger can supersede them. They are
	// consumed — cleared from the returned call so a requeue doesn't
	// re-merge them at the next boundary. Note the merge contract:
	// only sessionState triggers ever ride the carrier, and their
	// "prompt if a slot is free" case resolves through the FRESH scan
	// — a carrier-eligible edge's scan re-derives its evidence from
	// session state, so a nil scan genuinely means resolved and the
	// carried trigger records cleared rather than taking a slot.
	carried := make(map[string]deferredTrigger, len(call.deferred))
	for _, d := range call.deferred {
		carried[d.edge.name] = d
	}
	call.deferred = nil

	if ctx.Err() != nil {
		// The boundary is already dead before any edge evaluated —
		// every edge records cancelled, carried triggers keep their
		// detail, and nothing enqueues.
		for _, edge := range edges {
			var t *edgeTrigger
			if d, ok := carried[edge.name]; ok {
				t = d.trigger
			}
			a.recordEdgeFiring(ctx, call, in, edge.name, t, edgeOutcomeCancelled)
		}
		return false, call
	}

	if isOwnerStopPrompt(call.Prompt) || in.foldedOwnerStop {
		// The owner told the run to stop. Edges still scan so the
		// would-have-fired verdict lands in telemetry, but resolve
		// never runs and no trigger takes a retry slot — a resume
		// edge here restarts work the owner just halted.
		for i, edge := range edges {
			t := edge.scan(ctx, call, in)
			if ctx.Err() != nil {
				a.recordEdgeFiring(ctx, call, in, edge.name, t, edgeOutcomeCancelled)
				a.recordCancelledBoundary(ctx, call, in, edges[i+1:], nil, nil, carried)
				return false, call
			}
			d, carriedOne := carried[edge.name]
			delete(carried, edge.name)
			if t == nil {
				if carriedOne {
					// The fresh scan re-derived the evidence and it
					// no longer holds — the carried trigger clears
					// rather than dying silently.
					a.recordEdgeFiring(ctx, call, in, edge.name, d.trigger, edgeOutcomeCleared)
				}
				continue
			}
			// A fresh trigger supersedes its carried twin. The
			// verdict is owner-stop unless the scan itself flagged
			// the trigger gated or suppressed.
			outcome := edgeOutcomeOwnerStop
			if t.hint == edgeOutcomeGated || t.hint == edgeOutcomeSuppressed {
				outcome = t.hint
			}
			a.recordEdgeFiring(ctx, call, in, edge.name, t, outcome)
		}
		for _, d := range carried {
			// Leftover carried entries name an edge no longer in the
			// set — cleared, matching the normal path's convention.
			a.recordEdgeFiring(ctx, call, in, d.edge.name, d.trigger, edgeOutcomeCleared)
		}
		return false, call
	}

	var contenders []contender
	// stillDeferred holds carried triggers that land on a non-clean
	// boundary — they can't take a retry slot here, but they ride the
	// retry clone forward if this boundary produces one, and only die
	// (cancelled row + terminal note) when it doesn't.
	var stillDeferred []deferredTrigger

	for i, edge := range edges {
		t := edge.scan(ctx, call, in)
		if ctx.Err() != nil {
			// Cancel landed inside scan — this edge's verdict (if
			// any) is cancelled, not real, and every edge after it
			// never evaluated.
			a.recordEdgeFiring(ctx, call, in, edge.name, t, edgeOutcomeCancelled)
			a.recordCancelledBoundary(ctx, call, in, edges[i+1:], contenders, stillDeferred, carried)
			return false, call
		}
		if t != nil && (t.hint == edgeOutcomeGated || t.hint == edgeOutcomeSuppressed) {
			// Flag-off or marker-suppressed: the predicate was still
			// evaluated — record the verdict and skip resolve, notes,
			// and the deferred merge entirely. A carried trigger for
			// the edge dies here unrecorded — the gated/suppressed row
			// holds the edge's (session, turn_seq, edge) key, so a
			// second row can't coexist; its earlier deferred row is
			// the audit trail.
			a.recordEdgeFiring(ctx, call, in, edge.name, t, t.hint)
			delete(carried, edge.name)
			continue
		}
		if t != nil {
			// A fresh trigger supersedes any carried one for this edge.
			delete(carried, edge.name)
			if edge.resolve != nil {
				edge.resolve(ctx, call, t)
				if ctx.Err() != nil {
					// Cancelled mid-resolution: enqueue nothing and
					// record cancelled rows for this edge (with its
					// trigger detail), every pending contender, every
					// carried trigger, and every un-scanned edge so
					// no-row=clean stays true.
					a.recordEdgeFiring(ctx, call, in, edge.name, t, edgeOutcomeCancelled)
					a.recordCancelledBoundary(ctx, call, in, edges[i+1:], contenders, stillDeferred, carried)
					return false, call
				}
			}
			if !t.fire {
				outcome := edgeOutcomeCleared
				if t.hint == edgeOutcomeDegraded {
					outcome = edgeOutcomeDegraded
				}
				a.recordEdgeFiring(ctx, call, in, edge.name, t, outcome)
				continue
			}
			contenders = append(contenders, contender{edge: edge, t: t})
			continue
		}
		// The fresh scan produced nothing — a carried trigger may still
		// stand for this edge.
		d, ok := carried[edge.name]
		if !ok {
			continue
		}
		delete(carried, edge.name)
		if !clean {
			// A non-clean boundary (StopTurn, loop stop) offers no
			// retry slot — the trigger stays pending until the
			// boundary's own retry decision is known.
			stillDeferred = append(stillDeferred, d)
			continue
		}
		// Clean boundary, fresh scan nil: the deferral resolved
		// itself — for session-state evidence the fresh scan IS the
		// re-check (nil = cleared), and a step-bound trigger that
		// reached the carrier anyway has stale evidence it cannot
		// re-fire on.
		a.recordEdgeFiring(ctx, call, in, edge.name, d.trigger, edgeOutcomeCleared)
	}
	// Any carried trigger left over names an edge no longer in the
	// set — record it cleared rather than dropping it silently.
	for _, d := range carried {
		a.recordEdgeFiring(ctx, call, in, d.edge.name, d.trigger, edgeOutcomeCleared)
	}

	// collectDeadDeferred records the terminal row for each carried
	// trigger whose boundary produced no retry to ride — cancelled
	// when the boundary died (StopTurn), exhausted when the budget
	// did — and returns its note edges/lines/reports for a single
	// merged exhaustion write.
	collectDeadDeferred := func(outcome edgeOutcome) (noteEdges, notes, reports []string) {
		for _, d := range stillDeferred {
			a.recordEdgeFiring(ctx, call, in, d.edge.name, d.trigger, outcome)
			if d.trigger.report != "" {
				reports = append(reports, d.trigger.report)
			}
			if d.edge.note == nil {
				continue
			}
			if n := d.edge.note(d.trigger, call.RepairAttempts); n != "" {
				notes = append(notes, n)
				noteEdges = append(noteEdges, d.edge.name)
			}
		}
		return noteEdges, notes, reports
	}
	if len(contenders) == 0 {
		edges2, notes2, reports2 := collectDeadDeferred(edgeOutcomeCancelled)
		a.writeRepairExhaustion(ctx, call, in.currentAssistant, edges2, notes2, reports2)
		return false, call
	}

	// Terminal evidence collects per firing trigger regardless of who
	// wins the prompt slot — exhaustion shows every edge's note.
	var notes, noteEdges, reports []string
	for _, c := range contenders {
		if c.edge.note != nil {
			if n := c.edge.note(c.t, call.RepairAttempts); n != "" {
				notes = append(notes, n)
				noteEdges = append(noteEdges, c.edge.name)
			}
		}
		// A firing trigger can still carry a structured report (the
		// stall edge's blocker summary) — budget exhaustion shows the
		// terse note but must not lose it.
		if c.t.report != "" {
			reports = append(reports, c.t.report)
		}
	}

	if call.RepairAttempts >= a.edges().MaxRepairAttempts {
		for _, c := range contenders {
			a.recordEdgeFiring(ctx, call, in, c.edge.name, c.t, edgeOutcomeExhausted)
		}
		// Carried triggers die with the budget too — merge their
		// notes into the same terminal write.
		deadEdges, deadNotes, deadReports := collectDeadDeferred(edgeOutcomeExhausted)
		noteEdges = append(noteEdges, deadEdges...)
		notes = append(notes, deadNotes...)
		reports = append(reports, deadReports...)
		// Budget exhausted: surface the terminal state on the final
		// assistant message — it is the last assistant message of the
		// run, so the text reaches RunComplete.Text for `crush run`.
		a.writeRepairExhaustion(ctx, call, in.currentAssistant, noteEdges, notes, reports)
		return false, call
	}

	// Escalation-family prompts win the single retry slot outright —
	// first in runEdgeSet order. Retry-family triggers keep
	// concatenating when no escalation fired; losers defer onto the
	// clone.
	winnerIdx := -1
	for i, c := range contenders {
		if c.t.family == edgeFamilyEscalate {
			winnerIdx = i
			break
		}
	}
	var winners, losers []contender
	if winnerIdx >= 0 {
		winners = contenders[winnerIdx : winnerIdx+1]
		losers = append(losers, contenders[:winnerIdx]...)
		losers = append(losers, contenders[winnerIdx+1:]...)
	} else {
		winners = contenders
	}

	var prompts []string
	for i := range winners {
		if p := winners[i].edge.prompt(winners[i].t); p != "" {
			prompts = append(prompts, p)
			winners[i].prompted = true
		}
	}
	if len(prompts) == 0 {
		// Defensive: every shipped firing edge renders a non-empty
		// prompt. An empty render records cleared rather than a
		// phantom firing; losers that lost the slot still record
		// deferred even though nothing carries them.
		for _, c := range winners {
			a.recordEdgeFiring(ctx, call, in, c.edge.name, c.t, edgeOutcomeCleared)
		}
		for _, c := range losers {
			a.recordEdgeFiring(ctx, call, in, c.edge.name, c.t, edgeOutcomeDeferred)
		}
		deadEdges, deadNotes, deadReports := collectDeadDeferred(edgeOutcomeCancelled)
		// Contender notes/reports collected for the exhaustion path
		// are still the boundary's terminal evidence — don't drop
		// them with the prompts.
		deadEdges = append(deadEdges, noteEdges...)
		deadNotes = append(deadNotes, notes...)
		deadReports = append(deadReports, reports...)
		a.writeRepairExhaustion(ctx, call, in.currentAssistant, deadEdges, deadNotes, deadReports)
		return false, call
	}

	// Clone the caller's call — ProviderOptions, sampling params,
	// NonInteractive, and OnAuthRefresh all carry through — with the
	// prompt replaced and the budget incremented. The same RunID keeps
	// the retry non-foldable and suppresses the premature RunComplete;
	// Accepted/acceptSeq are cleared so a cancel mark drops it.
	retry := call
	retryPrompt := strings.Join(prompts, "\n")
	// The edge advisor (#440): the deterministic judge already decided
	// this edge fired; the advisor reads the same evidence and
	// proposes one correction. Advisory only — a failed or empty call
	// changes nothing.
	if advice := a.adviseOnEdge(ctx, call, winners); advice != "" {
		retryPrompt += "\n\n" + advice
	}
	retry.Prompt = retryPrompt + repairRetryOutro
	retry.RepairAttempts++
	retry.Accepted = nil
	retry.acceptSeq = 0
	retry.deferred = nil
	var deadEdges, deadNotes, deadReports []string
	for _, c := range losers {
		// Only session-state evidence survives an escalation turn:
		// the escalate run's steps are new, so a step-bound trigger
		// riding the carrier would re-fire on stale evidence. Those
		// losers are dropped — still recorded deferred at the
		// boundary where they lost. Verification is the one loser
		// whose evidence is durable (failed verdicts persist on the
		// stored tool results), but re-firing on stored metadata
		// would re-litigate checks the escalation turn may already
		// have resolved — the verdict stays on the tool result the
		// transcript shows, so the drop is the right call.
		if c.t.sessionState {
			retry.deferred = append(retry.deferred, deferredTrigger{edge: c.edge, trigger: c.t})
			continue
		}
		// A step-bound loser (masked-stall replan losing to
		// burn-watch) is dropped, but its terminal evidence isn't —
		// the note/report still lands on the final assistant message
		// so the signal survives the lost slot.
		if c.t.report != "" {
			deadReports = append(deadReports, c.t.report)
		}
		if c.edge.note != nil {
			if n := c.edge.note(c.t, call.RepairAttempts); n != "" {
				deadNotes = append(deadNotes, n)
				deadEdges = append(deadEdges, c.edge.name)
			}
		}
	}
	// Carried triggers that found no slot at this non-clean boundary
	// ride forward — they survive to the next clean boundary.
	retry.deferred = append(retry.deferred, stillDeferred...)

	if ctx.Err() != nil {
		// Cancelled between verdict and enqueue: nothing runs, so
		// every contender records cancelled — a `fired` row for a
		// retry that never ran would be a telemetry lie. Carried
		// triggers die here too.
		for _, c := range contenders {
			a.recordEdgeFiring(ctx, call, in, c.edge.name, c.t, edgeOutcomeCancelled)
		}
		cancelEdges, cancelNotes, cancelReports := collectDeadDeferred(edgeOutcomeCancelled)
		cancelEdges = append(cancelEdges, deadEdges...)
		cancelNotes = append(cancelNotes, deadNotes...)
		cancelReports = append(cancelReports, deadReports...)
		a.writeRepairExhaustion(ctx, call, in.currentAssistant, cancelEdges, cancelNotes, cancelReports)
		return false, call
	}

	// The marker stamps on the clone before it enqueues — a fired
	// burn-watch suppresses the next crossing on this chain.
	for _, c := range winners {
		if c.prompted && c.edge.name == "burn-watch" {
			retry.burnWatched = true
		}
	}

	// The retry is enqueued before its outcomes are recorded — under
	// the session mutex with a final cancel check — so a `fired` row
	// only exists for a retry that actually landed on the queue.
	// Residual race: a cancel between the unlock and the dequeue can
	// still drop the queued retry via its cancel mark — the row
	// records that the edge fired and queued a retry, not that the
	// retry ran. A cancel landing inside this section records
	// cancelled for every contender instead.
	mu := a.sessionMu(call.SessionID)
	mu.Lock()
	if ctx.Err() != nil {
		mu.Unlock()
		for _, c := range contenders {
			a.recordEdgeFiring(ctx, call, in, c.edge.name, c.t, edgeOutcomeCancelled)
		}
		cancelEdges, cancelNotes, cancelReports := collectDeadDeferred(edgeOutcomeCancelled)
		cancelEdges = append(cancelEdges, deadEdges...)
		cancelNotes = append(cancelNotes, deadNotes...)
		cancelReports = append(cancelReports, deadReports...)
		a.writeRepairExhaustion(ctx, call, in.currentAssistant, cancelEdges, cancelNotes, cancelReports)
		return false, call
	}
	existing, _ := a.messageQueue.Get(call.SessionID)
	a.messageQueue.Set(call.SessionID, append([]SessionAgentCall{retry}, existing...))
	mu.Unlock()

	for _, c := range winners {
		outcome := edgeOutcomeFired
		if !c.prompted {
			outcome = edgeOutcomeCleared
		} else if c.t.commit != nil {
			// The retry enqueued carrying this prompt — commit is
			// where a landed firing acknowledges its evidence
			// (reconcile stamps its once-per-epoch mark here, never
			// at scan, so a losing or cancelled boundary can't
			// consume a reminder that was never rendered).
			c.t.commit()
		}
		a.recordEdgeFiring(ctx, call, in, c.edge.name, c.t, outcome)
	}
	for _, c := range losers {
		a.recordEdgeFiring(ctx, call, in, c.edge.name, c.t, edgeOutcomeDeferred)
	}
	for _, d := range stillDeferred {
		// A carried trigger that rode this boundary's retry forward
		// records deferred here too — the edge's lifecycle row for
		// this boundary is "still waiting", not clean.
		a.recordEdgeFiring(ctx, call, in, d.edge.name, d.trigger, edgeOutcomeDeferred)
	}
	a.writeRepairExhaustion(ctx, call, in.currentAssistant, deadEdges, deadNotes, deadReports)
	return true, call
}

// recordCancelledBoundary writes cancelled rows for the edges a
// mid-loop ctx.Err() prevented from reaching a verdict — the trigger
// whose resolve died, the pending contenders, the still-pending
// carried triggers, and every un-scanned edge. Writes run on a
// detached context: the insert must succeed even though the run
// context is dead.
func (a *sessionAgent) recordCancelledBoundary(ctx context.Context, call SessionAgentCall, in edgeInput, remaining []runEdge, pending []contender, deferred []deferredTrigger, carried map[string]deferredTrigger) {
	for _, c := range pending {
		a.recordEdgeFiring(ctx, call, in, c.edge.name, c.t, edgeOutcomeCancelled)
	}
	for _, d := range deferred {
		a.recordEdgeFiring(ctx, call, in, d.edge.name, d.trigger, edgeOutcomeCancelled)
	}
	for _, edge := range remaining {
		// A trigger parked on the carrier for an un-scanned edge
		// still carries its detail.
		var t *edgeTrigger
		if d, ok := carried[edge.name]; ok {
			t = d.trigger
		}
		a.recordEdgeFiring(ctx, call, in, edge.name, t, edgeOutcomeCancelled)
	}
	for _, d := range carried {
		// Leftover entries name edges no longer in the set —
		// unreachable today (every carried trigger is a set member)
		// but the post-loop path records them; the cancel path
		// shouldn't leak the row.
		if !slices.ContainsFunc(remaining, func(e runEdge) bool { return e.name == d.edge.name }) {
			a.recordEdgeFiring(ctx, call, in, d.edge.name, d.trigger, edgeOutcomeCancelled)
		}
	}
}

// detachedWriteCtx detaches boundary evidence writes from a dying run
// context — a cancel mid-boundary must not lose terminal evidence —
// bounded so a hung write can't stall the boundary itself.
func detachedWriteCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
}

// recordEdgeFiring writes one edge_firings row for an evaluated edge —
// INSERT OR IGNORE makes the write idempotent within a boundary, and
// the in-memory counter only advances on a real insert. Writes run on
// a detached context: a cancel landing between the mid-loop ctx.Err()
// check and the outcome writes must not lose the row — an unrecorded
// fired edge reads as clean and breaks the invariant.
func (a *sessionAgent) recordEdgeFiring(ctx context.Context, call SessionAgentCall, in edgeInput, edgeName string, t *edgeTrigger, outcome edgeOutcome) {
	if a.edgeStore == nil {
		return
	}
	turnSeq := in.turnSeq
	if turnSeq == 0 && call.RunStamp != 0 {
		// The user-message count failed — key the row off the run
		// stamp and repair attempt instead of collapsing every
		// edge's rows onto turn_seq=0 and letting INSERT OR IGNORE
		// eat them. The stamp is chain-shared, so the attempt index
		// disambiguates boundaries inside the chain; the negative
		// keeps the fallback out of the real ordinal range. The mask
		// bounds the product inside int64. The ×8 stride assumes
		// RepairAttempts stays under the repair-attempts bound
		// (max 7) — widen the stride if the budget ever grows past
		// it.
		turnSeq = -((int64(call.RunStamp)%(1<<40))*8 + int64(call.RepairAttempts))
	} else if turnSeq == 0 {
		// Both the count and the stamp failed — the row dedupes into
		// every other boundary's. Warn so the silent loss is at
		// least visible in logs.
		slog.Warn("Edge firing row keyed at turn_seq 0", "session_id", call.SessionID, "edge", edgeName)
	}
	params := db.InsertEdgeFiringParams{
		SessionID:      call.SessionID,
		TurnSeq:        turnSeq,
		Edge:           edgeName,
		RepairAttempts: int64(call.RepairAttempts),
		Outcome:        string(outcome),
		RunStamp:       int64(call.RunStamp),
	}
	if t != nil {
		params.Variant = t.variant
		params.TriggerDetail = t.detail
	}
	// Detached so a mid-boundary cancel can't lose the row, but
	// bounded — a hung write must not stall the boundary.
	wctx, cancel := detachedWriteCtx(ctx)
	defer cancel()
	n, err := a.edgeStore.InsertEdgeFiring(wctx, params)
	if err != nil {
		slog.Warn("Failed to record edge firing", "error", err, "session_id", call.SessionID, "edge", edgeName)
		return
	}
	if n == 0 || a.edgeStats == nil {
		return
	}
	// Copy-on-write: SessionTelemetry iterates the stored map from
	// another goroutine, so the counter is never mutated in place.
	m, _ := a.edgeStats.Get(call.SessionID)
	next := make(map[string]int, len(m)+1)
	for k, v := range m {
		next[k] = v
	}
	next[edgeName+":"+string(outcome)]++
	a.edgeStats.Set(call.SessionID, next)
}

// edgeTurnSeq returns the absolute ordinal of the user message that
// initiated this run — the count of user-role messages taken just after
// the run's own message lands, before folded queued prompts add
// non-initiating user messages mid-run. Zero when the firing store is
// absent or the count fails.
func (a *sessionAgent) edgeTurnSeq(ctx context.Context, sessionID string) int64 {
	if a.edgeStore == nil {
		return 0
	}
	n, err := a.edgeStore.CountUserMessagesBySession(ctx, sessionID)
	if err != nil {
		slog.Warn("Failed to count user messages for edge firing turn sequence", "error", err, "session_id", sessionID)
		return 0
	}
	return n
}

// cleanStop reports whether the run ended on a genuine completion claim:
// the terminal step finished with reason stop, and no tool result halted
// the turn (a hook halt, permission denial, or question-tool answer is
// not a completion claim and is never gated).
func cleanStop(in edgeInput) bool {
	if in.result == nil || len(in.result.Steps) == 0 {
		return false
	}
	terminal := in.result.Steps[len(in.result.Steps)-1]
	if terminal.FinishReason != fantasy.FinishReasonStop {
		return false
	}
	for _, tr := range terminal.Content.ToolResults() {
		if tr.StopTurn {
			return false
		}
	}
	return true
}

// ownerStopPrompts is the explicit stop vocabulary — normalized
// whole-prompt matches only. Anything longer ("stop the server",
// "stop nginx") is task content, not a stop command, so exact-match
// against a small set keeps false positives at zero at the cost of
// missing phrasings outside the list — suppression is a courtesy,
// not a safety gate.
var ownerStopPrompts = map[string]bool{
	"stop":            true,
	"stop it":         true,
	"stop now":        true,
	"stop working":    true,
	"stop everything": true,
	"please stop":     true,
	"cancel":          true,
	"cancel it":       true,
	"abort":           true,
	"abort it":        true,
	"halt":            true,
	"enough":          true,
	"that's enough":   true,
	"thats enough":    true,
	"never mind":      true,
	"nevermind":       true,
}

// isOwnerStopPrompt reports whether the run's initiating prompt is a
// bare stop command — the owner telling the agent to halt, not task
// content. Normalization lowercases, collapses whitespace, and strips
// trailing punctuation so "Stop!" and "stop." both match.
func isOwnerStopPrompt(prompt string) bool {
	p := strings.ToLower(strings.TrimSpace(prompt))
	p = strings.TrimRight(p, ".!…")
	p = strings.Join(strings.Fields(p), " ")
	return ownerStopPrompts[p]
}

// endedOnStopTurn reports whether the run's terminal step carries a
// tool result flagged StopTurn — the question tool's pause-for-input.
func endedOnStopTurn(r *fantasy.AgentResult) bool {
	if r == nil || len(r.Steps) == 0 {
		return false
	}
	for _, tr := range r.Steps[len(r.Steps)-1].Content.ToolResults() {
		if tr.StopTurn {
			return true
		}
	}
	return false
}

// writeRepairExhaustion appends the merged exhaustion notes to the
// final assistant message so the terminal state is visible in the TUI
// and reaches RunComplete.Text for `crush run`. The label names the
// edges whose budget ran out.
func (a *sessionAgent) writeRepairExhaustion(ctx context.Context, call SessionAgentCall, currentAssistant *message.Message, edgeNames, notes, reports []string) {
	if currentAssistant == nil || len(notes) == 0 {
		return
	}
	for i, name := range edgeNames {
		edgeNames[i] = strings.ToUpper(name[:1]) + name[1:]
	}
	currentAssistant.AppendContent("\n\n" + strings.Join(edgeNames, ", ") + ": " + strings.Join(notes, " "))
	for _, report := range reports {
		currentAssistant.AppendContent("\n\n" + report)
	}
	// Detached like the firing rows: the terminal line must land even
	// when the run context is already dead — bounded so a hung write
	// can't stall the boundary.
	var cancel context.CancelFunc
	ctx, cancel = detachedWriteCtx(ctx)
	defer cancel()
	if err := a.messages.Update(ctx, *currentAssistant); err != nil {
		slog.Error("Failed to record repair exhaustion", "error", err, "session_id", call.SessionID)
	} else if err := a.messages.FlushAll(ctx); err != nil {
		// Same flush race as the outcome writes: a fast notebook
		// goroutine would generate this turn's entries without
		// the exhaustion line.
		slog.Error("Failed to flush repair exhaustion", "error", err, "session_id", call.SessionID)
	}
}

// --- verification edge ---

// scanVerificationEdge collects this run's write-tool verification
// entries. Pending checks start unfired: resolve decides whether any of
// them resolve to failed.
func (a *sessionAgent) scanVerificationEdge(_ context.Context, _ SessionAgentCall, in edgeInput) *edgeTrigger {
	if !cleanStop(in) {
		return nil
	}
	failed, pending, observed := scanVerification(in.result.Steps)
	if len(failed) == 0 && len(pending) == 0 {
		return nil
	}
	t := &edgeTrigger{
		failed:   failed,
		pending:  pending,
		observed: observed,
		fire:     len(failed) > 0,
	}
	t.detail = verificationDetail(t)
	return t
}

// verificationDetail is the trigger_detail for a verification firing —
// the failed/pending counts at record time. resolve recomputes it so
// the row reflects post-resolution state.
func verificationDetail(t *edgeTrigger) string {
	return fmt.Sprintf("failed=%d pending=%d", len(t.failed), len(t.pending))
}

// resolveVerificationEdge runs the pending checks harness-side,
// persists the resolved outcomes onto the stored tool results, and
// refires the edge when any pending check resolved to failed.
func (a *sessionAgent) resolveVerificationEdge(ctx context.Context, call SessionAgentCall, t *edgeTrigger) {
	if len(t.pending) == 0 {
		return
	}
	unique := map[string]bool{}
	for _, p := range t.pending {
		unique[p.check.Identity()] = true
	}
	a.notifyVerifying(call, len(unique))
	resolved := a.runGateChecks(ctx, call.SessionID, a.configStore.WorkingDir(), t.pending, t.observed)
	if ctx.Err() != nil {
		// Cancelled mid-gate: leave pending entries pending (the
		// notebook maps them to unverified) rather than writing
		// failed verdicts for checks that never completed.
		return
	}
	for i := range t.pending {
		out, ok := resolved[t.pending[i].check.Identity()]
		if !ok {
			continue
		}
		t.pending[i].check.State = out.state
		t.pending[i].check.Detail = out.detail
		t.pending[i].output = out.output
	}
	// Persist the resolved states onto the originating results, then
	// flush: the post-run goroutine's List reads storage directly and
	// would otherwise miss a debounced metadata-only update.
	a.writeVerificationOutcomes(ctx, call.SessionID, t.pending)
	if err := a.messages.FlushAll(ctx); err != nil {
		slog.Error("Failed to flush verification outcomes", "error", err, "session_id", call.SessionID)
	}
	for _, p := range t.pending {
		if p.check.State == message.VerificationFailed {
			t.failed = append(t.failed, p)
		}
	}
	t.fire = len(t.failed) > 0
	t.detail = verificationDetail(t)
}

// Repair-prompt leading literals. Repair turns are enqueued inside the
// firing `crush run` process, so they never start a new process-turn —
// the eval analyzer (internal/eval/analyze.go) fingerprints these
// prefixes to segment turns when the trajectory isn't known.
const (
	verificationRetryPrefix = "Verification failed."
	todosRetryPrefix        = "The todo list still has"
	stallRetryPrefix        = "The previous attempt was stopped"
	// stallReplanPrefix must stay distinct from stallRetryPrefix —
	// the eval analyzer fingerprints the leading literal to split the
	// stall edge's replan/escalate variants.
	stallReplanPrefix = "The previous attempt stalled"
	burnWatchPrefix   = "This run spent"
	// The verify-loop prefixes must stay distinct from the stall and
	// burn-watch literals — the eval analyzer fingerprints the leading
	// text to attribute the repair turn.
	verifyLoopReplanPrefix   = "The previous attempt kept verifying the same fix"
	verifyLoopEscalatePrefix = "This run kept verifying the same fix without converging"
)

// repairRetryOutro closes every merged repair prompt: the summary the
// boundary's run already produced was premature — the repair turn ends
// by restating the task's real final state, not by echoing it. Without
// the directive a compliant model reports the repair's evidence and
// leaves the stale summary standing (#430).
const repairRetryOutro = "\n\nWhen this repair is done — resolved or explained — end the turn with an updated summary of the task's actual state. The previous turn's summary was written before this repair ran; do not repeat it as-is."

// RepairPromptPrefixes is every repair-prompt leading literal — the
// eval analyzer fingerprints these to distinguish harness-authored
// repair turns from process-boundary user messages.
var RepairPromptPrefixes = []string{
	verificationRetryPrefix,
	todosRetryPrefix,
	stallRetryPrefix,
	stallReplanPrefix,
	burnWatchPrefix,
	verifyLoopReplanPrefix,
	verifyLoopEscalatePrefix,
	reconcileRetryPrefix,
	freshReviewPrefix,
}

// failedCheckGroups merges failed entries minted by one write into a
// single renderable failure — a write whose diagnostics delta broke
// three files recorded three per-file entries but is one broken write
// sharing one tool output, not three checks.
func failedCheckGroups(failed []gateCheckOutcome) [][]gateCheckOutcome {
	var order []string
	groups := map[string][]gateCheckOutcome{}
	for _, f := range failed {
		key := f.toolCallID + "\x00" + f.check.Check
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], f)
	}
	out := make([][]gateCheckOutcome, 0, len(order))
	for _, k := range order {
		out = append(out, groups[k])
	}
	return out
}

// verificationRetrySection renders the failed checks' raw output
// (truncated to the tool-result cap) — evidence the turn claimed done
// prematurely. Per-file paths render workingDir-relative, matching the
// plan reasons in the same prompt.
func (a *sessionAgent) verificationRetrySection(t *edgeTrigger) string {
	if len(t.failed) == 0 {
		return ""
	}
	workingDir := ""
	spillDir := ""
	ctx := context.Background()
	if a.configStore != nil {
		workingDir = a.configStore.WorkingDir()
		if cfg := a.configStore.Config(); cfg != nil && cfg.Options != nil {
			spillDir = cfg.Options.DataDirectory
			// The prompt path carries no run context — rebuild the
			// redact flag the run context would have carried.
			ctx = redact.WithEnabled(ctx, cfg.Options.SecretsRedacted())
		}
	}
	var b strings.Builder
	b.WriteString(verificationRetryPrefix + " The following check(s) did not pass — fix the underlying issue; do not restate success.\n")
	for _, group := range failedCheckGroups(t.failed) {
		f := group[0]
		fmt.Fprintf(&b, "\n<check name=%q>\n", f.check.Check)
		// Per-file entries name each affected path, then the shared
		// tool output renders once — for a single-entry group this is
		// the only place the attributed path appears.
		for _, g := range group {
			if g.check.Path == "" {
				continue
			}
			b.WriteString(relPlanPath(workingDir, g.check.Path))
			if g.check.Detail != "" {
				b.WriteString(": " + g.check.Detail)
			}
			b.WriteString("\n")
		}
		out := f.output
		if out == "" {
			out = f.check.Detail
		}
		b.WriteString(tools.TruncateOutput(ctx, out, spillDir))
		b.WriteString("\n</check>\n")
	}
	// The escape valve (#259): without it the retry reads as an
	// overriding authority — eval runs showed agents editing files
	// the task forbade, or weakening the spec assertion, to satisfy
	// the check. Verification is step-bound, so a reply that
	// produces no new failed evidence never re-fires; the claim
	// "does not re-prompt" is the mechanism, not a courtesy.
	b.WriteString("\nIf a check's failure is the task's intent — the request asked for an " +
		"intentionally failing state, or fixing would violate an explicit constraint in the " +
		"request (e.g. \"do not modify X\") — explain why it stays failing instead of fixing. " +
		"Explicit instructions in the user's request take precedence over these checks; an " +
		"explained failure stays recorded but does not re-prompt, while re-running a " +
		"still-failing check re-flags it.\n")
	return b.String()
}

// verificationExhaustNote renders the budget-exhausted line for checks
// that never went green.
func verificationExhaustNote(t *edgeTrigger, attempts int) string {
	if len(t.failed) == 0 {
		return ""
	}
	last := t.failed[len(t.failed)-1]
	headline := last.check.Detail
	if headline == "" {
		headline = firstLine(last.output)
	}
	return fmt.Sprintf("%d check(s) still failing after %d attempt(s). Last failure: %s",
		len(failedCheckGroups(t.failed)), attempts, headline)
}

// --- todos edge ---

// scanTodosEdge fires when a clean stop leaves plan items unresolved —
// open marks, or completed marks the evidence contradicts. Done-ness
// evaluates on final state: a check green at mark-time that regressed
// on a later write reopens the item here.
func (a *sessionAgent) scanTodosEdge(ctx context.Context, call SessionAgentCall, in edgeInput) *edgeTrigger {
	if !cleanStop(in) {
		return nil
	}
	open := a.planVerdicts(ctx, call.SessionID)
	if len(open) == 0 {
		return nil
	}
	return &edgeTrigger{
		plan: open,
		fire: true,
		// Plan evidence re-scans from session state, so a deferred
		// todos trigger records cleared when the escalation turn
		// closed the items.
		sessionState: true,
		detail:       fmt.Sprintf("open=%d", len(open)),
	}
}

// todosRetrySection renders the unresolved plan items left behind by a
// turn that reported done: ready work first (DependsOn satisfied), then
// evidence-blocked items with their reasons, then dep-blocked items —
// the ready-before-blocked ordering DependsOn's first consumer reads.
func todosRetrySection(t *edgeTrigger) string {
	if len(t.plan) == 0 {
		return ""
	}
	keyByID := map[string]string{}
	for _, v := range t.plan {
		if v.item.Key != "" {
			keyByID[v.item.ID] = v.item.Key
		}
	}
	var b strings.Builder
	b.WriteString(todosRetryPrefix + " unresolved item(s) — a turn is not done while its declared tasks are open:\n")
	const maxListedTodos = 20
	listed := 0
	render := func(v planVerdict, suffix string) bool {
		if listed >= maxListedTodos {
			return false
		}
		listed++
		fmt.Fprintf(&b, "- [%s] %s%s\n", v.item.Status, v.item.Content, suffix)
		return true
	}
	for _, v := range t.plan {
		if v.state == planOpen && v.ready {
			render(v, "")
		}
	}
	for _, v := range t.plan {
		if v.state == planEvidenceBlocked {
			render(v, " — marked completed but "+v.reason)
		}
	}
	for _, v := range t.plan {
		if v.state == planOpen && !v.ready {
			var names []string
			for _, dep := range v.item.DependsOn {
				if k := keyByID[dep]; k != "" {
					names = append(names, k)
				}
			}
			suffix := ""
			if len(names) > 0 {
				suffix = " (blocked by: " + strings.Join(names, ", ") + ")"
			}
			render(v, suffix)
		}
	}
	if len(t.plan) > listed {
		fmt.Fprintf(&b, "- … and %d more\n", len(t.plan)-listed)
	}
	b.WriteString("Finish the remaining work, or reconcile the list with the todos tool (mark genuinely done items completed; drop abandoned ones). An evidence-blocked item needs its evidence resolved — run the check or rebind it — not a repeated completed mark. Do not report the task finished while the list says otherwise.\n")
	return b.String()
}

// todosExhaustNote renders the budget-exhausted line for unresolved
// plan items.
func todosExhaustNote(t *edgeTrigger, attempts int) string {
	if len(t.plan) == 0 {
		return ""
	}
	return fmt.Sprintf("%d todo item(s) still unresolved after %d attempt(s).",
		len(t.plan), attempts)
}

// --- stall edge ---

// scanStallEdge fires when the loop detector stopped the run — the
// repeated-signature signal is evidence of no progress, and a silent
// stop is the wrong action for it. The edge's prompt branches on the
// shared repair budget: the first stall produces a model-directed
// replan turn (retry family — it fires headless, no question tool
// needed); a stall on a repair turn escalates to the interactive
// question (escalation family), degrading to the blocker report when
// the run can't ask. Opt-in via options.ambiguity_clarification —
// flag-off records a gated row but does not act.
func (a *sessionAgent) scanStallEdge(_ context.Context, call SessionAgentCall, in edgeInput) *edgeTrigger {
	// in.stalled covers the detector trip; the fallback re-scan covers
	// the context-pressure mask — the summarize StopWhen runs before
	// the detector and short-circuits it, so a stalled run that also
	// crossed the context threshold ends with loopStopped false.
	sig, tool, repeats := repeatedToolSignature(in.result.Steps, a.edges().LoopDetectionWindowSize, a.edges().LoopDetectionMaxRepeats)
	if !in.stalled {
		// The fallback only exists for the mask shape: a run that
		// ended mid-tool-chain (FinishReasonToolCalls — the summarize
		// StopWhen fired between the model's calls). A run that ended
		// stop/error had the detector evaluated on its last step
		// already, and a question-tool StopTurn is an escalation in
		// progress — neither is stall evidence.
		if sig == "" || endedOnStopTurn(in.result) ||
			in.result.Steps[len(in.result.Steps)-1].FinishReason != fantasy.FinishReasonToolCalls {
			return nil
		}
	}
	report := stallBlockerReport(tool)
	detail := fmt.Sprintf("tool=%q repeats=%d signature=%s", tool, repeats, sig)
	if sig == "" {
		// The detector tripped but the winning signature aged out of
		// the trailing window — keep the report honest instead of
		// claiming a repeated call.
		report = "The loop detector stopped this run: the step pattern repeated without progress."
		detail = "stalled (signature aged out of window)"
	}
	t := &edgeTrigger{
		assistant: in.currentAssistant,
		report:    report,
		detail:    detail,
		steps:     in.result.Steps,
		writeSet:  stepWriteSet(in.result.Steps),
	}
	if call.RepairAttempts == 0 {
		// First stall — the cheap model-directed replan. "First" means
		// first repair slot, not first stall ever: a run that burned a
		// verification repair and then stalls skips straight to
		// escalation. The variant lands before the gate so a gated row
		// still records which branch would have fired.
		t.variant = "replan"
		t.family = edgeFamilyRetry
	} else {
		t.variant = "escalate"
		t.family = edgeFamilyEscalate
	}
	if !a.ambiguityClarification {
		t.hint = edgeOutcomeGated
		return t
	}
	if t.variant == "replan" {
		t.fire = true
		return t
	}
	t.fire = a.interactive && !call.NonInteractive && a.hasTool(tools.QuestionToolName)
	if !t.fire {
		t.hint = edgeOutcomeDegraded
	}
	return t
}

// resolveStallEdge performs the edge's resolve-side work. For the
// replan branch it pulls the re-orientation payload — the session's
// latest checkpoint and, with project_index on, a map slice over the
// run's touched dirs — so the forced turn starts re-oriented at zero
// model cost. For the headless degrade it lands the structured blocker
// report on the final assistant message — it reaches RunComplete.Text
// for `crush run` — instead of a retry nobody can answer.
func (a *sessionAgent) resolveStallEdge(ctx context.Context, call SessionAgentCall, t *edgeTrigger) {
	if t.variant == "replan" && t.fire {
		a.pullReplanHandoff(ctx, call, t)
		return
	}
	if t.variant == "escalate" && t.fire {
		a.pullEscalationHandoff(ctx, call, t)
		return
	}
	if t.fire || t.assistant == nil || t.report == "" {
		return
	}
	// Headless degrade — the question can't be asked, so the same
	// deterministic handoff payload lands on the final message where
	// RunComplete.Text picks it up. The pull shares the write's
	// detached context — the blocker report is terminal evidence and
	// must land even on a dead run context.
	wctx, cancel := detachedWriteCtx(ctx)
	defer cancel()
	a.pullEscalationHandoff(wctx, call, t)
	t.assistant.AppendContent("\n\nRun state:\n" + escalationHandoffLines(t))
	if err := a.messages.Update(wctx, *t.assistant); err != nil {
		slog.Error("Failed to record stall blocker report", "error", err, "session_id", call.SessionID)
	} else if err := a.messages.FlushAll(wctx); err != nil {
		slog.Error("Failed to flush stall blocker report", "error", err, "session_id", call.SessionID)
	}
}

// pullReplanHandoff loads the replan turn's re-orientation payload.
// The run-end checkpoint generates asynchronously after runEdges, so
// the latest committed checkpoint is always the previous turn's (or a
// mid-run) one — never this run's. Every pull is best-effort: a
// notebook-off or index-off session degrades to evidence-only.
func (a *sessionAgent) pullReplanHandoff(ctx context.Context, call SessionAgentCall, t *edgeTrigger) {
	if a.notebook != nil {
		if entries, err := a.notebook.GetEntries(ctx, call.SessionID); err == nil {
			latest := map[string]bool{}
			for _, id := range notebook.LatestCheckpointIDs(entries) {
				latest[id] = true
			}
			// Boundary and session granularities can both be "latest"
			// — take the newest by (turn, event) so the pick doesn't
			// depend on GetEntries ordering.
			var best *notebook.Entry
			for i := range entries {
				e := &entries[i]
				if !latest[e.ID] {
					continue
				}
				if best == nil ||
					e.TurnNumber > best.TurnNumber ||
					(e.TurnNumber == best.TurnNumber && e.EventNumber > best.EventNumber) {
					best = e
				}
			}
			if best != nil {
				// Prefer the uncompressed text — the replan prompt
				// gets one shot at re-orientation, matching
				// buildCheckpointInput's precedence.
				t.checkpoint = best.EntryTextFull
				if t.checkpoint == "" {
					t.checkpoint = best.EntryText
				}
			}
		}
	}
	// Match the verification prompt's path rendering — write-set
	// paths under the working dir render relative.
	workingDir := a.configStore.WorkingDir()
	for i, p := range t.writeSet {
		t.writeSet[i] = relPlanPath(workingDir, p)
	}

	opts := a.configStore.Config().Options
	if opts == nil || !opts.ProjectIndexEnabled() {
		return
	}
	dirs := relTouchedDirs(workingDir, t.steps)
	if len(dirs) == 0 {
		return
	}
	svc := index.Shared(opts.DataDirectory, workingDir)
	if err := svc.Ready(); err != nil {
		return
	}
	var b strings.Builder
	for _, dir := range dirs {
		slice, err := svc.Subtree(ctx, dir, 150)
		if err != nil || slice == "" {
			continue
		}
		// Subtree reports guidance ("Path ... is absolute", "No
		// indexed files under ...") as a nil-error string — never a
		// map. Keep those out of the prompt.
		if strings.HasPrefix(slice, "Path ") || strings.HasPrefix(slice, "No indexed files") {
			continue
		}
		b.WriteString(slice)
		b.WriteString("\n")
	}
	t.mapSlice = strings.TrimSpace(b.String())
}

// relTouchedDirs is touchedDirs' output translated into the
// project-relative form Subtree requires: absolute dirs under the
// working dir are relativized, dirs outside the root (or that fail to
// relativize) are skipped.
func relTouchedDirs(workingDir string, steps []fantasy.StepResult) []string {
	var out []string
	for _, dir := range touchedDirs(steps) {
		if filepath.IsAbs(dir) {
			rel, err := filepath.Rel(workingDir, dir)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue
			}
			dir = rel
		}
		if dir == "." {
			// The working dir itself normalizes to the root form
			// Subtree expects — keeps the two spellings deduped.
			dir = ""
		}
		out = append(out, dir)
	}
	return out
}

// stepWriteSet scans a run's steps for write-class call targets —
// the file_path inputs of mutating tool calls plus bash redirect
// operands via the shared toolclass vocabulary.
func stepWriteSet(steps []fantasy.StepResult) []string {
	seen := map[string]bool{}
	var out []string
	for _, step := range steps {
		for _, tc := range step.Content.ToolCalls() {
			if !toolclass.IsMutatingCall(tc.ToolName, tc.Input) {
				continue
			}
			if tc.ToolName == tools.BashToolName {
				// A bash mutation's target is the redirect operand,
				// not a path field — the toolclass vocabulary
				// already extracts it.
				var params struct {
					Command string `json:"command"`
				}
				if json.Unmarshal([]byte(tc.Input), &params) != nil {
					continue
				}
				for _, p := range toolclass.BashRedirectTargets(params.Command) {
					if p != "" && !seen[p] {
						seen[p] = true
						out = append(out, p)
					}
				}
				continue
			}
			var params struct {
				FilePath string `json:"file_path"`
				Path     string `json:"path"`
			}
			if json.Unmarshal([]byte(tc.Input), &params) != nil {
				continue
			}
			p := cmp.Or(params.FilePath, params.Path)
			if p != "" && !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	return out
}

// touchedDirs is the deduped directory set of every file-path-bearing
// call in the run — the map slice's render targets.
func touchedDirs(steps []fantasy.StepResult) []string {
	seen := map[string]bool{}
	var out []string
	for _, step := range steps {
		for _, tc := range step.Content.ToolCalls() {
			var params struct {
				FilePath string `json:"file_path"`
				Path     string `json:"path"`
			}
			if json.Unmarshal([]byte(tc.Input), &params) != nil {
				continue
			}
			p := cmp.Or(params.FilePath, params.Path)
			if p == "" {
				continue
			}
			dir := filepath.Dir(p)
			if dir == "." {
				dir = ""
			}
			if !seen[dir] {
				seen[dir] = true
				out = append(out, dir)
			}
		}
	}
	return out
}

// stallBlockerReport builds the structured blocker report for a
// loop-stopped run: what was tried, what's blocking, and the minimal
// way forward. The tool name comes from the signature-returning
// detector — the exact repeated interaction, not the window's dominant
// name.
func stallBlockerReport(toolName string) string {
	tool := "the same tool call"
	if toolName != "" {
		tool = fmt.Sprintf("%q", toolName)
	}
	return fmt.Sprintf("Stopped: %s repeated without making progress. "+
		"What's blocking: identical input produced identical output, so no state changed. "+
		"Ways forward: restate the task with a concrete file or command, narrow the scope, or grant the missing access.",
		tool)
}

// stallPromptSection dispatches the stall edge's prompt on the
// trigger's variant: replan is a model-directed retry, escalate is the
// interactive question turn.
func stallPromptSection(t *edgeTrigger) string {
	if t.variant == "replan" {
		return stallReplanSection(t)
	}
	return stallRetrySection(t)
}

// stallReplanSection renders the model-directed replan prompt for a
// first-stall run — the blocker report's evidence feeds the prompt
// instead of being computed and dropped, and the handoff payload
// re-orients the forced turn at zero model cost.
func stallReplanSection(t *edgeTrigger) string {
	var b strings.Builder
	b.WriteString(stallReplanPrefix + " — the same tool calls repeated without making progress.\n\n")
	if t.report != "" {
		b.WriteString(t.report + "\n\n")
	}
	if len(t.writeSet) > 0 {
		b.WriteString("Files written before the stall:\n")
		for _, p := range t.writeSet {
			b.WriteString("- " + p + "\n")
		}
		b.WriteString("\n")
	}
	if t.checkpoint != "" {
		b.WriteString("Latest session checkpoint:\n" + t.checkpoint + "\n\n")
	}
	if t.mapSlice != "" {
		b.WriteString("Project map over the touched directories:\n" + t.mapSlice + "\n\n")
	}
	b.WriteString("State which assumption failed in one line, then take a materially different approach — " +
		"a different file, command, or strategy. Do not repeat the same calls; if the task is genuinely " +
		"blocked, name what is missing instead of retrying.")
	return b.String()
}

// stallRetrySection renders the escalation prompt for a loop-stopped
// interactive run — what was tried, what's blocking, options with
// tradeoffs via the question tool's single_choice.
func stallRetrySection(t *edgeTrigger) string {
	return stallRetryPrefix + ": the same tool calls repeated without making progress.\n\n" +
		escalationHandoffSection(t) + "\n" +
		"Do not retry the same approach. Escalate with ONE question-tool call — a single_choice question " +
		"that presents the run state above and asks how to proceed, each choice describing the tradeoff of " +
		"that way forward. If the user cannot answer, proceed with your stated-best option."
}

// stallExhaustNote renders the budget-exhausted line for a run that
// stalled again after its repair turns.
func stallExhaustNote(_ *edgeTrigger, attempts int) string {
	return fmt.Sprintf("Stopped after repeating identical tool calls; %d repair attempt(s) exhausted.", attempts)
}

// --- verify-loop edge ---

// scanVerifyLoopEdge fires when the post-write verify-streak detector
// stopped the run — an early write followed by converging-free
// re-verification is the fix-verify loop (#329) that the identical-
// signature detector misses (the calls vary) and burn-watch never sees
// (a write exists). The prompt branches on the shared repair budget
// like stall's: the first trip gets a model-directed replan turn, a
// re-trip on the repair turn escalates to the interactive question,
// degrading to the blocker report when the run can't ask. Opt-in via
// options.ambiguity_clarification — flag-off records a gated row but
// does not act.
func (a *sessionAgent) scanVerifyLoopEdge(_ context.Context, call SessionAgentCall, in edgeInput) *edgeTrigger {
	// A boundary the identical-signature detector also claimed stays
	// with the stall edge — a streak of identical calls satisfies both
	// signatures and stall is the more specific diagnosis.
	if in.stalled {
		return nil
	}
	streak := postWriteStreakLen(in.result.Steps)
	if !in.verifyLoop {
		// Same context-pressure mask as stall: the summarize
		// StopWhen runs first and can end the run mid-tool-chain
		// before the streak detector evaluates — re-scan the steps
		// for the signature the flag would have carried. The full
		// predicate applies, sawWrite included — a write-less
		// mid-chain ending (summarize mask, step-cap cut) is
		// burn-watch-shaped, not verify-loop. A question-tool
		// StopTurn is an escalation in progress and a stop/error
		// ending evaluated the detector on its last step already —
		// neither is verify-loop evidence.
		if !hasPostWriteVerifyStreak(in.result.Steps, a.edges().VerifyLoopMinSteps) || endedOnStopTurn(in.result) ||
			in.result.Steps[len(in.result.Steps)-1].FinishReason != fantasy.FinishReasonToolCalls {
			return nil
		}
		// The mask can hide a boundary the stall fallback would also
		// claim — repeated signatures inside the streak stay stall's,
		// symmetric to the in.stalled guard above.
		if sig, _, _ := repeatedToolSignature(in.result.Steps,
			a.edges().LoopDetectionWindowSize, a.edges().LoopDetectionMaxRepeats); sig != "" {
			return nil
		}
	}
	t := &edgeTrigger{
		assistant: in.currentAssistant,
		report:    verifyLoopReport(streak, in.result.Steps),
		detail: fmt.Sprintf("post_write_streak=%d tools=%s",
			streak, strings.Join(postWriteStreakTools(in.result.Steps), ",")),
		steps:    in.result.Steps,
		writeSet: stepWriteSet(in.result.Steps),
	}
	if call.RepairAttempts == 0 {
		// First trip — the cheap model-directed replan. "First" means
		// first repair slot, not first streak ever.
		t.variant = "replan"
		t.family = edgeFamilyRetry
	} else {
		t.variant = "escalate"
		t.family = edgeFamilyEscalate
	}
	if !a.ambiguityClarification {
		t.hint = edgeOutcomeGated
		return t
	}
	if t.variant == "replan" {
		t.fire = true
		return t
	}
	t.fire = a.interactive && !call.NonInteractive && a.hasTool(tools.QuestionToolName)
	if !t.fire {
		t.hint = edgeOutcomeDegraded
	}
	return t
}

// resolveVerifyLoopEdge mirrors the stall edge's resolve: the firing
// replan branch pulls the re-orientation payload (latest checkpoint,
// touched-dir map slice) so the forced turn re-orients at zero model
// cost; the headless degrade lands the structured blocker report on
// the final assistant message — it reaches RunComplete.Text for
// `crush run` — instead of a retry nobody can answer.
func (a *sessionAgent) resolveVerifyLoopEdge(ctx context.Context, call SessionAgentCall, t *edgeTrigger) {
	if t.variant == "replan" && t.fire {
		a.pullReplanHandoff(ctx, call, t)
		return
	}
	if t.variant == "escalate" && t.fire {
		a.pullEscalationHandoff(ctx, call, t)
		return
	}
	if t.fire || t.assistant == nil || t.report == "" {
		return
	}
	// Headless degrade — same deterministic handoff payload lands on
	// the final message where RunComplete.Text picks it up. The pull
	// shares the write's detached context: terminal evidence must
	// land even on a dead run context.
	wctx, cancel := detachedWriteCtx(ctx)
	defer cancel()
	a.pullEscalationHandoff(wctx, call, t)
	t.assistant.AppendContent("\n\nRun state:\n" + escalationHandoffLines(t))
	if err := a.messages.Update(wctx, *t.assistant); err != nil {
		slog.Error("Failed to record verify-loop blocker report", "error", err, "session_id", call.SessionID)
	} else if err := a.messages.FlushAll(wctx); err != nil {
		slog.Error("Failed to flush verify-loop blocker report", "error", err, "session_id", call.SessionID)
	}
}

// postWriteStreakTools collects the distinct tool names called in the
// trailing post-write streak — "what kept running" evidence for the
// firing record's detail column.
func postWriteStreakTools(steps []fantasy.StepResult) []string {
	n := postWriteStreakLen(steps)
	if n == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for i := len(steps) - n; i < len(steps); i++ {
		for _, tc := range steps[i].Content.ToolCalls() {
			if !seen[tc.ToolName] {
				seen[tc.ToolName] = true
				out = append(out, tc.ToolName)
			}
		}
	}
	return out
}

// verifyLoopReport builds the structured blocker report for a
// verify-loop-stopped run: what kept running, what's blocking, and
// the minimal way forward.
func verifyLoopReport(streak int, steps []fantasy.StepResult) string {
	tools := ""
	if names := postWriteStreakTools(steps); len(names) > 0 {
		tools = fmt.Sprintf(" (%s)", strings.Join(names, ", "))
	}
	return fmt.Sprintf("Stopped: %d consecutive verification step(s)%s after the last write produced no new edit. "+
		"What's blocking: the check keeps reporting the same failure — either the fix did not take, or the check "+
		"fails for a reason outside this fix's scope. "+
		"Ways forward: state what the failed check proves about the current diagnosis and change the fix, "+
		"test a different hypothesis, say why the failing check is outside this fix's scope and move on, "+
		"or name the missing piece if the task is genuinely blocked.",
		streak, tools)
}

// verifyLoopPromptSection dispatches the verify-loop edge's prompt on
// the trigger's variant: replan is a model-directed retry, escalate
// is the interactive question turn.
func verifyLoopPromptSection(t *edgeTrigger) string {
	if t.variant == "replan" {
		return verifyLoopReplanSection(t)
	}
	return verifyLoopEscalateSection(t)
}

// verifyLoopReplanSection renders the model-directed replan prompt —
// the blocker report's evidence feeds the prompt and the handoff
// payload re-orients the forced turn at zero model cost. The closing
// instruction targets the mechanism directly: verification of an
// already-known failure is not progress.
func verifyLoopReplanSection(t *edgeTrigger) string {
	var b strings.Builder
	b.WriteString(verifyLoopReplanPrefix + " — consecutive post-write steps went to " +
		"checking without a new edit, and the check still reports the same failure.\n\n")
	if t.report != "" {
		b.WriteString(t.report + "\n\n")
	}
	if len(t.writeSet) > 0 {
		b.WriteString("Files written before the loop:\n")
		for _, p := range t.writeSet {
			b.WriteString("- " + p + "\n")
		}
		b.WriteString("\n")
	}
	if t.checkpoint != "" {
		b.WriteString("Latest session checkpoint:\n" + t.checkpoint + "\n\n")
	}
	if t.mapSlice != "" {
		b.WriteString("Project map over the touched directories:\n" + t.mapSlice + "\n\n")
	}
	b.WriteString("Re-running the same check confirms what is already known — either the fix did not take or the " +
		"check fails for a reason outside this fix's scope; neither is moved by another verification. State in " +
		"one line what the failed check proves about the current diagnosis, then act on it: change the fix, " +
		"test a different hypothesis, say why the check is outside the fix's scope and move on, or name what " +
		"is missing if the task is genuinely blocked. Do not spend another step verifying an outcome that is " +
		"already known.")
	return b.String()
}

// verifyLoopEscalateSection renders the escalation prompt for a
// verify-loop-stopped interactive run — what kept failing, plus
// options with tradeoffs via the question tool's single_choice.
func verifyLoopEscalateSection(t *edgeTrigger) string {
	return verifyLoopEscalatePrefix + ": the check keeps producing the same failure after the write.\n\n" +
		escalationHandoffSection(t) + "\n" +
		"Do not re-run the same check. Escalate with ONE question-tool call — a single_choice question " +
		"that presents the run state above and asks how to proceed, each choice describing the tradeoff of " +
		"that way forward. If the user cannot answer, proceed with your stated-best option."
}

// verifyLoopExhaustNote renders the budget-exhausted line for a run
// that verify-looped again after its repair turns.
func verifyLoopExhaustNote(t *edgeTrigger, attempts int) string {
	return fmt.Sprintf("Stopped after %d consecutive post-write verification step(s) without a new edit; %d repair attempt(s) exhausted.",
		postWriteStreakLen(t.steps), attempts)
}

// --- burn-watch edge ---

// Burn-watch thresholds live in params.Edges (#408): generous
// tripwires, not a governor — the edge surfaces write-less spend,
// it doesn't throttle it. The token arm is conjunctive: InputTokens
// counts the re-sent prompt per step, so on a non-caching provider
// any few-step turn in a mature session crosses a flat threshold —
// the step floor keeps the arm honest. Cache-read tokens are
// excluded where the provider separates them (Anthropic reports
// input excluding cache reads; OpenAI subtracts cached tokens) —
// but Google folds PromptTokenCount cached tokens into InputTokens,
// so a heavy-cache Gemini run trips the arm earlier than intended.
// The step floor bounds the damage.

// scanBurnWatchEdge fires when a clean-stopping, non-stalled run spent
// heavily while producing zero mutating calls — monotone progress that
// never writes is the "60M tokens and I didn't notice" failure as a
// declared transition. Mutation uses the shared IsMutatingCall
// vocabulary (write tools + download + mutating bash/redirects), not
// the narrow write-tool map — a run that wrote only via `bash > f`
// must not false-trip. Opt-in via options.ambiguity_clarification;
// the once-per-crossing marker suppresses a re-fire inside one
// run-chain.
func (a *sessionAgent) scanBurnWatchEdge(_ context.Context, call SessionAgentCall, in edgeInput) *edgeTrigger {
	if !cleanStop(in) || in.stalled {
		return nil
	}
	steps := len(in.result.Steps)
	mutating, explorations, filesRead := scanStepCallClasses(in.result.Steps)
	if mutating > 0 {
		return nil
	}
	tokens := in.result.TotalUsage.InputTokens
	edges := a.edges()
	if steps <= edges.BurnWatchStepsThreshold &&
		(steps < edges.BurnWatchMinSteps || tokens <= edges.BurnWatchInputTokens) {
		return nil
	}
	t := &edgeTrigger{
		assistant:   in.currentAssistant,
		family:      edgeFamilyEscalate,
		detail:      fmt.Sprintf("steps=%d input_tokens=%d explorations=%d files_read=%d writes=0", steps, tokens, explorations, filesRead),
		steps:       in.result.Steps,
		inputTokens: tokens,
	}
	if !a.ambiguityClarification {
		t.hint = edgeOutcomeGated
		return t
	}
	if call.burnWatched {
		t.hint = edgeOutcomeSuppressed
		return t
	}
	t.fire = a.interactive && !call.NonInteractive && a.hasTool(tools.QuestionToolName)
	if !t.fire {
		t.hint = edgeOutcomeDegraded
	}
	return t
}

// resolveBurnWatchEdge performs the edge's headless degrade: a run that
// can't ask gets a logged assumption appended to the final assistant
// message — the degrade path has no carrier, so no marker stamps and a
// later write-less run may append another note.
func (a *sessionAgent) resolveBurnWatchEdge(ctx context.Context, call SessionAgentCall, t *edgeTrigger) {
	if t.fire {
		a.pullEscalationHandoff(ctx, call, t)
		return
	}
	if t.hint != edgeOutcomeDegraded || t.assistant == nil {
		return
	}
	// The pull shares the write's detached context — the assumption
	// and handoff are terminal evidence and must land even on a dead
	// run context.
	wctx, cancel := detachedWriteCtx(ctx)
	defer cancel()
	a.pullEscalationHandoff(wctx, call, t)
	t.assistant.AppendContent("\n\n" + burnWatchAssumption(t) + "\n\nRun state:\n" + escalationHandoffLines(t))
	if err := a.messages.Update(wctx, *t.assistant); err != nil {
		slog.Error("Failed to record burn-watch assumption", "error", err, "session_id", call.SessionID)
	} else if err := a.messages.FlushAll(wctx); err != nil {
		slog.Error("Failed to flush burn-watch assumption", "error", err, "session_id", call.SessionID)
	}
}

// scanStepCallClasses sweeps a run's steps for the call-class counts
// burn-watch evidence needs: mutating calls, non-mutating
// explorations, and file reads — all classified by the shared
// vocabulary so the write boundary and the tripwire agree.
func scanStepCallClasses(steps []fantasy.StepResult) (mutating, explorations, filesRead int) {
	for _, step := range steps {
		for _, tc := range step.Content.ToolCalls() {
			if toolclass.IsMutatingCall(tc.ToolName, tc.Input) {
				mutating++
				continue
			}
			explorations++
			if toolclass.ReadToolNames[tc.ToolName] {
				filesRead++
			}
		}
	}
	return mutating, explorations, filesRead
}

// runHasMutatingCall reports whether the finished run made a mutating
// call — the write that clears the burn-watch marker on a stamped
// run-chain.
func runHasMutatingCall(steps []fantasy.StepResult) bool {
	for _, step := range steps {
		for _, tc := range step.Content.ToolCalls() {
			if toolclass.IsMutatingCall(tc.ToolName, tc.Input) {
				return true
			}
		}
	}
	return false
}

// burnWatchRetrySection renders the escalation prompt for a write-less
// high-spend run — a single_choice question reporting the spend and
// asking how to proceed.
func burnWatchRetrySection(t *edgeTrigger) string {
	return fmt.Sprintf("%s %s over %d steps without producing any file writes.\n\n%s\n"+
		"Escalate with ONE question-tool call — a single_choice question presenting the run state above and "+
		"asking how to proceed, with choices covering continue as-is, replan toward a concrete write target, and "+
		"stop. If the user cannot answer, proceed with your stated-best option.",
		burnWatchPrefix, edgeTokens(t.inputTokens), len(t.steps), escalationHandoffSection(t))
}

// burnWatchAssumption is the headless degrade line — the run spent
// write-less budget and couldn't ask, so the visible assumption is the
// terminal signal.
func burnWatchAssumption(t *edgeTrigger) string {
	return fmt.Sprintf("Burn-watch: %s over %d steps with no file writes — "+
		"assuming the exploration was intended and continuing.",
		edgeTokens(t.inputTokens), len(t.steps))
}

// burnWatchExhaustNote renders the budget-exhausted line for a
// write-less spend run — needed for the interactive exhaustion path
// where a firing edge alongside carries the signal to the terminal
// message.
func burnWatchExhaustNote(t *edgeTrigger, attempts int) string {
	return fmt.Sprintf("Spent %s over %d steps with no writes after %d attempt(s).",
		edgeTokens(t.inputTokens), len(t.steps), attempts)
}

// edgeTokens renders a token count compactly for prompt and note
// text — 200000 becomes "200K tokens". Named distinctly from the
// compaction readout's humanTokens, which formats without the suffix.
func edgeTokens(n int64) string {
	if n >= 1000 {
		return fmt.Sprintf("%dK tokens", n/1000)
	}
	return fmt.Sprintf("%d tokens", n)
}

// --- reconcile edge ---

// scanReconcileEdge fires when a clean stop leaves failure rows this
// session observed still open: the run reported done while a command
// it ran last failed and the row is still live. Evidence is the join
// of open failure_memory rows against command_memory's last-writer
// stamp — a row another session opened or re-ran since never enters
// the set, which is what keeps a concurrently opened row this run
// never observed from flagging.
func (a *sessionAgent) scanReconcileEdge(ctx context.Context, call SessionAgentCall, in edgeInput) *edgeTrigger {
	if !cleanStop(in) || a.isSubAgent {
		return nil
	}
	if a.cmdlog == nil {
		return nil
	}
	if a.memoryTelemetry != nil && a.memoryTelemetry.holdoutOff(call.SessionID) {
		// The holdout suppresses every memory read for the session,
		// not just the tail render — firing here would re-inject the
		// suppressed signal through the retry prompt and contaminate
		// the control arm. No row is recorded: the session must
		// behave as if the edge did not exist (a gated row would land
		// in the flag-on arm, where eval's gated starvation rule
		// requires the flag off).
		return nil
	}
	open, err := a.cmdlog.ListSessionOpenFailures(ctx, call.SessionID)
	if err != nil {
		slog.Warn("Reconcile edge failed to list session failures", "session_id", call.SessionID, "error", err)
		return nil
	}
	if len(open) == 0 {
		return nil
	}
	// Once-per-session suppression, keyed on the row's open epoch
	// (signature + first_seen): a row whose reminder landed at one
	// boundary is not re-flagged — the model's explanation or
	// tolerance stands for the session and re-firing every clean
	// stop would tax an intentionally-open failure forever. Landing
	// means the trigger's commit ran (the retry enqueued carrying
	// the prompt); a firing that deferred or cancelled marked
	// nothing and re-fires. A resolve-and-reopen has a fresh
	// first_seen and flags again; so does a new session. The ledger
	// row is untouched — suppression is attention, not resolution.
	var unseen []cmdlog.Failure
	suppressed := 0
	for _, f := range open {
		if _, ok := a.reconcileSeen.Load(reconcileSeenKey(call.SessionID, f)); ok {
			suppressed++
			continue
		}
		unseen = append(unseen, f)
	}
	introduced := 0
	for _, f := range unseen {
		// Both sides truncate to milliseconds — a row created in
		// the run's first partial millisecond still reads as the
		// run's own, and a resurrected row counts as introduced
		// (its open epoch started now, which IS this run's mess).
		if !in.startedAt.IsZero() && f.FirstSeen.UnixMilli() >= in.startedAt.UnixMilli() {
			introduced++
		}
	}
	t := &edgeTrigger{
		openFailures: unseen,
		// Open-failure state re-scans from the ledger, so a deferred
		// reconcile trigger records cleared when the escalation
		// turn's re-runs resolved the rows.
		sessionState: true,
		detail:       fmt.Sprintf("open=%d introduced=%d suppressed=%d", len(open), introduced, suppressed),
	}
	switch {
	case len(unseen) == 0:
		// Every qualifying row's reminder already landed — the
		// predicate held, so the verdict records suppressed rather
		// than reading as clean. Ordered before the flag check on
		// purpose-but-fragile: reconcileSeen only populates from a
		// fired trigger's commit, which requires flag-on — under
		// flag-off the unseen set can never empty, so suppressed is
		// unreachable there and eval's flag-on starvation rule stays
		// honest. Moving the mark into a flag-off path would let
		// suppressed leak into the wrong arm.
		t.hint = edgeOutcomeSuppressed
	case !a.failureMemory || a.failureMemoryEdgesOff:
		// Memory reads are off (or the edge is ablated off): the flag
		// gates acting, not measuring — record the would-have-fired
		// verdict.
		t.hint = edgeOutcomeGated
	default:
		t.fire = true
		// Stamping waits for the prompt to land — commit runs only
		// after the retry enqueues, so a firing that defers to an
		// escalation winner or dies to a mid-boundary cancel leaves
		// the rows unseen and re-fires at the next one. And only the
		// rendered prefix marks: the prompt names at most
		// maxReconcileListed commands, so rows past the cut were
		// never named, stay unseen, and get their own firing at a
		// later boundary.
		t.commit = func() {
			for _, f := range unseen[:min(maxReconcileListed, len(unseen))] {
				a.reconcileSeen.Store(reconcileSeenKey(call.SessionID, f), true)
			}
		}
	}
	return t
}

// reconcileSeenKey scopes suppression to the row's open epoch.
func reconcileSeenKey(sessionID string, f cmdlog.Failure) string {
	return sessionID + "\x00" + f.Signature + "\x00" + strconv.FormatInt(f.FirstSeen.UnixMilli(), 10)
}

// forgetSessionState drops the session's agent-local caches —
// reconcile suppression entries, the user-turn selection, and the
// per-Run tail audit history. The agent is shared across sessions,
// so deleted sessions' entries would otherwise accumulate for the
// process's lifetime. Called from the coordinator's session-deletion
// watcher.
func (a *sessionAgent) forgetSessionState(sessionID string) {
	prefix := sessionID + "\x00"
	a.reconcileSeen.Range(func(key, _ any) bool {
		if s, ok := key.(string); ok && strings.HasPrefix(s, prefix) {
			a.reconcileSeen.Delete(key)
		}
		return true
	})
	if a.turnSels != nil {
		a.turnSels.Del(sessionID)
	}
	if a.tailRuns != nil {
		a.tailRuns.Del(sessionID)
	}
}

// reconcileRetryPrefix heads the repair prompt's reconcile section.
const reconcileRetryPrefix = "Observed failures still open"

// maxReconcileListed caps the rows the retry prompt names — and the
// rows commit marks seen. Rows past the cut render only as "… and N
// more" and stay unflagged, so they re-fire at a later boundary
// rather than being suppressed for reminders never delivered.
const maxReconcileListed = 10

// reconcileRetrySection renders the rows the finished run observed and
// left open. A row resolves only when its recorded command re-runs
// clean — the prompt names the exact commands rather than asking the
// model to rediscover them.
func reconcileRetrySection(t *edgeTrigger) string {
	if len(t.openFailures) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s — a run is not done while command(s) it ran still have open failure rows:\n", reconcileRetryPrefix)
	for i, f := range t.openFailures {
		if i >= maxReconcileListed {
			fmt.Fprintf(&b, "- … and %d more\n", len(t.openFailures)-maxReconcileListed)
			break
		}
		where := ""
		if f.CWD != "" && f.CWD != "." {
			where = " in " + tailSafeText(f.CWD)
		}
		// The row's fields are tool output persisted into memory —
		// the same neutralization and headline screen the tail render
		// applies runs here so a legacy poisoned row can't ride the
		// retry. The SQL join already happened; this is display only.
		headline := tailSafeText(cmdlog.ScreenHeadline(f.Headline))
		fmt.Fprintf(&b, "- `%s`%s — %s\n", tailSafeText(f.Cmd), where, headline)
	}
	b.WriteString("A failure row resolves only when its recorded command is re-run and passes. Re-run each listed command to verify the failure is gone; if it still fails, fix the cause or explain why it stays open. Do not report the task finished while these rows remain open. Flagged rows are not re-litigated this session — an explanation stands — but a row stays in memory until its command passes and flags again in a new session.\n")
	return b.String()
}

// reconcileExhaustNote renders the budget-exhausted line for observed
// failures still open. The line lands inside the final assistant
// message — the last text the model reads — so it must actively
// discharge the retry prompt's "do not report finished" directive,
// not merely stop re-firing: without the lift, the residue anchors a
// compliant model into an unbounded re-verify loop (#319).
func reconcileExhaustNote(t *edgeTrigger, attempts int) string {
	if len(t.openFailures) == 0 {
		return ""
	}
	return fmt.Sprintf("%d observed failure(s) still open after %d attempt(s). The retry budget is spent — they remain flagged but no longer block finishing: state them in your summary and finish.",
		len(t.openFailures), attempts)
}
