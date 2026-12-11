package eval

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/charmbracelet/crush/internal/agent"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/stretchr/testify/require"
)

// writeTrajectory scaffolds corpus/<id>/ with a spec, check.sh, and
// fixture. Returns the trajectory dir.
func writeTrajectory(t *testing.T, corpusRoot, id string, spec map[string]any) string {
	t.Helper()
	if spec == nil {
		spec = map[string]any{}
	}
	dir := filepath.Join(corpusRoot, id)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "fixture"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture", "hello.txt"), []byte("hi\n"), 0o644))
	if _, ok := spec["check"]; !ok {
		spec["check"] = map[string]any{"script": "check.sh", "expect_start_state": "fail"}
	}
	if _, ok := spec["check_script_body"]; !ok {
		spec["check_script_body"] = "#!/bin/bash\ntest -f fixed.marker\n"
	}
	body := spec["check_script_body"].(string)
	delete(spec, "check_script_body")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "check.sh"), []byte(body), 0o755))

	if _, ok := spec["origin"]; !ok {
		spec["origin"] = map[string]any{"kind": "synthetic"}
	}
	if _, ok := spec["start_state"]; !ok {
		spec["start_state"] = map[string]any{"kind": "fixture", "fixture_dir": "fixture"}
	}
	if _, ok := spec["task"]; !ok {
		spec["task"] = map[string]any{"turns": []string{"fix it"}}
	}
	spec["id"] = id
	spec["schema_version"] = 1
	data, err := json.Marshal(spec)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "trajectory.json"), data, 0o644))
	return dir
}

func newEvalDir(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "corpus"), 0o755))
	return root
}

// --- trajectory validation ---

func TestValidateTrajectory_PassGuardRequiresCounterexample(t *testing.T) {
	t.Parallel()
	root := newEvalDir(t)
	dir := writeTrajectory(t, filepath.Join(root, "corpus"), "t1", map[string]any{
		"check": map[string]any{"script": "check.sh", "expect_start_state": "pass"},
	})
	tr, err := LoadTrajectory(dir)
	require.Error(t, err)
	require.Nil(t, tr)
	require.Contains(t, err.Error(), "counterexample.patch is required")
}

func TestValidateTrajectory_CounterexampleOnFailIsError(t *testing.T) {
	t.Parallel()
	root := newEvalDir(t)
	dir := writeTrajectory(t, filepath.Join(root, "corpus"), "t1", nil)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "counterexample.patch"), []byte("x"), 0o644))
	_, err := LoadTrajectory(dir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "counterexample.patch on a \"fail\" trajectory")
}

func TestValidateTrajectory_SeedScriptRequiresPriorSessions(t *testing.T) {
	t.Parallel()
	root := newEvalDir(t)
	dir := writeTrajectory(t, filepath.Join(root, "corpus"), "t1", map[string]any{
		"check": map[string]any{"script": "check.sh", "expect_start_state": "fail", "seed_script": "seed_check.sh"},
	})
	require.NoError(t, os.WriteFile(filepath.Join(dir, "seed_check.sh"), []byte("#!/bin/bash\nexit 0\n"), 0o755))
	_, err := LoadTrajectory(dir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "seed_script requires seeding")
}

func TestValidateTrajectory_SeedScriptMustExist(t *testing.T) {
	t.Parallel()
	root := newEvalDir(t)
	writeTrajectory(t, filepath.Join(root, "corpus"), "t1", map[string]any{
		"prior_sessions": []any{map[string]any{"turns": []string{"seed it"}}},
		"check":          map[string]any{"script": "check.sh", "expect_start_state": "fail", "seed_script": "seed_check.sh"},
	})
	_, err := LoadTrajectory(filepath.Join(root, "corpus", "t1"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "seed check script")
}

func TestValidateTrajectory_RegressionRequiresReference(t *testing.T) {
	t.Parallel()
	root := newEvalDir(t)
	dir := writeTrajectory(t, filepath.Join(root, "corpus"), "t1", map[string]any{
		"origin": map[string]any{"kind": "regression"},
	})
	_, err := LoadTrajectory(dir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "reference.patch is required")
}

func TestValidateTrajectory_ProductionRequiresScrubbed(t *testing.T) {
	t.Parallel()
	root := newEvalDir(t)
	dir := writeTrajectory(t, filepath.Join(root, "corpus"), "t1", map[string]any{
		"origin": map[string]any{"kind": "production"},
	})
	_, err := LoadTrajectory(dir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "scrubbed")
}

func TestValidateTrajectory_GitNetworkConflict(t *testing.T) {
	t.Parallel()
	root := newEvalDir(t)
	dir := writeTrajectory(t, filepath.Join(root, "corpus"), "t1", map[string]any{
		"start_state": map[string]any{"kind": "git", "repo": "https://example.com/r.git", "ref": "abc"},
		"requires":    map[string]any{"network": false},
	})
	_, err := LoadTrajectory(dir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "network=false")
}

func TestValidateTrajectory_OK(t *testing.T) {
	t.Parallel()
	root := newEvalDir(t)
	dir := writeTrajectory(t, filepath.Join(root, "corpus"), "t1", nil)
	tr, err := LoadTrajectory(dir)
	require.NoError(t, err)
	require.Equal(t, "t1", tr.ID)
}

func TestValidateTrajectory_PriorSessionsNeedTurns(t *testing.T) {
	t.Parallel()
	root := newEvalDir(t)
	dir := writeTrajectory(t, filepath.Join(root, "corpus"), "t1", map[string]any{
		"prior_sessions": []any{
			map[string]any{"turns": []string{"explore — change nothing"}},
			map[string]any{"turns": []string{}},
			map[string]any{"turns": []string{"  "}},
		},
	})
	_, err := LoadTrajectory(dir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "prior_sessions[1].turns must contain at least one prompt")
	require.Contains(t, err.Error(), "prior_sessions[2].turns[0] is empty")
}

// warm_start.* predicates on a cold trajectory can never be met —
// the ledger only exists when prior_sessions seeds. Reject at load
// rather than starving every run inconclusive.
func TestValidateTrajectory_WarmStartCoverageNeedsPriorSessions(t *testing.T) {
	t.Parallel()
	root := newEvalDir(t)
	dir := writeTrajectory(t, filepath.Join(root, "corpus"), "t1", map[string]any{
		"coverage": map[string]any{"min_warm_start.sessions": 1},
	})
	_, err := LoadTrajectory(dir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "warm_start.* requires seeding")

	// Same predicate on a seeded trajectory loads clean.
	dir = writeTrajectory(t, filepath.Join(root, "corpus"), "t2", map[string]any{
		"prior_sessions": []any{map[string]any{"turns": []string{"seed"}}},
		"coverage":       map[string]any{"min_warm_start.sessions": 1},
	})
	_, err = LoadTrajectory(dir)
	require.NoError(t, err)
}

// --- content hash ---

func TestContentHash_ScopesToRevision(t *testing.T) {
	t.Parallel()
	root := newEvalDir(t)
	dir := writeTrajectory(t, filepath.Join(root, "corpus"), "t1", nil)
	h1, err := ContentHash(dir)
	require.NoError(t, err)
	h2, err := ContentHash(dir)
	require.NoError(t, err)
	require.Equal(t, h1, h2)

	// Editing the check changes the hash — samples scored by the old
	// function are stale.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "check.sh"), []byte("#!/bin/bash\nexit 0\n"), 0o755))
	h3, err := ContentHash(dir)
	require.NoError(t, err)
	require.NotEqual(t, h1, h3)
}

// TestContentHash_ExternalRefs pins the shared-fixture case: a cell
// borrowing "../shared/fixture" must re-key when the borrowed content
// changes — the borrowing dir's own files are untouched, so a dir-only
// hash would carry a stale baseline across the fixture revision.
func TestContentHash_ExternalRefs(t *testing.T) {
	t.Parallel()
	root := newEvalDir(t)
	corpusDir := filepath.Join(root, "corpus")
	shared := filepath.Join(corpusDir, "shared", "fixture")
	require.NoError(t, os.MkdirAll(shared, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(shared, "main.go"), []byte("package main\n"), 0o644))
	borrower := writeTrajectory(t, corpusDir, "borrower", map[string]any{
		"start_state": map[string]any{"kind": "fixture", "fixture_dir": "../shared/fixture"},
	})
	tr, err := LoadTrajectory(borrower)
	require.NoError(t, err)
	refs := trajContentRefs(borrower, tr)
	require.Len(t, refs, 2)

	h1, err := ContentHash(borrower, refs...)
	require.NoError(t, err)
	// Repeating is stable; the borrower's own files are inside its
	// dir so passing its dir again dedupes to the same hash.
	h2, err := ContentHash(borrower, shared, borrower)
	require.NoError(t, err)
	require.Equal(t, h1, h2)

	// Editing the shared fixture changes the borrower's hash even
	// though nothing under its own dir moved — while the dir-only
	// hash stays put, which is the stale-baseline failure mode this
	// signature exists to prevent.
	dirOnly, err := ContentHash(borrower)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(shared, "main.go"), []byte("package main\n// v2\n"), 0o644))
	h3, err := ContentHash(borrower, refs...)
	require.NoError(t, err)
	require.NotEqual(t, h1, h3)
	dirOnlyAfter, err := ContentHash(borrower)
	require.NoError(t, err)
	require.Equal(t, dirOnly, dirOnlyAfter)
}

// --- check.sh contract ---

func TestRunCheck_PassFailAndEvalJSON(t *testing.T) {
	t.Parallel()
	root := newEvalDir(t)
	dir := writeTrajectory(t, filepath.Join(root, "corpus"), "t1", map[string]any{
		"check_script_body": "#!/bin/bash\necho 'EVAL_JSON {\"why\":\"marker missing\"}'\nexit 1\n",
	})
	tr, err := LoadTrajectory(dir)
	require.NoError(t, err)
	wd := t.TempDir()
	res := RunCheck(context.Background(), tr, dir, wd, nil)
	require.NoError(t, res.Err)
	require.Equal(t, 1, res.Exit)
	require.Equal(t, "marker missing", res.Detail["why"])

	// Malformed EVAL_JSON never changes the verdict.
	dir2 := writeTrajectory(t, filepath.Join(root, "corpus"), "t2", map[string]any{
		"check_script_body": "#!/bin/bash\necho 'EVAL_JSON {broken'\nexit 0\n",
	})
	tr2, err := LoadTrajectory(dir2)
	require.NoError(t, err)
	res2 := RunCheck(context.Background(), tr2, dir2, wd, nil)
	require.Equal(t, 0, res2.Exit)
	require.Nil(t, res2.Detail)
}

func TestRunCheck_TimeoutIsError(t *testing.T) {
	t.Parallel()
	root := newEvalDir(t)
	dir := writeTrajectory(t, filepath.Join(root, "corpus"), "t1", map[string]any{
		"check":             map[string]any{"script": "check.sh", "expect_start_state": "fail", "timeout_seconds": 1},
		"check_script_body": "#!/bin/bash\nsleep 5\n",
	})
	tr, err := LoadTrajectory(dir)
	require.NoError(t, err)
	res := RunCheck(context.Background(), tr, dir, t.TempDir(), nil)
	require.Error(t, res.Err)
	require.Contains(t, res.Err.Error(), "timed out")
}

// --- coverage ---

