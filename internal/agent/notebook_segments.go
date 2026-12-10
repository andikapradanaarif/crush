package agent

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"charm.land/fantasy"
	notebooktool "github.com/charmbracelet/crush/internal/agent/tools/notebook"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/notebook"
)

const (
	// segmentTokenThreshold closes a segment once it accumulates this
	// many estimated tokens. It is the effective granularity of the
	// raw window: DefaultRawTokenBudget becomes a soft ceiling over
	// whole segments rather than a hard cut.
	segmentTokenThreshold = 15_000
	// segmentMaxStepCount closes a segment after this many assistant
	// steps even when the token threshold has not tripped.
	segmentMaxStepCount = 10
	// stubRecentSegmentGuard is the recency guard for stub promotion
	// in segment terms: results in the last two segments (the open
	// segment and the most recent closed one) are never stubbed.
	stubRecentSegmentGuard = 2
	// segmentRetryBase/segmentRetryMax bound the exponential backoff
	// applied to failed segment generation attempts.
	segmentRetryBase = 30 * time.Second
	segmentRetryMax  = 10 * time.Minute
	// segmentGenBurstLimit caps how many segment generations one
	// detection pass may fire. A legacy session or crash-recovery
	// backlog would otherwise launch a small-model call per uncovered
	// segment at once; uncovered segments stay raw via pull-back and
	// are picked up by later passes.
	segmentGenBurstLimit = 4
	// segmentGenTimeout bounds a detached generation goroutine. A
	// hung small-model call must eventually release its in-flight
	// mark so the segment retries under backoff instead of staying
	// raw forever.
	segmentGenTimeout = 10 * time.Minute
)

// segmentKey identifies a segment within a session: its turn number
// and its index within that turn.
type segmentKey struct {
	turn    int64
	segment int64
}

// segment is a group of completed steps inside a user turn — the
// coverage and recency unit for intra-turn boundaries. Start is
// inclusive, End exclusive; both are message indices into the slice
// the segment was computed on. Open marks the trailing segment still
// accumulating steps: it is always raw and never needs coverage.
type segment struct {
	turn   int64
	number int64
	start  int
	end    int
	open   bool
}

func (s segment) key() segmentKey {
	return segmentKey{turn: s.turn, segment: s.number}
}

// allCallsResolved is the reference predicate for segment safety.
// segmentBoundaries implements a strictly stricter variant inline via
// its pending map — it keeps a call pending until the LAST position
// of its results, while this predicate accepts the first — so tests
// asserting this on every closed boundary verify the minimum
// invariant the implementation must satisfy.
//
// allCallsResolved reports whether index i is a safe cut: every tool
// call in msgs[:i] has its result in msgs[:i], or has no result
// anywhere in msgs. A call whose result exists but lands after i makes
// the cut unsafe — it would split a call from its result. A call with
// no result anywhere (cancelled/interrupted calls never produce one;
// the render synthesizes a response instead) is an orphan and must not
// block, or one cancelled call would freeze the predicate and pin the
// entire post-cancel tail raw forever.
func allCallsResolved(msgs []message.Message, i int) bool {
	resolved := make(map[string]bool) // results at index < i
	known := make(map[string]bool)    // results anywhere in msgs
	for j, m := range msgs {
		if m.Role != message.Tool {
			continue
		}
		for _, tr := range m.ToolResults() {
			known[tr.ToolCallID] = true
			if j < i {
				resolved[tr.ToolCallID] = true
			}
		}
	}
	for j := 0; j < i && j < len(msgs); j++ {
		if msgs[j].Role != message.Assistant {
			continue
		}
		for _, tc := range msgs[j].ToolCalls() {
			if known[tc.ID] && !resolved[tc.ID] {
				return false
			}
		}
	}
	return true
}

// segmentBoundaries partitions msgs into segments. A segment closes at
// the first safe index after any of: the token threshold since the
// segment opened, the step cap, or a user message (a hard boundary —
// a folded mid-run prompt ends the segment and starts a new turn).
// The final segment is the open tail. Segmentation is deterministic
// and forward-only, and the token accumulator counts full stored
// content regardless of stub application, so a promotion inside a
// closed segment cannot drift its recomputed close point.
func segmentBoundaries(msgs []message.Message, tokenThreshold, maxSteps int) []segment {
	if len(msgs) == 0 {
		return nil
	}
	// Index the LAST position of each call's result so the walk keeps
	// a call pending until every stored result for it has been passed
	// — a call whose results span multiple tool messages must not be
	// cut between them.
	resultPos := make(map[string]int)
	for i, m := range msgs {
		if m.Role != message.Tool {
			continue
		}
		for _, tr := range m.ToolResults() {
			resultPos[tr.ToolCallID] = i
		}
	}
	// pending holds calls whose result lands at or after the current
	// position. Orphaned calls (no result anywhere) are never added.
	pending := make(map[string]int)
	// resolvedBefore drops entries whose result precedes a cut at
	// index cut, leaving exactly the calls that would be split.
	resolvedBefore := func(cut int) {
		for id, pos := range pending {
			if pos < cut {
				delete(pending, id)
			}
		}
	}

	turns := messageTurns(msgs)
	var segs []segment
	start := 0
	acc := 0
	steps := 0
	curTurn := turns[0]
	var segNum int64
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		if m.Role == message.Assistant {
			for _, tc := range m.ToolCalls() {
				if pos, ok := resultPos[tc.ID]; ok && pos > i {
					pending[tc.ID] = pos
				}
			}
			steps++
		}
		acc += estimateSegmentTokens(msgs[i : i+1])
		cut := i + 1
		if cut >= len(msgs) {
			break
		}
		resolvedBefore(cut)
		if isRealUserMsg(msgs[cut]) {
			// A real user message is a hard boundary and wins over
			// the pending guard: a call whose results straddle the
			// fold cannot block it, or the segment would swallow the
			// user message and mislabel every following segment's
			// turn. Harness rows (repair prompts, shell outputs,
			// reports) are inside a turn — the straggler result
			// lands in the next segment as an orphan, which the
			// renderer drops gracefully.
			segs = append(segs, segment{turn: curTurn, number: segNum, start: start, end: cut})
			start = cut
			acc, steps = 0, 0
			curTurn = turns[cut]
			segNum = 0
			continue
		}
		if len(pending) > 0 {
			// Unsafe: a call opened before the cut resolves after
			// it. Keep accumulating until the run completes.
			continue
		}
		if acc >= tokenThreshold || steps >= maxSteps {
			segs = append(segs, segment{turn: curTurn, number: segNum, start: start, end: cut})
			start = cut
			acc, steps = 0, 0
			segNum++
		}
	}
	segs = append(segs, segment{turn: curTurn, number: segNum, start: start, end: len(msgs), open: true})
	return segs
}

