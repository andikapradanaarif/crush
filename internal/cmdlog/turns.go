// Turn-level outcome labels (#340): the acceptance verdict at the
// unit procedural memory mines — one row per (session, user turn),
// carrying what the turn did (edited paths, added-line fingerprints,
// commands) and what the follow-up judged (next_verdict). Rows open
// unsettled and freeze once at their observation window's close —
// the same settlement contract the referent labels follow, so the
// fold and the calibrator never read a label that can still change.
package cmdlog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/charmbracelet/crush/internal/db"
	"github.com/charmbracelet/crush/internal/redact/scrub"
	"github.com/charmbracelet/crush/internal/toolclass"
)

// Turn outcome verdicts — the closed vocabulary settled rows carry.
// unknown covers every case the evidence cannot decide: read-only
// turns, unreadable files with no commit evidence, unparseable
// follow-ups. It is never a passing grade.
const (
	TurnAccepted = "accepted"
	TurnRevised  = "revised"
	TurnFailed   = "failed"
	TurnUnknown  = "unknown"
	// TurnNotApplicable marks a turn that carried no verdict-bearing
	// artifact at all — no edited paths and no test-kind command —
	// so there is nothing the evidence could have decided (r03: 13
	// of 14 settled 'unknown's were exactly this — Q&A, diagnostic,
	// and gh-poll turns the owner judged accepted). Kept out of
	// 'unknown' so the undecidable class holds only real ambiguity.
	TurnNotApplicable = "not_applicable"
)

// HunkEdit is one applied mutation's verbatim input pair (#394):
// the text it replaced and the text it wrote. old both preserves the
// pre-edit content and helps locate the region later; a write call
// contributes {new: content}, the old file being unknowable from the
// call. Entries stay per-edit so same-turn self-corrections don't
// blur together — a write-then-edit sequence must not read the
// write's text as still-live output.
type HunkEdit struct {
	Old string `json:"old,omitempty"`
	New string `json:"new,omitempty"`
}

// TurnOutcome is what one user turn did — the row's evidence columns.
// The agent extracts it from the message slice (or stored parts on
// backfill); the store owns settlement.
type TurnOutcome struct {
	SessionID string
	// TurnID is the turn's user-message ID — the row's identity.
	// Stable under compaction, where a slice-relative ordinal would
	// shift between the live tail and the full-transcript backfill.
	TurnID string
	// EditedPaths are the workspace-relative files the turn mutated.
	EditedPaths []string
	// EditHunks maps each edited path to the normalized added lines
	// its edits introduced — the survival fingerprint.
	EditHunks map[string][]string
	// HunkAdded maps each edited path to the turn's verbatim edits
	// there (#394) — the agent-output half of the (output,
	// what-the-region-became) pair the preference tier mines. The
	// store bounds and redacts at write.
	HunkAdded map[string][]HunkEdit
	// HunkSpans maps each edited path to the line spans the turn's
	// edits touched, computed at extraction from the tool results'
	// own before/after content — execution-time truth, immune to
	// whatever the user types or edits before the row records.
	HunkSpans map[string][]HunkSpan
	// Commands are the turn's bash invocations in ledger-normal form
	// (NormalizeOutcomeCommand).
	Commands []string
	// NextVerdict is the cue judgment the following user prompt
	// carried at record time — "" when the turn closed without a
	// follow-up (session end) or the backfill observed none.
	NextVerdict string
	// CreatedAt is the turn's user-message timestamp in millis. Zero
	// falls back to record time; the backfill stamps the real one so
	// historical rows keep their true observation window and commit
	// evidence inside it can still count.
	CreatedAt int64
}

// RecordTurnOutcome opens one turn's row on (session_id, turn_id).
// settle_at is the +24h cap off the turn's own timestamp; the
// newer-session trigger is evaluated at settle time. A conflict on
// an unsettled, still-unjudged placeholder row (next_verdict = ”)
// refreshes verdict and evidence — a backfill can mint a
// placeholder for a concurrent session's in-flight turn, and the
// real prompt's record must repair it. 'unknown' is a judged cue
// verdict, not a placeholder: a judged verdict or a frozen row is
// never rewritten.
func (s *service) RecordTurnOutcome(ctx context.Context, o TurnOutcome) error {
	if o.SessionID == "" || o.TurnID == "" {
		return nil
	}
	paths := marshalNoEscape(o.EditedPaths)
	hunks := marshalNoEscape(o.EditHunks)
	added := marshalNoEscape(s.buildHunkAdded(ctx, s.captureView(ctx), o.HunkAdded, o.HunkSpans, o.EditedPaths))
	cmds := marshalNoEscape(o.Commands)
	now := s.now().UnixMilli()
	createdAt := o.CreatedAt
	if createdAt <= 0 {
		createdAt = now
	}
	return s.q.InsertTurnOutcome(ctx, db.InsertTurnOutcomeParams{
		SessionID:    o.SessionID,
		TurnID:       o.TurnID,
		ProjectKey:   s.projectKey,
		EditedPaths:  string(paths),
		EditHunks:    string(hunks),
		Commands:     string(cmds),
		HunkAdded:    added,
		NextVerdict:  o.NextVerdict,
		SettleAt:     createdAt + settleWindowMillis,
		ParamVersion: s.paramVersion,
		CreatedAt:    createdAt,
		Workdir:      s.workingDir,
	})
}