func TestCoverage_MinMaxAndClosedGrammar(t *testing.T) {
	t.Parallel()
	rec := &RunRecord{Steps: 6}
	rec.StubStats.BoundaryAdvances = 2
	met, err := CoverageMet(Coverage{"min_steps": 3, "min_stub_stats.boundary_advances": 1}, rec)
	require.NoError(t, err)
	require.True(t, met)

	met, err = CoverageMet(Coverage{"min_stub_stats.boundary_advances": 3}, rec)
	require.NoError(t, err)
	require.False(t, met)

	_, _, err = ParseCoverageKey("min_steps")
	require.NoError(t, err)
	_, _, err = ParseCoverageKey("min_bogus")
	require.Error(t, err)
	_, _, err = ParseCoverageKey("gte_steps")
	require.Error(t, err)
}

func TestCoverage_StubKinds(t *testing.T) {
	t.Parallel()
	rec := &RunRecord{}
	rec.StubStats.Kinds = map[string]int{"deleted": 2, "superseded": 1}

	// Every declared kind is a valid coverage field — a new kind that
	// missed registration fails here.
	for _, kind := range message.StubKinds() {
		_, _, err := ParseCoverageKey("min_stub_stats.kinds." + kind.String())
		require.NoError(t, err, "kind %q must be a valid coverage field", kind)
	}

	met, err := CoverageMet(Coverage{"min_stub_stats.kinds.deleted": 1}, rec)
	require.NoError(t, err)
	require.True(t, met)

	// The empty-string superseded mark spells "superseded" in the
	// kinds map — and is a valid predicate.
	met, err = CoverageMet(Coverage{"min_stub_stats.kinds.superseded": 1}, rec)
	require.NoError(t, err)
	require.True(t, met)

	// Kinds absent from the map count as 0.
	met, err = CoverageMet(Coverage{"min_stub_stats.kinds.rerun": 1}, rec)
	require.NoError(t, err)
	require.False(t, met)

	// An unknown kind is still rejected by the closed grammar.
	_, _, err = ParseCoverageKey("min_stub_stats.kinds.bogus")
	require.Error(t, err)
}

func TestCoverage_ArmScoped(t *testing.T) {
	t.Parallel()

	// The arm grammar reaches the flag-dependent call_metrics fields
	// trajectory coverage excludes — asserting "the model called map"
	// is legal only where the arm itself fixes project_index.
	_, _, err := ParseArmCoverageKey("min_call_metrics.map_calls_ok")
	require.NoError(t, err)
	_, _, err = ParseCoverageKey("min_call_metrics.map_calls_ok")
	require.Error(t, err)

	// Shared fields work in both grammars.
	_, _, err = ParseArmCoverageKey("min_stub_stats.results")
	require.NoError(t, err)

	rec := &RunRecord{CallMetrics: &CallMetrics{MapCalls: 3, MapCallsOK: 2}}
	met, err := ArmCoverageMet(Coverage{"min_call_metrics.map_calls": 1}, rec)
	require.NoError(t, err)
	require.True(t, met)

	met, err = ArmCoverageMet(Coverage{"min_call_metrics.map_calls_ok": 3}, rec)
	require.NoError(t, err)
	require.False(t, met)

	// Same fail-closed rule as trajectory coverage: absent analysis
	// starves call_metrics predicates, even max_ ones.
	met, err = ArmCoverageMet(Coverage{"max_call_metrics.map_result_bytes": 1024}, &RunRecord{})
	require.NoError(t, err)
	require.False(t, met)

	// Unknown fields stay rejected.
	_, _, err = ParseArmCoverageKey("min_call_metrics.bogus")
	require.Error(t, err)
}

func TestCoverage_RequestFields(t *testing.T) {
	t.Parallel()

	// request.* decomposes the final rendered request — the direct
	// "did content reach the prompt" predicate.
	for _, f := range []string{
		"prompt_requests", "prompt_tokens_peak", "system_bytes",
		"notebook_bytes", "history_bytes", "tool_call_bytes",
		"tool_result_bytes",
	} {
		_, _, err := ParseCoverageKey("min_request." + f)
		require.NoError(t, err, "request.%s must be a coverage field", f)
	}

	rec := &RunRecord{Request: &RequestStats{NotebookBytes: 4096, SystemBytes: 21037}}
	met, err := CoverageMet(Coverage{"min_request.notebook_bytes": 1}, rec)
	require.NoError(t, err)
	require.True(t, met)
	met, err = CoverageMet(Coverage{"min_request.notebook_bytes": 4097}, rec)
	require.NoError(t, err)
	require.False(t, met)

	// Absent request stats fail closed in BOTH directions — a
	// missing snapshot is not "0 bytes rendered".
	bare := &RunRecord{}
	met, err = CoverageMet(Coverage{"min_request.system_bytes": 1}, bare)
	require.NoError(t, err)
	require.False(t, met)
	met, err = CoverageMet(Coverage{"max_request.system_bytes": 1}, bare)
	require.NoError(t, err)
	require.False(t, met)
	met, err = ArmCoverageMet(Coverage{"min_request.notebook_bytes": 1}, bare)
	require.NoError(t, err)
	require.False(t, met)
}

func TestCoverage_PressureAbsentFailsClosed(t *testing.T) {
	t.Parallel()

	// No Pressure block means the gate never evaluated — notebook or
	// gate flag off, or no window to measure against. Predicates fail
	// closed in BOTH directions: absent silence is not a zero.
	bare := &RunRecord{}
	met, err := ArmCoverageMet(Coverage{"max_pressure.activations": 0}, bare)
	require.NoError(t, err)
	require.False(t, met, "absent gate telemetry must not satisfy max_")
	met, err = ArmCoverageMet(Coverage{"min_pressure.activations": 0}, bare)
	require.NoError(t, err)
	require.False(t, met)

	// Present and silent: the gate ran and never fired — the
	// comfortable-regime assertion.
	rec := &RunRecord{Pressure: &Pressure{Estimate: 42_000}}
	met, err = ArmCoverageMet(Coverage{"max_pressure.activations": 0}, rec)
	require.NoError(t, err)
	require.True(t, met)

	// Present and fired: the latch reads through.
	rec.Pressure.Activations = 1
	rec.Pressure.Engaged = true
	met, err = ArmCoverageMet(Coverage{"min_pressure.engaged": 1}, rec)
	require.NoError(t, err)
	require.True(t, met)
}

func TestCoverage_SeedMetrics(t *testing.T) {
	t.Parallel()

	for _, f := range []string{
		"calls", "files_viewed", "read_files_rows", "discovery_calls_before_write",
	} {
		_, _, err := ParseCoverageKey("min_warm_start.seed." + f)
		require.NoError(t, err, "warm_start.seed.%s must be a coverage field", f)
	}

	// Ledger + analysis both present: the aggregated counts read
	// through in both directions.
	rec := &RunRecord{WarmStart: &WarmStart{
		Sessions:    2,
		SeedMetrics: &SeedMetrics{Calls: 4, FilesViewed: 2},
	}}
	met, err := CoverageMet(Coverage{"min_warm_start.seed.calls": 4}, rec)
	require.NoError(t, err)
	require.True(t, met)
	met, err = CoverageMet(Coverage{"max_warm_start.seed.files_viewed": 0}, rec)
	require.NoError(t, err)
	require.False(t, met)
	rec.WarmStart.SeedMetrics.FilesViewed = 0
	met, err = CoverageMet(Coverage{"max_warm_start.seed.files_viewed": 0}, rec)
	require.NoError(t, err)
	require.True(t, met)

	// Seeds ran but analysis never landed — nil SeedMetrics fails
	// closed in BOTH directions. An unverified peek is not a zero.
	rec.WarmStart.SeedMetrics = nil
	met, err = CoverageMet(Coverage{"max_warm_start.seed.files_viewed": 0}, rec)
	require.NoError(t, err)
	require.False(t, met)
	met, err = CoverageMet(Coverage{"min_warm_start.seed.calls": 0}, rec)
	require.NoError(t, err)
	require.False(t, met)
	met, err = ArmCoverageMet(Coverage{"max_warm_start.seed.files_viewed": 0}, rec)
	require.NoError(t, err)
	require.False(t, met)

	// Cold run: no seeding ledger at all — also fails closed.
	bare := &RunRecord{}
	met, err = CoverageMet(Coverage{"max_warm_start.seed.files_viewed": 0}, bare)
	require.NoError(t, err)
	require.False(t, met)
}

// The telemetry doc's pressure block decodes into runTelemetry and
// folds across the trajectory's per-turn processes: activations sum
// (each process latches independently), engaged ORs, and estimate
// keeps the latest non-zero — the wire contract and its semantics.
func TestRunTelemetry_PressureDecodeAndFold(t *testing.T) {
	t.Parallel()

	var tel runTelemetry
	require.NoError(t, json.Unmarshal([]byte(
		`{"pressure":{"activations":1,"engaged":true,"estimate":51200}}`), &tel))
	require.Equal(t, 1, tel.Pressure.Activations)
	require.True(t, tel.Pressure.Engaged)
	require.Equal(t, int64(51_200), tel.Pressure.Estimate)

	var res RunResult
	res.addTurnTelemetry(tel, 0)
	res.addTurnTelemetry(tel, 1)
	require.Equal(t, 2, res.Pressure.Activations, "per-process latches sum")
	require.True(t, res.Pressure.Engaged)
	require.Equal(t, int64(51_200), res.Pressure.Estimate)

	// A later turn's larger estimate wins; a turn with none doesn't
	// clobber the audit trail.
	tel.Pressure.Estimate = 61_000
	res.addTurnTelemetry(tel, 2)
	res.addTurnTelemetry(runTelemetry{}, 3)
	require.Equal(t, int64(61_000), res.Pressure.Estimate)
}

// The parameter-snapshot identity is process-constant — it lands on
// the record once, from the first turn that reports it, so a cohort
// split reads which parameter set produced the outcomes (#228).
func TestRunTelemetry_ParamVersionFold(t *testing.T) {
	t.Parallel()

	var tel runTelemetry
	require.NoError(t, json.Unmarshal([]byte(`{"param_version":"pv1-deadbeef"}`), &tel))
	require.Equal(t, "pv1-deadbeef", tel.ParamVersion)

	var res RunResult
	res.addTurnTelemetry(tel, 0)
	res.addTurnTelemetry(runTelemetry{}, 1) // Older/mid-run child: absent.
	require.Equal(t, "pv1-deadbeef", res.ParamVersion)
}

// An arm's memory_params overlay resolves at manifest validation —
// a typo'd key or out-of-bounds value is a load error, not a
// per-run app.New crash loop inside the harness.
func TestValidateArmFlags_MemoryParams(t *testing.T) {
	t.Parallel()
	manifest := &FlagsManifest{Defaults: map[string]any{"memory_params": nil}}
	exp := &Experiment{Arms: map[string]Arm{
		ArmControl: {},
		ArmTreatment: {Config: ArmConfig{Options: map[string]any{
			"memory_params": map[string]any{"open_render_limit": 8},
		}}},
	}}
	require.NoError(t, manifest.ValidateArmFlags(exp))

	exp.Arms[ArmTreatment] = Arm{Config: ArmConfig{Options: map[string]any{
		"memory_params": map[string]any{"open_rennder_limit": 8},
	}}}
	require.ErrorContains(t, manifest.ValidateArmFlags(exp), "memory_params")

	exp.Arms[ArmTreatment] = Arm{Config: ArmConfig{Options: map[string]any{
		"memory_params": map[string]any{"open_failure_ttl": "2h"}, // Below the 24h skeleton floor.
	}}}
	require.ErrorContains(t, manifest.ValidateArmFlags(exp), "memory_params")

	exp.Arms[ArmTreatment] = Arm{Config: ArmConfig{Options: map[string]any{
		"memory_params": "open_render_limit=8",
	}}}
	require.ErrorContains(t, manifest.ValidateArmFlags(exp), "must be an object")
}

