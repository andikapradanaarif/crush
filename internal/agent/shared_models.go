package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"charm.land/catwalk/v3/pkg/catwalk"
	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/config"
)

// ModelSet is the large and small model an agent sends requests through.
type ModelSet struct {
	Large, Small Model
}

// rebuildModels makes every build rebuild on its next use, for callers that
// changed a credential in place. It then builds the configured models so a
// broken selection is reported here.
func (c *coordinator) rebuildModels(context.Context) error {
	c.modelsGen.Add(1)
	if _, err := c.slotModel(config.SelectedModelTypeLarge, false); err != nil {
		return err
	}
	_, err := c.slotModel(config.SelectedModelTypeSmall, true)
	return err
}

// buildKey is what a provider client is built from. A selection's other
// settings shape requests, not the client, so they ride on the Model.
type buildKey struct {
	provider, model string
	// thinking adds Anthropic's interleaved-thinking header to the client.
	thinking bool
	// subAgent marks requests agent-initiated, which Copilot bills apart.
	subAgent bool
}

func (c *coordinator) buildKeyFor(sel config.SelectedModel, subAgent bool) buildKey {
	return buildKey{
		provider: sel.Provider,
		model:    sel.Model,
		thinking: c.isAnthropicThinking(sel),
		subAgent: subAgent && sel.Provider == string(catwalk.InferenceProviderCopilot),
	}
}

// sharedBuild is one provider client every user of its key shares. It
// rebuilds lazily once the config is replaced or rebuildModels runs.
type sharedBuild struct {
	c        *coordinator
	sel      config.SelectedModel
	subAgent bool

	mu    sync.Mutex
	model Model
	cfg   *config.Config // The config the build was made from.
	gen   uint64         // c.modelsGen the build was made under.
}

// refresh returns the build, rebuilding it first if it is stale. A failed
// rebuild keeps the old build rather than switching models.
func (b *sharedBuild) refresh() (Model, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	// Read before building: a change mid-build leaves the build stale.
	cfg, gen := b.c.cfg.Config(), b.c.modelsGen.Load()
	if b.model.Model != nil && b.cfg == cfg && b.gen == gen {
		return b.model, nil
	}
	model, err := b.c.buildModelFromSelection(context.Background(), b.sel, b.subAgent)
	if err != nil {
		if b.model.Model != nil {
			slog.Warn("Failed to refresh a model; keeping the previous build",
				"model", b.sel.Model, "provider", b.sel.Provider, "error", err)
		}
		return b.model, err
	}
	model.build = b
	b.model, b.cfg, b.gen = model, cfg, gen
	return b.model, nil
}

// latest returns the newest build of the model a turn started with, so a
// retry gets a refreshed credential but never a different model.
func (m Model) latest() fantasy.LanguageModel {
	if m.build == nil {
		return m.Model
	}
	current, _ := m.build.refresh()
	return current.Model
}

// selectionModel serves a selection from its shared build. A selection that
// fails its first build is not cached, so a later call tries afresh.
func (c *coordinator) selectionModel(sel config.SelectedModel, subAgent bool) (Model, error) {
	key := c.buildKeyFor(sel, subAgent)
	c.buildsMu.Lock()
	if c.builds == nil {
		c.builds = make(map[buildKey]*sharedBuild)
	}
	entry, ok := c.builds[key]
	if !ok {
		entry = &sharedBuild{c: c, sel: sel, subAgent: subAgent}
		c.builds[key] = entry
	}
	c.buildsMu.Unlock()

	model, err := entry.refresh()
	if model.Model == nil {
		c.buildsMu.Lock()
		if c.builds[key] == entry {
			delete(c.builds, key)
		}
		c.buildsMu.Unlock()
		return Model{}, err
	}
	model.ModelCfg = sel
	return model, nil
}

