package agent

import (
	"encoding/json"
	"testing"

	"charm.land/catwalk/v3/pkg/catwalk"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/csync"
	"github.com/charmbracelet/crush/internal/db"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/session"
	"github.com/stretchr/testify/require"
)

// sessionModelTestEnv wires the minimum a coordinator's model-override
// path touches: a real session service for persistence and a config
// carrying one offline-buildable provider.
type sessionModelTestEnv struct {
	coord    *coordinator
	sessions session.Service
}

func newSessionModelTestEnv(t *testing.T) *sessionModelTestEnv {
	t.Helper()
	dataDir := t.TempDir()
	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Release(dataDir) })

	sessions := session.NewService(db.New(conn), conn)
	cfg, err := config.Init(t.Context(), t.TempDir(), "", false)
	require.NoError(t, err)
	cfg.Config().Providers.Set("test-openai-compat", config.ProviderConfig{
		ID:      "test-openai-compat",
		Name:    "Test",
		Type:    openaicompat.Name,
		BaseURL: "http://127.0.0.1:0/v1",
		APIKey:  "test",
		Models:  []catwalk.Model{{ID: "override-model"}},
	})

	return &sessionModelTestEnv{
		coord: &coordinator{
			cfg:            cfg,
			sessions:       sessions,
			messages:       message.NewService(db.New(conn)),
			modelOverrides: csync.NewMap[string, config.SelectedModel](),
		},
		sessions: sessions,
	}
}

// TestSessionModels_OverrideResolutionOrder pins the resolution chain:
// a session override replaces the shared Large selection while Small
// stays shared, other sessions see the shared set, and clearing the
// override restores the shared selection.
func TestSessionModels_OverrideResolutionOrder(t *testing.T) {
	t.Parallel()
	env := newSessionModelTestEnv(t)
	ctx := t.Context()

	sess, err := env.sessions.Create(ctx, "override target")
	require.NoError(t, err)

	sharedLarge := Model{ModelCfg: config.SelectedModel{Provider: "shared", Model: "shared-large"}}
	sharedSmall := Model{ModelCfg: config.SelectedModel{Provider: "shared", Model: "shared-small"}}
	resolve := env.coord.resolveSessionModels(func() ModelSet {
		return ModelSet{Large: sharedLarge, Small: sharedSmall}
	}, false)

	// No override: the session resolves the shared set.
	got := resolve(sess.ID)
	require.Equal(t, "shared-large", got.Large.ModelCfg.Model)
	require.Equal(t, "shared-small", got.Small.ModelCfg.Model)

	sel := config.SelectedModel{Provider: "test-openai-compat", Model: "override-model"}
	require.NoError(t, env.coord.SetSessionModelOverride(ctx, sess.ID, sel))

	got = resolve(sess.ID)
	require.Equal(t, "override-model", got.Large.ModelCfg.Model,
		"the session override must win the large slot")
	require.Equal(t, "shared-small", got.Small.ModelCfg.Model,
		"the small slot stays shared under an override")

	got = resolve("other-session")
	require.Equal(t, "shared-large", got.Large.ModelCfg.Model,
		"another session still resolves the shared selection")

	env.coord.ClearSessionModelOverride(sess.ID)
	got = resolve(sess.ID)
	require.Equal(t, "shared-large", got.Large.ModelCfg.Model,
		"clearing the override restores the shared selection")
}