// The tail audit's wire contract: the child emits sections/bytes/
// sha256/text without a turn index; the driver stamps Turn at fold
// time and appends — a nil tail appends nothing so "no tail" and
// "telemetry absent" stay distinguishable.
func TestRunTelemetry_TailDecodeAndFold(t *testing.T) {
	t.Parallel()

	var tel runTelemetry
	require.NoError(t, json.Unmarshal([]byte(
		`{"tail":{"sections":[{"name":"open_failures","bytes":120}],"bytes":120,"sha256":"abc","text":"<open_failures>x</open_failures>",`+
			`"decisions":[{"signature":"go test ./decoy@.","cmd":"go test ./decoy","admit":false,"reason":"narrow_scope"}],`+
			`"fetch_error":"cmdlog unavailable"}}`), &tel))
	require.NotNil(t, tel.Tail)
	require.Equal(t, "open_failures", tel.Tail.Sections[0].Name)
	// The decisions + fetch_error wire fields decode — a tag drift
	// between agent and eval mirrors silently zeroes every
	// decisions.* predicate, so the round-trip pins the contract.
	require.Len(t, tel.Tail.Decisions, 1)
	require.Equal(t, "go test ./decoy@.", tel.Tail.Decisions[0].Signature)
	require.Equal(t, "go test ./decoy", tel.Tail.Decisions[0].Cmd)
	require.False(t, tel.Tail.Decisions[0].Admit)
	require.Equal(t, "narrow_scope", tel.Tail.Decisions[0].Reason)
	require.Equal(t, "cmdlog unavailable", tel.Tail.FetchError)

	var res RunResult
	res.addTurnTelemetry(tel, 2)
	res.addTurnTelemetry(runTelemetry{}, 3) // no tail this turn
	require.Len(t, res.Tail, 1)
	require.Equal(t, 2, res.Tail[0].Turn)
	require.Equal(t, 120, res.Tail[0].Bytes)
	require.Equal(t, "abc", res.Tail[0].SHA256)
	require.Equal(t, "<open_failures>x</open_failures>", res.Tail[0].Text)
	require.Len(t, res.Tail[0].Decisions, 1)
	require.Equal(t, "cmdlog unavailable", res.Tail[0].FetchError)
}

// tail.decisions.* counts the selector's per-candidate verdicts —
// candidates every evaluated row, admitted only the rendered ones.
func TestArmCoverage_TailDecisions(t *testing.T) {
	t.Parallel()

	rec := &RunRecord{Tail: []TurnTail{
		{Turn: 0, Decisions: []FailureDecision{
			{Signature: "go test .@.", Cmd: "go test .", Admit: true, Reason: "admit", SettledBy: "identifier"},
			{Signature: "go test ./decoy@.", Cmd: "go test ./decoy", Admit: false, Reason: "narrow_scope", SettledBy: "lexicon"},
			{Signature: "go test ./extra@.", Cmd: "go test ./extra", Admit: false, Reason: "render_capped", SettledBy: "lexicon"},
			{Signature: "ls vendor@.", Cmd: "ls vendor", Admit: false, Reason: "kind_mismatch", SettledBy: "lexicon"},
		}},
	}}
	met, err := ArmCoverageMet(Coverage{"min_tail.decisions.candidates": 4}, rec)
	require.NoError(t, err)
	require.True(t, met)
	met, err = ArmCoverageMet(Coverage{"min_tail.decisions.admitted": 1}, rec)
	require.NoError(t, err)
	require.True(t, met)
	met, err = ArmCoverageMet(Coverage{"max_tail.decisions.admitted": 0}, rec)
	require.NoError(t, err)
	require.False(t, met)

	// Reason-keyed counts split what candidates−admitted conflates:
	// the capped row was bound but budget-cut, not vetoed.
	met, err = ArmCoverageMet(Coverage{"min_tail.decisions.reasons.render_capped": 1}, rec)
	require.NoError(t, err)
	require.True(t, met)
	met, err = ArmCoverageMet(Coverage{
		"min_tail.decisions.reasons.kind_mismatch": 1,
		"min_tail.decisions.reasons.narrow_scope":  1,
	}, rec)
	require.NoError(t, err)
	require.True(t, met)
	met, err = ArmCoverageMet(Coverage{"min_tail.decisions.reasons.stale_suspect": 1}, rec)
	require.NoError(t, err)
	require.False(t, met)

	// A reason outside the closed vocabulary fails parse rather than
	// starving silently.
	_, err = ArmCoverageMet(Coverage{"min_tail.decisions.reasons.bogus": 1}, rec)
	require.Error(t, err)

	// settled.* counts the layer that produced each decision —
	// identifier-layer admits are how non-English binding shows up
	// in evals.
	met, err = ArmCoverageMet(Coverage{
		"min_tail.decisions.settled.identifier": 1,
		"min_tail.decisions.settled.lexicon":    3,
	}, rec)
	require.NoError(t, err)
	require.True(t, met)
	met, err = ArmCoverageMet(Coverage{"min_tail.decisions.settled.state": 1}, rec)
	require.NoError(t, err)
	require.False(t, met)

	// A layer outside the closed vocabulary fails parse too.
	_, err = ArmCoverageMet(Coverage{"min_tail.decisions.settled.bogus": 1}, rec)
	require.Error(t, err)

	// The boundary-guard pair is registered so a reconcile-enabled
	// manifest can assert the tripwire: zero non_user_prompt means
	// no harness-authored text reached the selector.
	_, err = ArmCoverageMet(Coverage{"max_tail.decisions.reasons.non_user_prompt": 0}, rec)
	require.NoError(t, err)
	met, err = ArmCoverageMet(Coverage{"min_tail.decisions.settled.harness": 1}, rec)
	require.NoError(t, err)
	require.False(t, met)
	rec.Tail[0].Decisions = append(rec.Tail[0].Decisions,
		FailureDecision{Signature: "h1", Cmd: "go test .", Admit: false, Reason: "non_user_prompt", SettledBy: "harness"})
	met, err = ArmCoverageMet(Coverage{"min_tail.decisions.settled.harness": 1}, rec)
	require.NoError(t, err)
	require.True(t, met)

	// An audited-empty decision list satisfies max_ abstention —
	// "evaluated, none bound" is evidence, not silence.
	rec = &RunRecord{Tail: []TurnTail{{Turn: 0, Decisions: []FailureDecision{
		{Signature: "go test ./decoy@.", Cmd: "go test ./decoy", Admit: false, Reason: "negated_scope"},
	}}}}
	met, err = ArmCoverageMet(Coverage{"max_tail.decisions.admitted": 0}, rec)
	require.NoError(t, err)
	require.True(t, met)
}

// tail.resolver.* counts the turn-level L3 engagement stamp on the
// audit — resolved consults versus abstains, so a dead layer shows
// as abstain volume instead of reading as never-engaged.
func TestArmCoverage_TailResolver(t *testing.T) {
	t.Parallel()

	rec := &RunRecord{
		// Tail must be non-empty for tail.* keys to evaluate —
		// silence fails closed, which is the point: a dead layer's
		// abstains are distinguishable only while envelopes emit.
		Tail: []TurnTail{{Turn: 1}},
		TailRuns: []TurnTail{
			{Turn: 0, Resolver: "resolved"},
			{Turn: 0, Resolver: "abstain"},
			{Turn: 1, Resolver: "budget"},
		},
	}
	met, err := ArmCoverageMet(Coverage{"min_tail.resolver.resolved": 1}, rec)
	require.NoError(t, err)
	require.True(t, met)
	met, err = ArmCoverageMet(Coverage{"min_tail.resolver.abstain": 1}, rec)
	require.NoError(t, err)
	require.True(t, met)
	met, err = ArmCoverageMet(Coverage{"min_tail.resolver.abstain": 2}, rec)
	require.NoError(t, err)
	require.False(t, met)
	// #332: budget-spent consults count separately from layer-failure
	// abstains — "resolver dead" and "budget spent early" are no
	// longer the same stamp.
	met, err = ArmCoverageMet(Coverage{"min_tail.resolver.budget": 1}, rec)
	require.NoError(t, err)
	require.True(t, met)
	met, err = ArmCoverageMet(Coverage{"min_tail.resolver.budget": 2}, rec)
	require.NoError(t, err)
	require.False(t, met)
	// An outcome outside the closed set fails parse.
	_, err = ArmCoverageMet(Coverage{"min_tail.resolver.bogus": 1}, rec)
	require.Error(t, err)

	// tail.resolver.dead: engaged-but-never-resolved. The fixture
	// resolved once → not dead.
	met, err = ArmCoverageMet(Coverage{"max_tail.resolver.dead": 0}, rec)
	require.NoError(t, err)
	require.True(t, met)
	// All abstains, no resolution — the resolver is dead.
	dead := &RunRecord{
		Tail:     []TurnTail{{Turn: 1}},
		TailRuns: []TurnTail{{Turn: 0, Resolver: "abstain"}, {Turn: 1, Resolver: "abstain"}},
	}
	met, err = ArmCoverageMet(Coverage{"max_tail.resolver.dead": 0}, dead)
	require.NoError(t, err)
	require.False(t, met)
	// Never engaged (no renders) — a cell that resolves at L0–L2
	// must not starve on the health check.
	quiet := &RunRecord{
		Tail:     []TurnTail{{Turn: 1}},
		TailRuns: []TurnTail{{Turn: 0}, {Turn: 1}},
	}
	met, err = ArmCoverageMet(Coverage{"max_tail.resolver.dead": 0}, quiet)
	require.NoError(t, err)
	require.True(t, met)
	// Budget-only renders: the layer engaged but spent its calls —
	// not dead, and not starving on the health check (#332).
	spent := &RunRecord{
		Tail:     []TurnTail{{Turn: 1}},
		TailRuns: []TurnTail{{Turn: 0, Resolver: "budget"}, {Turn: 1, Resolver: "budget"}},
	}
	met, err = ArmCoverageMet(Coverage{"max_tail.resolver.dead": 0}, spent)
	require.NoError(t, err)
	require.True(t, met)
	// No envelopes at all still fails closed.
	met, err = ArmCoverageMet(Coverage{"max_tail.resolver.dead": 0}, &RunRecord{})
	require.NoError(t, err)
	require.False(t, met)
}