// ListRecentSessionIDs exposes the session ids a backfill scans —
// sessions demonstrably in this project (the ledger-membership proof
// the query carries), except the live one, newest first. Sessions
// stamp created_at in seconds.
func (s *service) ListRecentSessionIDs(ctx context.Context, excludeID string, limit int) ([]db.ListRecentSessionsRow, error) {
	if limit <= 0 {
		limit = defaultListLimit
	}
	return s.q.ListRecentSessions(ctx, db.ListRecentSessionsParams{
		ID:           excludeID,
		ProjectKey:   s.projectKey,
		ProjectKey_2: s.projectKey,
		ProjectKey_3: s.projectKey,
		Limit:        int64(limit),
	})
}

// HasTurnOutcome reports whether a (session, turn) row exists — the
// backfill's skip check so already-recorded turns cost no parse.
func (s *service) HasTurnOutcome(ctx context.Context, sessionID, turnID string) (bool, error) {
	n, err := s.q.HasTurnOutcome(ctx, db.HasTurnOutcomeParams{
		SessionID: sessionID,
		TurnID:    turnID,
	})
	return n > 0, err
}

// SettleTurnOutcomes freezes the verdicts of turn rows whose window
// closed — same dual trigger as episode settlement, same frozen-once
// contract. Bounded per call; runs detached off the hot path.
func (s *service) SettleTurnOutcomes(ctx context.Context, limit int) error {
	// Same guard as the episode pass: writes are idempotent, so a
	// skipped pass under contention costs nothing.
	if !s.labelMu.TryLock() {
		return nil
	}
	defer s.labelMu.Unlock()
	if limit <= 0 {
		limit = defaultListLimit
	}
	now := s.now().UnixMilli()
	rows, err := s.q.ListUnsettledTurnOutcomes(ctx, db.ListUnsettledTurnOutcomesParams{
		ProjectKey: s.projectKey,
		SettleAt:   now,
		Limit:      int64(limit),
	})
	if err != nil || len(rows) == 0 {
		// No due rows: skip the worktree-listing probe and the
		// evidence prefetch entirely — the pass costs the query
		// alone.
		return err
	}
	// Same batching as the episode pass: one git log + one ledger
	// read over the union window, then per-row filtering. The
	// capture view is per pass: worktrees created or removed
	// mid-batch resolve at the pass's own discovery.
	v := s.captureView(ctx)
	winLo, winHi := now, int64(0)
	winEnds := make([]int64, len(rows))
	for i, r := range rows {
		winEnds[i] = s.windowEnd(ctx, r.CreatedAt, r.SessionID, r.SettleAt)
		if r.CreatedAt < winLo {
			winLo = r.CreatedAt
		}
		if winEnds[i] > winHi {
			winHi = winEnds[i]
		}
	}
	ev := s.prefetchCommitEvidence(ctx, winLo, winHi)
	// One later-rows read for the whole batch — the per-row filter
	// (created_at > row's) happens in memory instead of an unbounded
	// query per settling row.
	later := s.laterEditedPaths(ctx, s.projectKey, winLo)
	for i, r := range rows {
		if err := s.settleTurn(ctx, r, winEnds[i], ev, now, later, v); err != nil {
			return err
		}
	}
	return nil
}