// TestSessionModelOverride_RehydratesFromSessionRow covers the restart
// path: an override persisted by a previous process is rebuilt lazily
// on first resolution — no startup scan, no API call needed.
func TestSessionModelOverride_RehydratesFromSessionRow(t *testing.T) {
	t.Parallel()
	env := newSessionModelTestEnv(t)
	ctx := t.Context()

	sess, err := env.sessions.Create(ctx, "persisted override")
	require.NoError(t, err)

	sel := config.SelectedModel{Provider: "test-openai-compat", Model: "override-model"}
	raw, err := json.Marshal(sel)
	require.NoError(t, err)
	_, err = env.sessions.SetModelOverride(ctx, sess.ID, raw)
	require.NoError(t, err)

	// modelOverrides is empty — the restart stand-in — so resolution
	// must reach the session row and build the persisted selection.
	sharedLarge := Model{ModelCfg: config.SelectedModel{Provider: "shared", Model: "shared-large"}}
	resolve := env.coord.resolveSessionModels(func() ModelSet {
		return ModelSet{Large: sharedLarge, Small: sharedLarge}
	}, false)
	got := resolve(sess.ID)
	require.Equal(t, "override-model", got.Large.ModelCfg.Model,
		"a persisted override must apply after a restart")

	// A session whose row carries NULL keeps the shared selection and
	// caches the miss — no repeated store reads.
	sess2, err := env.sessions.Create(ctx, "plain")
	require.NoError(t, err)
	got = resolve(sess2.ID)
	require.Equal(t, "shared-large", got.Large.ModelCfg.Model)
	marker, ok := env.coord.modelOverrides.Get(sess2.ID)
	require.True(t, ok, "the no-override verdict should be cached")
	require.Empty(t, marker.Model, "the negative marker is the zero selection")
	require.Equal(t, config.SelectedModel{}, marker)
}

// TestSessionModels_ExplicitPinOutranksPersistedOverride pins the merge
// integration contract for CLI --model/--reasoning-effort: the explicit
// ephemeral pin written for a local non-interactive run is newer
// per-process intent than the persisted override, so resolution must
// return it — while an implicit sticky-materialization pin, being mere
// bookkeeping, must never shadow a persisted override.
func TestSessionModels_ExplicitPinOutranksPersistedOverride(t *testing.T) {
	t.Parallel()
	env := newSessionModelTestEnv(t)
	ctx := t.Context()

	env.coord.cfg.Config().Providers.Set("test-openai-compat", config.ProviderConfig{
		ID:      "test-openai-compat",
		Name:    "Test",
		Type:    openaicompat.Name,
		BaseURL: "http://127.0.0.1:0/v1",
		APIKey:  "test",
		Models:  []catwalk.Model{{ID: "override-model"}, {ID: "pin-model"}},
	})

	sess, err := env.sessions.Create(ctx, "continued session")
	require.NoError(t, err)

	overrideSel := config.SelectedModel{Provider: "test-openai-compat", Model: "override-model"}
	require.NoError(t, env.coord.SetSessionModelOverride(ctx, sess.ID, overrideSel))

	resolve := env.coord.resolveSessionModels(func() ModelSet {
		shared := Model{ModelCfg: config.SelectedModel{Provider: "shared", Model: "shared-large"}}
		return ModelSet{Large: shared, Small: shared}
	}, false)

	got := resolve(sess.ID)
	require.Equal(t, "override-model", got.Large.ModelCfg.Model,
		"before any ephemeral intent, the persisted override applies")

	// crush run --continue --model B: the explicit ephemeral pin wins
	// over the persisted override.
	pinSel := config.SelectedModel{Provider: "test-openai-compat", Model: "pin-model"}
	require.NoError(t, env.coord.SetSessionModel(ctx, sess.ID, pinSel))
	got = resolve(sess.ID)
	require.Equal(t, "pin-model", got.Large.ModelCfg.Model,
		"an explicit ephemeral pin is newer intent than the persisted override")

	// And sessionSelection agrees — SessionModel consumers see the pin too.
	sel, lane, err := env.coord.sessionSelection(ctx, sess.ID)
	require.NoError(t, err)
	require.True(t, lane.sticky())
	require.Equal(t, laneExplicit, lane)
	require.Equal(t, "pin-model", sel.Model)
}

// TestSessionModels_ImplicitPinYieldsToOverride pins the reversal guard:
// the implicit sticky-materialization pin is bookkeeping, so a persisted
// override written after it still wins.
func TestSessionModels_ImplicitPinYieldsToOverride(t *testing.T) {
	t.Parallel()
	env := newSessionModelTestEnv(t)
	ctx := t.Context()

	sess, err := env.sessions.Create(ctx, "sticky session")
	require.NoError(t, err)

	// Simulate the sticky materialization a first turn writes.
	env.coord.sessionModelsMu.Lock()
	env.coord.setSessionImplicitPinLocked(sess.ID, config.SelectedModel{Provider: "test-openai-compat", Model: "override-model"})
	env.coord.sessionModelsMu.Unlock()

	// A persisted override written later must still win.
	env.coord.cfg.Config().Providers.Set("test-openai-compat", config.ProviderConfig{
		ID:      "test-openai-compat",
		Name:    "Test",
		Type:    openaicompat.Name,
		BaseURL: "http://127.0.0.1:0/v1",
		APIKey:  "test",
		Models:  []catwalk.Model{{ID: "override-model"}, {ID: "user-model"}},
	})
	userSel := config.SelectedModel{Provider: "test-openai-compat", Model: "user-model"}
	require.NoError(t, env.coord.SetSessionModelOverride(ctx, sess.ID, userSel))

	sel, _, err := env.coord.sessionSelection(ctx, sess.ID)
	require.NoError(t, err)
	require.Equal(t, "user-model", sel.Model,
		"the override is intent; the implicit pin is only bookkeeping")
}

