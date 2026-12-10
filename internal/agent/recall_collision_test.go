package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/charmbracelet/crush/internal/agent/tools/notebook"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/csync"
	"github.com/charmbracelet/crush/internal/db"
	nb "github.com/charmbracelet/crush/internal/notebook"
	"github.com/stretchr/testify/require"
)

// TestBothMemorySystemsRegisterDistinctRecallTools is the regression
// test for the upstream-sync collision: the fork's notebook recall and
// upstream's ledger recall both answered to "recall", so enabling
// notebook_enabled and compaction.observe_memory together emitted two
// identically-named tools — which Anthropic-type providers reject
// outright. The fork's tool is now notebook_recall; this test pins
// that both memory systems can be enabled simultaneously with exactly
// one recall (ledger) and one notebook_recall (notebook) registered.
func TestBothMemorySystemsRegisterDistinctRecallTools(t *testing.T) {
	t.Parallel()
	env := testEnv(t)
	crushJSON := `{
  "options": {"disable_default_providers": true, "disable_provider_auto_update": true,
    "notebook_enabled": true, "compaction": {"observe_memory": true}},
  "providers": {"mock": {"id": "mock", "name": "Mock", "type": "openai",
    "base_url": "http://127.0.0.1:9/v1", "api_key": "test-key",
    "models": [{"id": "mock-model", "name": "Mock", "context_window": 8192, "default_max_tokens": 128}]}},
  "models": {"large": {"provider": "mock", "model": "mock-model"},
             "small": {"provider": "mock", "model": "mock-model"}}
}`
	require.NoError(t, os.WriteFile(filepath.Join(env.workingDir, "crush.json"), []byte(crushJSON), 0o644))

	cfg, err := config.Init(t.Context(), env.workingDir, "", false)
	require.NoError(t, err)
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
		ledger:       env.ledger,
		notebook:     nb.NewService(db.New(env.conn), nil, nb.Options{}),
		cmdlog:       env.cmdlog,
	}

	agentCfg := cfg.Config().Agents[config.AgentCoder]
	built, err := coord.buildTools(t.Context(), agentCfg, false, Model{})
	require.NoError(t, err)

	counts := map[string]int{}
	for _, tool := range built {
		counts[tool.Info().Name]++
	}
	for name, count := range counts {
		require.Equal(t, 1, count, "duplicate tool name registered: %s", name)
	}
	require.Equal(t, 1, counts["recall"], "ledger recall must be registered")
	require.Equal(t, 1, counts[notebook.RecallToolName], "notebook recall must be registered")
	require.Equal(t, "notebook_recall", notebook.RecallToolName)
}