// settleTurn computes one row's verdict inside its closed window and
// freezes it. The order encodes the review's rules: a revision cue
// leads — it is scoped to this very turn, so it judges the unit the
// row certifies — and it is the ONLY revised evidence (r03: the six
// drifted-hunk 'revised' calls the owner disputed were post-apply
// polish, not direction corrections — divergence alone now falls
// through to commit-or-unknown). A turn with no verdict-bearing
// artifact settles not_applicable rather than unknown. A red test
// verdict fails only a turn that RAN the red command — the
// session-grain read failed every turn when any turn's test went
// red, minting 'failed' on unrelated PR-ops turns (#353's
// acknowledged smear, r03's two disputed 'failed' rows). Acceptance
// requires survival or external-commit evidence — never a default.
// ReferentEpisodeOutcome intentionally inverts the cue-vs-artifact
// order: an episode's claim is path-scoped, so the file's own
// survival/commit evidence outranks a cue that may object to a
// different file in the same turn.
func (s *service) settleTurn(ctx context.Context, r db.ListUnsettledTurnOutcomesRow, winEnd int64, ev commitEvidence, now int64, laterRows []laterEditRow, v *captureView) error {
	var paths []string
	var hunks map[string][]string
	var cmds []string
	// Columns written by this package are JSON-or-empty; a corrupt
	// cell degrades to zero evidence — the honest failure shape.
	_ = json.Unmarshal([]byte(r.EditedPaths), &paths)
	_ = json.Unmarshal([]byte(r.EditHunks), &hunks)
	_ = json.Unmarshal([]byte(r.Commands), &cmds)

	var added map[string]hunkAddedEntry
	// hunk_added columns written by this package are JSON-or-empty;
	// a corrupt cell degrades to no spans — settle marks the path's
	// region unknown rather than guessing at it. Note this is the
	// list-time snapshot: a placeholder-repair landing between the
	// batch list and SettleTurnOutcome freezes hunk_after off stale
	// spans while hunk_added stores the repaired ones. The same
	// gap pre-exists for edit_hunks/verdict — the pair inherits it.
	_ = json.Unmarshal([]byte(r.HunkAdded), &added)
	later := map[string]bool{}
	for _, lr := range laterRows {
		if lr.createdAt <= r.CreatedAt {
			continue
		}
		for _, p := range lr.paths {
			later[p] = true
		}
	}
	// A row settling far past its own window — almost always a
	// backfilled historical turn — produces a stale pair: the
	// windows are real but the "post-window" state is not.
	stale := now-r.CreatedAt > 2*settleWindowMillis

	// Reads route through the row's stamped workdir (#360) — under a
	// shared store the settling service's own checkout is the wrong
	// place to look.
	base := r.Workdir
	if base == "" {
		base = s.workingDir
	}
	diverged := false
	// decidable marks "at least one fingerprint produced a readable
	// survival verdict" — either way it read. A diverged read is
	// decidable too, so acceptance must also require !diverged:
	// every readable fingerprint survived.
	decidable := false
	after := make(map[string]hunkAfterEntry, len(paths))
	afterTotal := 0
	var repoPaths []string
	for _, p := range paths {
		hint := ""
		var recs []HunkSpan
		if e, ok := added[p]; ok {
			recs = e.Spans
			hint = e.RepoPath
		}
		// The commit-evidence keyspace is repo-relative: the
		// recorded repo path when there is one, else the path
		// resolved under a capture root, else the stored spelling
		// under the workspace prefix — the legacy lookup form.
		rp := hint
		if rp == "" {
			if _, sub, _, ok := resolveTarget(p, base, v.roots); ok {
				rp = repoPath(sub)
			} else if workspacePathSafe(p) {
				rp = s.repoPrefix + p
			}
		}
		if rp != "" {
			repoPaths = append(repoPaths, rp)
		}
		fr := s.readHunkSource(ctx, p, base, v, hint)
		after[p] = captureHunkCell(fr, p, recs, later[p], stale, &afterTotal)
		if len(hunks[p]) == 0 {
			// An empty fingerprint (a pure deletion, or a
			// pre-fingerprint row) abstains — absence is no
			// evidence.
			continue
		}
		// Verdict parity with the pre-capture reader: the
		// fingerprint check reads ANY readable file — a file the
		// capture gates as too_large or binary still yields a
		// survival verdict, same as before #394.
		data, ok := fr.data, fr.state == hunkOK
		if !ok && !fr.escaped {
			if root, sub, _, rok := resolveTarget(p, base, v.roots); rok {
				data, _, ok = s.readCaptureData(ctx, v, root, sub, rp)
			} else {
				data, _, ok = s.readCaptureData(ctx, v, "", "", rp)
			}
		}
		switch {
		case ok:
			if d := fingerprintDiverged(data, hunks[p]); d.Valid {
				decidable = true
				if d.Int64 == 1 {
					diverged = true
				}
			}
		case fr.escaped:
			// Out-of-scope targets abstain, same as the
			// pre-capture reader's textual-escape rule; symlink
			// escapes are this column's narrowing.
		default:
			// A safe path that still doesn't read is gone or
			// refused — nothing survived.
			decidable, diverged = true, true
		}
	}
	committed := s.hasRepo && len(repoPaths) > 0 &&
		ev.inWindow(repoPaths, r.CreatedAt, winEnd)
	hasTestCmd := slices.ContainsFunc(cmds, func(c string) bool {
		return toolclass.CommandKind(c) == toolclass.CommandKindTest
	})
	green := s.turnTestsGreen(ctx, r.SessionID, cmds)

	var verdict string
	switch {
	case r.NextVerdict == ReferentRevised:
		// The re-scope cue is the only revised evidence: a user
		// redirect is what gold calls revision; hunk drift without
		// it is polish the owner still judged right (r03: 6/8
		// disputed 'revised' calls were exactly that).
		verdict = TurnRevised
	case len(paths) == 0 && !hasTestCmd:
		// No edits and nothing the ledger could verdict — a Q&A,
		// diagnostic, or gh-poll turn. Not 'unknown': unknown is
		// for ambiguity among real evidence.
		verdict = TurnNotApplicable
	case green.Valid && green.Int64 == 0:
		// Turn-grain: one of THIS turn's test commands ended red —
		// "failed" means this turn's own verification failed, not
		// that some other turn's did (#353's smear, fixed for the
		// turn channel).
		verdict = TurnFailed
	case committed || (decidable && !diverged):
		verdict = TurnAccepted
	case len(paths) == 0 && green.Valid && green.Int64 == 1:
		// A command-only turn whose own test commands all ended
		// green. Edit-only turns can't reach this arm — a pure
		// deletion leaves no fingerprint to read, so decidable
		// stays false and the row can only accept via commit
		// evidence. Asymmetric by design: missing evidence is
		// never acceptance.
		verdict = TurnAccepted
	default:
		verdict = TurnUnknown
	}
	return s.q.SettleTurnOutcome(ctx, db.SettleTurnOutcomeParams{
		Verdict:   sql.NullString{String: verdict, Valid: true},
		SettledAt: sql.NullInt64{Int64: now, Valid: true},
		HunkAfter: marshalNoEscape(after),
		ID:        r.ID,
	})
}

// Hunk-content bounds (#394). Runes, not bytes — text columns are
// line-shaped evidence, and a rune cap keeps the worst case near
// 4× before JSON escaping. Sensitive-path content is never stored.
const (
	// The per-path cap bounds edit/window TEXT only — span anchors
	// (≤160 runes each) count against the row cap, so a path can
	// exceed 16K effective when many spans ride along.
	maxHunkPathRunes = 16 * 1024 // per path, per column
	maxHunkRowRunes  = 64 * 1024 // per row, per column
	// MaxHunkReadBytes gates the settle-time read: a lockfile or
	// generated blob over this abstains rather than paying a
	// whole-file scan for the fingerprint and the capture. The
	// record side reuses it to skip span work on files settle
	// will never read.
	MaxHunkReadBytes = 1 << 20
	// hunkContextLines is the slack kept on each side of a stored
	// span when hunk_after slices it — enough to catch the user's
	// local rewrite without dragging unrelated file in.
	hunkContextLines = 32
	// HunkAnchorRunes caps a stored span anchor (the extractor and
	// the re-anchor share it — an anchor at the cap is a truncated
	// line prefix, not the line). Exported for the agent package's
	// span derivation.
	HunkAnchorRunes = 160
	// maxHunkSpans bounds located spans per path; beyond it the set
	// collapses to the min-max envelope.
	maxHunkSpans = 32
	// laterEditRowsLimit bounds the per-batch later-turns read —
	// best-effort flagging, not an exhaustive history scan.
	laterEditRowsLimit = 512
)