// estimateSegmentTokens is the segmentation accumulator: unlike
// estimateRawMessageTokens it always counts full stored content,
// ignoring whether a superseded mark has been applied. Stability of
// the close point must not depend on prompt-assembly state.
func estimateSegmentTokens(msgs []message.Message) int {
	var totalChars int
	for _, m := range msgs {
		for _, part := range m.Parts {
			switch v := part.(type) {
			case message.TextContent:
				totalChars += len(v.Text)
			case message.ToolCall:
				totalChars += len(v.Input)
			case message.ToolResult:
				totalChars += len(v.Content)
			case message.ReasoningContent:
				totalChars += len(v.Thinking)
			}
		}
	}
	return totalChars / 4
}

// findSegmentBoundaryByTokenBudget returns the index where the raw
// window starts. The raw window is always whole segments: the open
// tail plus however many trailing closed segments fit the budget. A
// closed segment that lacks processed coverage stays raw — the stale
// pull-back moves the boundary to the oldest uncovered segment's
// start, so nothing drops without entries behind it.
func findSegmentBoundaryByTokenBudget(msgs []message.Message, tokenBudget int, segs []segment, processed map[segmentKey]bool) int {
	if tokenBudget <= 0 || len(segs) == 0 {
		return 0
	}
	boundary := 0
	accumulated := 0
	for i := len(segs) - 1; i >= 0; i-- {
		s := segs[i]
		segTokens := estimateRawMessageTokens(msgs[s.start:s.end])
		if !s.open && accumulated+segTokens > tokenBudget {
			boundary = s.end
			break
		}
		boundary = s.start
		accumulated += segTokens
	}
	// Stale-segment fallback: coverage is per segment, so a dropped
	// segment without a processed marker pulls the boundary back to
	// its start — exposing roughly one segment, not the whole turn.
	for _, s := range segs {
		if s.open || s.end > boundary {
			break
		}
		if !processed[s.key()] {
			boundary = s.start
			break
		}
	}
	return boundary
}

// boundarySegmentKey returns the coverage key of the segment starting
// at boundary — the (turn, segment) pair entries compare against.
// Boundaries always land on segment starts; the zero key is the
// fallback for an empty list.
func boundarySegmentKey(segs []segment, boundary int) segmentKey {
	for _, s := range segs {
		if s.start == boundary {
			return s.key()
		}
		if s.start > boundary {
			break
		}
	}
	return segmentKey{}
}

// segmentOrdinals maps each message index to its segment's position in
// segs, for the segment-grained recency guard.
func segmentOrdinals(segs []segment, n int) []int {
	ord := make([]int, n)
	for i, s := range segs {
		for j := s.start; j < s.end && j < n; j++ {
			ord[j] = i
		}
	}
	return ord
}

// segmentRetryDue reports whether an unprocessed segment's next
// generation attempt is due — exponential backoff on retry_count,
// capped, so a persistently failing segment does not re-fire an LLM
// call on every detection pass.
func segmentRetryDue(seg notebook.ProcessedSegment, now time.Time) bool {
	if seg.LastAttemptAt == 0 {
		return true
	}
	backoff := segmentRetryBase << min(seg.RetryCount, 6)
	if backoff > segmentRetryMax {
		backoff = segmentRetryMax
	}
	return now.Sub(time.Unix(seg.LastAttemptAt, 0)) >= backoff
}

// segmentTracker holds the per-session in-memory segment state: which
// segments have a generation goroutine in flight (intra-process dedup
// — detection re-runs every step while generation is async), whether
// the pre-upgrade backfill has been attempted, and which drifted
// processed rows have already been logged.
type segmentTracker struct {
	mu                sync.Mutex
	inflight          map[segmentKey]bool
	backfillAttempted bool
	driftLogged       map[segmentKey]bool
	// digests holds the per-turn digest generation claims — the
	// in-flight dedup for the run-end catch-up pass; see
	// notebook_digest.go.
	digests map[int64]bool
	// Checkpoint bookkeeping: checkpointStamp/checkpointInFlight are
	// the per-run generation claim; checkpointFailures counts mid-run
	// failures against checkpointFailureRun's stamp — see
	// notebook_checkpoint.go.
	checkpointStamp      uint64
	checkpointInFlight   bool
	checkpointFailures   int
	checkpointFailureRun uint64
}

func newSegmentTracker() *segmentTracker {
	return &segmentTracker{inflight: make(map[segmentKey]bool), driftLogged: make(map[segmentKey]bool), digests: make(map[int64]bool)}
}

// markInflight atomically claims a segment for generation. The mark is
// taken in the same critical section as the decision to generate so a
// detection pass running while a completion commits cannot re-fire.
func (t *segmentTracker) markInflight(key segmentKey) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.inflight[key] {
		return false
	}
	t.inflight[key] = true
	return true
}

// clearInflight releases a segment's generation claim. Called only
// after the entries+marker commit has landed — clearing earlier would
// let a detection pass in the gap re-fire.
func (t *segmentTracker) clearInflight(key segmentKey) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.inflight, key)
}

func (t *segmentTracker) claimBackfill() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.backfillAttempted {
		return false
	}
	t.backfillAttempted = true
	return true
}

func (t *segmentTracker) resetBackfill() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.backfillAttempted = false
}

// claimDriftLog returns true the first time a drifted processed row is
// reported — the condition never self-resolves, so without the claim
// every detection pass would emit the same warning.
func (t *segmentTracker) claimDriftLog(key segmentKey) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.driftLogged[key] {
		return false
	}
	t.driftLogged[key] = true
	return true
}

// cachedPrefix is the rendered notebook prefix (notebook system
// message plus optional auto-inject message) cached on the boundary
// value and a fingerprint of everything the render reads: entries and
// relevance refs. A boundary that does not move reuses the cached
// prefix — the splice still runs every step, but the re-render is
// gated on actual input change, which makes the byte-identical-no-op
// criterion trivially satisfiable. files holds the file: basenames the
// render injected — the set the re-view counter joins view calls
// against.
type cachedPrefix struct {
	boundary    int
	fingerprint uint64
	msgs        []fantasy.Message
	files       map[string]bool
	// covered records whether the render's covered span had any real
	// entries — the value the boundary-rollback check needs on a
	// cache hit, where renderNotebookPrefix doesn't run.
	covered bool
}

