package agent

import (
	"testing"

	"github.com/charmbracelet/crush/internal/session"
	"github.com/stretchr/testify/require"
)

func TestSessionHeaders(t *testing.T) {
	t.Parallel()

	hash := session.HashID("session-1")

	t.Run("defaults only when the provider names no header", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, map[string]string{
			"x-session-id":       hash,
			"x-session-affinity": hash,
		}, sessionHeaders("session-1", ""))
	})

	t.Run("the provider's header is added beside the defaults", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, map[string]string{
			"x-session-id":         hash,
			"x-session-affinity":   hash,
			"x-litellm-session-id": hash,
		}, sessionHeaders("session-1", "x-litellm-session-id"))
	})

	t.Run("naming a default header changes nothing", func(t *testing.T) {
		t.Parallel()
		require.Len(t, sessionHeaders("session-1", "x-session-id"), 2)
	})
}

func TestSessionHeadersIncludesProviderAffinityHeader(t *testing.T) {
	t.Parallel()

	hash := session.HashID("session-id")
	headers := sessionHeaders("session-id", "x-opencode-session")

	require.Equal(t, hash, headers["x-session-id"])
	require.Equal(t, hash, headers["x-session-affinity"])
	require.Equal(t, hash, headers["x-opencode-session"])
}

func TestSessionHeadersDeduplicatesAffinityHeaderCaseInsensitively(t *testing.T) {
	t.Parallel()

	headers := sessionHeaders("session-id", "X-Session-Id", "")

	require.NotContains(t, headers, "X-Session-Id")
	require.Len(t, headers, 2)
}