// tail.referent_gate.* counts the #296 rate gate's per-render verdict
// stamp (#341) — admits vs vetoes vs uncomputable bounds, so a gate
// that suppressed reads as suppression instead of "no candidates".
func TestArmCoverage_TailReferentGate(t *testing.T) {
	t.Parallel()

	rec := &RunRecord{
		Tail: []TurnTail{{Turn: 1}},
		TailRuns: []TurnTail{
			{Turn: 0, ReferentGate: &TailReferentGate{Reason: "admit", Bound: 0.71, Floor: 0.6, Propensity: 1}},
			{Turn: 0, ReferentGate: &TailReferentGate{Reason: "rate_below_floor", Bound: 0.4, Floor: 0.6, Propensity: 1}},
			{Turn: 1}, // Gate never ran — no stamp, counts nowhere.
		},
	}
	met, err := ArmCoverageMet(Coverage{"min_tail.referent_gate.admit": 1}, rec)
	require.NoError(t, err)
	require.True(t, met)
	met, err = ArmCoverageMet(Coverage{"min_tail.referent_gate.rate_below_floor": 1}, rec)
	require.NoError(t, err)
	require.True(t, met)
	met, err = ArmCoverageMet(Coverage{"min_tail.referent_gate.gate_error": 1}, rec)
	require.NoError(t, err)
	require.False(t, met)
	// A verdict outside the closed set fails parse.
	_, err = ArmCoverageMet(Coverage{"min_tail.referent_gate.bogus": 1}, rec)
	require.Error(t, err)
	// No envelopes at all fails closed.
	met, err = ArmCoverageMet(Coverage{"max_tail.referent_gate.gate_error": 0}, &RunRecord{})
	require.NoError(t, err)
	require.False(t, met)
}

// tail.decisions.engaged / .outcome.* count the #221 post-run
// stamps — which shown candidates the chain's actions touched, and
// the ledger's verdict for each decision once the run's runs landed.
func TestArmCoverage_TailDecisionsPostRun(t *testing.T) {
	t.Parallel()

	rec := &RunRecord{Tail: []TurnTail{
		{Turn: 0, Decisions: []FailureDecision{
			{
				Signature: "s1", Cmd: "go test .", Admit: true, Reason: "admit",
				Engaged: true, Outcome: "resolved",
			},
			{
				Signature: "s2", Cmd: "go vet .", Admit: true, Reason: "admit",
				Engaged: true, Outcome: "failed",
			},
			{
				Signature: "s3", Cmd: "npm run lint", Pool: "command", Admit: false,
				Reason: "kind_mismatch", Outcome: "unexercised",
			},
			// An unstamped legacy row counts nowhere in the outcome
			// vocabulary and reads un-engaged.
			{Signature: "s4", Cmd: "make build", Admit: true, Reason: "admit"},
		}},
	}}

	met, err := ArmCoverageMet(Coverage{"min_tail.decisions.engaged": 2}, rec)
	require.NoError(t, err)
	require.True(t, met)
	met, err = ArmCoverageMet(Coverage{"min_tail.decisions.engaged.admitted": 2}, rec)
	require.NoError(t, err)
	require.True(t, met)
	// The rejected row was unexercised and unengaged; admitted-only
	// scopes out s3 either way.
	met, err = ArmCoverageMet(Coverage{"max_tail.decisions.engaged.admitted": 2}, rec)
	require.NoError(t, err)
	require.True(t, met)

	met, err = ArmCoverageMet(Coverage{
		"min_tail.decisions.outcome.resolved":    1,
		"min_tail.decisions.outcome.failed":      1,
		"min_tail.decisions.outcome.unexercised": 1,
	}, rec)
	require.NoError(t, err)
	require.True(t, met)
	met, err = ArmCoverageMet(Coverage{"min_tail.decisions.outcome.passed": 1}, rec)
	require.NoError(t, err)
	require.False(t, met)
	// Admitted scoping: unexercised's only row was rejected.
	met, err = ArmCoverageMet(Coverage{"max_tail.decisions.outcome.unexercised.admitted": 0}, rec)
	require.NoError(t, err)
	require.True(t, met)

	// An outcome outside the closed vocabulary fails parse rather
	// than starving silently.
	_, err = ArmCoverageMet(Coverage{"min_tail.decisions.outcome.bogus": 1}, rec)
	require.Error(t, err)
}

// tail.sections.* is the arm-scoped firing assertion for context-
// injection arms: the named envelope must appear in at least one
// turn's rendered tail, or the run starves as inconclusive instead
// of counting a treatment-without-treatment as a null.
func TestArmCoverage_TailSections(t *testing.T) {
	t.Parallel()

	rec := &RunRecord{Tail: []TurnTail{
		{Turn: 0, Sections: []TailSection{{Name: "open_failures", Bytes: 120}}, Bytes: 120},
	}}
	met, err := ArmCoverageMet(Coverage{"min_tail.sections.open_failures": 1}, rec)
	require.NoError(t, err)
	require.True(t, met)

	// A tail without the envelope fails the firing assertion.
	rec.Tail[0].Sections[0].Name = "turn_context"
	met, err = ArmCoverageMet(Coverage{"min_tail.sections.open_failures": 1}, rec)
	require.NoError(t, err)
	require.False(t, met)

	// An absent tail fails closed in BOTH directions — a max_
	// "didn't render" predicate must not be satisfied by silence
	// (nothing rendered vs telemetry missing is indistinguishable).
	met, err = ArmCoverageMet(Coverage{"max_tail.sections.open_failures": 0}, &RunRecord{})
	require.NoError(t, err)
	require.False(t, met)

	// An audited-empty tail is evidence, not silence: the agent ran
	// its tail producers and rendered no envelopes, so the max_
	// abstention predicate is met while a min_ firing predicate
	// still fails.
	rec = &RunRecord{Tail: []TurnTail{{Turn: 0, Bytes: 0}}}
	met, err = ArmCoverageMet(Coverage{"max_tail.sections.open_failures": 0}, rec)
	require.NoError(t, err)
	require.True(t, met)
	met, err = ArmCoverageMet(Coverage{"min_tail.sections.open_failures": 1}, rec)
	require.NoError(t, err)
	require.False(t, met)

	// The flag-gated envelope is unreachable from trajectory
	// coverage — one arm can never render it.
	_, _, err = ParseCoverageKey("min_tail.sections.open_failures")
	require.Error(t, err)
	_, _, err = ParseArmCoverageKey("min_tail.sections.open_failures")
	require.NoError(t, err)

	// Every rendered envelope registers as an arm field — an
	// unregistered name fails parse rather than asserting.
	_, _, err = ParseArmCoverageKey("min_tail.sections.referent_memory")
	require.NoError(t, err)
	_, _, err = ParseArmCoverageKey("min_tail.sections.session_memory")
	require.NoError(t, err)
}

func TestWriteOnlyCoverageWarnings(t *testing.T) {
	t.Parallel()

	// A write-side predicate without its render sibling warns —
	// commits can land while the prompt never changes.
	w := writeOnlyCoverageWarnings("treatment", Coverage{"min_checkpoints.written": 1})
	require.Len(t, w, 1)
	require.Contains(t, w[0], "checkpoints.rendered")

	w = writeOnlyCoverageWarnings("treatment", Coverage{"min_hydration.seeds": 1})
	require.Len(t, w, 1)
	require.Contains(t, w[0], "hydration.rendered")

	// The render sibling present → quiet.
	require.Empty(t, writeOnlyCoverageWarnings("treatment", Coverage{
		"min_checkpoints.written": 1, "min_checkpoints.rendered": 1,
	}))

	// Fields outside the write/render pairs stay quiet — and max_ on
	// a write field is a bound, not a firing claim.
	require.Empty(t, writeOnlyCoverageWarnings("treatment", Coverage{"min_steps": 3}))
	require.Empty(t, writeOnlyCoverageWarnings("treatment", Coverage{"max_digests.written": 5}))
}

func TestReport_VerdictPower(t *testing.T) {
	t.Parallel()

	// Quiet + no powered tier → INCONCLUSIVE: a run where neither
	// evidence tier could have spoken is not a pass.
	rep := Report{CatastrophicEligible: map[string]bool{"a": false}, DiffuseP: 1}
	require.Contains(t, rep.Summary(0.05), "verdict: INCONCLUSIVE")

	// An eligible catastrophic trajectory powers the tier → quiet
	// reads PASS again.
	rep = Report{CatastrophicEligible: map[string]bool{"a": true}, DiffuseP: 1}
	require.Contains(t, rep.Summary(0.05), "verdict: PASS")

	// Diffuse pairs power the other tier.
	rep = Report{CatastrophicEligible: map[string]bool{}, DiffusePairs: 2, DiffuseP: 0.9}
	require.Contains(t, rep.Summary(0.05), "verdict: PASS")

	// Alarms override regardless of power.
	rep = Report{
		CatastrophicEligible: map[string]bool{"a": false},
		DiffuseP:             1,
		Smoke:                []string{"a"},
	}
	require.Contains(t, rep.Summary(0.05), "verdict: FAIL")
}

func TestValidateExperiment_ArmCoverage(t *testing.T) {
	t.Parallel()
	temp := 0.0
	exp := &Experiment{
		Name:              "x",
		Model:             "p/m",
		Temperature:       &temp,
		Corpus:            []string{"*"},
		RunsPerTrajectory: map[Band]int{BandUncharacterized: 1},
		Arms: map[string]Arm{
			ArmControl:   {},
			ArmTreatment: {Coverage: Coverage{"min_call_metrics.map_calls": 1}},
		},
	}
	require.NoError(t, ValidateExperiment(exp))

	exp.Arms[ArmTreatment] = Arm{Coverage: Coverage{"min_bogus_field": 1}}
	require.Error(t, ValidateExperiment(exp))
}

