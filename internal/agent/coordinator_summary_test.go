package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/charmbracelet/crush/internal/agent/prompt"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/csync"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

// newSummaryTestCoordinator builds a coordinator with a summary model
// slot configured, for testing summary model resolution.
func newSummaryTestCoordinator(t *testing.T, crushJSON string) *coordinator {
	t.Helper()
	return newSummaryTestCoordinatorAt(t, crushJSON, true)
}

// newSummaryTestCoordinatorNoSummary is the same but drops the summary
// slot the developer's global config may have merged in — for the
// fallback tests "absent" must mean actually absent.
func newSummaryTestCoordinatorNoSummary(t *testing.T, crushJSON string) *coordinator {
	t.Helper()
	return newSummaryTestCoordinatorAt(t, crushJSON, false)
}

func newSummaryTestCoordinatorAt(t *testing.T, crushJSON string, keepSummary bool) *coordinator {
	t.Helper()

	env := testEnv(t)

	require.NoError(t, os.WriteFile(filepath.Join(env.workingDir, "crush.json"), []byte(crushJSON), 0o644))

	cfg, err := config.Init(t.Context(), env.workingDir, "", false)
	require.NoError(t, err)
	if !keepSummary {
		delete(cfg.Config().Models, config.SelectedModelTypeSummary)
	}
	cfg.SetupAgents()

	coord := &coordinator{
		cfg:          cfg,
		sessions:     env.sessions,
		messages:     env.messages,
		permissions:  env.permissions,
		history:      env.history,
		filetracker:  *env.filetracker,
		agents:       make(map[string]SessionAgent),
		summaryModel: csync.NewValue(Model{}),
	}

	p, err := coderPrompt(prompt.WithWorkingDir(env.workingDir))
	require.NoError(t, err)
	agentCfg := cfg.Config().Agents[config.AgentCoder]

	agent, err := coord.buildAgent(context.Background(), new(errgroup.Group), p, agentCfg, false)
	require.NoError(t, err)
	coord.mainAgent = agent
	coord.mainAgentName = config.AgentCoder
	coord.agents[config.AgentCoder] = agent

	return coord
}

func TestBuildAgentInitializesSummaryModel(t *testing.T) {
	crushJSON := `{
  "options": {"disable_default_providers": true, "disable_provider_auto_update": true},
  "providers": {"mock": {"id": "mock", "name": "Mock", "type": "openai",
    "base_url": "http://127.0.0.1:9/v1", "api_key": "test-key",
    "models": [{"id": "mock-model", "name": "Mock", "context_window": 8192, "default_max_tokens": 128}]}},
  "models": {"large": {"provider": "mock", "model": "mock-model"},
             "small": {"provider": "mock", "model": "mock-model"},
             "summary": {"provider": "mock", "model": "mock-model"}}
}`
	coord := newSummaryTestCoordinator(t, crushJSON)

	// summaryModel should be populated after buildAgent.
	sm := coord.summaryModel.Get()
	require.NotNil(t, sm.Model, "summary model must be initialized after buildAgent")
	require.Equal(t, "mock-model", sm.ModelCfg.Model)
}

func TestBuildAgentFallsBackToSmallWhenSummaryAbsent(t *testing.T) {
	crushJSON := `{
  "options": {"disable_default_providers": true, "disable_provider_auto_update": true},
  "providers": {"mock": {"id": "mock", "name": "Mock", "type": "openai",
    "base_url": "http://127.0.0.1:9/v1", "api_key": "test-key",
    "models": [{"id": "mock-model", "name": "Mock", "context_window": 8192, "default_max_tokens": 128}]}},
  "models": {"large": {"provider": "mock", "model": "mock-model"},
             "small": {"provider": "mock", "model": "mock-model"}}
}`
	coord := newSummaryTestCoordinatorNoSummary(t, crushJSON)

	// summaryModel should fall back to small when summary slot absent.
	sm := coord.summaryModel.Get()
	require.NotNil(t, sm.Model, "summary model must fall back to small")
	require.Equal(t, "mock-model", sm.ModelCfg.Model)
}

