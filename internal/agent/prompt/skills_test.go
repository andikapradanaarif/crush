package prompt

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/db"
	"github.com/charmbracelet/crush/internal/session"
	"github.com/stretchr/testify/require"
)

func TestSkillOverridesPersistAndApplyOnNextBuild(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	skillDir := filepath.Join(dir, "skills", "toggle-fixture")
	require.NoError(t, os.MkdirAll(skillDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(`---
name: toggle-fixture
description: Exercise repository skill overrides.
---
Test instructions.
`), 0o644))
	store := newTestStore(t, dir)
	store.Config().Options.SkillsPaths = []string{filepath.Dir(skillDir)}
	store.Config().Options.DisabledSkills = []string{"toggle-fixture", "jq"}

	dataDir := t.TempDir()
	t.Cleanup(func() { require.NoError(t, db.Release(dataDir)) })
	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	sessions := session.NewService(db.New(conn), conn)

	p, err := NewPrompt("test", `{{.AvailSkillXML}}`, WithSkillOverrides(
		func(ctx context.Context) []string {
			names, err := sessions.SkillsDisabled(ctx)
			require.NoError(t, err)
			return names
		},
		func(ctx context.Context) []string {
			names, err := sessions.SkillsEnabled(ctx)
			require.NoError(t, err)
			return names
		},
	))
	require.NoError(t, err)
	assertVisible := func(visible bool) {
		t.Helper()
		built, err := p.Build(t.Context(), "prov", "model", store)
		require.NoError(t, err)
		if visible {
			require.Contains(t, built.Text, "<name>toggle-fixture</name>")
		} else {
			require.NotContains(t, built.Text, "<name>toggle-fixture</name>")
		}
		require.NotContains(t, built.Text, "<name>jq</name>", "unrelated config-disabled skills stay disabled")
	}

	assertVisible(false)
	require.NoError(t, sessions.SetSkillDisabled(t.Context(), "toggle-fixture", false, true))
	assertVisible(true)

	// Reopen the database to prove the override survives a restart.
	require.NoError(t, db.Release(dataDir))
	conn, err = db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	sessions = session.NewService(db.New(conn), conn)
	assertVisible(true)

	require.NoError(t, sessions.SetSkillDisabled(t.Context(), "toggle-fixture", true, true))
	assertVisible(false)
	require.NoError(t, sessions.SetSkillDisabled(t.Context(), "toggle-fixture", false, true))
	assertVisible(true)
}

// isolateSkillEnv points HOME/XDG/CRUSH_* at a throwaway directory so the
// config loader only sees the files the test writes.
func isolateSkillEnv(t *testing.T) (workDir, dataDir string) {
	t.Helper()
	isolated := t.TempDir()
	t.Setenv("HOME", isolated)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(isolated, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(isolated, ".local", "share"))
	t.Setenv("CRUSH_GLOBAL_CONFIG", filepath.Join(isolated, ".config", "crush"))
	t.Setenv("CRUSH_GLOBAL_DATA", filepath.Join(isolated, ".local", "share", "crush"))
	return t.TempDir(), t.TempDir()
}

// writeSkillDir creates a minimal valid skill in skillsDir.
func writeSkillDir(t *testing.T, skillsDir, name string) {
	t.Helper()
	dir := filepath.Join(skillsDir, name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	content := "---\nname: " + name +
		"\ndescription: Test skill " + name + ".\n---\nSay ok.\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644))
}

// newSkillPromptStore loads an isolated config with two skills, one of them
// disabled globally, and returns the store plus a Prompt using the given
// repository-scoped overrides.
func newSkillPromptStore(t *testing.T, repoDisabled, repoEnabled []string) (string, *Prompt, *config.ConfigStore) {
	t.Helper()
	workDir, dataDir := isolateSkillEnv(t)

	skillsDir := filepath.Join(workDir, ".crush", "skills")
	writeSkillDir(t, skillsDir, "toggle-me")
	writeSkillDir(t, skillsDir, "always-on")

	rc := "option disable-skill toggle-me\n"
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "crushrc"), []byte(rc), 0o644))

	store, err := config.Load(t.Context(), workDir, dataDir, false)
	require.NoError(t, err)

	overrides := func(disabled, enabled []string) (func(ctx context.Context) []string, func(ctx context.Context) []string) {
		return func(ctx context.Context) []string {
				return disabled
			}, func(ctx context.Context) []string {
				return enabled
			}
	}
	p, err := NewPrompt("test", "Skills: {{.AvailSkillXML}}",
		WithSkillOverrides(overrides(repoDisabled, repoEnabled)))
	require.NoError(t, err)
	return workDir, p, store
}

// TestPromptDataRepoEnabledOverrideRestoresConfigDisabledSkill verifies that
// a repository-scoped enabled override brings back a globally disabled skill.
func TestPromptDataRepoEnabledOverrideRestoresConfigDisabledSkill(t *testing.T) {
	_, p, store := newSkillPromptStore(t, nil, []string{"toggle-me"})

	out, err := p.Build(t.Context(), "test", "test", store)
	require.NoError(t, err)
	require.Contains(t, out.Text, "toggle-me",
		"repo-enabled override must restore a config-disabled skill")
	require.Contains(t, out.Text, "always-on")
}

// TestPromptDataRepoToggleBothWaysStaysDisabled verifies that a skill the
// repository both disables and enables stays hidden: a repo disable wins
// over a conflicting repo enable.
func TestPromptDataRepoToggleBothWaysStaysDisabled(t *testing.T) {
	_, p, store := newSkillPromptStore(t, []string{"toggle-me"}, []string{"toggle-me"})

	out, err := p.Build(t.Context(), "test", "test", store)
	require.NoError(t, err)
	require.NotContains(t, out.Text, "toggle-me",
		"repo-disabled skill must stay hidden even when also repo-enabled")
}

// TestPromptDataRepoDisabledSkillIsHidden verifies that a repository-scoped
// disable hides a skill that the global config leaves enabled.
func TestPromptDataRepoDisabledSkillIsHidden(t *testing.T) {
	_, p, store := newSkillPromptStore(t, []string{"always-on"}, nil)

	out, err := p.Build(t.Context(), "test", "test", store)
	require.NoError(t, err)
	require.NotContains(t, out.Text, "always-on",
		"repo-disabled override must hide an otherwise enabled skill")
	require.NotContains(t, out.Text, "toggle-me",
		"config-disabled skills stay hidden without an enabled override")
}