// sensitiveBasenames are file names whose content never persists in
// the hunk columns: credential-carrying configs and key material.
// Named-key redaction can't catch free-form secret files (URL
// credentials, webhook secrets, connection strings), so these paths
// record a state instead of text — on both sides of the pair.
var sensitiveBasenames = []string{
	// *.env covers the dotless convention — prod.env, staging.env.
	".env", ".env.*", "*.env", ".envrc", ".git-credentials", ".netrc",
	".npmrc", ".pypirc", ".htpasswd", ".pgpass", "my.cnf",
	"*.pem", "*.key", "*.p8", "*.ppk", "*.p12", "*.pfx", "*.keystore",
	"*.ovpn",
	"*.tfvars", "*.tfvars.json", "*.tfstate", "*.tfstate.*",
	// *_id_* covers my_id_rsa-style prefixed names the bare
	// id_* prefixes miss (the underscore separator keeps
	// avoid_rsa.go out).
	"id_rsa*", "id_dsa*", "id_ecdsa*", "id_ed25519*",
	"*_id_rsa*", "*_id_dsa*", "*_id_ecdsa*", "*_id_ed25519*",
	// Credential-carrying directories — segment matching marks
	// everything under them.
	".kube", ".docker", ".aws", ".gnupg",
	"credentials*", "secrets", "secrets.*", "kubeconfig",
	".kubeconfig", "kubeconfig.*",
	"service-account*.json", "service_account*.json",
}

// sensitiveSourceExts are file extensions that exempt a name from
// the credentials*/secrets.* patterns — credentials.go and
// secrets.go are ordinary source files, not credential stores.
// Scripts (.sh, .pl, .pm) are NOT exempt: a credentials.sh is a
// plausible secret carrier, not code in the same sense.
var sensitiveSourceExts = map[string]bool{
	".go": true, ".rs": true, ".py": true, ".js": true, ".ts": true,
	".tsx": true, ".jsx": true, ".java": true, ".kt": true,
	".c": true, ".h": true, ".cc": true, ".cpp": true, ".hpp": true,
	".cs": true, ".rb": true, ".php": true, ".swift": true,
	".m": true, ".scala": true, ".clj": true, ".ex": true,
	".exs": true, ".erl": true, ".hrl": true, ".lua": true,
	".r": true, ".jl": true,
}

func sensitivePath(path string) bool {
	// Every segment, not just the basename — a `.env/` directory's
	// contents carry the same risk as the file.
	for _, seg := range strings.Split(filepath.ToSlash(path), "/") {
		base := strings.ToLower(seg)
		for _, pat := range sensitiveBasenames {
			if ok, _ := filepath.Match(pat, base); !ok {
				continue
			}
			if (strings.HasPrefix(pat, "credentials") || strings.HasPrefix(pat, "secrets.")) &&
				sensitiveSourceExts[filepath.Ext(base)] {
				continue
			}
			return true
		}
	}
	return false
}

// HunkSpan locates one mutation call's touched lines in new-file
// coordinates at execution time — derived by extraction from the
// tool result's own before/after evidence, never by re-searching
// the file. Before and After are the nearest non-blank lines
// flanking the span (trimmed, scrubbed): settlement re-anchors
// through them when the absolute numbers drift under later edits.
type HunkSpan struct {
	Start  int    `json:"start"`
	End    int    `json:"end"`
	Before string `json:"before,omitempty"`
	After  string `json:"after,omitempty"`
	// AnchorsDropped marks a span whose boundary text was shed to
	// keep the hunk_added cell under the row cap. It reads as a bare
	// {start,end} — like a whole-file span — but its position is
	// unverified, so settle flags it drifted rather than trust the
	// absolute numbers.
	AnchorsDropped bool `json:"anchors_dropped,omitempty"`
	// BeforeCapped/AfterCapped mark anchors truncated at
	// HunkAnchorRunes. Only a truly-capped anchor re-matches by
	// prefix — an uncapped 160-rune line is complete, and prefix
	// matching it would let a same-prefix impostor relocate the
	// span confidently.
	BeforeCapped bool `json:"before_capped,omitempty"`
	AfterCapped  bool `json:"after_capped,omitempty"`
	// NoAnchors marks a mid-file span whose boundary search found
	// no usable line (blank or redacted surroundings) — distinct
	// from a whole-file span, whose absolute numbers are the
	// definition. Settle flags it drifted, not silently ok.
	NoAnchors bool `json:"no_anchors,omitempty"`
}