func TestUpdateSummaryModelResolvesFromConfig(t *testing.T) {
	crushJSON := `{
  "options": {"disable_default_providers": true, "disable_provider_auto_update": true},
  "providers": {"mock": {"id": "mock", "name": "Mock", "type": "openai",
    "base_url": "http://127.0.0.1:9/v1", "api_key": "test-key",
    "models": [{"id": "mock-model", "name": "Mock", "context_window": 8192, "default_max_tokens": 128}]}},
  "models": {"large": {"provider": "mock", "model": "mock-model"},
             "small": {"provider": "mock", "model": "mock-model"},
             "summary": {"provider": "mock", "model": "mock-model"}}
}`
	coord := newSummaryTestCoordinator(t, crushJSON)

	err := coord.UpdateSummaryModel(context.Background())
	require.NoError(t, err)
	sm := coord.summaryModel.Get()
	require.NotNil(t, sm.Model)
	require.Equal(t, "mock-model", sm.ModelCfg.Model)
}

func TestUpdateSummaryModelFallsBackToSmallWhenAbsent(t *testing.T) {
	crushJSON := `{
  "options": {"disable_default_providers": true, "disable_provider_auto_update": true},
  "providers": {"mock": {"id": "mock", "name": "Mock", "type": "openai",
    "base_url": "http://127.0.0.1:9/v1", "api_key": "test-key",
    "models": [{"id": "mock-model", "name": "Mock", "context_window": 8192, "default_max_tokens": 128}]}},
  "models": {"large": {"provider": "mock", "model": "mock-model"},
             "small": {"provider": "mock", "model": "mock-model"}}
}`
	coord := newSummaryTestCoordinatorNoSummary(t, crushJSON)

	err := coord.UpdateSummaryModel(context.Background())
	require.NoError(t, err)
	sm := coord.summaryModel.Get()
	require.NotNil(t, sm.Model)
}

func TestUpdateModelsResolvesSummaryModel(t *testing.T) {
	crushJSON := `{
  "options": {"disable_default_providers": true, "disable_provider_auto_update": true},
  "providers": {"mock": {"id": "mock", "name": "Mock", "type": "openai",
    "base_url": "http://127.0.0.1:9/v1", "api_key": "test-key",
    "models": [{"id": "mock-model", "name": "Mock", "context_window": 8192, "default_max_tokens": 128}]}},
  "models": {"large": {"provider": "mock", "model": "mock-model"},
             "small": {"provider": "mock", "model": "mock-model"},
             "summary": {"provider": "mock", "model": "mock-model"}}
}`
	coord := newSummaryTestCoordinator(t, crushJSON)

	err := coord.UpdateModels(context.Background())
	require.NoError(t, err)
	sm := coord.summaryModel.Get()
	require.NotNil(t, sm.Model)
	require.Equal(t, "mock-model", sm.ModelCfg.Model)
}

func TestBuildModelReturnsErrModelNotFound(t *testing.T) {
	crushJSON := `{
  "options": {"disable_default_providers": true, "disable_provider_auto_update": true},
  "providers": {"mock": {"id": "mock", "name": "Mock", "type": "openai",
    "base_url": "http://127.0.0.1:9/v1", "api_key": "test-key",
    "models": [{"id": "mock-model", "name": "Mock", "context_window": 8192, "default_max_tokens": 128}]}},
  "models": {"large": {"provider": "mock", "model": "mock-model"},
             "small": {"provider": "mock", "model": "mock-model"},
             "missing": {"provider": "mock", "model": "nonexistent-model"}}
}`
	coord := newSummaryTestCoordinator(t, crushJSON)

	// Request a model that doesn't exist in the provider catalog.
	_, err := coord.slotModel(config.SelectedModelType("missing"), true)
	require.ErrorIs(t, err, errModelNotFound)
}

func TestBuildModelReturnsErrModelProviderNotConfigured(t *testing.T) {
	crushJSON := `{
  "options": {"disable_default_providers": true, "disable_provider_auto_update": true},
  "providers": {"mock": {"id": "mock", "name": "Mock", "type": "openai",
    "base_url": "http://127.0.0.1:9/v1", "api_key": "test-key",
    "models": [{"id": "mock-model", "name": "Mock", "context_window": 8192, "default_max_tokens": 128}]}},
  "models": {"large": {"provider": "mock", "model": "mock-model"},
             "small": {"provider": "mock", "model": "mock-model"},
             "ghost": {"provider": "nonexistent-provider", "model": "some-model"}}
}`
	coord := newSummaryTestCoordinator(t, crushJSON)

	// Request a provider that doesn't exist.
	_, err := coord.slotModel(config.SelectedModelType("ghost"), true)
	require.ErrorIs(t, err, errModelProviderNotConfigured)
}