// errNotebookPrefixEmpty marks a successful render that emitted
// nothing for the covered span — coverage said the segments were
// processed but no entries exist to stand in for them. The caller
// treats it like a fetch failure: the boundary rolls back to
// verbatim rather than evicting history to nothing.
var errNotebookPrefixEmpty = errors.New("notebook prefix rendered no covered entries")

func (a *sessionAgent) segTokenBudget() int {
	if a.segmentTokenBudget > 0 {
		return a.segmentTokenBudget
	}
	return segmentTokenThreshold
}

func (a *sessionAgent) segMaxSteps() int {
	if a.segmentMaxSteps > 0 {
		return a.segmentMaxSteps
	}
	return segmentMaxStepCount
}

func (a *sessionAgent) segmentTracker(sessionID string) *segmentTracker {
	return a.segmentTrackers.GetOrSet(sessionID, newSegmentTracker)
}

// detectSegments is the per-step segment pass: recompute segment
// boundaries, backfill the registry for pre-upgrade sessions, record
// freshly closed segments as unprocessed, and fire generation for any
// closed segment lacking coverage — including catch-up for past turns
// whose runs never generated entries. It returns the segments and the
// set of segment keys with committed coverage. All durable writes go
// through a bounded detached context so a stream cancellation cannot
// wedge the registry.
func (a *sessionAgent) detectSegments(ctx context.Context, sessionID string, msgs []message.Message) (segs []segment, processed map[segmentKey]bool) {
	segs = segmentBoundaries(msgs, a.segTokenBudget(), a.segMaxSteps())
	processed = make(map[segmentKey]bool)
	if sessionID == "" || a.notebook == nil {
		return segs, processed
	}
	detCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	tracker := a.segmentTracker(sessionID)

	registry, err := a.segmentRegistry(detCtx, sessionID)
	if err != nil {
		return segs, processed
	}

	// Migration backfill: a pre-upgrade session has entries but an
	// empty registry. Mark every closed segment of a turn that has
	// entries processed directly — no regeneration, or covered turns
	// would double into the notebook. Runs once per session; a failed
	// attempt resets so the next pass retries.
	if len(registry) == 0 && tracker.claimBackfill() {
		if a.backfillSegmentRegistry(detCtx, sessionID, segs) {
			if registry, err = a.segmentRegistry(detCtx, sessionID); err != nil {
				return segs, processed
			}
		} else {
			tracker.resetBackfill()
		}
	}

	fired := 0
	closed := false
	for _, s := range segs {
		key := s.key()
		row, recorded := registry[key]
		if s.open {
			// The trailing segment stays open until the next user
			// message lands, but a run-end pass may already have
			// committed coverage for its current extent — an
			// extent-matching processed row counts as covered so the
			// just-finished turn satisfies the prior-turn collapse
			// gate at the next run's start.
			if recorded && row.State == notebook.SegmentProcessed &&
				row.StartIndex == int64(s.start) && row.EndIndex == int64(s.end) {
				processed[key] = true
			}
			continue
		}
		if !recorded {
			// Record the close before the boundary walk so this same
			// render's pull-back already sees the segment.
			if err := a.notebook.RecordSegmentClose(detCtx, sessionID, s.turn, s.number, int64(s.start), int64(s.end)); err != nil {
				slog.Warn("Failed to record segment close", "session_id", sessionID, "turn", s.turn, "segment", s.number, "error", err)
				continue
			}
			closed = true
			row = notebook.ProcessedSegment{TurnNumber: s.turn, SegmentNumber: s.number, State: notebook.SegmentUnprocessed}
			registry[key] = row
		} else if row.State == notebook.SegmentUnprocessed &&
			(row.StartIndex != int64(s.start) || row.EndIndex != int64(s.end)) {
			// The recomputed extent drifted from what was recorded —
			// refresh the row (upsert applies while unprocessed) so
			// generation covers the current extent.
			if err := a.notebook.RecordSegmentClose(detCtx, sessionID, s.turn, s.number, int64(s.start), int64(s.end)); err == nil {
				row.StartIndex = int64(s.start)
				row.EndIndex = int64(s.end)
				registry[key] = row
			}
		}
		if row.State == notebook.SegmentProcessed {
			// Coverage claims are extent-checked: a processed row
			// whose recorded extent no longer matches the recomputed
			// segment fails closed and stays raw rather than dropping
			// messages it may not actually summarize.
			if row.StartIndex == int64(s.start) && row.EndIndex == int64(s.end) {
				processed[key] = true
			} else if tracker.claimDriftLog(key) {
				slog.Warn("Processed segment extent drifted; keeping raw",
					"session_id", sessionID, "turn", s.turn, "segment", s.number,
					"recorded", fmt.Sprintf("[%d,%d)", row.StartIndex, row.EndIndex),
					"recomputed", fmt.Sprintf("[%d,%d)", s.start, s.end))
			}
			continue
		}
		if fired >= segmentGenBurstLimit ||
			!segmentRetryDue(row, time.Now()) || !tracker.markInflight(key) {
			continue
		}
		fired++
		// Each goroutine gets a private deep clone: flagging and
		// promotion mutate tool-result parts and mark pointers, so a
		// shared or shallow clone would race with sibling goroutines
		// and with stub promotion on this goroutine. The context is
		// detached but bounded — a hung call must release the
		// in-flight mark so the segment retries under backoff.
		genMsgs := cloneMessagesForGen(msgs[s.start:s.end])
		genCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), segmentGenTimeout)
		if a.syncSegmentGen {
			a.generateSegment(genCtx, sessionID, s, genMsgs, tracker)
			cancel()
		} else {
			a.spawnDetached(func() {
				defer cancel()
				a.generateSegment(genCtx, sessionID, s, genMsgs, tracker)
			})
		}
	}
	// Write-boundary checkpoint trigger — runs on the same per-step
	// detection pass, cheap-scan first.
	a.maybeCheckpointBoundary(ctx, sessionID, msgs, segs, processed)

	// Flag superseded tool results once per pass that fired generation
	// or recorded a close — the mid-run stub win ("a read superseded
	// two segments ago gets stubbed") needs a pass over the full
	// history; running it only on fires would delay supersession while
	// a slow generation sits in-flight.
	if (fired > 0 || closed) && a.stubSuperseded {
		flagMsgs := cloneMessagesForGen(msgs)
		flagCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), segmentGenTimeout)
		if a.syncSegmentGen {
			a.flagPrunableToolResults(flagCtx, flagMsgs)
			cancel()
		} else {
			a.spawnDetached(func() {
				defer cancel()
				a.flagPrunableToolResults(flagCtx, flagMsgs)
			})
		}
	}
	return segs, processed
}

