package agent

import (
	"testing"

	"github.com/charmbracelet/crush/internal/session"
	"github.com/stretchr/testify/require"
)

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