// TestSessionModels_ClearedOverrideLeavesNoStalePin pins the finding's
// exact sequence: a session whose override is merely probed (or run)
// must not keep the override selection after the override is cleared —
// the override is durable state, so resolution never copies it into the
// implicit lane.
func TestSessionModels_ClearedOverrideLeavesNoStalePin(t *testing.T) {
	t.Parallel()
	env := newSessionModelTestEnv(t)
	ctx := t.Context()

	sess, err := env.sessions.Create(ctx, "override probe victim")
	require.NoError(t, err)

	overrideSel := config.SelectedModel{Provider: "test-openai-compat", Model: "override-model"}
	require.NoError(t, env.coord.SetSessionModelOverride(ctx, sess.ID, overrideSel))

	// Probe like the UI does, and resolve like a turn does — both used
	// to materialize the override into the implicit lane.
	_, err = env.coord.SessionModel(ctx, sess.ID)
	require.NoError(t, err)
	_, err = env.coord.modelForSession(ctx, sess.ID)
	require.NoError(t, err)

	env.coord.ClearSessionModelOverride(sess.ID)

	resolve := env.coord.resolveSessionModels(func() ModelSet {
		shared := Model{ModelCfg: config.SelectedModel{Provider: "shared", Model: "shared-large"}}
		return ModelSet{Large: shared, Small: shared}
	}, false)
	got := resolve(sess.ID)
	require.Equal(t, "shared-large", got.Large.ModelCfg.Model,
		"clearing the override must return the session to the shared selection")

	env.coord.sessionModelsMu.Lock()
	_, implicitPinned := env.coord.sessionImplicitPins[sess.ID]
	env.coord.sessionModelsMu.Unlock()
	require.False(t, implicitPinned,
		"an override-sourced selection must never enter the implicit lane")
}

// TestSessionModels_TranscriptOutranksImplicitPin pins the reordering:
// an implicit pin materialized before the session's first turn must not
// shadow the newer truth of the transcript once the session has replied
// on a different model (e.g. under a since-cleared override).
func TestSessionModels_TranscriptOutranksImplicitPin(t *testing.T) {
	t.Parallel()
	env := newSessionModelTestEnv(t)
	ctx := t.Context()

	env.coord.cfg.Config().Providers.Set("test-openai-compat", config.ProviderConfig{
		ID:      "test-openai-compat",
		Name:    "Test",
		Type:    openaicompat.Name,
		BaseURL: "http://127.0.0.1:0/v1",
		APIKey:  "test",
		Models:  []catwalk.Model{{ID: "override-model"}, {ID: "pin-model"}},
	})

	// A configured default is required for resolution to reach the
	// transcript lanes at all.
	env.coord.cfg.Config().Models[config.SelectedModelTypeLarge] = config.SelectedModel{
		Provider: "test-openai-compat", Model: "pin-model",
	}

	sess, err := env.sessions.Create(ctx, "transcript moves on")
	require.NoError(t, err)

	// The first turn froze the then-default A into the implicit lane.
	env.coord.sessionModelsMu.Lock()
	env.coord.setSessionImplicitPinLocked(sess.ID, config.SelectedModel{Provider: "test-openai-compat", Model: "pin-model"})
	env.coord.sessionModelsMu.Unlock()

	// The session later genuinely replied on B (under a since-cleared
	// override). Wire the transcript record directly.
	_, err = env.coord.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role:     message.Assistant,
		Parts:    []message.ContentPart{message.TextContent{Text: "reply"}},
		Provider: "test-openai-compat",
		Model:    "override-model",
	})
	require.NoError(t, err)

	sel, lane, err := env.coord.sessionSelection(ctx, sess.ID)
	require.NoError(t, err)
	require.Equal(t, laneLastReply, lane)
	require.Equal(t, "override-model", sel.Model,
		"the transcript is newer truth than the stale materialization")
}