// isHydratedSeed reports whether the entry was written by session
// hydration — the tag SyncEntries also uses to keep seeds out of
// mem0.
func isHydratedSeed(e notebook.Entry) bool {
	return slices.Contains(e.Tags, notebook.TagHydrated)
}

// cloneMessagesForGen deep-copies messages for a generation goroutine.
// Message.Clone copies the parts slice but shares pointer fields —
// ToolResult.Superseded is a *SupersededMark that stub flagging and
// promotion both mutate, so the mark must be copied too or a
// generation goroutine still aliases the live message's marks.
func cloneMessagesForGen(msgs []message.Message) []message.Message {
	out := make([]message.Message, len(msgs))
	for i := range msgs {
		out[i] = msgs[i].Clone()
		for j, p := range out[i].Parts {
			if tr, ok := p.(message.ToolResult); ok && tr.Superseded != nil {
				mark := *tr.Superseded
				tr.Superseded = &mark
				out[i].Parts[j] = tr
			}
		}
	}
	return out
}

// segmentRegistry loads the processed_segments table into a lookup
// keyed by (turn, segment).
func (a *sessionAgent) segmentRegistry(ctx context.Context, sessionID string) (map[segmentKey]notebook.ProcessedSegment, error) {
	rows, err := a.notebook.ProcessedSegments(ctx, sessionID)
	if err != nil {
		slog.Error("Failed to list processed segments", "session_id", sessionID, "error", err)
		return nil, err
	}
	registry := make(map[segmentKey]notebook.ProcessedSegment, len(rows))
	for _, r := range rows {
		registry[segmentKey{turn: r.TurnNumber, segment: r.SegmentNumber}] = r
	}
	return registry, nil
}

// backfillSegmentRegistry marks segments of turns that already have
// entries as processed — including the open tail. A turn with
// turn-grain entries is always a completed run, so its open tail's
// extent [start, len(msgs)) is final: it closes at exactly that index
// when the next user message lands, and the extent match keeps it
// processed instead of regenerating over messages the turn-grain
// entries already summarize. Returns false when the backfill could
// not complete so the caller retries on the next pass.
func (a *sessionAgent) backfillSegmentRegistry(ctx context.Context, sessionID string, segs []segment) bool {
	turns, err := a.notebook.TurnsWithEntries(ctx, sessionID)
	if err != nil || len(turns) == 0 {
		return err == nil
	}
	var covered []notebook.ProcessedSegment
	for _, s := range segs {
		if !turns[s.turn] {
			continue
		}
		covered = append(covered, notebook.ProcessedSegment{
			TurnNumber:    s.turn,
			SegmentNumber: s.number,
			StartIndex:    int64(s.start),
			EndIndex:      int64(s.end),
		})
	}
	if len(covered) == 0 {
		return true
	}
	if err := a.notebook.MarkSegmentsProcessed(ctx, sessionID, covered); err != nil {
		slog.Error("Failed to backfill processed segments", "session_id", sessionID, "error", err)
		return false
	}
	return true
}

// generateSegment runs entry generation for one closed segment.
// Completion — entries and the processed marker — lands in one
// transaction inside GenerateSegmentEntries; on failure the in-flight
// mark clears and the segment stays unprocessed, retryable under
// backoff. The attempt stamp is recorded only when the generation
// ran to completion (success or real failure): a generation killed
// in flight — process exit, timeout — leaves no stamp, so it retries
// immediately instead of inheriting backoff it never earned.
func (a *sessionAgent) generateSegment(ctx context.Context, sessionID string, s segment, segMsgs []message.Message, tracker *segmentTracker) {
	defer tracker.clearInflight(s.key())
	err := a.notebook.GenerateSegmentEntries(ctx, sessionID, s.turn, s.number, int64(s.start), int64(s.end), segMsgs)
	if ctx.Err() == nil {
		if recErr := a.notebook.RecordSegmentAttempt(ctx, sessionID, s.turn, s.number); recErr != nil {
			slog.Warn("Failed to record segment attempt", "session_id", sessionID, "turn", s.turn, "segment", s.number, "error", recErr)
		}
	}
	if err != nil {
		slog.Error("Failed to generate segment entries", "session_id", sessionID, "turn", s.turn, "segment", s.number, "error", err)
		return
	}
	if a.notebookSyncMem0 && a.configStore != nil {
		entries, err := a.notebook.GetByTurnSegment(ctx, sessionID, s.turn, s.number)
		if err != nil {
			slog.Error("Failed to get segment entries for mem0 sync", "error", err)
		} else {
			// A checkpoint keyed to this segment can land while its
			// generation was in flight — runCheckpoint syncs those
			// itself, so syncing them here would double-push.
			fresh := slices.DeleteFunc(entries, func(e notebook.Entry) bool {
				return e.EventType == notebook.EventCheckpoint
			})
			mem0 := notebook.NewMem0Sync(a.configStore, a.notebookMemoryServer)
			mem0.SyncEntries(ctx, fresh)
		}
	}
}