// hunkAddedEntry is one path's record-time cell in hunk_added: the
// turn's verbatim edits, plus the execution-time spans and boundary
// anchors that let settlement slice the same region's post-window
// content instead of the whole file. The edits record the model's
// REQUESTED input while the spans anchor the applied result — a
// PreToolUse input rewrite makes them diverge by design (the result
// metadata carries hook.input_rewrite for joiners that care).
type hunkAddedEntry struct {
	V         int        `json:"v"`
	Edits     []HunkEdit `json:"edits,omitempty"`
	Spans     []HunkSpan `json:"spans,omitempty"`
	State     string     `json:"state,omitempty"`
	Truncated bool       `json:"truncated,omitempty"`
	// RepoPath is the target's path inside its own worktree root
	// (#360, R8) — the address that survives the worktree's removal,
	// letting settle fall back to the merged default-branch content.
	RepoPath string `json:"repo_path,omitempty"`
}

// hunkWindow is one captured region slice: Start is its first line
// number in the file as captured, 0-based like the spans, so
// consumers can line windows up with the recorded spans.
type hunkWindow struct {
	Start int    `json:"start"`
	Text  string `json:"text"`
}

// hunkAfterEntry is one path's settle-time cell in hunk_after:
// per-span windows of the post-window file, or the state naming why
// no content was captured. relocated/drifted mark whether settle
// could re-anchor the recorded spans; stale marks settlement far
// past the turn's own window (typically a backfilled row).
type hunkAfterEntry struct {
	V                int          `json:"v"`
	State            string       `json:"state"`
	Windows          []hunkWindow `json:"windows,omitempty"`
	Truncated        bool         `json:"truncated,omitempty"`
	LaterTurnTouched bool         `json:"later_turn_touched,omitempty"`
	Relocated        bool         `json:"relocated,omitempty"`
	Drifted          bool         `json:"drifted,omitempty"`
	Stale            bool         `json:"stale,omitempty"`
	// Merged marks content read from the default branch — the
	// recorded checkout was gone, so this is the merged worktree's
	// file, not a live filesystem read (#360, R8).
	Merged bool `json:"merged,omitempty"`
}

// Hunk-content states — why an entry carries no text.
const (
	hunkOK             = "ok"
	hunkMissing        = "missing"
	hunkUnreadable     = "unreadable"
	hunkBinary         = "binary"
	hunkTooLarge       = "too_large"
	hunkSensitive      = "sensitive"
	hunkOutOfWorkspace = "out_of_workspace"
	// cross_repo: the target sits under a different git repository —
	// a designed abstention whose evidence belongs to that repo's
	// partition, distinct from a path under no repo at all (#466).
	hunkCrossRepo = "cross_repo"
	hunkOverCap   = "over_cap"
	// region_unknown: the file read fine but the record pass located
	// no span — the region the agent wrote can't be identified at
	// settle (already rewritten, legacy row, pure deletion).
	hunkRegionUnknown = "region_unknown"
)

// HunkAbstentionStates are the cell states where the capture model
// makes no claim — designed abstentions, not failed captures
// (#466). Consumers computing ok-share denominators must exclude
// these; the set lives next to the state constants so a rename or
// addition can't desync.
var HunkAbstentionStates = []string{hunkCrossRepo, hunkOutOfWorkspace, hunkSensitive}

// hunkFileRead is one settle-time read of an edited path: the state
// the capture records, and the content when the state carries it.
type hunkFileRead struct {
	data    []byte
	state   string
	escaped bool // the path resolves out of scope — text or symlink
	merged  bool // content came from the default branch, not the fs
}

// readHunkSource performs the one-per-path settle read: scope
// resolution against the repo's capture roots, a size stat before
// the content read so a huge file never pays the scan, then binary
// detection. The same content feeds the survival check and the
// window capture, so the verdict and the snapshot can never
// disagree. base is the row's stamped workdir (#360); targets under
// no live root — or under a root whose file is gone — fall back to
// the merged default-branch content at their recorded repo path
// (R8), which is the only way dropped-worktree work still reads.
// The merged arm is bounded like the fs arm: a giant blob reports
// too_large rather than paying the scan the stat gate exists to
// avoid.
func (s *service) readHunkSource(ctx context.Context, path, base string, v *captureView, repoHint string) hunkFileRead {
	root, sub, abs, ok := resolveTarget(path, base, v.roots)
	if !ok {
		// Under no live root: a removed worktree's path. The
		// recorded repo path is the only address left — merged
		// content still reads, anything else means the work
		// survived nowhere (missing → diverged, not abstained).
		if repoHint != "" {
			if data, state, rok := s.mergedRead(ctx, v, repoHint, true); rok {
				return hunkFileRead{data: data, state: hunkOK, merged: true}
			} else {
				return hunkFileRead{state: state}
			}
		}
		return hunkFileRead{state: s.outOfScopeState(ctx, v, abs), escaped: true}
	}
	if repoHint == "" {
		repoHint = repoPath(sub)
	}
	if _, err := os.Lstat(abs); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if data, state, rok := s.mergedRead(ctx, v, repoHint, true); rok {
				return hunkFileRead{data: data, state: hunkOK, merged: true}
			} else {
				return hunkFileRead{state: state}
			}
		}
		return hunkFileRead{state: hunkUnreadable}
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		// A root failure isn't a missing file — the read was
		// refused before the path was even reached.
		return hunkFileRead{state: hunkUnreadable}
	}
	defer r.Close()
	fi, err := r.Stat(sub)
	if err != nil {
		return hunkFileRead{state: hunkUnreadable}
	}
	if fi.Size() > MaxHunkReadBytes {
		return hunkFileRead{state: hunkTooLarge}
	}
	data, err := r.ReadFile(sub)
	if err != nil {
		return hunkFileRead{state: hunkUnreadable}
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return hunkFileRead{state: hunkBinary}
	}
	return hunkFileRead{data: data, state: hunkOK}
}