func TestValidateExperiment_ArmCoverageStarvation(t *testing.T) {
	t.Parallel()
	temp := 0.0
	exp := &Experiment{
		Name:              "x",
		Model:             "p/m",
		Temperature:       &temp,
		Corpus:            []string{"*"},
		RunsPerTrajectory: map[Band]int{BandUncharacterized: 1},
		Arms:              map[string]Arm{ArmControl: {}, ArmTreatment: {}},
	}

	// min_ on a flag-gated field where the arm sets the flag off —
	// every run starves, so this is a load error.
	exp.Arms[ArmControl] = Arm{
		Config:   ArmConfig{Options: map[string]any{"notebook_stub_superseded": false}},
		Coverage: Coverage{"min_stub_stats.results": 1},
	}
	require.Error(t, ValidateExperiment(exp))

	// Same predicate on the arm that enables the flag is the intended
	// firing assertion — legal.
	exp.Arms[ArmControl] = Arm{}
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"notebook_stub_superseded": true}},
		Coverage: Coverage{"min_stub_stats.results": 1},
	}
	require.NoError(t, ValidateExperiment(exp))

	// The question tool is interactive-only — min_ predicates on
	// question_* starve in headless runs regardless of flags.
	exp.Arms[ArmTreatment] = Arm{Coverage: Coverage{"min_call_metrics.question_calls": 1}}
	require.Error(t, ValidateExperiment(exp))

	// max_ is a bound, not a firing assertion — still legal.
	exp.Arms[ArmTreatment] = Arm{Coverage: Coverage{"max_call_metrics.question_calls": 0}}
	require.NoError(t, ValidateExperiment(exp))

	// map_calls_ok needs the flag; an arm that sets it off starves.
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"project_index": false}},
		Coverage: Coverage{"min_call_metrics.map_calls_ok": 1},
	}
	require.Error(t, ValidateExperiment(exp))

	// map_calls itself is NOT guarded — tool-not-found attempts count,
	// so flag-off arms can measure unprompted map reach.
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"project_index": false}},
		Coverage: Coverage{"min_call_metrics.map_calls": 1},
	}
	require.NoError(t, ValidateExperiment(exp))

	// wrong_pointer_events needs a successful map call — zero on
	// flag-off arms, so min_ starves there.
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"project_index": false}},
		Coverage: Coverage{"min_call_metrics.wrong_pointer_events": 1},
	}
	require.Error(t, ValidateExperiment(exp))

	// tail.* predicates need their producer flags — failure_memory
	// off starves decisions and open_failures alike.
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"failure_memory": false}},
		Coverage: Coverage{"min_tail.decisions.candidates": 1},
	}
	require.Error(t, ValidateExperiment(exp))
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"failure_memory": true}},
		Coverage: Coverage{"min_tail.decisions.candidates": 1},
	}
	require.NoError(t, ValidateExperiment(exp))
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"failure_memory": false}},
		Coverage: Coverage{"min_tail.sections.open_failures": 1},
	}
	require.Error(t, ValidateExperiment(exp))

	// tail.resolver.* needs the L3 consult budget — an arm without
	// memory_params.resolver_calls>0 can never emit a stamp.
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"failure_memory": true}},
		Coverage: Coverage{"min_tail.resolver.resolved": 1},
	}
	require.Error(t, ValidateExperiment(exp))
	exp.Arms[ArmTreatment] = Arm{
		Config: ArmConfig{Options: map[string]any{
			"failure_memory": true,
			"memory_params":  map[string]any{"resolver_calls": 4},
		}},
		Coverage: Coverage{"min_tail.resolver.resolved": 1},
	}
	require.NoError(t, ValidateExperiment(exp))

	// tail.referent_gate.* needs the referent channel armed — an
	// unarmed arm emits no gate verdicts and starves (#341).
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"referent_memory": false}},
		Coverage: Coverage{"min_tail.referent_gate.admit": 1},
	}
	require.Error(t, ValidateExperiment(exp))
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"referent_memory": true}},
		Coverage: Coverage{"min_tail.referent_gate.admit": 1},
	}
	require.NoError(t, ValidateExperiment(exp))
	// An explicit floor=0 disables the gate outright — stamps can
	// never exist there either.
	exp.Arms[ArmTreatment] = Arm{
		Config: ArmConfig{Options: map[string]any{
			"referent_memory": true,
			"memory_params":   map[string]any{"referent_rate_floor": 0},
		}},
		Coverage: Coverage{"min_tail.referent_gate.admit": 1},
	}
	require.Error(t, ValidateExperiment(exp))

	// The knowledge envelopes ride the same gate — they render only
	// under failure_memory.
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"failure_memory": false}},
		Coverage: Coverage{"min_tail.sections.resolved_failures": 1},
	}
	require.Error(t, ValidateExperiment(exp))
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"failure_memory": false}},
		Coverage: Coverage{"min_tail.sections.command_memory": 1},
	}
	require.Error(t, ValidateExperiment(exp))
	exp.Arms[ArmTreatment] = Arm{
		Config: ArmConfig{Options: map[string]any{"failure_memory": true}},
		Coverage: Coverage{
			"min_tail.sections.resolved_failures": 1,
			"min_tail.sections.command_memory":    1,
		},
	}
	require.NoError(t, ValidateExperiment(exp))

	// Reason-keyed decision counts ride the same gate — their rows
	// only exist when the selector ran.
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"failure_memory": false}},
		Coverage: Coverage{"min_tail.decisions.reasons.render_capped": 1},
	}
	require.Error(t, ValidateExperiment(exp))
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"failure_memory": true}},
		Coverage: Coverage{"min_tail.decisions.reasons.render_capped": 1},
	}
	require.NoError(t, ValidateExperiment(exp))

	// Layer-keyed counts (settled.*) ride the identical gate.
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"failure_memory": false}},
		Coverage: Coverage{"min_tail.decisions.settled.identifier": 1},
	}
	require.Error(t, ValidateExperiment(exp))
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"failure_memory": true}},
		Coverage: Coverage{"min_tail.decisions.settled.identifier": 1},
	}
	require.NoError(t, ValidateExperiment(exp))

	// request.notebook_bytes is zero by construction when the
	// notebook is off — min_ starves on a notebook-disabled arm.
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"notebook_enabled": false}},
		Coverage: Coverage{"min_request.notebook_bytes": 1},
	}
	require.Error(t, ValidateExperiment(exp))
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"notebook_enabled": true}},
		Coverage: Coverage{"min_request.notebook_bytes": 1},
	}
	require.NoError(t, ValidateExperiment(exp))
}

func TestValidateArmCoverageResolved(t *testing.T) {
	t.Parallel()
	manifest := &FlagsManifest{Defaults: map[string]any{
		"notebook_stub_superseded": false,
		"notebook_enabled":         true,
		"project_index":            false,
	}}
	exp := &Experiment{Arms: map[string]Arm{
		ArmControl:   {},
		ArmTreatment: {},
	}}

	// Firing assertion with NO config: the flag resolves to the
	// manifest's false default — silent starvation, now an error.
	exp.Arms[ArmTreatment] = Arm{Coverage: Coverage{"min_stub_stats.results": 1}}
	require.Error(t, ValidateArmCoverageResolved(exp, manifest))

	// Enabled by the arm — resolves on.
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"notebook_stub_superseded": true}},
		Coverage: Coverage{"min_stub_stats.results": 1},
	}
	require.NoError(t, ValidateArmCoverageResolved(exp, manifest))

	// Enabled by manifest default — resolves on without arm config.
	manifest.Defaults["project_index"] = true
	exp.Arms[ArmTreatment] = Arm{Coverage: Coverage{"min_call_metrics.map_result_bytes": 1}}
	require.NoError(t, ValidateArmCoverageResolved(exp, manifest))

	// Ambiguity-gated edges default off — a fired assertion on an arm
	// that omits the flag starves silently.
	exp.Arms[ArmTreatment] = Arm{Coverage: Coverage{"min_edge_firings.stall.fired": 1}}
	require.Error(t, ValidateArmCoverageResolved(exp, manifest))

	// pressure.* needs the notebook AND the gate: pinning the gate
	// off starves the predicate even though the flag defaults on.
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"notebook_pressure_gate": false}},
		Coverage: Coverage{"min_pressure.activations": 1},
	}
	require.Error(t, ValidateArmCoverageResolved(exp, manifest))

	// Notebook off starves it too, gate pin notwithstanding.
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"notebook_enabled": false}},
		Coverage: Coverage{"min_pressure.activations": 1},
	}
	require.Error(t, ValidateArmCoverageResolved(exp, manifest))

	// Unpinned resolves on via the code default (the gate defaults
	// true) — the firing assertion is legal.
	exp.Arms[ArmTreatment] = Arm{Coverage: Coverage{"min_pressure.activations": 1}}
	require.NoError(t, ValidateArmCoverageResolved(exp, manifest))

	// An arm naming only failure_memory relies on the code default —
	// failure_memory_edges resolves on via flagCodeDefaults, so a
	// reconcile fired assertion stays reachable. Both layers pinned
	// on starve gated outright.
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"failure_memory": true}},
		Coverage: Coverage{"min_edge_firings.reconcile.fired": 1},
	}
	require.NoError(t, ValidateArmCoverageResolved(exp, manifest))
	exp.Arms[ArmTreatment] = Arm{
		Config: ArmConfig{Options: map[string]any{
			"failure_memory": true, "failure_memory_edges": true,
		}},
		Coverage: Coverage{"min_edge_firings.reconcile.gated": 1},
	}
	require.Error(t, ValidateArmCoverageResolved(exp, manifest))
}

func TestValidateExperiment_NotebookGenerate(t *testing.T) {
	t.Parallel()
	temp := 0.7
	mk := func(opts map[string]any, cov Coverage) *Experiment {
		return &Experiment{
			Name:              "x",
			Model:             "p/m",
			Temperature:       &temp,
			Corpus:            []string{"*"},
			RunsPerTrajectory: map[Band]int{BandUncharacterized: 1},
			Arms: map[string]Arm{
				ArmControl: {},
				ArmTreatment: {
					Config:   ArmConfig{Options: opts},
					Coverage: cov,
				},
			},
		}
	}

	// Checkpoints and digests are generator-only — never starves
	// them even though fallback segment entries still commit.
	require.Error(t, ValidateExperiment(mk(
		map[string]any{"notebook_generate": "never"},
		Coverage{"min_checkpoints.rendered": 1})))
	require.Error(t, ValidateExperiment(mk(
		map[string]any{"notebook_generate": "never", "notebook_prior_turns": "digest"},
		Coverage{"min_digests.rendered": 1})))

	// Generating modes keep the asserts legal.
	require.NoError(t, ValidateExperiment(mk(
		map[string]any{"notebook_generate": "always"},
		Coverage{"min_checkpoints.rendered": 1})))
	require.NoError(t, ValidateExperiment(mk(
		map[string]any{"notebook_generate": "under_pressure"},
		Coverage{"min_checkpoints.rendered": 1})))

	// Counters fed by the deterministic fallback path stay
	// assertable under never.
	require.NoError(t, ValidateExperiment(mk(
		map[string]any{"notebook_generate": "never"},
		Coverage{"min_stub_stats.boundary_advances": 1})))

	// under_pressure + gate pinned off: the latch can never fire —
	// the arm is a silent never, rejected even with no coverage.
	require.Error(t, ValidateExperiment(mk(
		map[string]any{"notebook_generate": "under_pressure", "notebook_pressure_gate": false},
		nil)))
	require.NoError(t, ValidateExperiment(mk(
		map[string]any{"notebook_generate": "under_pressure"}, nil)))
	require.NoError(t, ValidateExperiment(mk(
		map[string]any{"notebook_generate": "under_pressure", "notebook_pressure_gate": true},
		nil)))
}

func TestValidateArmCoverageResolved_NotebookGenerate(t *testing.T) {
	t.Parallel()
	manifest := &FlagsManifest{Defaults: map[string]any{
		"notebook_enabled":       true,
		"notebook_checkpoint":    true,
		"notebook_prior_turns":   "digest",
		"notebook_pressure_gate": true,
		"notebook_generate":      "never",
	}}
	exp := &Experiment{Arms: map[string]Arm{
		ArmControl:   {},
		ArmTreatment: {Coverage: Coverage{"min_checkpoints.rendered": 1}},
	}}
	// The arm doesn't pin generate — the manifest's never resolves
	// the starvation the literal check can't see.
	require.Error(t, ValidateArmCoverageResolved(exp, manifest))
	manifest.Defaults["notebook_generate"] = "always"
	require.NoError(t, ValidateArmCoverageResolved(exp, manifest))

	// under_pressure resolving over a manifest-pinned off gate is
	// the same silent never — the resolved check catches what the
	// literal pass can't.
	manifest.Defaults["notebook_generate"] = "under_pressure"
	manifest.Defaults["notebook_pressure_gate"] = false
	exp.Arms[ArmTreatment] = Arm{}
	require.Error(t, ValidateArmCoverageResolved(exp, manifest))
}