// slotModel serves the model configured for a slot. Build failures
// name the slot — a bad selection otherwise surfaces with no hint of
// which slot pointed at it.
func (c *coordinator) slotModel(slot config.SelectedModelType, subAgent bool) (Model, error) {
	sel, ok := c.cfg.Config().Models[slot]
	if !ok {
		return Model{}, fmt.Errorf("%s %w", slot, errModelNotSelected)
	}
	model, err := c.selectionModel(sel, subAgent)
	if err != nil {
		return Model{}, fmt.Errorf("model %q: %w", slot, err)
	}
	return model, nil
}

// modelSet serves the configured models; one that fails to build is zero.
func (c *coordinator) modelSet(subAgent bool) ModelSet {
	large, _ := c.slotModel(config.SelectedModelTypeLarge, subAgent)
	small, _ := c.slotModel(config.SelectedModelTypeSmall, true)
	return ModelSet{Large: large, Small: small}
}

func (c *coordinator) mainModels() ModelSet { return c.modelSet(false) }

func (c *coordinator) subAgentModels() ModelSet { return c.modelSet(true) }

// smallOnlyModels serves agents that use the small model for everything.
func (c *coordinator) smallOnlyModels() ModelSet {
	small := c.modelSet(true).Small
	return ModelSet{Large: small, Small: small}
}

// selectionLane identifies which resolution lane a session's selection
// came from. The lane matters for materialization: override and
// last-reply resolutions are already backed by durable state (the
// session row, the transcript), while the default is not — a fresh
// session following the default needs an implicit pin so a later pick
// elsewhere can't move it mid-flight.
type selectionLane int

const (
	laneDefault   selectionLane = iota // follows the default; not sticky
	laneLastReply                      // sticky transcript derivation
	laneImplicit                       // materialized bookkeeping pin
	laneOverride                       // persisted override
	laneExplicit                       // ephemeral explicit pin
)

// sticky reports whether the session holds the lane's selection rather
// than following the default.
func (l selectionLane) sticky() bool { return l != laneDefault }

// sessionSelection returns what a session runs on, in priority order: an
// explicit in-memory pin (newest per-process intent — CLI --model, the
// ephemeral endpoint), then the persisted override, then the model of
// its last reply while that is still offered, then the implicit
// sticky-materialization pin, else the default.
func (c *coordinator) sessionSelection(ctx context.Context, sessionID string) (sel config.SelectedModel, lane selectionLane, err error) {
	// An explicit ephemeral pin is the strongest lane: it is always
	// newer intent than anything durable, written for this process.
	c.sessionModelsMu.Lock()
	pin, pinned := c.sessionModels[sessionID]
	implicit, implicitPinned := c.sessionImplicitPins[sessionID]
	c.sessionModelsMu.Unlock()
	if pinned {
		return pin, laneExplicit, nil
	}

	// A persisted override is explicit user intent that survives
	// restarts; it outranks bookkeeping but not newer ephemeral intent.
	if override, ok := c.sessionModelOverride(sessionID); ok {
		return override, laneOverride, nil
	}

	cfg := c.cfg.Config()
	def, configured := cfg.Models[config.SelectedModelTypeLarge]
	if !configured {
		return config.SelectedModel{}, laneDefault, fmt.Errorf("%s %w", config.SelectedModelTypeLarge, errModelNotSelected)
	}
	// Transcript stickiness outranks the implicit pin: the pin is
	// bookkeeping materialized at an earlier resolution, while the
	// transcript records what the session actually ran most recently.
	// They only diverge when the session replied under an override or
	// ephemeral pin — newer truth the stale pin must not shadow. The
	// pin still governs what the transcript cannot: a fresh session's
	// frozen default (no replies yet) and a reply model that left the
	// catalog (surfacing the build error rather than migrating).
	last, err := c.lastReplyModel(ctx, sessionID)
	if err != nil {
		return config.SelectedModel{}, laneDefault, err
	}
	if last.Model != "" {
		switch {
		case implicitPinned && implicit.Provider == last.Provider && implicit.Model == last.Model:
			// Pin and transcript agree on identity: the pin wins
			// because it carries the session's frozen settings —
			// effort, think, tuning — while the transcript records
			// only provider/model. Returning the bare reply (or
			// worse, the evolved default) would silently move a
			// session pinned to effort=low onto the default's
			// effort=high.
			return implicit, laneImplicit, nil
		case !cfg.IsModelAvailable(last.Provider, last.Model):
			if implicitPinned {
				// The pin is stale — the session genuinely replied
				// on a different model — so it must not be
				// resurrected. Resolve the unavailable reply and
				// let the build error surface instead.
				slog.Debug("Not resuming a session on a model no longer offered", "provider", last.Provider, "model", last.Model)
				return last, laneLastReply, nil
			}
			slog.Debug("Not resuming a session on a model no longer offered", "provider", last.Provider, "model", last.Model)
		case last.Provider == def.Provider && last.Model == def.Model:
			return def, laneLastReply, nil
		default:
			return last, laneLastReply, nil
		}
	}

	if implicitPinned {
		return implicit, laneImplicit, nil
	}
	return def, laneDefault, nil
}