// buildHunkAdded writes each path's record-time cell (#394): the
// verbatim edits — redacted, bounded at whole-edit granularity —
// plus the execution-time spans and boundary anchors extraction
// derived from the tool results' own before/after content. Sensitive
// paths store only their state. Iteration follows edited_paths
// order so the row cap cuts tail paths deterministically; dropped
// entries carry over_cap rather than vanishing.
func (s *service) buildHunkAdded(ctx context.Context, v *captureView, raw map[string][]HunkEdit, spans map[string][]HunkSpan, order []string) map[string]hunkAddedEntry {
	out := make(map[string]hunkAddedEntry, len(raw))
	total := 0
	for _, p := range order {
		e := hunkAddedEntry{V: 1, State: hunkOK}
		_, sub, abs, inScope := resolveTarget(p, s.workingDir, v.roots)
		switch {
		case !inScope:
			// Same scope gate as the settle side — an outside file's
			// pre-edit content doesn't persist in the project DB,
			// even though it's the agent's own output. In-scope
			// means under a worktree root of this repo now, not
			// just the workspace (#360, R8). The state names which
			// abstention it was (#466).
			e.State = s.outOfScopeState(ctx, v, abs)
		case sensitivePath(p):
			e.State = hunkSensitive
		case len(raw[p]) == 0 && len(spans[p]) == 0:
			// Nothing recorded for the path — no cell rather than
			// an empty one a miner could misread.
			continue
		case total >= maxHunkRowRunes:
			e.State = hunkOverCap
		default:
			e.Edits, e.Truncated = boundHunkEdits(raw[p],
				min(maxHunkPathRunes, maxHunkRowRunes-total))
			for _, ed := range e.Edits {
				total += len([]rune(ed.Old)) + len([]rune(ed.New))
			}
		}
		if e.State == hunkOK || e.State == hunkOverCap {
			// The repo-relative path is the file's durable address —
			// it survives the worktree's removal into the merged
			// fallback.
			e.RepoPath = repoPath(sub)
			// Spans ride along where content is in scope — over_cap
			// drops text, not the anchors the after side still needs.
			// Out-of-scope anchors would be lines from a file the
			// gate refuses, so the geometry goes with the content.
			e.Spans = mergeSpanRecs(spans[p])
			for i, sp := range e.Spans {
				c := len([]rune(sp.Before)) + len([]rune(sp.After))
				if total+c > maxHunkRowRunes {
					// The row is full — keep the span geometry
					// but shed the anchor text rather than grow
					// the cell past the bound. The flag keeps the
					// bare span honest at settle: an unverifiable
					// position, not a whole-file definition.
					e.Spans[i].Before, e.Spans[i].After = "", ""
					e.Spans[i].AnchorsDropped = true
					e.Truncated = true
					continue
				}
				total += c
			}
		}
		out[p] = e
	}
	return out
}

// boundHunkEdits keeps edits within the rune budget — redacted
// first so a credential never persists, then counted. A cut mid-list
// flags truncation and stops at the boundary, so every stored
// {old,new} pair stays whole for the miner; a first edit bigger than
// the entire budget keeps its new truncated rather than storing
// nothing. The result is always a prefix of the input.
func boundHunkEdits(edits []HunkEdit, budget int) ([]HunkEdit, bool) {
	var kept []HunkEdit
	for _, e := range edits {
		e.Old = scrub.Secrets(e.Old)
		e.New = scrub.Secrets(e.New)
		cost := len([]rune(e.Old)) + len([]rune(e.New))
		if cost <= budget {
			budget -= cost
			kept = append(kept, e)
			continue
		}
		if len(kept) == 0 && budget > 0 {
			// The first edit may not exceed the budget either —
			// split it evenly so the agent's new text keeps at
			// least half while the pair stays within the cap.
			half := max(budget/2, 0)
			e.Old = truncateRunes(e.Old, half)
			e.New = truncateRunes(e.New, budget-len([]rune(e.Old)))
			kept = append(kept, e)
		}
		return kept, true
	}
	return kept, false
}

// mergeSpanRecs sorts and merges overlapping or touching half-open
// span records — the merged record keeps the earliest before-anchor
// and the latest after-anchor. More than maxHunkSpans fragments
// collapse into the single min–max envelope.
func mergeSpanRecs(spans []HunkSpan) []HunkSpan {
	if len(spans) == 0 {
		return nil
	}
	// Clone before sorting — spans is the caller's
	// TurnOutcome.HunkSpans backing array, and reordering it in
	// place is a side effect the record path shouldn't pay for.
	// Stable too: two edits can hit the same Start, and an unstable
	// merge would let either's Before win — nondeterministic cells
	// for identical input.
	spans = slices.Clone(spans)
	slices.SortStableFunc(spans, func(a, b HunkSpan) int { return a.Start - b.Start })
	out := []HunkSpan{spans[0]}
	for _, s := range spans[1:] {
		last := &out[len(out)-1]
		if s.Start <= last.End {
			// Only a span reaching the merged end contributes an
			// after-anchor — a contained span's After points inside
			// the merged region, and an extending span with no
			// After leaves the old anchor stranded inside too.
			if s.End >= last.End {
				if s.After != "" {
					last.After, last.AfterCapped = s.After, s.AfterCapped
				} else if s.End > last.End {
					last.After, last.AfterCapped = "", false
				}
				last.End = s.End
			}
			last.AnchorsDropped = last.AnchorsDropped || s.AnchorsDropped
			last.NoAnchors = last.NoAnchors || s.NoAnchors
		} else {
			out = append(out, s)
		}
	}
	if len(out) > maxHunkSpans {
		return []HunkSpan{{
			Start: out[0].Start, End: out[len(out)-1].End,
			Before: out[0].Before, After: out[len(out)-1].After,
			BeforeCapped: out[0].BeforeCapped,
			AfterCapped:  out[len(out)-1].AfterCapped,
			AnchorsDropped: out[0].AnchorsDropped ||
				out[len(out)-1].AnchorsDropped,
			NoAnchors: out[0].NoAnchors ||
				out[len(out)-1].NoAnchors,
		}}
	}
	return out
}