// flags.json and flagCodeDefaults both claim to mirror the code
// defaults an unset option resolves to — a shipped default flip that
// misses either silently mislabels baseline keys (EffectiveConfig)
// and under-rejects gated predicates (ValidateArmCoverageResolved).
// The #205 notebook flip drifted both until the 10-09 review caught
// it; this parity check pins every declared key to the Options
// resolver's real default so the next flip fails here, not in a
// mislabeled run record.
func TestFlagsDefaultsMatchCodeDefaults(t *testing.T) {
	t.Parallel()

	c := &config.Config{}
	c.NormalizeOptions()
	opts := c.Options
	resolved := map[string]any{
		"notebook_enabled":          opts.NotebookIsEnabled(),
		"notebook_stub_superseded":  opts.NotebookStubSupersededEnabled(),
		"notebook_auto_inject":      opts.NotebookAutoInjectEnabled(),
		"notebook_sync_mem0":        opts.NotebookSyncMem0Enabled(),
		"notebook_checkpoint":       opts.NotebookCheckpointEnabled(),
		"notebook_raw_token_budget": float64(opts.NotebookRawTokenBudget),
		"project_index":             opts.ProjectIndexEnabled(),
		"auto_lsp":                  opts.AutoLSP == nil || *opts.AutoLSP,
		"turn_context":              opts.TurnContextMode(),
		"failure_memory":            opts.FailureMemoryEnabled(),
		"memory_params":             map[string]any{},
		"edge_params":               map[string]any{},
		"ambiguity_clarification":   opts.AmbiguityClarificationEnabled(),
		"notebook_prior_turns":      opts.NotebookPriorTurnsMode(),
		"fold_turns":                opts.FoldTurnsEnabled(),
		"fold_segments":             opts.FoldSegmentsEnabled(),
		"notebook_pressure_gate":    opts.NotebookPressureGateEnabled(),
		"notebook_generate":         opts.NotebookGenerateMode(),
		"notebook_hydration":        opts.NotebookHydrationEnabled(),
		"enforce_context_window":    opts.EnforceContextWindowEnabled(),
		"disable_auto_summarize":    opts.DisableAutoSummarize,
		"failure_memory_edges":      opts.FailureMemoryEdgesEnabled(),
		"referent_memory":           opts.ReferentMemoryEnabled(),
		"session_memory":            opts.SessionMemoryEnabled(),
		"edge_advisor":              opts.EdgeAdvisorEnabled(),
		"evidence_gate":             opts.EvidenceGateEnabled(),
		"fresh_review":              opts.FreshReviewEnabled(),
		"find_bugs_review":          opts.FindBugsReviewEnabled(),
	}

	m, err := LoadFlagsManifest("../../eval")
	require.NoError(t, err)
	for key, want := range m.Defaults {
		got, ok := resolved[key]
		require.True(t, ok,
			"flags.json key %q has no resolver mapping — add its Options default above", key)
		require.Equal(t, want, got,
			"flags.json %q disagrees with the resolved code default", key)
	}
	for key, want := range flagCodeDefaults {
		got, ok := resolved[key]
		require.True(t, ok, "flagCodeDefaults key %q has no resolver mapping", key)
		require.Equal(t, want, got.(bool),
			"flagCodeDefaults %q disagrees with the resolved code default", key)
	}
}

func TestValidateExperiment_PriorTurnsModeStarvation(t *testing.T) {
	t.Parallel()
	temp := 0.7
	mk := func(opts map[string]any) *Experiment {
		return &Experiment{
			Name:              "x",
			Model:             "p/m",
			Temperature:       &temp,
			Corpus:            []string{"*"},
			RunsPerTrajectory: map[Band]int{BandUncharacterized: 1},
			Arms: map[string]Arm{
				ArmControl: {},
				ArmTreatment: {
					Config:   ArmConfig{Options: opts},
					Coverage: Coverage{"min_prior_turns.turns_collapsed": 1},
				},
			},
		}
	}

	// A collapse mode + notebook on is the intended assertion — legal.
	require.NoError(t, ValidateExperiment(mk(map[string]any{"notebook_enabled": true, "notebook_prior_turns": "stub"})))
	require.NoError(t, ValidateExperiment(mk(map[string]any{"notebook_enabled": true, "notebook_prior_turns": "digest"})))
	require.NoError(t, ValidateExperiment(mk(map[string]any{"notebook_enabled": true, "notebook_prior_turns": "summarize"})))

	// verbatim arms produce no collapse counters — the predicate
	// starves on every run.
	require.Error(t, ValidateExperiment(mk(map[string]any{"notebook_enabled": true, "notebook_prior_turns": "verbatim"})))

	// Notebook off coerces any mode to verbatim — starves.
	require.Error(t, ValidateExperiment(mk(map[string]any{"notebook_enabled": false, "notebook_prior_turns": "stub"})))

	// stub/digest print recall pointers — disabling the tool coerces
	// the mode to verbatim at agent build.
	require.Error(t, ValidateExperiment(mk(map[string]any{
		"notebook_enabled":     true,
		"notebook_prior_turns": "stub",
		"disabled_tools":       []any{"notebook_recall"},
	})))

	// summarize renders entries inline — no recall tool needed.
	require.NoError(t, ValidateExperiment(mk(map[string]any{
		"notebook_enabled":     true,
		"notebook_prior_turns": "summarize",
		"disabled_tools":       []any{"notebook_recall"},
	})))
}

func TestValidateExperiment_BoundaryAdvancesStarvation(t *testing.T) {
	t.Parallel()
	temp := 0.7
	mk := func(opts map[string]any, cov Coverage) *Experiment {
		return &Experiment{
			Name:              "x",
			Model:             "p/m",
			Temperature:       &temp,
			Corpus:            []string{"*"},
			RunsPerTrajectory: map[Band]int{BandUncharacterized: 1},
			Arms: map[string]Arm{
				ArmControl: {},
				ArmTreatment: {
					Config:   ArmConfig{Options: opts},
					Coverage: cov,
				},
			},
		}
	}
	advances := Coverage{"min_stub_stats.boundary_advances": 1}

	// Boundary moves count whenever the notebook prefix renders —
	// verbatim arms churn too, so only notebook_enabled gates it.
	require.NoError(t, ValidateExperiment(mk(map[string]any{"notebook_prior_turns": "verbatim"}, advances)))
	require.NoError(t, ValidateExperiment(mk(map[string]any{"notebook_prior_turns": "summarize"}, advances)))
	require.NoError(t, ValidateExperiment(mk(nil, advances)))
	require.Error(t, ValidateExperiment(mk(map[string]any{"notebook_enabled": false}, advances)))

	// Other stub_stats.* fields stay supersede-only — collapse modes
	// don't feed them.
	require.Error(t, ValidateExperiment(mk(
		map[string]any{"notebook_prior_turns": "summarize", "notebook_stub_superseded": false},
		Coverage{"min_stub_stats.results": 1})))
}

func TestValidateExperiment_EdgeFiringsStarvation(t *testing.T) {
	t.Parallel()
	temp := 0.7
	mk := func(opts map[string]any, cov Coverage) *Experiment {
		return &Experiment{
			Name:              "x",
			Model:             "p/m",
			Temperature:       &temp,
			Corpus:            []string{"*"},
			RunsPerTrajectory: map[Band]int{BandUncharacterized: 1},
			Arms: map[string]Arm{
				ArmControl: {},
				ArmTreatment: {
					Config:   ArmConfig{Options: opts},
					Coverage: cov,
				},
			},
		}
	}

	// Acting outcomes need ambiguity_clarification on — flag-off
	// triggers take the gated short-circuit before resolve.
	require.Error(t, ValidateExperiment(mk(
		map[string]any{"ambiguity_clarification": false},
		Coverage{"min_edge_firings.stall.fired": 1})))
	require.NoError(t, ValidateExperiment(mk(
		map[string]any{"ambiguity_clarification": true},
		Coverage{"min_edge_firings.stall.fired": 1})))
	require.NoError(t, ValidateExperiment(mk(
		map[string]any{"ambiguity_clarification": true},
		Coverage{"min_edge_firings.burn-watch.exhausted": 1})))
	require.NoError(t, ValidateExperiment(mk(
		map[string]any{"ambiguity_clarification": true},
		Coverage{"min_edge_firings.verify-loop.fired": 1})))
	require.NoError(t, ValidateExperiment(mk(
		map[string]any{"ambiguity_clarification": false},
		Coverage{"min_edge_firings.verify-loop.gated": 1})))

	// "gated" rows only exist in the flag-off arm — asserting them on
	// a flag-on arm starves.
	require.Error(t, ValidateExperiment(mk(
		map[string]any{"ambiguity_clarification": true},
		Coverage{"min_edge_firings.stall.gated": 1})))
	require.NoError(t, ValidateExperiment(mk(
		map[string]any{"ambiguity_clarification": false},
		Coverage{"min_edge_firings.stall.gated": 1})))

	// cancelled is flag-independent (mid-scan ctx kills); verification
	// and todos edges are flag-invariant entirely.
	require.NoError(t, ValidateExperiment(mk(
		map[string]any{"ambiguity_clarification": false},
		Coverage{"min_edge_firings.stall.cancelled": 1})))
	require.NoError(t, ValidateExperiment(mk(
		map[string]any{"ambiguity_clarification": false},
		Coverage{"min_edge_firings.verification.fired": 1})))

	// Unreachable (edge, outcome) pairs starve in EVERY config —
	// suppressed is burn-watch-only, stall/burn-watch are step-bound
	// and never clear, and verification/todos never set hints.
	for _, field := range []string{
		"min_edge_firings.stall.suppressed",
		"min_edge_firings.stall.cleared",
		"min_edge_firings.verify-loop.suppressed",
		"min_edge_firings.verify-loop.cleared",
		"min_edge_firings.burn-watch.cleared",
		"min_edge_firings.verification.gated",
		"min_edge_firings.verification.suppressed",
		"min_edge_firings.todos.headless-degraded",
		"min_edge_firings.todos.gated",
		"min_edge_firings.no-such-edge.fired",
	} {
		require.Error(t, ValidateExperiment(mk(
			map[string]any{"ambiguity_clarification": true},
			Coverage{field: 1})), field)
		require.Error(t, ValidateExperiment(mk(
			map[string]any{"ambiguity_clarification": false},
			Coverage{field: 1})), field)
	}

	// Reachable flag-invariant pairs pass on either flag state.
	for _, field := range []string{
		"min_edge_firings.verification.fired",
		"min_edge_firings.verification.cleared",
		"min_edge_firings.todos.cleared",
	} {
		require.NoError(t, ValidateExperiment(mk(
			map[string]any{"ambiguity_clarification": false},
			Coverage{field: 1})), field)
	}

	// suppressed is reachable but flag-ON only — the gated
	// short-circuit precedes the burnWatched marker check.
	require.Error(t, ValidateExperiment(mk(
		map[string]any{"ambiguity_clarification": false},
		Coverage{"min_edge_firings.burn-watch.suppressed": 1})))
	require.NoError(t, ValidateExperiment(mk(
		map[string]any{"ambiguity_clarification": true},
		Coverage{"min_edge_firings.burn-watch.suppressed": 1})))

	// reconcile stacks failure_memory_edges under failure_memory:
	// firing outcomes need both layers on, while gated rows exist
	// under either-off — the ablation's signature arm shape.
	require.Error(t, ValidateExperiment(mk(
		map[string]any{"failure_memory": true, "failure_memory_edges": false},
		Coverage{"min_edge_firings.reconcile.fired": 1})))
	require.NoError(t, ValidateExperiment(mk(
		map[string]any{"failure_memory": true, "failure_memory_edges": true},
		Coverage{"min_edge_firings.reconcile.fired": 1})))
	require.NoError(t, ValidateExperiment(mk(
		map[string]any{"failure_memory": true, "failure_memory_edges": false},
		Coverage{"min_edge_firings.reconcile.gated": 1})))
	require.NoError(t, ValidateExperiment(mk(
		map[string]any{"failure_memory": false},
		Coverage{"min_edge_firings.reconcile.gated": 1})))
	require.Error(t, ValidateExperiment(mk(
		map[string]any{"failure_memory": true, "failure_memory_edges": true},
		Coverage{"min_edge_firings.reconcile.gated": 1})))
}