// generateRunEndSegments is the post-run coverage pass: it fires
// generation for every segment of the turns this run produced that
// still lacks committed coverage — the uncovered tail plus any
// segments whose mid-run generation failed — and nothing before this
// run's first turn. Prior-turn closes retry under mid-run catch-up:
// PrepareStep(0) fires before the first request of every run
// (including no-tool-call runs), so the next run's rebuild always
// sees this run's persisted user message and detects the close.
// The tail becomes a closed segment the moment the next user message
// lands; writing its marker in the same transaction as its entries is
// what keeps the next run's catch-up from re-firing it into duplicate
// entries. A user message created by a *later* run (visible past this
// run's final assistant message) means the open tail belongs to that
// run and is left for its own detection.
func (a *sessionAgent) generateRunEndSegments(ctx context.Context, sessionID string, msgs []message.Message, preTurnMsgCount int, lastAssistantID string) {
	if a.notebook == nil || sessionID == "" || preTurnMsgCount >= len(msgs) {
		return
	}
	turns := messageTurns(msgs)
	thisTurn := turns[preTurnMsgCount]
	segs := segmentBoundaries(msgs, a.segTokenBudget(), a.segMaxSteps())

	// The tail belongs to the turn containing this run's final
	// assistant message; a user message after it means a newer run
	// owns the tail now.
	tailTurn := thisTurn
	if lastAssistantID != "" {
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].ID == lastAssistantID {
				tailTurn = turns[i]
				break
			}
		}
	}

	registry, err := a.segmentRegistry(ctx, sessionID)
	if err != nil {
		return
	}
	tracker := a.segmentTracker(sessionID)
	for _, s := range segs {
		if s.turn < thisTurn || s.turn > tailTurn {
			continue
		}
		if s.open && s.turn != tailTurn {
			continue
		}
		key := s.key()
		row, recorded := registry[key]
		if !recorded {
			if err := a.notebook.RecordSegmentClose(ctx, sessionID, s.turn, s.number, int64(s.start), int64(s.end)); err != nil {
				slog.Warn("Failed to record segment close", "session_id", sessionID, "turn", s.turn, "segment", s.number, "error", err)
				continue
			}
			row = notebook.ProcessedSegment{State: notebook.SegmentUnprocessed}
			registry[key] = row
		}
		if row.State == notebook.SegmentProcessed || !tracker.markInflight(key) {
			continue
		}
		genMsgs := cloneMessagesForGen(msgs[s.start:s.end])
		genCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), segmentGenTimeout)
		if a.syncSegmentGen {
			a.generateSegment(genCtx, sessionID, s, genMsgs, tracker)
			cancel()
		} else {
			a.spawnDetached(func() {
				defer cancel()
				a.generateSegment(genCtx, sessionID, s, genMsgs, tracker)
			})
		}
	}
}

// prefixFingerprint hashes every input the notebook prefix render
// reads: the boundary position, its coverage key, the entries
// (identity plus the fields compaction rewrites), the relevance refs,
// the selection inputs — working set, file liveness, fill band — and
// toolPtr, the recall-pointer suffix the live tool set produces. The
// palette changes nothing else in the hash but SetTools can swap it
// mid-run, and a cached prefix must not serve a pointer to a tool the
// render would no longer emit. Identical inputs must render
// byte-identical output, so the cache key is the input set itself.
func prefixFingerprint(boundary int, bKey, floor segmentKey, entries []notebook.Entry, refs []string, sel selectionInput, toolPtr string) uint64 {
	h := fnv.New64a()
	var scratch [8]byte
	write := func(v int64) {
		binary.LittleEndian.PutUint64(scratch[:], uint64(v))
		h.Write(scratch[:])
	}
	write(int64(boundary))
	write(bKey.turn)
	write(bKey.segment)
	// The pass-1 recency floor moves when a zero-entry segment
	// commits inside the covered region — entries, refs, and the
	// boundary can all stay put while the render changes.
	write(floor.turn)
	write(floor.segment)
	write(sel.bandFloor.turn)
	write(sel.bandFloor.segment)
	for _, e := range entries {
		h.Write([]byte(e.ID))
		write(e.TurnNumber)
		write(e.SegmentNumber)
		write(e.EventNumber)
		write(e.CompressionLevel)
		write(e.TokenCount)
		// Hash the text itself, not just its length: compaction
		// rewrites entry text and only convention bumps the numeric
		// fields the fingerprint reads.
		h.Write([]byte(e.EntryText))
		write(int64(len(e.EntryText)))
		h.Write([]byte(e.EntryTextFull))
		write(int64(len(e.EntryTextFull)))
	}
	for _, r := range refs {
		h.Write([]byte(r))
		write(int64(len(r)))
	}
	// The working set grows mid-turn without touching entries/refs/
	// boundary, and a file dying changes no existing input — both must
	// join the hash or the cache serves stale renders.
	for _, base := range slices.Sorted(maps.Keys(sel.workingSet)) {
		h.Write([]byte(base))
		for _, p := range slices.Sorted(slices.Values(sel.workingSet[base])) {
			h.Write([]byte(p))
		}
	}
	for _, p := range slices.Sorted(maps.Keys(sel.livePaths)) {
		h.Write([]byte(p))
		if sel.livePaths[p] {
			write(1)
		} else {
			write(0)
		}
	}
	// The digest-eligible turn set changes the render (post-selection
	// demotion) without changing any entry — see the note where it is
	// populated in notebookPrefix.
	for _, t := range slices.Sorted(maps.Keys(sel.digestEligible)) {
		write(t)
	}
	h.Write([]byte(toolPtr))
	return h.Sum64()
}

// buildSelectionInput assembles the working set and file-liveness
// inputs for selection. The working set is the session's most recently
// touched files (basename -> tracked absolute paths); livePaths stats
// only the tracked paths whose basename appears on a COVERED candidate
// entry — bKey-scoped, so a post-boundary file's deletion can't churn
// the fingerprint into a byte-identical re-render.
func (a *sessionAgent) buildSelectionInput(ctx context.Context, sessionID string, entries []notebook.Entry, segs []segment, boundary int, bKey segmentKey) selectionInput {
	sel := selectionInput{bandFloor: fillBandFloor(segs, boundary)}
	if a.filetracker == nil {
		return sel
	}
	paths, err := a.filetracker.ListRecentReadFiles(ctx, sessionID, workingSetFileCap)
	if err != nil {
		// Silent here would disable the pass invisibly every step.
		slog.Debug("Working-set read list failed; skipping pass", "session_id", sessionID, "error", err)
		return sel
	}
	if len(paths) == 0 {
		return sel
	}
	sel.workingSet = make(map[string][]string, len(paths))
	for _, p := range paths {
		base := filepath.Base(p)
		sel.workingSet[base] = append(sel.workingSet[base], p)
	}
	// Stat only the tracked paths whose basename some covered
	// candidate entry carries — the demotion check can't see untagged
	// basenames, and entries at/after the boundary never render.
	want := make(map[string]bool)
	for _, e := range entries {
		if e.TurnNumber > bKey.turn || (e.TurnNumber == bKey.turn && e.SegmentNumber >= bKey.segment) {
			continue
		}
		for _, tag := range e.Tags {
			if base, ok := strings.CutPrefix(tag, "file:"); ok {
				want[base] = true
			}
		}
	}
	sel.livePaths = make(map[string]bool)
	for base := range want {
		for _, p := range sel.resolveFileTag(base) {
			_, err := os.Stat(p)
			// Only ErrNotExist counts as dead — a permission error or
			// transient FS failure is not evidence of deletion.
			sel.livePaths[p] = !errors.Is(err, fs.ErrNotExist)
		}
	}
	return sel
}