// mergeLineSpans sorts and merges overlapping or touching half-open
// [start,end) line spans.
func mergeLineSpans(spans [][2]int) [][2]int {
	if len(spans) == 0 {
		return nil
	}
	slices.SortFunc(spans, func(a, b [2]int) int { return a[0] - b[0] })
	out := [][2]int{spans[0]}
	for _, s := range spans[1:] {
		last := &out[len(out)-1]
		if s[0] <= last[1] {
			last[1] = max(last[1], s[1])
		} else {
			out = append(out, s)
		}
	}
	return out
}

// reanchorSpan re-locates a recorded span in the file as captured
// at settle. Absolute line numbers drift under later edits — more
// than hunkContextLines inserted above the region would push it out
// of the window — so the span's boundary lines re-anchor it first.
// Lines are compared in already-scrubbed space, matching the
// anchors' stored form. Returns the adjusted span and flags:
// moved (relocated) only when unique anchors verify the new
// position — a repeated anchor text ("}", "return") can re-attach
// to the wrong occurrence, so an ambiguous match that moved the
// span reports drifted instead of a confident relocation.
func reanchorSpan(lines []string, rec HunkSpan) (span [2]int, moved, drifted bool) {
	span = [2]int{rec.Start, rec.End}
	if rec.Before == "" && rec.After == "" {
		if rec.AnchorsDropped || rec.NoAnchors {
			// Anchors were shed for the row cap, or the boundary
			// search found none — unlike a whole-file span, this
			// position is a guess, so it must not read as verified.
			return span, false, true
		}
		// No anchors recorded (a whole-file span) — the absolute
		// numbers are the definition, not a guess.
		return span, false, false
	}
	// matchAnchor compares a trimmed line to the stored anchor —
	// exactly, or as a prefix when the anchor was actually capped at
	// record (the capped flag, not rune length: a complete 160-rune
	// line must still match whole or a same-prefix impostor could
	// claim the position).
	matchAnchor := func(line, anchor string, capped bool) bool {
		l := strings.TrimSpace(line)
		if l == anchor {
			return true
		}
		return capped && strings.HasPrefix(l, anchor)
	}
	// Each anchor counts its matches: the nearest occurrence wins
	// the position, but a count over one means "nearest" was a
	// guess — a moved span on a duplicated anchor is drift, not a
	// verified relocation.
	bIdx, aIdx, bCount, aCount := -1, -1, 0, 0
	if rec.Before != "" {
		for i, l := range lines {
			if !matchAnchor(l, rec.Before, rec.BeforeCapped) {
				continue
			}
			bCount++
			if bIdx < 0 || abs(i-(rec.Start-1)) < abs(bIdx-(rec.Start-1)) {
				bIdx = i
			}
		}
	}
	if rec.After != "" {
		for i, l := range lines {
			if !matchAnchor(l, rec.After, rec.AfterCapped) {
				continue
			}
			aCount++
			if aIdx < 0 || abs(i-rec.End) < abs(aIdx-rec.End) {
				aIdx = i
			}
		}
	}
	// "Found" means recorded AND located — an absent anchor must not
	// route into the two-anchor arm, or it pins the missing side to a
	// file edge instead of reconstructing from the found one.
	bFound := rec.Before != "" && bIdx >= 0
	aFound := rec.After != "" && aIdx >= 0
	size := rec.End - rec.Start
	// single resolves a one-anchor result: unmoved is verified
	// enough (a shift would have moved the anchor), a unique match
	// that moved is a real relocation, a duplicated one is drift.
	single := func(ns [2]int, count int) ([2]int, bool, bool) {
		switch {
		case ns == span:
			return ns, false, false
		case count == 1:
			return ns, true, false
		default:
			return ns, false, true
		}
	}
	switch {
	case bFound && aFound:
		start, end := bIdx+1, aIdx
		// A zero-width span (a pure deletion) verifies on adjacent
		// anchors — end == start is its correct shape. end < start,
		// or a nonempty region collapsed to nothing, means the
		// anchors crossed and the file can't be trusted.
		if end > start || (end == start && size == 0) {
			ns := [2]int{start, end}
			moved = ns != span
			// Either boundary on a duplicated text is a guess.
			return ns, moved && bCount == 1 && aCount == 1,
				moved && (bCount > 1 || aCount > 1)
		}
		return span, false, true
	case bFound:
		ns := [2]int{bIdx + 1, min(bIdx+1+size, len(lines))}
		// An EOF clip is not a relocation — the region's tail no
		// longer exists wherever the start anchors.
		if ns != span && ns[1] < bIdx+1+size {
			return ns, false, true
		}
		return single(ns, bCount)
	case aFound:
		ns := [2]int{max(0, aIdx-size), aIdx}
		// Same clip on the head side — the region's front is gone.
		if ns != span && ns[0] > aIdx-size {
			return ns, false, true
		}
		return single(ns, aCount)
	default:
		return span, false, true
	}
}