// lastReplyModel returns the model of a session's last reply, zero if none.
func (c *coordinator) lastReplyModel(ctx context.Context, sessionID string) (config.SelectedModel, error) {
	if c.messages == nil {
		return config.SelectedModel{}, nil
	}
	msg, err := c.messages.GetLastAssistantMessage(ctx, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return config.SelectedModel{}, nil
	}
	if err != nil {
		return config.SelectedModel{}, fmt.Errorf("failed to read the session's last reply: %w", err)
	}
	if msg.Provider == "" || msg.Model == "" {
		return config.SelectedModel{}, nil
	}
	return config.SelectedModel{Provider: msg.Provider, Model: msg.Model}, nil
}

// sessionModel serves a session's model. pin keeps the default for a session
// that has none yet, so a later pick elsewhere can't move it.
func (c *coordinator) sessionModel(ctx context.Context, sessionID string, pin bool) (Model, error) {
	sel, lane, err := c.sessionSelection(ctx, sessionID)
	if err != nil {
		return Model{}, err
	}
	model, err := c.selectionModel(sel, false)
	if err != nil {
		return Model{}, err
	}
	// Materialize the resolution as an implicit pin where upstream
	// semantics need it: transcript-stickiness, so the session stays
	// pinned to its reply selection even if that model leaves the
	// catalog (surfacing the build error rather than silently
	// migrating), and the pinned default of a fresh session, so a later
	// pick elsewhere can't move it mid-flight. Never materialize
	// override-sourced selections — the override is already durable in
	// the session row, and copying it into the lane would leave a
	// stale pin behind when the override is cleared. Explicit and
	// implicit lanes already hold their own record, so the
	// write-if-absent below is a no-op for them either way.
	materialize := lane == laneLastReply || (pin && lane == laneDefault)
	if materialize {
		c.sessionModelsMu.Lock()
		_, explicit := c.sessionModels[sessionID]
		_, implicit := c.sessionImplicitPins[sessionID]
		switch {
		case explicit:
			// An explicit pin is newer intent and outranks this write.
		case lane == laneLastReply:
			// Refresh, don't just fill: the transcript is newer truth
			// than any earlier materialization, and the pin must hold
			// the latest reply selection for the catalog-removal edge.
			c.setSessionImplicitPinLocked(sessionID, sel)
		case !implicit:
			c.setSessionImplicitPinLocked(sessionID, sel)
		}
		c.sessionModelsMu.Unlock()
	}
	return model, nil
}

// modelForSession serves the model a session's turn runs on, pinning it.
func (c *coordinator) modelForSession(ctx context.Context, sessionID string) (Model, error) {
	return c.sessionModel(ctx, sessionID, true)
}

// SessionModel implements Coordinator. A session that has never replied
// follows the default until its first turn.
func (c *coordinator) SessionModel(ctx context.Context, sessionID string) (Model, error) {
	return c.sessionModel(ctx, sessionID, false)
}