// notebookPrefix returns the prefix messages (notebook system message
// plus the optional auto-inject blob) for the given boundary. The
// render is cached on (boundary, fingerprint) so a step where nothing
// covered changed emits a byte-identical prefix without re-rendering.
// collapse carries the run's prior-turn collapse state — its
// digestTurns freeze is populated on the run's first call, before
// the cache check.
func (a *sessionAgent) notebookPrefix(ctx context.Context, sessionID string, msgs []message.Message, boundary int, bKey segmentKey, segs []segment, collapse *turnCollapse) ([]fantasy.Message, error) {
	if a.notebook == nil || sessionID == "" {
		return nil, nil
	}
	detCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	entries, err := a.notebook.GetEntries(detCtx, sessionID)
	if err != nil {
		slog.Error("Failed to get notebook entries", "error", err)
		// The prefix is the only render of the covered span — the
		// caller needs the error to roll the boundary back rather
		// than evict raw history to nothing.
		return nil, err
	}
	if boundary <= 0 && !slices.ContainsFunc(entries, isHydratedSeed) {
		// No covered segments yet and nothing seeded — nothing to
		// render. Hydration seeds are the carve-out: they exist
		// precisely for the first turn, and their sentinel keys sit
		// below every real boundary key so the downstream filters
		// pass them unmodified.
		return nil, nil
	}
	// Freeze digest eligibility here, before the cache check — a
	// prefix cache hit must not defer the per-run freeze past the
	// window where a mid-run digest commit could still slip in.
	freezeDigestEligibility(collapse, entries, bKey)
	// Refs and auto-inject scan the FULL message list for the latest
	// user message: once a long turn's initiating prompt is covered by
	// the notebook, the raw window holds no user message at all, and
	// restricting the scan to it would silently drop file: refs for
	// the rest of the run.
	refs := notebookRelevanceRefs(detCtx, a.sessions, sessionID, msgs)
	sel := a.buildSelectionInput(detCtx, sessionID, entries, segs, boundary, bKey)
	if collapse != nil {
		// The eligibility set is run-frozen, not entry-derived — a
		// later run can face the same entry set with a wider frozen
		// set (an earlier run froze before a digest committed). It
		// must feed the fingerprint or the cache can serve a render
		// built under the older, looser eligibility.
		sel.digestEligible = collapse.digestTurns
	}
	floor := coveredSegmentFloor(segs, boundary)
	// Compute the recall-pointer suffix once per render: it feeds both
	// the fingerprint and the breadcrumb, so a SetTools landing
	// mid-render cannot split the cache key from the content it keys.
	toolPtr := a.recallVia()
	fp := prefixFingerprint(boundary, bKey, floor, entries, refs, sel, toolPtr)
	var (
		prefix  []fantasy.Message
		covered bool
	)
	hit := false
	if a.prefixCache != nil {
		if c, ok := a.prefixCache.Get(sessionID); ok && c.boundary == boundary && c.fingerprint == fp {
			prefix, covered = c.msgs, c.covered
			hit = true
		}
	}
	if !hit {
		var files map[string]bool
		prefix, files, covered = a.renderNotebookPrefix(detCtx, sessionID, entries, msgs, bKey, floor, refs, sel, collapse, toolPtr)
		if a.prefixCache != nil {
			a.prefixCache.Set(sessionID, cachedPrefix{boundary: boundary, fingerprint: fp, msgs: prefix, files: files, covered: covered})
		}
	}
	if boundary > 0 && !covered {
		// The covered span produced no render — entries may be
		// missing for processed segments (a zero-event segment marks
		// coverage without writing any). Applying the boundary
		// anyway would evict that history to nothing; the caller
		// rolls back. The prefix still returns — nearly always nil
		// here since an auto-inject blob needs a covered entry, but
		// an entry committing mid-render could fill one.
		slog.Warn("Notebook prefix rendered no covered entries; boundary will roll back",
			"session", sessionID, "boundary", boundary)
		return prefix, errNotebookPrefixEmpty
	}
	return prefix, nil
}

// rebuildStepMessages recomputes the prompt from stored messages for
// the current step: flush pending debounced writes, re-list, run the
// shared preparePrompt path (segment detection, boundary, prefix), and
// re-attach the leading system message from the request's own message
// list. Returns false on any failure — the caller keeps Fantasy's
// accumulated messages, which is always a safe fallback.
func (a *sessionAgent) rebuildStepMessages(ctx context.Context, sessionID string, optionsMsgs []fantasy.Message, supportsImages, supportsAudio bool, collapse *turnCollapse) ([]fantasy.Message, bool) {
	// Update is debounced; List reads storage. Flush first so the
	// boundary never computes against a stale view.
	if err := a.messages.FlushAll(ctx); err != nil {
		slog.Warn("Failed to flush messages before step boundary recompute", "session_id", sessionID, "error", err)
		return nil, false
	}
	msgs, err := a.messages.List(ctx, sessionID)
	if err != nil || len(msgs) == 0 {
		return nil, false
	}
	history, _ := a.preparePrompt(ctx, msgs, supportsImages, supportsAudio, collapse, false)
	out := history
	if a.systemPrompt.Get() != "" && len(optionsMsgs) > 0 && optionsMsgs[0].Role == fantasy.MessageRoleSystem {
		out = make([]fantasy.Message, 0, len(history)+1)
		out = append(out, optionsMsgs[0])
		out = append(out, history...)
	}
	if envEnabled(envNotebookShadow) {
		// Shadow mode: rebuild and diff every step but splice nothing —
		// the request keeps Fantasy's accumulated messages.
		diffFantasyMessages(sessionID, optionsMsgs, out)
		return nil, false
	}
	return out, true
}

// envNotebookShadow switches the splice into shadow mode: the rebuild
// still runs every step but is only diffed against Fantasy's
// accumulated messages and logged — the request keeps the accumulated
// tail. Tail fidelity is a release blocker, so the mode stays as an
// escape hatch for comparing rebuilt and accumulated message lists on
// a live provider.
const envNotebookShadow = "CRUSH_NOTEBOOK_SHADOW"