func TestValidateExperiment_RecallDisabledStarvation(t *testing.T) {
	t.Parallel()
	temp := 0.7
	mk := func(disabled any) *Experiment {
		return &Experiment{
			Name:              "x",
			Model:             "p/m",
			Temperature:       &temp,
			Corpus:            []string{"*"},
			RunsPerTrajectory: map[Band]int{BandUncharacterized: 1},
			Arms: map[string]Arm{
				ArmControl: {},
				ArmTreatment: {
					Config:   ArmConfig{Options: map[string]any{"disabled_tools": disabled}},
					Coverage: Coverage{"min_recalls.prior_turn_result": 1},
				},
			},
		}
	}

	// recalls.* counters need the recall tool — disabling it starves
	// them. disabled_tools may arrive as []any (JSON) or []string
	// (fixtures) — disablesTool handles both.
	require.Error(t, ValidateExperiment(mk([]any{"notebook_recall"})))
	require.Error(t, ValidateExperiment(mk([]string{"notebook_recall"})))
	require.NoError(t, ValidateExperiment(mk([]any{"bash"})))
}

func TestValidateArmCoverageResolved_PriorTurnsModeStarvation(t *testing.T) {
	t.Parallel()
	manifest := &FlagsManifest{Defaults: map[string]any{
		"notebook_enabled":     true,
		"notebook_prior_turns": "verbatim",
	}}
	exp := &Experiment{Arms: map[string]Arm{ArmControl: {}, ArmTreatment: {}}}

	// The arm omits the mode: the manifest's verbatim default means
	// no collapse counters exist — silent starvation, now an error.
	exp.Arms[ArmTreatment] = Arm{Coverage: Coverage{"min_prior_turns.turns_collapsed": 1}}
	require.Error(t, ValidateArmCoverageResolved(exp, manifest))

	// digests.* needs digest mode specifically, not any collapse mode.
	exp.Arms[ArmTreatment] = Arm{
		Config:   ArmConfig{Options: map[string]any{"notebook_prior_turns": "stub"}},
		Coverage: Coverage{"min_digests.written": 1},
	}
	require.Error(t, ValidateArmCoverageResolved(exp, manifest))
	exp.Arms[ArmTreatment].Config.Options["notebook_prior_turns"] = "digest"
	require.NoError(t, ValidateArmCoverageResolved(exp, manifest))
}

func TestValidateArmCoverageVsCorpus(t *testing.T) {
	t.Parallel()
	mkTraj := func(id string, turns int) *Trajectory {
		ts := make([]string, turns)
		for i := range ts {
			ts[i] = "turn"
		}
		return &Trajectory{ID: id, Task: Task{Turns: ts}}
	}
	mk := func(cov Coverage) *Experiment {
		return &Experiment{Arms: map[string]Arm{
			ArmControl:   {},
			ArmTreatment: {Coverage: cov},
		}}
	}
	trajs3 := []*Trajectory{mkTraj("a", 3), mkTraj("b", 3)}

	// turns_collapsed ceiling is T−1: the last turn never collapses.
	require.NoError(t, ValidateArmCoverageVsCorpus(mk(Coverage{"min_prior_turns.turns_collapsed": 2}), trajs3))
	require.Error(t, ValidateArmCoverageVsCorpus(mk(Coverage{"min_prior_turns.turns_collapsed": 3}), trajs3))
	require.Error(t, ValidateArmCoverageVsCorpus(mk(Coverage{"min_prior_turns.turns_collapsed": 1}), []*Trajectory{mkTraj("one", 1)}))

	// digests.written ceiling is T — the run-end pass digests the
	// just-finished turn too.
	require.NoError(t, ValidateArmCoverageVsCorpus(mk(Coverage{"min_digests.written": 3}), trajs3))
	require.Error(t, ValidateArmCoverageVsCorpus(mk(Coverage{"min_digests.written": 4}), trajs3))

	// Prior-turn counters are structurally zero below two turns even
	// without a tighter bound.
	require.Error(t, ValidateArmCoverageVsCorpus(mk(Coverage{"min_digests.rendered": 1}), []*Trajectory{mkTraj("one", 1)}))
	require.NoError(t, ValidateArmCoverageVsCorpus(mk(Coverage{"min_digests.rendered": 1}), trajs3))
	// checkpoints.rendered shares the floor: a checkpoint committed
	// at turn k renders at k+1 earliest — no guaranteed render on a
	// 1-turn trajectory.
	require.Error(t, ValidateArmCoverageVsCorpus(mk(Coverage{"min_checkpoints.rendered": 1}), []*Trajectory{mkTraj("one", 1)}))
	require.NoError(t, ValidateArmCoverageVsCorpus(mk(Coverage{"min_checkpoints.rendered": 1}), trajs3))
	require.Error(t, ValidateArmCoverageVsCorpus(mk(Coverage{"min_recalls.prior_turn_result": 1}), []*Trajectory{mkTraj("one", 1)}))
	require.Error(t, ValidateArmCoverageVsCorpus(mk(Coverage{"min_prior_turns.events_collapsed": 1}), []*Trajectory{mkTraj("one", 1)}))

	// max_ bounds and non-turn-bounded fields pass anywhere.
	require.NoError(t, ValidateArmCoverageVsCorpus(mk(Coverage{"max_prior_turns.turns_collapsed": 5}), []*Trajectory{mkTraj("one", 1)}))
	require.NoError(t, ValidateArmCoverageVsCorpus(mk(Coverage{"min_checkpoints.written": 9}), trajs3))

	// warm_start.* reads a ledger only seeded trajectories produce —
	// rejected on cold ones regardless of operator.
	warm := []*Trajectory{mkTraj("w", 1)}
	warm[0].PriorSessions = PriorSessions{{Turns: []string{"seed"}}}
	require.Error(t, ValidateArmCoverageVsCorpus(mk(Coverage{"min_warm_start.sessions": 1}), trajs3))
	require.Error(t, ValidateArmCoverageVsCorpus(mk(Coverage{"max_warm_start.steps": 5}), trajs3))
	require.NoError(t, ValidateArmCoverageVsCorpus(mk(Coverage{"min_warm_start.sessions": 1}), warm))

	// A violation on ANY selected trajectory errors and names it.
	err := ValidateArmCoverageVsCorpus(mk(Coverage{"min_prior_turns.turns_collapsed": 1}), []*Trajectory{mkTraj("ok", 3), mkTraj("short", 1)})
	require.Error(t, err)
	require.Contains(t, err.Error(), `"short"`)
}

func TestValidateTrajectory_FlagGatedMinRejected(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "fixture"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "check.sh"), []byte("#!/bin/sh\nexit 1\n"), 0o755))
	mk := func(cov Coverage) *Trajectory {
		return &Trajectory{
			ID: "x", SchemaVersion: 1,
			Origin:     Origin{Kind: "synthetic"},
			StartState: StartState{Kind: "fixture", FixtureDir: "fixture"},
			Task:       Task{Turns: []string{"do it"}},
			Check:      Check{Script: "check.sh", ExpectStartState: "fail"},
			Coverage:   cov,
		}
	}

	// A shared min_ on a flag-gated field starves the flag-off arm —
	// load-time error, not a surprise at run time.
	problems := ValidateTrajectory(mk(Coverage{"min_stub_stats.results": 1}), dir)
	require.NotEmpty(t, problems)
	require.Contains(t, problems[0], "flag-gated")

	problems = ValidateTrajectory(mk(Coverage{"min_recalls.entry": 1}), dir)
	require.NotEmpty(t, problems)

	// request.notebook_bytes is zero by construction on a
	// notebook-off arm — a shared min_ starves it.
	problems = ValidateTrajectory(mk(Coverage{"min_request.notebook_bytes": 1}), dir)
	require.NotEmpty(t, problems)
	require.Contains(t, problems[0], "flag-gated")

	// max_ bounds both arms legitimately — still legal unscoped.
	problems = ValidateTrajectory(mk(Coverage{"max_stub_stats.results": 10}), dir)
	require.Empty(t, problems)

	// Flag-invariant fields unaffected.
	problems = ValidateTrajectory(mk(Coverage{"min_steps": 1}), dir)
	require.Empty(t, problems)
}

func TestValidateTrajectory_StepsBudgetCeiling(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "fixture"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "check.sh"), []byte("#!/bin/sh\nexit 1\n"), 0o755))
	mk := func(cov Coverage) *Trajectory {
		return &Trajectory{
			ID: "x", SchemaVersion: 1,
			Origin:     Origin{Kind: "synthetic"},
			StartState: StartState{Kind: "fixture", FixtureDir: "fixture"},
			Task:       Task{Turns: []string{"do it"}},
			Budget:     Budget{MaxSteps: 10},
			Check:      Check{Script: "check.sh", ExpectStartState: "fail"},
			Coverage:   cov,
		}
	}

	// steps and request.prompt_requests count the same event stream
	// — a min_ above the trajectory-wide cap starves forever.
	problems := ValidateTrajectory(mk(Coverage{"min_steps": 11}), dir)
	require.NotEmpty(t, problems)
	require.Contains(t, problems[0], "max_steps")

	problems = ValidateTrajectory(mk(Coverage{"min_request.prompt_requests": 11}), dir)
	require.NotEmpty(t, problems)
	require.Contains(t, problems[0], "max_steps")

	// At the cap is reachable; max_ bounds stay legal above it.
	require.Empty(t, ValidateTrajectory(mk(Coverage{"min_request.prompt_requests": 10}), dir))
	require.Empty(t, ValidateTrajectory(mk(Coverage{"max_request.prompt_requests": 11}), dir))
}

// --- run telemetry ---

// TestRunTelemetry_StubKinds pins the telemetry contract end to end:
// the child's stub_stats.kinds object parses, and per-turn kind deltas
// sum into the trajectory totals like the other counters.
func TestRunTelemetry_StubKinds(t *testing.T) {
	t.Parallel()
	writeTel := func(kinds map[string]int) runTelemetry {
		doc := map[string]any{
			"session_id": "s1",
			"steps":      3,
			"stub_stats": map[string]any{
				"invalidations":     1,
				"results":           2,
				"saved_bytes":       900,
				"boundary_advances": 1,
				"kinds":             kinds,
			},
		}
		path := filepath.Join(t.TempDir(), "tel.json")
		data, err := json.Marshal(doc)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0o644))
		tel, err := readTelemetry(path)
		require.NoError(t, err)
		return tel
	}

	var res RunResult
	res.addTurnTelemetry(writeTel(map[string]int{"superseded": 1, "stale": 1}), 0)
	// A mid-run turn may emit no kinds at all — sparse map or absent.
	res.addTurnTelemetry(writeTel(nil), 1)
	res.addTurnTelemetry(writeTel(map[string]int{"deleted": 2}), 2)

	require.Equal(t, 9, res.Steps)
	require.Equal(t, 6, res.StubStats.Results)
	require.Equal(t, map[string]int{"superseded": 1, "stale": 1, "deleted": 2}, res.StubStats.Kinds)
}