// SetSessionModel implements Coordinator. The selection must build.
func (c *coordinator) SetSessionModel(_ context.Context, sessionID string, sel config.SelectedModel) error {
	if _, err := c.selectionModel(sel, false); err != nil {
		return err
	}
	c.sessionModelsMu.Lock()
	c.setSessionModelLocked(sessionID, sel)
	c.sessionModelsMu.Unlock()
	return nil
}

func (c *coordinator) setSessionModelLocked(sessionID string, sel config.SelectedModel) {
	if c.sessionModels == nil {
		c.sessionModels = make(map[string]config.SelectedModel)
	}
	c.sessionModels[sessionID] = sel
}

func (c *coordinator) setSessionImplicitPinLocked(sessionID string, sel config.SelectedModel) {
	if c.sessionImplicitPins == nil {
		c.sessionImplicitPins = make(map[string]config.SelectedModel)
	}
	c.sessionImplicitPins[sessionID] = sel
}

// SetSessionModelOverride pins the session's large model slot to the given
// selection, consulting the shared build so the pin serves the same client
// every other user of the selection shares. The pin applies from the next
// run — an in-flight run keeps the model it started with. Unlike
// SetSessionModel's ephemeral pin, the override is persisted in the session
// row by the backend and rehydrated after a restart.
func (c *coordinator) SetSessionModelOverride(ctx context.Context, sessionID string, model config.SelectedModel) error {
	if c.modelOverrides == nil {
		return errors.New("session model overrides unavailable")
	}
	if _, err := c.selectionModel(model, false); err != nil {
		return err
	}
	c.modelOverrideMu.Lock()
	if c.modelOverrideGen == nil {
		c.modelOverrideGen = make(map[string]uint64)
	}
	c.modelOverrides.Set(sessionID, model)
	c.modelOverrideGen[sessionID]++
	c.modelOverrideMu.Unlock()
	// An explicit ephemeral pin outranks even the override, so it must
	// not survive being superseded by newer durable intent — and
	// clearing the override later must fall back to stickiness, not to
	// a stale pin of the override itself.
	c.sessionModelsMu.Lock()
	delete(c.sessionModels, sessionID)
	c.sessionModelsMu.Unlock()
	return nil
}

// ClearSessionModelOverride removes a session's pinned override so its
// resolution falls back to stickiness and the shared selection again.
func (c *coordinator) ClearSessionModelOverride(sessionID string) {
	if c.modelOverrides == nil {
		return
	}
	c.modelOverrideMu.Lock()
	if c.modelOverrideGen == nil {
		c.modelOverrideGen = make(map[string]uint64)
	}
	c.modelOverrides.Del(sessionID)
	c.modelOverrideGen[sessionID]++
	c.modelOverrideMu.Unlock()
	// Drop the in-memory pin as well: it may hold the override's selection
	// from a previous run's pinning, which would keep the session on the
	// cleared override until restart.
	c.sessionModelsMu.Lock()
	delete(c.sessionModels, sessionID)
	c.sessionModelsMu.Unlock()
}

