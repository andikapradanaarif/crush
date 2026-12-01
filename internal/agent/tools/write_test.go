package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/filetracker"
	"github.com/charmbracelet/crush/internal/fsext"
	"github.com/charmbracelet/crush/internal/permission/testutil"
	"github.com/stretchr/testify/require"
)

type mockFileTrackerService struct{}

func (m mockFileTrackerService) RecordRead(ctx context.Context, sessionID, path string) {}

func (m mockFileTrackerService) LastReadTime(ctx context.Context, sessionID, path string) time.Time {
	return time.Now()
}

func (m mockFileTrackerService) ListReadFiles(ctx context.Context, sessionID string) ([]string, error) {
	return nil, nil
}

func (m mockFileTrackerService) ListHotFiles(ctx context.Context, sessionID string, limit int) ([]filetracker.HotFile, error) {
	return nil, nil
}

func (m mockFileTrackerService) ListRecentReadFiles(ctx context.Context, sessionID string, limit int) ([]string, error) {
	return nil, nil
}

func TestWriteToolWritesEmptyNewFile(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	tool := NewWriteTool(&testutil.MockPermissionService{}, &mockHistoryService{}, mockFileTrackerService{}, workingDir)

	input, err := json.Marshal(WriteParams{FilePath: "empty.txt", Content: ""})
	require.NoError(t, err)

	resp, err := tool.Run(ctx, fantasy.ToolCall{
		ID:    "test-call",
		Name:  WriteToolName,
		Input: string(input),
	})
	require.NoError(t, err)
	require.False(t, resp.IsError)

	b, err := os.ReadFile(filepath.Join(workingDir, "empty.txt"))
	require.NoError(t, err)
	require.Equal(t, "", string(b))
}

func TestWriteToolWritesThroughSymlinkedParent(t *testing.T) {
	t.Parallel()

	// A write through a symlinked directory must land in the resolved
	// physical target — the path the permission scope was computed
	// from — rather than following a retargetable lexical path.
	workingDir := t.TempDir()
	real := t.TempDir()
	require.NoError(t, os.Symlink(real, filepath.Join(workingDir, "link")))

	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")
	tool := NewWriteTool(&testutil.MockPermissionService{}, &mockHistoryService{}, mockFileTrackerService{}, workingDir)

	input, err := json.Marshal(WriteParams{FilePath: filepath.Join("link", "out.txt"), Content: "pinned"})
	require.NoError(t, err)

	resp, err := tool.Run(ctx, fantasy.ToolCall{
		ID:    "test-call",
		Name:  WriteToolName,
		Input: string(input),
	})
	require.NoError(t, err)
	require.False(t, resp.IsError)

	b, err := os.ReadFile(filepath.Join(real, "out.txt"))
	require.NoError(t, err)
	require.Equal(t, "pinned", string(b))
}

func TestWritePinnedFollowsApprovedTarget(t *testing.T) {
	t.Parallel()

	// The approved target is pinned at resolution time: retargeting the
	// symlink after the permission scope was computed must not redirect
	// the write — target A approved, target A written.
	workingDir := t.TempDir()
	targetA := t.TempDir()
	targetB := t.TempDir()
	link := filepath.Join(workingDir, "link")
	require.NoError(t, os.Symlink(targetA, link))

	root := fsext.NewRoot(workingDir)
	realPath, _, _ := resolveForPermission(root, filepath.Join(workingDir, "link", "out.txt"))

	// The prompt is open; the symlink is retargeted meanwhile.
	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Symlink(targetB, link))

	require.NoError(t, writeFilePinned(realPath, []byte("pinned")))

	b, err := os.ReadFile(filepath.Join(targetA, "out.txt"))
	require.NoError(t, err, "the approved target must receive the write")
	require.Equal(t, "pinned", string(b))
	_, err = os.Stat(filepath.Join(targetB, "out.txt"))
	require.True(t, os.IsNotExist(err), "the retargeted destination must not receive the write")
}