// captureHunkCell slices the post-window content of one edited path
// around the recorded spans (#394). Content is scrubbed line-wise
// BEFORE slicing — a window cut inside a PEM block can't leak its
// middle lines — then each span re-anchors through its boundary
// lines. The cell records an explicit state for every non-content
// outcome and flags relocated/drifted positions rather than
// presenting drifted windows as exact.
func captureHunkCell(fr hunkFileRead, path string, recs []HunkSpan, later, stale bool, rowTotal *int) hunkAfterEntry {
	e := hunkAfterEntry{
		V: 1, State: fr.state, Merged: fr.merged,
		LaterTurnTouched: later, Stale: stale,
	}
	if fr.state != hunkOK {
		return e
	}
	switch {
	case sensitivePath(path):
		e.State = hunkSensitive
	case *rowTotal >= maxHunkRowRunes:
		// The row is full — over_cap names why nothing was even
		// attempted, ahead of the no-spans case.
		e.State = hunkOverCap
	case len(recs) == 0:
		e.State = hunkRegionUnknown
	default:
		lines := strings.Split(
			scrub.SecretsLinePreserving(string(fr.data)), "\n")
		var adj [][2]int
		for _, r := range recs {
			span, moved, drifted := reanchorSpan(lines, r)
			e.Relocated = e.Relocated || moved
			e.Drifted = e.Drifted || drifted
			adj = append(adj, span)
		}
		budget := min(maxHunkPathRunes, maxHunkRowRunes-*rowTotal)
		for _, w := range spanWindows(lines, adj) {
			if len([]rune(w.Text)) > budget {
				e.Truncated = true
				if budget <= 0 {
					break
				}
				w.Text = truncateRunes(w.Text, budget)
			}
			e.Windows = append(e.Windows, w)
			used := len([]rune(w.Text))
			budget -= used
			*rowTotal += used
		}
		if len(e.Windows) == 0 && !e.Truncated {
			e.State = hunkRegionUnknown
		}
	}
	return e
}

// spanWindows expands each span by the context slack, clamps to the
// file, merges overlaps, and returns the windowed chunks with their
// first line number in the captured file.
func spanWindows(lines []string, spans [][2]int) []hunkWindow {
	var out []hunkWindow
	for _, s := range mergeLineSpans(expandSpans(spans, hunkContextLines)) {
		s[0] = max(s[0], 0)
		s[1] = min(s[1], len(lines))
		if s[0] < s[1] {
			out = append(out, hunkWindow{
				Start: s[0],
				Text:  strings.Join(lines[s[0]:s[1]], "\n"),
			})
		}
	}
	return out
}

func expandSpans(spans [][2]int, ctx int) [][2]int {
	out := make([][2]int, len(spans))
	for i, s := range spans {
		out[i] = [2]int{s[0] - ctx, s[1] + ctx}
	}
	return out
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// fingerprintDiverged is the survival check over already-read file
// content — the line-presence half of hunkDiverged lifted so
// settleTurn's single read feeds both verdict and capture.
func fingerprintDiverged(data []byte, fingerprint []string) sql.NullInt64 {
	if len(fingerprint) == 0 {
		return sql.NullInt64{}
	}
	fileLines := map[string]struct{}{}
	for _, l := range strings.Split(string(data), "\n") {
		if t := strings.TrimSpace(l); t != "" {
			fileLines[t] = struct{}{}
		}
	}
	present := 0
	for _, l := range fingerprint {
		if _, ok := fileLines[l]; ok {
			present++
		}
	}
	if float64(present)/float64(len(fingerprint)) < survivalMajority {
		return sql.NullInt64{Int64: 1, Valid: true}
	}
	return sql.NullInt64{Int64: 0, Valid: true}
}

// laterEditRow is one later turn's edited-path list, keyed by its
// created_at so each settling row filters to rows strictly after it.
type laterEditRow struct {
	createdAt int64
	paths     []string
}

// laterEditedPaths fetches the project's turn rows newer than
// createdAt once per settle batch — the flag that separates "user
// revised the region" from "a later agent turn rewrote it" (#400
// review). Cross-session because the newer-session settle trigger
// means the next session's first-turn edits often land before
// settlement runs. Best-effort: a later turn whose row hasn't opened
// yet can't mark the flag.
func (s *service) laterEditedPaths(ctx context.Context, projectKey string, createdAt int64) []laterEditRow {
	rows, err := s.q.ListLaterTurnEditPaths(ctx, db.ListLaterTurnEditPathsParams{
		ProjectKey: projectKey,
		CreatedAt:  createdAt,
		// Best-effort bound — DESC keeps the newest rows, where a
		// settling row's later turns actually live; a deep-backfill
		// row can still miss mid-history touches, which stale
		// already discounts.
		Limit: laterEditRowsLimit,
	})
	if err != nil {
		return nil
	}
	out := make([]laterEditRow, 0, len(rows))
	for _, r := range rows {
		var ps []string
		if json.Unmarshal([]byte(r.EditedPaths), &ps) == nil {
			out = append(out, laterEditRow{createdAt: r.CreatedAt, paths: ps})
		}
	}
	return out
}

// marshalNoEscape is json.Marshal without HTML escaping — hunk
// content stores code, and <, >, & must read as themselves in
// sqlite3 rather than \u003c.
func marshalNoEscape(v any) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if e.Encode(v) != nil {
		return "{}"
	}
	return strings.TrimRight(b.String(), "\n")
}