// sessionModelOverride resolves a session's pinned large model selection,
// rehydrating the in-memory map from the persisted session row on a miss — a
// restarted process finds overrides set before it died without a startup
// scan. A hit with an empty selection is the cached "no override" verdict;
// ok reports whether an override actually applies.
func (c *coordinator) sessionModelOverride(sessionID string) (config.SelectedModel, bool) {
	// A nil map means this coordinator carries no override support
	// (test fixtures and partial constructions) — every session
	// resolves the shared selection.
	if c.modelOverrides == nil {
		return config.SelectedModel{}, false
	}
	override, ok := c.modelOverrides.Get(sessionID)
	if ok {
		return override, override.Model != ""
	}
	// Capture the generation before the store read: a Set/Clear
	// landing between the read and the publish below bumps it, and
	// the recheck discards our now-stale row.
	c.modelOverrideMu.Lock()
	gen := c.modelOverrideGen[sessionID]
	c.modelOverrideMu.Unlock()
	sess, err := c.sessions.Get(context.Background(), sessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Session is gone — tombstone it like the permission
			// path does instead of re-reading the row on every
			// resolution.
			c.modelOverrideMu.Lock()
			if _, ok := c.modelOverrides.Get(sessionID); !ok {
				c.modelOverrides.Set(sessionID, config.SelectedModel{})
			}
			c.modelOverrideMu.Unlock()
			return config.SelectedModel{}, false
		}
		// Transient failure — retry next time rather than pin the
		// shared selection until restart.
		return config.SelectedModel{}, false
	}
	// Resolve the verdict off the mutex: store reads and model builds
	// are too slow to hold it across. The publish section below
	// rechecks under modelOverrideMu so a SetSessionModelOverride pin
	// that landed during the read is never clobbered.
	verdict := config.SelectedModel{}
	if len(sess.ModelOverride) > 0 {
		var sel config.SelectedModel
		if err := json.Unmarshal(sess.ModelOverride, &sel); err != nil {
			slog.Error("Failed to unmarshal persisted session model override",
				"session_id", sessionID, "error", err)
		} else if _, err := c.selectionModel(sel, false); err != nil {
			slog.Error("Failed to build persisted session model override",
				"session_id", sessionID,
				"provider", sel.Provider,
				"model", sel.Model,
				"error", err)
		} else {
			verdict = sel
		}
	}
	c.modelOverrideMu.Lock()
	defer c.modelOverrideMu.Unlock()
	if override, ok := c.modelOverrides.Get(sessionID); ok {
		// A writer landed while we were reading — keep its entry.
		return override, override.Model != ""
	}
	if c.modelOverrideGen[sessionID] != gen {
		// A Set/Clear interleaved with the store read — the verdict
		// may describe the row before it. The map holds the final
		// writer's state and it's empty, so the writer was a Clear:
		// seed the no-override marker (the row is NULL).
		c.modelOverrides.Set(sessionID, config.SelectedModel{})
		return config.SelectedModel{}, false
	}
	c.modelOverrides.Set(sessionID, verdict)
	return verdict, verdict.Model != ""
}

// advisorModelFn resolves the edge advisor's model per call (#440).
// options.edge_advisor off returns nil — the advisor never fires on
// its own. A configured edge_advisor_model key serves the shared
// selection build (the stronger-than-solver default hypothesis); the
// session's large slot is the fallback for unset or unknown keys. A
// named build failure skips advice rather than silently switching the
// arm to the solver model. The resolver's ctx bounds a fire-time
// provider build — the caller passes the advisor's timeout context.
func (c *coordinator) advisorModelFn(opts *config.Options) func(context.Context, string) Model {
	if opts == nil || !opts.EdgeAdvisorEnabled() {
		return nil
	}
	largeSlot := func(ctx context.Context, sessionID string) Model {
		model, err := c.sessionModel(ctx, sessionID, false)
		if err != nil {
			return Model{}
		}
		return model
	}
	key := config.SelectedModelType(opts.EdgeAdvisorModel)
	if key == "" {
		return largeSlot
	}
	sel, ok := c.cfg.Config().Models[key]
	if !ok {
		slog.Warn("Option edge_advisor_model names no configured model; advisor uses the session large slot", "key", key)
		return largeSlot
	}
	// Warm the shared build now so the first edge fire never stalls a
	// run boundary on a provider build. A failed warm is not cached —
	// the closure below retries at fire time under the caller's ctx.
	// The advisor build is agent-initiated, so it shares the subagent
	// build Copilot bills apart.
	if _, err := c.selectionModel(sel, true); err != nil {
		slog.Warn("Edge advisor model pre-build failed; build retries at fire time", "key", key, "error", err)
	}
	return func(ctx context.Context, _ string) Model {
		model, err := c.selectionModel(sel, true)
		if err != nil {
			slog.Warn("Edge advisor model build failed; advice skipped", "key", key, "error", err)
			return Model{}
		}
		return model
	}
}