func envEnabled(name string) bool {
	return os.Getenv(name) == "1" || strings.EqualFold(os.Getenv(name), "true")
}

// diffFantasyMessages compares what Fantasy accumulated (the list
// actually sent) with the rebuilt candidate and logs the first
// divergence. Part-level provider metadata (reasoning signatures,
// provider-executed calls) and rewritten tool-call inputs are the
// expected mismatch sources.
func diffFantasyMessages(sessionID string, accumulated, rebuilt []fantasy.Message) {
	n := min(len(accumulated), len(rebuilt))
	for i := 0; i < n; i++ {
		if !fantasyMessageEqual(accumulated[i], rebuilt[i]) {
			slog.Info("Notebook shadow diff: rebuilt message diverges",
				"session_id", sessionID,
				"index", i,
				"accumulated_role", accumulated[i].Role,
				"rebuilt_role", rebuilt[i].Role,
				"accumulated_parts", len(accumulated[i].Content),
				"rebuilt_parts", len(rebuilt[i].Content),
			)
			return
		}
	}
	if len(accumulated) != len(rebuilt) {
		slog.Info("Notebook shadow diff: rebuilt list length diverges",
			"session_id", sessionID,
			"accumulated_len", len(accumulated),
			"rebuilt_len", len(rebuilt),
		)
	}
}

// fantasyMessageEqual compares role plus each part's type and content
// — the wire-relevant payload — ignoring call-frame data like
// ProviderOptions, which is stripped and reapplied separately.
func fantasyMessageEqual(a, b fantasy.Message) bool {
	if a.Role != b.Role || len(a.Content) != len(b.Content) {
		return false
	}
	for i := range a.Content {
		if !fantasyPartEqual(a.Content[i], b.Content[i]) {
			return false
		}
	}
	return true
}

func fantasyPartEqual(a, b fantasy.MessagePart) bool {
	switch ap := a.(type) {
	case fantasy.TextPart:
		bp, ok := b.(fantasy.TextPart)
		return ok && ap.Text == bp.Text
	case *fantasy.TextPart:
		bp, ok := b.(*fantasy.TextPart)
		return ok && ap.Text == bp.Text
	case fantasy.ReasoningPart:
		bp, ok := b.(fantasy.ReasoningPart)
		return ok && ap.Text == bp.Text
	case *fantasy.ReasoningPart:
		bp, ok := b.(*fantasy.ReasoningPart)
		return ok && ap.Text == bp.Text
	case fantasy.FilePart:
		bp, ok := b.(fantasy.FilePart)
		return ok && ap.Filename == bp.Filename && ap.MediaType == bp.MediaType && string(ap.Data) == string(bp.Data)
	case *fantasy.FilePart:
		bp, ok := b.(*fantasy.FilePart)
		return ok && ap.Filename == bp.Filename && ap.MediaType == bp.MediaType && string(ap.Data) == string(bp.Data)
	case fantasy.ToolCallPart:
		bp, ok := b.(fantasy.ToolCallPart)
		return ok && ap.ToolCallID == bp.ToolCallID && ap.ToolName == bp.ToolName && ap.Input == bp.Input && ap.ProviderExecuted == bp.ProviderExecuted
	case *fantasy.ToolCallPart:
		bp, ok := b.(*fantasy.ToolCallPart)
		return ok && ap.ToolCallID == bp.ToolCallID && ap.ToolName == bp.ToolName && ap.Input == bp.Input && ap.ProviderExecuted == bp.ProviderExecuted
	case fantasy.ToolResultPart:
		bp, ok := b.(fantasy.ToolResultPart)
		return ok && ap.ToolCallID == bp.ToolCallID && fantasyToolResultOutputEqual(ap.Output, bp.Output)
	case *fantasy.ToolResultPart:
		bp, ok := b.(*fantasy.ToolResultPart)
		return ok && ap.ToolCallID == bp.ToolCallID && fantasyToolResultOutputEqual(ap.Output, bp.Output)
	}
	return false
}

func fantasyToolResultOutputEqual(a, b fantasy.ToolResultOutputContent) bool {
	switch ao := a.(type) {
	case fantasy.ToolResultOutputContentText:
		bo, ok := b.(fantasy.ToolResultOutputContentText)
		return ok && ao.Text == bo.Text
	case *fantasy.ToolResultOutputContentText:
		bo, ok := b.(*fantasy.ToolResultOutputContentText)
		return ok && ao.Text == bo.Text
	case fantasy.ToolResultOutputContentError:
		bo, ok := b.(fantasy.ToolResultOutputContentError)
		return ok && ao.Error != nil && bo.Error != nil && ao.Error.Error() == bo.Error.Error()
	case *fantasy.ToolResultOutputContentError:
		bo, ok := b.(*fantasy.ToolResultOutputContentError)
		return ok && ao.Error != nil && bo.Error != nil && ao.Error.Error() == bo.Error.Error()
	case fantasy.ToolResultOutputContentMedia:
		bo, ok := b.(fantasy.ToolResultOutputContentMedia)
		return ok && ao.Data == bo.Data && ao.MediaType == bo.MediaType && ao.Text == bo.Text
	case *fantasy.ToolResultOutputContentMedia:
		bo, ok := b.(*fantasy.ToolResultOutputContentMedia)
		return ok && ao.Data == bo.Data && ao.MediaType == bo.MediaType && ao.Text == bo.Text
	}
	return false
}

