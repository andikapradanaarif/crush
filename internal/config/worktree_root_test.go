package config

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// physicalDir resolves symlinks in dir, because git reports the physical
// top-level — on macOS t.TempDir() lives below a symlinked /var.
func physicalDir(t *testing.T, dir string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	return resolved
}

func TestWorktreeRoot_NegativeVerdictIsNotCached(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// The first probe of a plain directory misses the cache and finds
	// no repository.
	require.Empty(t, worktreeRoot(dir))

	// Once the directory becomes a worktree, the next probe must see
	// it — a cached negative verdict would hide the repository for the
	// rest of the process.
	require.NoError(t, exec.CommandContext(t.Context(), "git", "-C", dir, "init").Run())
	require.Equal(t, physicalDir(t, dir), worktreeRoot(dir))
}

func TestWorktreeRoot_PositiveVerdictIsCached(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, exec.CommandContext(t.Context(), "git", "-C", dir, "init").Run())

	want := physicalDir(t, dir)
	require.Equal(t, want, worktreeRoot(dir))

	cached, ok := worktreeRootCache.Load(dir)
	require.True(t, ok, "a positive verdict should be memoized")
	require.Equal(t, want, cached)
}

func TestWorktreeRoot_NegativeVerdictLeavesNoCacheEntry(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	require.Empty(t, worktreeRoot(dir))
	_, ok := worktreeRootCache.Load(dir)
	require.False(t, ok, "a negative verdict should not be memoized")
}