// TestRunTelemetry_EdgeFirings pins the edge_firings contract: the
// child's per-edge outcome map parses and per-turn deltas sum into
// trajectory totals — the counters reset with each `crush run`
// process, so a repair turn's replan shows up in the same turn's
// file and the next turn's rows add on top.
func TestRunTelemetry_EdgeFirings(t *testing.T) {
	t.Parallel()
	writeTel := func(firings map[string]map[string]int) runTelemetry {
		doc := map[string]any{
			"session_id":   "s1",
			"steps":        3,
			"edge_firings": firings,
		}
		path := filepath.Join(t.TempDir(), "tel.json")
		data, err := json.Marshal(doc)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0o644))
		tel, err := readTelemetry(path)
		require.NoError(t, err)
		return tel
	}

	var res RunResult
	res.addTurnTelemetry(writeTel(map[string]map[string]int{
		"stall":        {"fired": 1},
		"todos":        {"fired": 1},
		"verification": {"cleared": 1},
	}), 0)
	res.addTurnTelemetry(writeTel(nil), 1)
	res.addTurnTelemetry(writeTel(map[string]map[string]int{
		"stall":      {"fired": 1, "exhausted": 1},
		"burn-watch": {"gated": 1},
	}), 2)

	require.Equal(t, map[string]map[string]int{
		"stall":        {"fired": 2, "exhausted": 1},
		"todos":        {"fired": 1},
		"verification": {"cleared": 1},
		"burn-watch":   {"gated": 1},
	}, res.EdgeFirings)
}

// TestRunTelemetry_RequestCurve pins the request-telemetry contract:
// the child's per-turn prompt_tokens_last appends to the growth
// curve (never sums — a snapshot, not a counter), peak takes the
// max, and the composition keeps the latest turn's bytes.
func TestRunTelemetry_RequestCurve(t *testing.T) {
	t.Parallel()
	writeTel := func(last, peak, toolResultBytes int64) runTelemetry {
		doc := map[string]any{
			"session_id": "s1",
			"steps":      2,
			"request": map[string]any{
				"prompt_requests":    2,
				"prompt_tokens_last": last,
				"prompt_tokens_peak": peak,
				"system_bytes":       1000,
				"notebook_bytes":     2000,
				"history_bytes":      3000,
				"tool_call_bytes":    400,
				"tool_result_bytes":  toolResultBytes,
			},
		}
		path := filepath.Join(t.TempDir(), "tel.json")
		data, err := json.Marshal(doc)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0o644))
		tel, err := readTelemetry(path)
		require.NoError(t, err)
		return tel
	}

	var res RunResult
	res.addTurnTelemetry(writeTel(12000, 12000, 8000), 0)
	res.addTurnTelemetry(writeTel(0, 0, 0), 1) // turn with no requests — no curve point
	res.addTurnTelemetry(writeTel(25000, 30000, 9000), 2)

	require.Equal(t, []int64{12000, 25000}, res.PromptTokensPerTurn)
	require.Equal(t, int64(6), res.Request.PromptRequests)
	require.Equal(t, int64(30000), res.Request.PromptTokensPeak)
	// Composition keeps the last turn's rendered request.
	require.Equal(t, int64(9000), res.Request.ToolResultBytes)
	require.Equal(t, int64(3000), res.Request.HistoryBytes)
}

// TestRunTelemetry_StepRecords pins the per-request table contract:
// request.steps rows fold across turns with the trajectory turn
// stamped on each, generator_tokens sums the sidecar spend, and a
// notebook-off child leaving the block empty contributes nothing.
func TestRunTelemetry_StepRecords(t *testing.T) {
	t.Parallel()
	writeTel := func(steps []map[string]any, gen map[string]any) runTelemetry {
		doc := map[string]any{
			"session_id": "s1",
			"steps":      len(steps),
			"request": map[string]any{
				"prompt_requests": len(steps),
				"steps":           steps,
			},
		}
		if gen != nil {
			doc["generator_tokens"] = gen
		}
		path := filepath.Join(t.TempDir(), "tel.json")
		data, err := json.Marshal(doc)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0o644))
		tel, err := readTelemetry(path)
		require.NoError(t, err)
		return tel
	}

	var res RunResult
	res.addTurnTelemetry(writeTel([]map[string]any{
		{"step": 0, "input_tokens": 100, "output_tokens": 10, "cache_read_tokens": 5, "cache_write_tokens": 3, "prefix_hash": "aa", "first_changed_index": 0, "first_changed_cause": "cold"},
		{"step": 1, "input_tokens": 120, "output_tokens": 8, "prefix_hash": "aa", "first_changed_index": 2, "first_changed_cause": "append"},
	}, map[string]any{"calls": 2, "input": 300, "output": 30, "cache_write": 12}), 0)
	res.addTurnTelemetry(writeTel([]map[string]any{
		{"step": 0, "input_tokens": 200, "output_tokens": 20, "cache_read_tokens": 150, "prefix_hash": "bb", "first_changed_index": 1, "first_changed_cause": "notebook-prefix"},
	}, nil), 1)

	require.Len(t, res.StepRecords, 3)
	require.Equal(t, 0, res.StepRecords[0].Turn)
	require.Equal(t, 0, res.StepRecords[0].Step)
	require.Equal(t, int64(100), res.StepRecords[0].InputTokens)
	require.Equal(t, int64(5), res.StepRecords[0].CacheReadTokens)
	require.Equal(t, "cold", res.StepRecords[0].FirstChangedCause)
	require.Equal(t, 1, res.StepRecords[2].Turn)
	require.Equal(t, "notebook-prefix", res.StepRecords[2].FirstChangedCause)
	require.Equal(t, "bb", res.StepRecords[2].PrefixHash)

	require.Equal(t, 2, res.GeneratorTokens.Calls)
	require.Equal(t, int64(300), res.GeneratorTokens.Input)
	require.Equal(t, int64(30), res.GeneratorTokens.Output)
	require.Equal(t, int64(12), res.GeneratorTokens.CacheWrite)
}

// TestStepRecord_WireContract pins the agent→eval wire shape: the
// child marshals agent.StepRecord into the telemetry doc and
// addTurnTelemetry decodes into eval.StepRecord. A renamed JSON tag
// on either side compiles fine and silently drops the field —
// round-tripping a fully populated row makes drift visible.
func TestStepRecord_WireContract(t *testing.T) {
	t.Parallel()
	src := agent.StepRecord{
		Step:              3,
		InputTokens:       11,
		OutputTokens:      22,
		CacheReadTokens:   33,
		CacheWriteTokens:  44,
		Estimated:         true,
		Failed:            true,
		PrefixHash:        "deadbeef",
		FirstChanged:      7,
		FirstChangedCause: "notebook-prefix",
	}
	b, err := json.Marshal(src)
	require.NoError(t, err)
	var dst StepRecord
	require.NoError(t, json.Unmarshal(b, &dst))
	require.Equal(t, src.Step, dst.Step)
	require.Equal(t, src.InputTokens, dst.InputTokens)
	require.Equal(t, src.OutputTokens, dst.OutputTokens)
	require.Equal(t, src.CacheReadTokens, dst.CacheReadTokens)
	require.Equal(t, src.CacheWriteTokens, dst.CacheWriteTokens)
	require.Equal(t, src.Estimated, dst.Estimated)
	require.Equal(t, src.Failed, dst.Failed)
	require.Equal(t, src.PrefixHash, dst.PrefixHash)
	require.Equal(t, src.FirstChanged, dst.FirstChanged)
	require.Equal(t, src.FirstChangedCause, dst.FirstChangedCause)
	// Turn is driver-assigned (addTurnTelemetry stamps it), not wire.
	require.Zero(t, dst.Turn)
}

// TestArmTokenStats pins the informational benefit metric: conclusive
// runs only, prompt-side = input + cache read + cache write, and the
// last-turn mean reads each run's curve tail.
func TestArmTokenStats(t *testing.T) {
	t.Parallel()
	recs := []RunRecord{
		{Arm: ArmControl, Outcome: OutcomePass, Tokens: TokenUsage{Input: 1000, CacheRead: 9000}, PromptTokensPerTurn: []int64{10, 40}},
		{Arm: ArmControl, Outcome: OutcomeInconclusive, Tokens: TokenUsage{Input: 99999}}, // excluded
		{Arm: ArmControl, Outcome: OutcomeFail, Tokens: TokenUsage{Input: 2000}, PromptTokensPerTurn: []int64{30}},
		{Arm: ArmTreatment, Outcome: OutcomePass, Tokens: TokenUsage{Input: 500, CacheRead: 5500, CacheWrite: 1000}, PromptTokensPerTurn: []int64{10, 20}},
	}
	stats := armTokenStats(recs, true)
	require.Equal(t, 2, stats[ArmControl].Runs)
	require.Equal(t, int64(12000), stats[ArmControl].PromptTotal)
	require.InDelta(t, 35, stats[ArmControl].LastTurnMean(), 1e-9) // (40+30)/2
	require.Equal(t, int64(7000), stats[ArmTreatment].PromptTotal)
	require.InDelta(t, 20, stats[ArmTreatment].LastTurnMean(), 1e-9)
	require.Nil(t, armTokenStats(nil, true))
	// The excluded stratum reports the runs resampling drops.
	excl := armTokenStats(recs, false)
	require.Equal(t, 1, excl[ArmControl].Runs)
	require.Equal(t, int64(99999), excl[ArmControl].PromptTotal)
}

// --- stats ---

func TestFisherExactCollapse_KnownValues(t *testing.T) {
	t.Parallel()
	// 0/3 vs 3/3 → one-sided p = 0.05.
	require.InDelta(t, 0.05, FisherExactCollapse(3, 3, 0, 3), 1e-9)
	// 0/3 vs 29/30 → ≈ 7.33e-4.
	require.InDelta(t, 0.000733, FisherExactCollapse(3, 3, 1, 30), 1e-5)
	// 0/3 vs 19/20 → ≈ 0.00226.
	require.InDelta(t, 0.002259, FisherExactCollapse(3, 3, 1, 20), 1e-5)
	// No failures in current arm → p = 1.
	require.InDelta(t, 1.0, FisherExactCollapse(0, 3, 5, 30), 1e-9)
}

func TestPermutationP_DetectsShift(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(1, 2))

	// Uniform degradation: treatment fails everywhere, control passes.
	var pairs []ArmPair
	for range 10 {
		pairs = append(pairs, ArmPair{
			Control:   []bool{true, true, true, true, true},
			Treatment: []bool{false, false, false, false, false},
		})
	}
	p := PermutationP(pairs, 2000, rng)
	require.Less(t, p, 0.001)

	// Null-ish: arms identical → p should be well above 0.05.
	var nullPairs []ArmPair
	for range 10 {
		nullPairs = append(nullPairs, ArmPair{
			Control:   []bool{true, false, true, true, false},
			Treatment: []bool{true, false, true, true, false},
		})
	}
	p = PermutationP(nullPairs, 2000, rng)
	require.Greater(t, p, 0.05)
}