// renderNotebookPrefix filters entries to segments covered before the
// boundary, relevance-selects them, and renders the notebook system
// message plus the optional auto-inject blob. msgs is the full stored
// history — auto-inject scans it for the latest user message, which
// may itself sit inside the covered prefix of a long turn. The
// returned file set holds the file: basenames this render injected —
// the coverage signal the re-view counter joins against. collapse's
// digestTurns freeze happens in notebookPrefix before the cache
// check; the call here covers direct render callers. toolPtr is the
// recall-pointer suffix the caller computed once for this render —
// the same value the fingerprint hashed, so content and cache key
// can never split across a palette swap. The third return reports
// whether the covered span held any real entries — the signal the
// boundary-rollback check needs, since an auto-inject blob alone is
// not a covered-span render.
func (a *sessionAgent) renderNotebookPrefix(ctx context.Context, sessionID string, entries []notebook.Entry, msgs []message.Message, bKey segmentKey, floor segmentKey, refs []string, sel selectionInput, collapse *turnCollapse, toolPtr string) ([]fantasy.Message, map[string]bool, bool) {
	var filtered []notebook.Entry
	covered := false
	for _, e := range entries {
		if e.TurnNumber < bKey.turn || (e.TurnNumber == bKey.turn && e.SegmentNumber < bKey.segment) {
			filtered = append(filtered, e)
			// Hydration seeds key below every real boundary, so they
			// always filter in — they must not satisfy the covered-
			// span representation check on their own.
			if !isHydratedSeed(e) {
				covered = true
			}
		}
	}
	// notebookPrefix freezes digest eligibility before the cache
	// check; this call covers direct callers and is a no-op once the
	// run's set exists.
	freezeDigestEligibility(collapse, entries, bKey)
	if collapse != nil {
		sel.digestEligible = collapse.digestTurns
	}
	files := make(map[string]bool)
	var out []fantasy.Message
	// digested holds the turns whose digest rendered this prefix —
	// auto-inject drops their same-turn candidates so a digested
	// turn's entries never double into the prompt.
	var digested map[int64]bool
	if len(filtered) > 0 {
		selected, diff := selectNotebookEntries(filtered, refs, floor, sel)
		a.noteSelectionDiff(sessionID, diff)
		digested = renderedDigests(selected, sel.digestEligible)
		for _, e := range selected {
			// A checkpoint's file: tags cite evidence rather than
			// cover the file — counting them here would inflate
			// CoveredReViews, the metric the checkpoint eval arm
			// reads.
			if e.EventType == notebook.EventCheckpoint {
				continue
			}
			for _, tag := range e.Tags {
				if base, ok := strings.CutPrefix(tag, "file:"); ok {
					files[base] = true
				}
			}
		}
		rendered := notebook.RenderEntries(selected)
		// Turns whose every entry was budget-evicted have entries but
		// nothing rendered. Emit a breadcrumb so the omission isn't
		// silent — the raw window intentionally does not extend to
		// them. The omission check runs against the FULL filtered
		// set, so a render where every entry was evicted still emits
		// a pointers-only notebook message rather than nothing.
		selectedTurns := make(map[int64]bool, len(selected))
		for _, e := range selected {
			selectedTurns[e.TurnNumber] = true
		}
		var omitted []int64
		for _, e := range filtered {
			// Seeds key below every boundary — an evicted one would
			// print as "turn -1", so they never join the breadcrumb.
			if isHydratedSeed(e) {
				continue
			}
			if (rendered == "" || !selectedTurns[e.TurnNumber]) && !slices.Contains(omitted, e.TurnNumber) {
				omitted = append(omitted, e.TurnNumber)
			}
		}
		if len(omitted) > 0 {
			slices.Sort(omitted)
			if rendered != "" {
				rendered += "\n\n"
			}
			rendered += "[turns " + formatTurnRanges(omitted) + " have notebook entries not injected here" + toolPtr + "]"
		}
		if rendered != "" {
			msg := fantasy.NewSystemMessage("<notebook>\n" + rendered + "</notebook>")
			out = append(out, msg)
		}
	}
	if a.notebookAutoInject && len(msgs) > 0 {
		if injectMsg := a.maybeAutoInject(ctx, msgs, sessionID, bKey, files, digested); injectMsg != nil {
			out = append(out, *injectMsg)
		}
	}
	return out, files, covered
}

// recallVia names the notebook lookup tools the rendering agent can
// actually call, for pointers emitted into its prompt. The live tool
// set is the gate — a build-time flag goes stale when a config reload
// rebuilds the palette, and a pointer to a tool the agent lacks is a
// dead end. Empty when neither tool is present.
func (a *sessionAgent) recallVia() string {
	hasRecall := a.hasTool(notebooktool.RecallToolName)
	hasSearch := a.hasTool(notebooktool.SearchToolName)
	switch {
	case hasRecall && hasSearch:
		return " — recallable via notebook_recall/notebook_search"
	case hasRecall:
		return " — recallable via notebook_recall"
	case hasSearch:
		// Search returns titles and tags only — the omitted entries'
		// content is not recoverable through it, only browsable.
		return " — browsable via notebook_search"
	}
	return ""
}

// noteSelectionDiff folds one render's per-pass contribution counts
// into the session's sufficiency stats.
// freezeDigestEligibility lazily fixes the run's set of turns whose
// rendered digest may demote same-turn entries: the turns holding a
// granularity:turn digest inside the render boundary at the run's
// first prefix call. A digest committing mid-run busts the prefix
// cache via the entries fingerprint and renders — but with this
// frozen set it can never demote already-rendered entries
// mid-window.
func freezeDigestEligibility(collapse *turnCollapse, entries []notebook.Entry, bKey segmentKey) {
	if collapse == nil || collapse.digestTurns != nil {
		return
	}
	var eligible map[int64]bool
	for _, e := range entries {
		if e.TurnNumber > bKey.turn || (e.TurnNumber == bKey.turn && e.SegmentNumber >= bKey.segment) {
			continue // Past the render boundary — invisible this run.
		}
		if notebook.CheckpointGranularity(e) == notebook.GranularityTurn {
			if eligible == nil {
				eligible = make(map[int64]bool)
			}
			eligible[e.TurnNumber] = true
		}
	}
	// Like collapse.Set, an empty result must not freeze: the
	// pressure gate's disengaged renders pass a zero boundary key, so
	// freezing {} here would lock digest eligibility out for the run
	// even after the machinery engages.
	if len(eligible) > 0 {
		collapse.digestTurns = eligible
	}
}

func (a *sessionAgent) noteSelectionDiff(sessionID string, diff selectionDiff) {
	if a.nbStats == nil || sessionID == "" || diff.total() == 0 {
		return
	}
	a.nbStats.Update(sessionID, func(s *notebook.Stats) {
		s.SelPassRecency += diff.recency
		s.SelPassPinned += diff.pinned
		s.SelPassRefs += diff.refs
		s.SelPassWorking += diff.working
		s.SelPassFill += diff.fill
		if diff.checkpoints > 0 {
			s.CheckpointRenders++
		}
		if diff.digests > 0 {
			s.DigestRenders++
		}
		if diff.hydrated > 0 {
			s.HydrationRenders++
		}
	})
}