// TestSessionModels_PinSettingsSurviveDefaultEvolution pins the
// settings-isolation invariant: when pin and transcript agree on
// provider/model, the pin's frozen settings win — the session must not
// silently adopt the evolved default's effort.
func TestSessionModels_PinSettingsSurviveDefaultEvolution(t *testing.T) {
	t.Parallel()
	env := newSessionModelTestEnv(t)
	ctx := t.Context()

	env.coord.cfg.Config().Providers.Set("test-openai-compat", config.ProviderConfig{
		ID:      "test-openai-compat",
		Name:    "Test",
		Type:    openaicompat.Name,
		BaseURL: "http://127.0.0.1:0/v1",
		APIKey:  "test",
		Models:  []catwalk.Model{{ID: "override-model"}, {ID: "pin-model"}},
	})
	env.coord.cfg.Config().Models[config.SelectedModelTypeLarge] = config.SelectedModel{
		Provider: "test-openai-compat", Model: "pin-model", ReasoningEffort: "high",
	}

	sess, err := env.sessions.Create(ctx, "settings isolation")
	require.NoError(t, err)

	// The session's pin froze effort=low; the transcript agrees on
	// identity but records no settings.
	env.coord.sessionModelsMu.Lock()
	env.coord.setSessionImplicitPinLocked(sess.ID, config.SelectedModel{
		Provider: "test-openai-compat", Model: "pin-model", ReasoningEffort: "low",
	})
	env.coord.sessionModelsMu.Unlock()
	_, err = env.coord.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role:     message.Assistant,
		Parts:    []message.ContentPart{message.TextContent{Text: "reply"}},
		Provider: "test-openai-compat",
		Model:    "pin-model",
	})
	require.NoError(t, err)

	sel, _, err := env.coord.sessionSelection(ctx, sess.ID)
	require.NoError(t, err)
	require.Equal(t, "low", sel.ReasoningEffort,
		"the pin's frozen settings win over the evolved default")
}

// TestSessionModels_UnavailableTranscriptBeatsStalePin pins the
// catalog-removal edge: a session that replied on a since-removed model
// must resolve that model — surfacing the build error — rather than
// fall back to a divergent stale pin.
func TestSessionModels_UnavailableTranscriptBeatsStalePin(t *testing.T) {
	t.Parallel()
	env := newSessionModelTestEnv(t)
	ctx := t.Context()

	env.coord.cfg.Config().Providers.Set("test-openai-compat", config.ProviderConfig{
		ID:      "test-openai-compat",
		Name:    "Test",
		Type:    openaicompat.Name,
		BaseURL: "http://127.0.0.1:0/v1",
		APIKey:  "test",
		Models:  []catwalk.Model{{ID: "pin-model"}},
	})
	env.coord.cfg.Config().Models[config.SelectedModelTypeLarge] = config.SelectedModel{
		Provider: "test-openai-compat", Model: "pin-model",
	}

	sess, err := env.sessions.Create(ctx, "catalog removal")
	require.NoError(t, err)

	// Divergent stale pin (available) vs. transcript reply on a model
	// that has left the catalog.
	env.coord.sessionModelsMu.Lock()
	env.coord.setSessionImplicitPinLocked(sess.ID, config.SelectedModel{
		Provider: "test-openai-compat", Model: "pin-model",
	})
	env.coord.sessionModelsMu.Unlock()
	_, err = env.coord.messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role:     message.Assistant,
		Parts:    []message.ContentPart{message.TextContent{Text: "reply"}},
		Provider: "test-openai-compat",
		Model:    "gone-model",
	})
	require.NoError(t, err)

	sel, _, err := env.coord.sessionSelection(ctx, sess.ID)
	require.NoError(t, err)
	require.Equal(t, "gone-model", sel.Model,
		"the unavailable latest reply must surface, not the stale pin")
}
