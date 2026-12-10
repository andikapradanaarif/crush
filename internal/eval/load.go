package eval

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// DefaultEvalDir is where the corpus lives relative to the repo root.
const DefaultEvalDir = "eval"

// Validation collects every trajectory spec violation instead of
// failing on the first — corpus review wants the full list.
type Validation struct {
	TrajectoryID string
	Problems     []string
}

func (v Validation) Error() string {
	return fmt.Sprintf("trajectory %s: %s", v.TrajectoryID, strings.Join(v.Problems, "; "))
}

// LoadTrajectory reads and validates corpus/<id>/trajectory.json.
// trajDir is the trajectory's corpus directory.
func LoadTrajectory(trajDir string) (*Trajectory, error) {
	path := filepath.Join(trajDir, "trajectory.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read trajectory spec: %w", err)
	}
	var t Trajectory
	if err := json.Unmarshal(data, &t); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if problems := ValidateTrajectory(&t, trajDir); len(problems) > 0 {
		return nil, Validation{TrajectoryID: t.ID, Problems: problems}
	}
	return &t, nil
}

// ValidateTrajectory checks the spec rules that are decidable at load
// time. trajDir is used to confirm referenced files exist.
func ValidateTrajectory(t *Trajectory, trajDir string) []string {
	var problems []string

	if t.ID == "" {
		problems = append(problems, "id is required")
	}
	if t.SchemaVersion != 1 {
		problems = append(problems, fmt.Sprintf("schema_version must be 1, got %d", t.SchemaVersion))
	}

	switch t.Origin.Kind {
	case "regression", "production", "synthetic":
		if t.Origin.Kind == "production" && (t.Origin.Scrubbed == nil || !*t.Origin.Scrubbed) {
			problems = append(problems, "origin.scrubbed must be true for production trajectories")
		}
		// A regression carrying any source reference is a real-world
		// artifact — same scrubbing requirement as production.
		if t.Origin.Kind == "regression" && t.Origin.Source != "" && (t.Origin.Scrubbed == nil || !*t.Origin.Scrubbed) {
			problems = append(problems, "origin.scrubbed must be true for regression trajectories with a real source")
		}
	case "":
		problems = append(problems, "origin.kind is required")
	default:
		problems = append(problems, fmt.Sprintf("origin.kind %q is not regression|production|synthetic", t.Origin.Kind))
	}

	switch t.StartState.Kind {
	case "fixture":
		if t.StartState.FixtureDir == "" {
			problems = append(problems, "start_state.fixture_dir is required for fixture kind")
		} else if _, err := os.Stat(filepath.Join(trajDir, t.StartState.FixtureDir)); err != nil {
			problems = append(problems, fmt.Sprintf("fixture dir %q: %v", t.StartState.FixtureDir, err))
		}
	case "git":
		if t.StartState.Repo == "" || t.StartState.Ref == "" {
			problems = append(problems, "start_state.repo and .ref are required for git kind")
		}
	case "":
		problems = append(problems, "start_state.kind is required (fixture|git)")
	default:
		problems = append(problems, fmt.Sprintf("start_state.kind %q is not fixture|git", t.StartState.Kind))
	}

	// A git start state under network:false must resolve repo to a
	// local source — the clone itself is egress.
	// Coverage must be achievable within budget — a min_steps
	// predicate above the step cap is permanently inconclusive and
	// burns attempts to the starvation cap forever. min_ over a
	// flag-gated field is worse: the counter is structurally absent
	// on the arm where the flag is off, so the pairing starves by
	// construction — those assertions belong in arm coverage.
	for key, v := range t.Coverage {
		op, field, err := ParseCoverageKey(key)
		if err != nil {
			problems = append(problems, fmt.Sprintf("coverage %q: %v", key, err))
			continue
		}
		// steps and request.prompt_requests count the same event
		// stream — one model call per step, summed trajectory-wide —
		// so both share the max_steps ceiling.
		if op == "min" && (field == "steps" || field == "request.prompt_requests") && t.Budget.MaxSteps > 0 && int(v) > t.Budget.MaxSteps {
			problems = append(problems, fmt.Sprintf("coverage %s=%v exceeds budget.max_steps=%d — permanently inconclusive", key, v, t.Budget.MaxSteps))
		}
		if op == "min" {
			for _, p := range flagGatedPrefixes {
				if strings.HasPrefix(field, p) {
					problems = append(problems, fmt.Sprintf("coverage %q: %s is flag-gated — a shared min_ predicate starves the arm where the flag is off; move it to arm coverage in the experiment", key, field))
				}
			}
		}
		// warm_start.* reads a ledger that only exists when the
		// trajectory seeds — the predicate would fail closed on
		// every run of a cold trajectory: permanently inconclusive
		// at load time, not a runtime surprise.
		if strings.HasPrefix(field, "warm_start.") && len(t.PriorSessions) == 0 && len(t.SeedCommands) == 0 {
			problems = append(problems, fmt.Sprintf("coverage %q: warm_start.* requires seeding (prior_sessions or seed_commands) — a cold trajectory carries no seeding ledger", key))
		}
	}
	if t.Requires.Network != nil && !*t.Requires.Network && t.StartState.Kind == "git" {
		repo := t.StartState.Repo
		if strings.HasPrefix(repo, "http://") || strings.HasPrefix(repo, "https://") || strings.HasPrefix(repo, "git@") {
			problems = append(problems, "requires.network=false conflicts with remote git start_state (use a local path, file:// URL, or pre-seeded mirror)")
		}
	}

	if len(t.Task.Turns) == 0 {
		problems = append(problems, "task.turns must contain at least one prompt")
	} else {
		for i, turn := range t.Task.Turns {
			if strings.TrimSpace(turn) == "" {
				problems = append(problems, fmt.Sprintf("task.turns[%d] is empty", i))
			}
		}
	}

	for i, ps := range t.PriorSessions {
		if len(ps.Turns) == 0 {
			problems = append(problems, fmt.Sprintf("prior_sessions[%d].turns must contain at least one prompt", i))
			continue
		}
		for j, turn := range ps.Turns {
			if strings.TrimSpace(turn) == "" {
				problems = append(problems, fmt.Sprintf("prior_sessions[%d].turns[%d] is empty", i, j))
			}
		}
	}

	for i, seed := range t.SeedCommands {
		if seed.AgoSeconds < 0 {
			problems = append(problems, fmt.Sprintf("seed_commands[%d].ago_seconds must be >= 0 — seeds model the past, not the future", i))
		}
		if len(seed.Commands) == 0 && len(seed.Files) == 0 && len(seed.Referents) == 0 && strings.TrimSpace(seed.Title) == "" {
			problems = append(problems, fmt.Sprintf("seed_commands[%d] must carry at least one of commands, files, referents, or title — a contentless session seeds nothing", i))
			continue
		}
		for j, cmd := range seed.Commands {
			if strings.TrimSpace(cmd) == "" {
				problems = append(problems, fmt.Sprintf("seed_commands[%d].commands[%d] is empty", i, j))
			}
		}
		for j, f := range seed.Files {
			if strings.TrimSpace(f) == "" {
				problems = append(problems, fmt.Sprintf("seed_commands[%d].files[%d] is empty", i, j))
			}
		}
		for j, ref := range seed.Referents {
			if strings.TrimSpace(ref.Phrase) == "" || strings.TrimSpace(ref.Target) == "" {
				problems = append(problems, fmt.Sprintf("seed_commands[%d].referents[%d] needs both phrase and target — a half-mapped episode cannot judge a binding", i, j))
			}
		}
	}

	if t.Check.Script == "" {
		problems = append(problems, "check.script is required")
	} else if _, err := os.Stat(filepath.Join(trajDir, t.Check.Script)); err != nil {
		problems = append(problems, fmt.Sprintf("check script %q: %v", t.Check.Script, err))
	}

	if t.Check.SeedScript != "" {
		// The gate exists to judge the state seeding left behind —
		// on a cold trajectory it would assert a state nothing
		// produces, which is a manifest bug, not a weaker check.
		if len(t.PriorSessions) == 0 && len(t.SeedCommands) == 0 {
			problems = append(problems, "check.seed_script requires seeding (prior_sessions or seed_commands) — there is no seeded state to assert")
		}
		if _, err := os.Stat(filepath.Join(trajDir, t.Check.SeedScript)); err != nil {
			problems = append(problems, fmt.Sprintf("seed check script %q: %v", t.Check.SeedScript, err))
		}
	}

	hasRef := fileExists(filepath.Join(trajDir, "reference.patch"))
	hasCounter := fileExists(filepath.Join(trajDir, "counterexample.patch"))

	switch t.Check.ExpectStartState {
	case "fail":
		// The strong form: the check must fail on the start state.
		if hasCounter {
			problems = append(problems, "counterexample.patch on a \"fail\" trajectory is a validation error")
		}
		if t.Origin.Kind == "regression" && !hasRef {
			// The fix diff is known by construction for a regression.
			problems = append(problems, "reference.patch is required for origin.kind=regression")
		}
	case "pass":
		// Required, not optional: without it a pass-guard accrues
		// p̂=1.0, joins stable, and can never fire — false coverage.
		if !hasCounter {
			problems = append(problems, "counterexample.patch is required for expect_start_state=pass")
		}
	case "":
		problems = append(problems, "check.expect_start_state is required (fail|pass)")
	default:
		problems = append(problems, fmt.Sprintf("check.expect_start_state %q is not fail|pass", t.Check.ExpectStartState))
	}

	if t.Budget.MaxSteps < 0 || t.Budget.RunTimeoutSeconds < 0 {
		problems = append(problems, "budget values must be non-negative")
	}

	return problems
}

// LoadCorpus discovers trajectories under evalDir/corpus. Validation
// failures are aggregated: one bad trajectory shouldn't hide the rest.
func LoadCorpus(evalDir string) (map[string]*Trajectory, error) {
	corpusDir := filepath.Join(evalDir, "corpus")
	entries, err := os.ReadDir(corpusDir)
	if err != nil {
		return nil, fmt.Errorf("read corpus dir: %w", err)
	}
	out := make(map[string]*Trajectory)
	var problems []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		t, err := LoadTrajectory(filepath.Join(corpusDir, e.Name()))
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		if t.ID != e.Name() {
			problems = append(problems, fmt.Sprintf("trajectory %s: id %q does not match directory name", e.Name(), t.ID))
			continue
		}
		out[t.ID] = t
	}
	if len(problems) > 0 {
		return out, fmt.Errorf("corpus validation failed:\n  %s", strings.Join(problems, "\n  "))
	}
	return out, nil
}

// LoadExperiment reads an experiment definition.
func LoadExperiment(path string) (*Experiment, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read experiment: %w", err)
	}
	var e Experiment
	if err := json.Unmarshal(data, &e); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := applyEnvModelOverride(&e); err != nil {
		return nil, fmt.Errorf("experiment %s: %w", path, err)
	}
	if err := ValidateExperiment(&e); err != nil {
		return nil, err
	}
	return &e, nil
}

// ValidateExperiment checks the experiment definition.
func ValidateExperiment(e *Experiment) error {
	if e.Name == "" {
		return fmt.Errorf("experiment name is required")
	}
	if e.Name == CharacterizeExperiment {
		return fmt.Errorf("experiment name %q is reserved for characterization runs", CharacterizeExperiment)
	}
	if e.Model == "" {
		return fmt.Errorf("experiment model pin is required (provider/model)")
	}
	if len(e.Arms) < 2 {
		return fmt.Errorf("analysis needs at least the control/treatment pair, got %d arms", len(e.Arms))
	}
	if _, ok := e.Arms[ArmControl]; !ok {
		return fmt.Errorf("arms must include \"control\", got %v", sortedKeys(e.Arms))
	}
	if _, ok := e.Arms[ArmTreatment]; !ok {
		return fmt.Errorf("arms must include \"treatment\", got %v", sortedKeys(e.Arms))
	}
	for name, arm := range e.Arms {
		// --aa clones control under this name in-memory, then
		// deletes it — an authored aa would be clobbered at run
		// time and its records would pool into the control-noise
		// floor (updateNoiseFromAA reads ArmControl|ArmAA with no
		// stamp filter).
		if name == ArmAA {
			return fmt.Errorf("arm %q is reserved for --aa calibration — the runner injects it in-memory, so it can't be authored", name)
		}
		// Arms beyond the gate pair carry no analysis role —
		// best_of_k is the only non-gate role defined: the arm's
		// records arrive via harbor ingest and are consumed by the
		// task-level read, never by Evaluate's pairing (#405).
		if name != ArmControl && name != ArmTreatment && arm.BestOfK == nil {
			return fmt.Errorf("arm %q has no consumer — extra arms exist only as best_of_k baselines", name)
		}
		// Coverage gates only read the treatment arm's block — a
		// third arm's declaration validates but can never fire.
		if name != ArmControl && name != ArmTreatment && len(arm.Coverage) > 0 {
			return fmt.Errorf("arm %q coverage has no consumer — coverage gates evaluate only the treatment arm", name)
		}
		// A foreign_agent arm's trials arrive only through harbor
		// ingest (#510) — without a harbor block the declaration is
		// dead config. Name and model are both required: name is the
		// arm-agent identity check, model the declared harbor-side
		// spelling the parity check compares.
		if arm.ForeignAgent != nil {
			if e.Harbor == nil {
				return fmt.Errorf("arm %q foreign_agent requires a harbor block — foreign trials only exist as harbor output", name)
			}
			if arm.ForeignAgent.Name == "" || arm.ForeignAgent.Model == "" {
				return fmt.Errorf("arm %q foreign_agent requires both name and model — name is the arm-agent identity check, model the declared parity spelling", name)
			}
			if arm.BestOfK != nil {
				return fmt.Errorf("arm %q foreign_agent + best_of_k is undefined — best-of-k's selection path keys on crush arms' records; a foreign best-of-k arm needs its own consumer", name)
			}
		}
		if arm.BestOfK == nil {
			continue
		}
		// A best_of_k arm's k trials are one answer per task, not
		// replicates — the gate's control/treatment pairing would
		// read them as independent draws. The arm lives on a
		// non-gate name and is consumed by the task-level read
		// (CompareBestOfK) only (#405).
		if name == ArmControl || name == ArmTreatment {
			return fmt.Errorf("arm %q may not declare best_of_k — the gate reads control/treatment records as replicates; put best_of_k on a third arm and read it via CompareBestOfK", name)
		}
		// Best-of-k measures external k-trial executions — the
		// harbor adapter is the only path that produces them.
		if e.Harbor == nil {
			return fmt.Errorf("arm %q best_of_k requires a harbor block — k trials execute externally through the adapter", name)
		}
		if arm.BestOfK.K < 2 {
			return fmt.Errorf("arm %q best_of_k.k must be >= 2, got %d — a single trial is an ordinary replicate", name, arm.BestOfK.K)
		}
		switch arm.BestOfK.Selection {
		case "", SelectionLastAttempt:
		default:
			return fmt.Errorf("arm %q best_of_k.selection %q unsupported — only %q (verifier-free) is defined", name, arm.BestOfK.Selection, SelectionLastAttempt)
		}
	}
	// Temperature is a run condition hashed into baseline keys —
	// characterize/smoke always pin it, so an unpinned experiment's
	// control records land in a "default"-temp cell no baseline can
	// join, silently darkening the catastrophic tier.
	if e.Temperature == nil {
		return fmt.Errorf("temperature must be pinned — unpinned arms never join characterized baselines")
	}
	if e.Primary != nil {
		switch e.Primary.Direction {
		case PrimaryIncrease, PrimaryDecrease:
		default:
			return fmt.Errorf("primary.direction must be %q or %q, got %q",
				PrimaryIncrease, PrimaryDecrease, e.Primary.Direction)
		}
		if e.Primary.MDE <= 0 || e.Primary.MDE >= 1 {
			return fmt.Errorf("primary.mde must be a relative effect in (0,1), got %g", e.Primary.MDE)
		}
		if e.Primary.MaxPassDrop < 0 || e.Primary.MaxPassDrop >= 1 {
			return fmt.Errorf("primary.max_pass_drop must be an absolute pass-rate fraction in [0,1), got %g", e.Primary.MaxPassDrop)
		}
		// The #197 acceptance rule arms when any of its fields is
		// pinned — floor is then required (it is the quality bound
		// the cost rule defers to), and cost_weights must exist or
		// ΔC is unpriceable and the rule can never run.
		if p := e.Primary; p.Floor != nil || p.NoiseBand != nil || p.BaseCostAllowance != nil {
			if p.Floor == nil {
				return fmt.Errorf("primary.floor is required when the cost-acceptance rule is armed")
			}
			if *p.Floor <= 0 || *p.Floor > 1 {
				return fmt.Errorf("primary.floor must be an absolute pass-rate bound in (0,1], got %g", *p.Floor)
			}
			if p.NoiseBand != nil && *p.NoiseBand < 0 {
				return fmt.Errorf("primary.noise_band must be >= 0, got %g", *p.NoiseBand)
			}
			if p.BaseCostAllowance != nil && *p.BaseCostAllowance < 0 {
				return fmt.Errorf("primary.base_cost_allowance must be >= 0, got %g", *p.BaseCostAllowance)
			}
			if e.CostWeights == nil {
				return fmt.Errorf("cost-acceptance rule requires cost_weights — a ΔC the rule can't price is unbounded spend")
			}
		}
		if _, err := primaryMetricFunc(e, e.Primary.Metric); err != nil {
			return err
		}
	}
	if e.CostWeights != nil {
		if err := e.CostWeights.check("cost_weights"); err != nil {
			return err
		}
	}
	if e.CostRates != nil {
		if err := e.CostRates.check("cost_rates"); err != nil {
			return err
		}
	}
	if e.Replay != nil {
		// The recorded prefix is shaped by one declared arm — an
		// unknown name would fork from a config that never ran.
		if src := e.Replay.SourceArm; src != "" {
			if _, ok := e.Arms[src]; !ok {
				return fmt.Errorf("replay.source_arm %q is not a declared arm (%v)", src, sortedKeys(e.Arms))
			}
			// Replayed records carry no best_of_k stamps — a
			// selection arm's forks would read as ordinary
			// replicates, the misread class the spec exists to
			// prevent.
			if e.Arms[src].BestOfK != nil {
				return fmt.Errorf("replay.source_arm %q declares best_of_k — replay can't select over unstamped records", src)
			}
		}
		seen := map[int]bool{}
		for _, f := range e.Replay.ForkTurns {
			if f < 0 {
				return fmt.Errorf("replay.fork_turns entries must be >= 0, got %d", f)
			}
			if seen[f] {
				return fmt.Errorf("replay.fork_turns lists %d twice", f)
			}
			seen[f] = true
		}
	}
	switch e.ProcessModel {
	case "", ProcessModelRestart, ProcessModelPersistent:
	default:
		return fmt.Errorf("process_model must be %q or %q, got %q",
			ProcessModelRestart, ProcessModelPersistent, e.ProcessModel)
	}
	if e.ProcessModel == ProcessModelPersistent && e.Replay != nil {
		// A replay fork restores boundary state per turn — restart-
		// shaped by construction. There is no persistent-regime
		// semantics for it to mean.
		return fmt.Errorf("process_model %q cannot combine with replay — forked boundaries restart per turn by construction", ProcessModelPersistent)
	}
	switch e.Resample {
	case "", ResampleStratified, ResampleCluster:
	default:
		return fmt.Errorf("resample must be %q or %q, got %q",
			ResampleStratified, ResampleCluster, e.Resample)
	}
	if h := e.Harbor; h != nil {
		// Externally executed experiments declare their task set in
		// the harbor block — the corpus slot carries the "harbor"
		// marker so the declaration is unambiguous and a glob that
		// silently matched nothing can't read as coverage.
		if len(e.Corpus) != 1 || e.Corpus[0] != "harbor" {
			return fmt.Errorf(`harbor experiment requires corpus: ["harbor"] — the task set is declared in the harbor block, not selected from the local corpus`)
		}
		if h.Dataset == "" {
			return fmt.Errorf("harbor.dataset is required — provenance for the external task set")
		}
		sources := 0
		if h.TB21Split != "" {
			sources++
			if h.TB21Split != "dev" && h.TB21Split != "sealed" {
				return fmt.Errorf("harbor.tb21_split must be %q or %q, got %q", "dev", "sealed", h.TB21Split)
			}
		}
		if len(h.TaskIDs) > 0 {
			sources++
		}
		if h.Sample != nil {
			sources++
			if h.Sample.TasksFile == "" {
				return fmt.Errorf("harbor.sample.tasks_file is required")
			}
			if h.Sample.N < 1 {
				return fmt.Errorf("harbor.sample.n must be >= 1, got %d", h.Sample.N)
			}
		}
		if sources != 1 {
			return fmt.Errorf("harbor task set: exactly one of tb21_split, task_ids, or sample must be set, got %d", sources)
		}
		for id, reason := range h.Exclude {
			if strings.TrimSpace(reason) == "" {
				return fmt.Errorf("harbor.exclude[%q]: a reason is required — an exclusion without one is just a skip", id)
			}
		}
		if h.K < 1 {
			return fmt.Errorf("harbor.k must be >= 1, got %d", h.K)
		}
		if h.HarnessRevision == "" {
			return fmt.Errorf("harbor.harness_revision is required — ingested records must attribute a build")
		}
		// Replay and the persistent regime are in-house runner
		// constructs — harbor trials are one restart-shaped `crush
		// run` each, so combining them would declare a semantics the
		// external path can't produce.
		if e.Replay != nil {
			return fmt.Errorf("harbor + replay is not supported — forked boundaries are an in-house runner construct")
		}
		if e.ProcessModel == ProcessModelPersistent {
			return fmt.Errorf("harbor + process_model %q is not supported — each trial is one `crush run` process", ProcessModelPersistent)
		}
	}
	for _, name := range e.EnvPassthrough {
		if err := validatePassthroughName(name); err != nil {
			return fmt.Errorf("env_passthrough: %w", err)
		}
	}
	if len(e.Corpus) == 0 {
		return fmt.Errorf("corpus selector is required")
	}
	for _, sel := range e.Corpus {
		base, _, _, err := parseCorpusSelector(sel)
		if err != nil {
			return err
		}
		if base == "band:"+string(BandQuarantined) {
			return fmt.Errorf("band:quarantined is never selectable — re-validating needs characterize mode, not an experiment arm")
		}
	}
	for band, n := range e.RunsPerTrajectory {
		switch band {
		case BandStable, BandMid, BandUncharacterized:
		case BandQuarantined:
			return fmt.Errorf("runs_per_trajectory cannot target quarantined band")
		default:
			return fmt.Errorf("runs_per_trajectory: unknown band %q", band)
		}
		if n <= 0 {
			return fmt.Errorf("runs_per_trajectory[%s] must be > 0", band)
		}
	}
	if d := e.ExpectedExclusion; d != nil {
		if d.Arm != ArmControl && d.Arm != ArmTreatment {
			return fmt.Errorf("expected_exclusion.arm must be %q or %q — the excluded differential only compares those arms", ArmControl, ArmTreatment)
		}
		arm, ok := e.Arms[d.Arm]
		if !ok {
			return fmt.Errorf("expected_exclusion.arm %q names no arm in this experiment", d.Arm)
		}
		if d.ErrorClass == "" {
			return fmt.Errorf("expected_exclusion.error_class is required — an unclassified death proves nothing about the regime")
		}
		if d.Min < 1 {
			return fmt.Errorf("expected_exclusion.min must be >= 1")
		}
		// window_cap_enforced can only occur under enforcement — a
		// declaration on an unenforced arm is unmeetable and must
		// fail at load rather than report a vacuous miss at runtime.
		if d.ErrorClass == "window_cap_enforced" {
			v, known := arm.Config.Options["enforce_context_window"]
			if b, _ := v.(bool); known && !b {
				return fmt.Errorf("expected_exclusion %s/%s: the declared arm pins enforce_context_window=false — the class can never occur", d.Arm, d.ErrorClass)
			}
		}
	}
	if err := e.validateDecisionRule(); err != nil {
		return err
	}
	for name, arm := range e.Arms {
		if err := checkUnderPressureGate(name, armOptionResolver(arm)); err != nil {
			return err
		}
		for key := range arm.Coverage {
			op, field, err := ParseArmCoverageKey(key)
			if err != nil {
				return fmt.Errorf("arm %q coverage %q: %w", name, key, err)
			}
			// At experiment load only the arm's literal options are
			// visible — an absent key defers to flags.json defaults
			// and can't be judged here. RunExperiment re-checks
			// against resolved options once the manifest is loaded.
			resolve := armOptionResolver(arm)
			if err := checkArmStarvation(name, key, op, field, resolve); err != nil {
				return err
			}
		}
		for _, w := range writeOnlyCoverageWarnings(name, arm.Coverage) {
			slog.Warn(w)
		}
	}
	return nil
}

// writeRenderPairs maps a write-side coverage field to the render-side
// sibling that proves the mechanism reached the prompt — the quantity
// a prompt-level claim actually needs. Write counters increment on
// commit regardless of whether any render ever selects the entry, so a
// write-only min_ can be satisfied while the prefix never changes.
var writeRenderPairs = map[string]string{
	"checkpoints.written":  "checkpoints.rendered",
	"digests.written":      "digests.rendered",
	"hydration.seeds":      "hydration.rendered",
	"hydration.plan_seeds": "hydration.rendered",
}

// writeOnlyCoverageWarnings flags arm coverage that asserts a write-
// side counter without its render-side sibling — advisory, since a
// write-only predicate is legitimate when the question is about the
// generation path itself rather than prompt inclusion.
func writeOnlyCoverageWarnings(armName string, cov Coverage) []string {
	var warnings []string
	for key := range cov {
		op, field, err := ParseArmCoverageKey(key)
		if err != nil || op != "min" {
			continue
		}
		rendered, ok := writeRenderPairs[field]
		if !ok {
			continue
		}
		if _, has := cov["min_"+rendered]; has {
			continue
		}
		warnings = append(warnings, fmt.Sprintf(
			"Arm %q coverage %q asserts writes, not prompt inclusion — "+
				"a run can commit entries that never render; add min_%s if the claim is prompt-level",
			armName, key, rendered))
	}
	return warnings
}

// starvationRule is one requirement an arm's resolved options must
// satisfy for a coverage field's counter to be reachable. ok receives
// the option resolver; unknown options must pass — the check only
// rejects what it can prove starves.
type starvationRule struct {
	desc string
	ok   func(resolve func(string) (any, bool)) bool
}

// boolOn requires a boolean option to resolve true.
func boolOn(opt string) starvationRule {
	return starvationRule{opt, func(resolve func(string) (any, bool)) bool {
		v, known := resolve(opt)
		b, _ := v.(bool)
		return !known || b
	}}
}

// boolOff requires a boolean option to resolve false — the "would
// have fired" measurement rows only exist in the flag-off arm.
func boolOff(opt string) starvationRule {
	return starvationRule{opt + "=false", func(resolve func(string) (any, bool)) bool {
		v, known := resolve(opt)
		b, _ := v.(bool)
		return !known || !b
	}}
}

// modeIs requires a string option to resolve to one of the accepted
// values.
func modeIs(opt string, modes ...string) starvationRule {
	return starvationRule{opt + "=" + strings.Join(modes, "|"), func(resolve func(string) (any, bool)) bool {
		v, known := resolve(opt)
		if !known {
			return true
		}
		s, _ := v.(string)
		return slices.Contains(modes, s)
	}}
}

// generatesEntries requires the sidecar generator to be reachable —
// checkpoints and digests skip outright under notebook_generate=never.
// An absent value resolves to the code default ("always"), so the
// rule passes unknown/nil rather than the restrictive modeIs read.
var generatesEntries = starvationRule{
	"notebook_generate != never",
	func(resolve func(string) (any, bool)) bool {
		v, known := resolve("notebook_generate")
		if !known {
			return true
		}
		s, _ := v.(string)
		return s != "never"
	},
}

// notebookRecallTool is internal/agent/tools/notebook's
// RecallToolName — the package boundary can't import it.
const notebookRecallTool = "notebook_recall"

// disablesTool reports whether a resolved disabled_tools value lists
// name. JSON unmarshals the option as []any; test fixtures may build
// it as []string.
func disablesTool(v any, name string) bool {
	switch l := v.(type) {
	case []string:
		return slices.Contains(l, name)
	case []any:
		return slices.Contains(l, any(name))
	}
	return false
}

// recallToolLive requires the recall tool to stay registered —
// disabled_tools:[recall] removes every pointer-resolving counter's
// only writer.
var recallToolLive = starvationRule{
	"recall tool enabled (disabled_tools must not list it)",
	func(resolve func(string) (any, bool)) bool {
		v, known := resolve("disabled_tools")
		return !known || !disablesTool(v, notebookRecallTool)
	},
}

// priorTurnsRecallLive is the conditional form for prior_turns.* and
// digests.*: stub/digest print recall pointers and die without the
// tool, while summarize renders entries inline and doesn't need it.
// The mode constants are internal/agent's priorTurns* strings — kept
// in sync with internal/agent/prior_turns.go; the package boundary
// can't import them.
var priorTurnsRecallLive = starvationRule{
	"notebook_prior_turns=stub|digest need the recall tool enabled",
	func(resolve func(string) (any, bool)) bool {
		v, known := resolve("notebook_prior_turns")
		if !known {
			return true
		}
		s, _ := v.(string)
		if s != "stub" && s != "digest" {
			return true
		}
		dt, known := resolve("disabled_tools")
		return !known || !disablesTool(dt, notebookRecallTool)
	},
}

// segmentFoldLive is the mode gate for
// prior_turns.segments_collapsed (#509): every mode but summarize
// carries a foldable shape — verbatim coerces to stub under
// fold_segments the same way it does under fold_turns — and an
// explicit summarize never computes the segment set at all, so a
// min_ predicate on it starves by construction.
var segmentFoldLive = starvationRule{
	"notebook_prior_turns!=summarize (segments never fold under summarize)",
	func(resolve func(string) (any, bool)) bool {
		v, known := resolve("notebook_prior_turns")
		if !known {
			return true
		}
		s, _ := v.(string)
		return s != "summarize"
	},
}

// referentFloorLive passes unless memory_params explicitly zeroes
// referent_rate_floor — the shipped default (0.6) keeps the gate
// live, so an absent overlay means "armed", while floor=0 disables
// the gate outright and no render can carry a verdict (#341).
var referentFloorLive = starvationRule{
	"memory_params.referent_rate_floor absent or > 0",
	func(resolve func(string) (any, bool)) bool {
		mp, known := resolve("memory_params")
		if !known {
			return true
		}
		m, _ := mp.(map[string]any)
		switch n := m["referent_rate_floor"].(type) {
		case int:
			return n > 0
		case float64:
			return n > 0
		}
		// Key absent inside a present overlay = default floor.
		return true
	},
}

// resolverCallsLive requires the L3 consult budget — memory_params
// is a nested options map; absent or resolver_calls=0 means the
// resolver gate never opens and no render can carry a stamp.
var resolverCallsLive = starvationRule{
	"memory_params.resolver_calls > 0",
	func(resolve func(string) (any, bool)) bool {
		mp, known := resolve("memory_params")
		if !known {
			return false
		}
		m, _ := mp.(map[string]any)
		// JSON-decoded manifests land as float64; Go fixtures as int.
		switch n := m["resolver_calls"].(type) {
		case int:
			return n > 0
		case float64:
			return n > 0
		}
		return false
	},
}

// reconcileGateOff passes when either layer of the reconcile gate —
// failure_memory itself or the failure_memory_edges sub-flag —
// resolves off, since gated rows record under either arm shape.
// Only a both-on arm starves the outcome.
var reconcileGateOff = starvationRule{
	"failure_memory=false or failure_memory_edges=false",
	func(resolve func(string) (any, bool)) bool {
		fm, _ := resolve("failure_memory")
		fme, _ := resolve("failure_memory_edges")
		fmOn, _ := fm.(bool)
		fmeOn, _ := fme.(bool)
		return !fmOn || !fmeOn
	},
}

// edgeOutcomeTable enumerates the (edge, outcome) pairs the
// scan/resolve/carrier machinery in run_edges.go can produce — a
// pair not listed can never appear in edge_firings and starves
// regardless of options. coverage.go's field registration iterates
// this table, so unreachable pairs fail parse with "unknown field";
// the check below is the same verdict expressed as a starvation rule
// for any field registered by a path that skips the table.
// Reachability:
//   - cancelled: mid-scan ctx kill — every edge, flag-independent.
//   - deferred/exhausted: contention loser or spent repair budget —
//     needs a firing trigger, so flag-on for stall/burn-watch.
//   - gated/suppressed/headless-degraded: stall/verify-loop/
//     burn-watch hints — verification/todos never set hints.
//     Reconcile sets gated under failure_memory=off, suppressed when
//     every qualifying row was already flagged this session; cleared
//     is its sessionState carrier ride.
//   - cleared: a !fire trigger with no hint (verification resolving
//     clean), or a sessionState carrier ride (todos, reconcile) —
//     stall, verify-loop, and burn-watch are step-bound and always
//     fire-or-hint, so they never clear.
var edgeOutcomeTable = map[string]map[string]bool{
	"verification": {"fired": true, "cleared": true, "cancelled": true, "deferred": true, "exhausted": true},
	"todos":        {"fired": true, "cleared": true, "cancelled": true, "deferred": true, "exhausted": true},
	"stall":        {"fired": true, "gated": true, "headless-degraded": true, "cancelled": true, "deferred": true, "exhausted": true},
	"verify-loop":  {"fired": true, "gated": true, "headless-degraded": true, "cancelled": true, "deferred": true, "exhausted": true},
	"burn-watch":   {"fired": true, "gated": true, "suppressed": true, "headless-degraded": true, "cancelled": true, "deferred": true, "exhausted": true},
	"reconcile":    {"fired": true, "gated": true, "suppressed": true, "cleared": true, "cancelled": true, "deferred": true, "exhausted": true},
}

// armStarvationRules maps a coverage field to the option requirements
// that must hold for its counter to be reachable. map_calls is
// absent deliberately: tool-not-found attempts still count, so a
// flag-off arm can measure unprompted map reach — only the *_ok /
// *_index_unavailable / result_bytes fields are truly unreachable.
func armStarvationRules(field string) []starvationRule {
	switch field {
	case "call_metrics.map_calls_ok",
		"call_metrics.map_calls_index_unavailable",
		"call_metrics.map_result_bytes",
		// The wrong-pointer detector requires a successful map call
		// (analyze.go skips is_error records) — structurally zero
		// wherever map isn't registered.
		"call_metrics.wrong_pointer_events":
		return []starvationRule{boolOn("project_index")}
	}
	if strings.HasPrefix(field, "stub_stats.") {
		if field == "stub_stats.boundary_advances" {
			// Boundary moves count whenever the notebook prefix
			// renders — supersession and collapse are just two of
			// its writers; verbatim arms churn too.
			return []starvationRule{boolOn("notebook_enabled")}
		}
		return []starvationRule{boolOn("notebook_stub_superseded"), boolOn("notebook_enabled"), recallToolLive}
	}
	if edge, ok := strings.CutPrefix(field, "edge_firings."); ok {
		name, outcome, found := strings.Cut(edge, ".")
		if !found {
			return nil
		}
		if outcomes, known := edgeOutcomeTable[name]; !known || !outcomes[outcome] {
			// The (edge, outcome) pair never appears — the scan/
			// resolve/carrier machinery can't produce it in any
			// configuration, so no option resolves the starvation.
			return []starvationRule{{
				"a reachable edge_firings pair",
				func(func(string) (any, bool)) bool { return false },
			}}
		}
		if name != "stall" && name != "verify-loop" && name != "burn-watch" && name != "reconcile" {
			// verification/todos never consult the flag.
			return nil
		}
		// Stall, verify-loop, and burn-watch ride
		// ambiguity_clarification; reconcile rides failure_memory.
		flag := "ambiguity_clarification"
		if name == "reconcile" {
			flag = "failure_memory"
		}
		switch outcome {
		case "gated":
			if name == "reconcile" {
				return []starvationRule{reconcileGateOff}
			}
			return []starvationRule{boolOff(flag)}
		case "cancelled":
			// Mid-scan ctx kills are flag-independent.
			return nil
		default:
			// Flag-off triggers take the gated short-circuit
			// before resolve/contention — every other outcome
			// needs the flag on.
			rules := []starvationRule{boolOn(flag)}
			if name == "reconcile" {
				rules = append(rules, boolOn("failure_memory_edges"))
			}
			return rules
		}
	}
	if strings.HasPrefix(field, "checkpoints.") {
		return []starvationRule{boolOn("notebook_checkpoint"), boolOn("notebook_enabled"), generatesEntries}
	}
	if field == "request.notebook_bytes" {
		// The rendered notebook block only exists when the feature
		// is on — flag-off arms carry a structural 0.
		return []starvationRule{boolOn("notebook_enabled")}
	}
	if strings.HasPrefix(field, "hydration.") {
		return []starvationRule{boolOn("notebook_hydration"), boolOn("notebook_enabled")}
	}
	if field == "prior_turns.segments_collapsed" {
		// The segment-grain fold (#509) fires inside the open turn —
		// its gate is the fold flag and a fold-capable mode, plus
		// unconditional recall since its stubs always print
		// pointers (the verbatim coerced mode would slip the
		// conditional prior_turns recall check).
		return []starvationRule{boolOn("notebook_enabled"), boolOn("fold_segments"), segmentFoldLive, recallToolLive}
	}
	if strings.HasPrefix(field, "prior_turns.") {
		return []starvationRule{boolOn("notebook_enabled"), modeIs("notebook_prior_turns", "stub", "digest", "summarize"), priorTurnsRecallLive}
	}
	if strings.HasPrefix(field, "tail.") {
		// Every tail producer is flag-gated: a min_tail.* predicate
		// on the wrong arm starves by construction. Decisions and
		// open_failures need failure_memory; the other envelopes need
		// their own flags. Unknown tail fields get no rule — a future
		// tail.* key must opt into a gate, not inherit the wrong one.
		if strings.HasPrefix(field, "tail.decisions.") {
			// The whole decisions family — candidates, admitted,
			// reasons.*, settled.* — only exists under
			// failure_memory.
			return []starvationRule{boolOn("failure_memory")}
		}
		if strings.HasPrefix(field, "tail.resolver.") {
			return []starvationRule{resolverCallsLive}
		}
		if strings.HasPrefix(field, "tail.referent_gate.") {
			// The #296 rate gate only stamps when the referent
			// channel is armed AND its floor is nonzero — a
			// referent_memory-off arm or an explicit floor=0
			// produces no verdicts, so min_ would starve by
			// construction.
			return []starvationRule{boolOn("referent_memory"), referentFloorLive}
		}
		switch field {
		case "tail.sections.turn_context":
			return []starvationRule{modeIs("turn_context", "session")}
		case "tail.sections.ambiguity_gate":
			return []starvationRule{boolOn("ambiguity_clarification")}
		case "tail.sections.open_failures",
			"tail.sections.resolved_failures",
			"tail.sections.command_memory":
			// All three memory envelopes render only under
			// failure_memory — a min_ on an fm-off arm starves
			// structurally.
			return []starvationRule{boolOn("failure_memory")}
		case "tail.sections.referent_memory":
			return []starvationRule{boolOn("referent_memory")}
		case "tail.sections.session_memory":
			return []starvationRule{boolOn("session_memory")}
		}
		return nil
	}
	if strings.HasPrefix(field, "digests.") {
		return []starvationRule{boolOn("notebook_enabled"), modeIs("notebook_prior_turns", "digest"), priorTurnsRecallLive, generatesEntries}
	}
	if strings.HasPrefix(field, "recalls.") {
		return []starvationRule{boolOn("notebook_enabled"), recallToolLive}
	}
	if strings.HasPrefix(field, "pressure.") {
		// The gate only evaluates when the notebook render path runs
		// with the flag on — either off means the counter can never
		// move, so a min_ asserts an impossibility.
		return []starvationRule{boolOn("notebook_enabled"), boolOn("notebook_pressure_gate")}
	}
	return nil
}

// validateDecisionRule checks the #152 pre-committed stop rule:
// every metric it names must resolve in the closed registry (or the
// two arm-aggregate names), arms must name the compared pair, and
// thresholds must be sane — a rule that can't evaluate is a rule
// that can't stop post-hoc reading.
func (e *Experiment) validateDecisionRule() error {
	d := e.DecisionRule
	if d == nil {
		return nil
	}
	if strings.TrimSpace(d.Hypothesis) == "" {
		return fmt.Errorf("decision_rule.hypothesis is required — the free-text claim is the thing the structured criteria falsify")
	}
	if d.Primary == nil && d.Guardrail == nil {
		return fmt.Errorf("decision_rule requires a primary or guardrail criterion — a rule with no measurable claim is post-hoc freedom, not pre-registration")
	}
	if d.Estimand != "" && d.Estimand != EstimandConditional && d.Estimand != EstimandPopulation {
		return fmt.Errorf("decision_rule.estimand must be %q or %q, got %q",
			EstimandConditional, EstimandPopulation, d.Estimand)
	}
	if d.Estimand != "" && !d.OOD {
		// The estimand is the OOD read's variance model — on a
		// non-OOD rule it declares intent nothing honors, and the
		// stamped report would claim an inference target the
		// compare never priced (#518 review).
		return fmt.Errorf("decision_rule.estimand requires ood: true — the variance model only applies to held-out claims")
	}
	if d.OOD {
		switch resolvedEstimand(e) {
		case EstimandPopulation:
			// The population claim carries task-sampling
			// uncertainty — the resample must draw tasks, not
			// reps within them.
			if e.Resample != ResampleCluster {
				return fmt.Errorf("decision_rule.ood requires resample %q — a held-out claim must carry task-sampling uncertainty; stratified resampling conditions on the task set", ResampleCluster)
			}
		case EstimandConditional:
			// The conditional read fixes the task set — cluster
			// resampling would price task-sampling variance the
			// estimand doesn't contain and under-power every
			// endpoint.
			if e.Resample == ResampleCluster {
				return fmt.Errorf("decision_rule.estimand %q requires stratified resampling — cluster resampling prices task-sampling variance the fixed-task estimand doesn't contain", EstimandConditional)
			}
		}
	}
	if d.OOD {
		// The held-out read sizes its task count against the
		// declared endpoints (#389): a primary min_improvement
		// (efficiency or pass superiority) or a pass_rate guardrail
		// min_delta (non-inferiority margin). A rule that declares
		// OOD but no sizable claim can't be powered — refuse it at
		// load, not at compare.
		sizable := d.Primary != nil && d.Primary.MinImprovement > 0 ||
			d.Guardrail != nil && d.Guardrail.Metric == "pass_rate" && d.Guardrail.MinDelta != 0
		if !sizable {
			return fmt.Errorf("decision_rule.ood requires a sizable endpoint — a primary min_improvement or a pass_rate guardrail min_delta; the OOD task count prices against the declared margin and effect (#389)")
		}
	}
	checkArms := func(kind, arm, vs string) error {
		if _, ok := e.Arms[arm]; !ok {
			return fmt.Errorf("decision_rule.%s.arm %q names no arm in this experiment", kind, arm)
		}
		if _, ok := e.Arms[vs]; !ok {
			return fmt.Errorf("decision_rule.%s.vs %q names no arm in this experiment", kind, vs)
		}
		if arm == vs {
			return fmt.Errorf("decision_rule.%s compares arm %q against itself", kind, arm)
		}
		// The endpoint reads (ArmTotals, evalDecisionRule) treat an
		// arm's records as replicates — a best_of_k arm's k trials
		// aren't. Refused upstream by Compare today; refused here
		// so a future read path can't inherit the trap (#405).
		if e.Arms[arm].BestOfK != nil || e.Arms[vs].BestOfK != nil {
			return fmt.Errorf("decision_rule.%s endpoints can't name a best_of_k arm — its trials aren't replicates; read it via CompareBestOfK", kind)
		}
		return nil
	}
	// ruleMetricKnown resolves the metric namespace: the paired
	// registry plus the two arm-aggregate names — pass_rate (the
	// conclusive-rate read) and tokens_to_done (the ArmTotals
	// cost-per-pass). Aggregates carry intervals only under
	// resample "cluster"; stratified evaluates them on the point —
	// the docstrings carry that limit.
	ruleMetricKnown := func(kind, metric string) error {
		switch metric {
		case "pass_rate":
			return nil
		case "tokens_to_done":
			if e.CostWeights == nil {
				return fmt.Errorf("decision_rule.%s.metric %q requires cost_weights — tokens-to-done is unpriceable without them", kind, metric)
			}
			return nil
		}
		if _, err := primaryMetricFunc(e, metric); err != nil {
			return fmt.Errorf("decision_rule.%s.metric: %w", kind, err)
		}
		return nil
	}
	// ruleDirection resolves the claimed improvement direction —
	// required on registry metrics (recalls.* and saved_bytes run
	// either way), implied for the aggregate names: pass_rate is
	// always "increase", tokens_to_done always "decrease". An
	// explicit contradicting direction is rejected rather than
	// silently reinterpreted.
	ruleDirection := func(kind, metric, dir string) (string, error) {
		implied := ""
		switch metric {
		case "pass_rate":
			implied = PrimaryIncrease
		case "tokens_to_done":
			implied = PrimaryDecrease
		}
		if dir == "" {
			if implied == "" {
				return "", fmt.Errorf("decision_rule.%s.direction is required for registry metric %q — the claimed direction is the claim", kind, metric)
			}
			return implied, nil
		}
		if dir != PrimaryIncrease && dir != PrimaryDecrease {
			return "", fmt.Errorf("decision_rule.%s.direction must be %q or %q, got %q", kind, PrimaryIncrease, PrimaryDecrease, dir)
		}
		if implied != "" && dir != implied {
			return "", fmt.Errorf("decision_rule.%s.direction %q contradicts %q — %s improvement is always %s", kind, dir, metric, metric, implied)
		}
		return dir, nil
	}
	if p := d.Primary; p != nil {
		if err := checkArms("primary", p.Arm, p.Vs); err != nil {
			return err
		}
		if err := ruleMetricKnown("primary", p.Metric); err != nil {
			return err
		}
		dir, err := ruleDirection("primary", p.Metric, p.Direction)
		if err != nil {
			return err
		}
		p.Direction = dir // Implied directions resolve once, at load.
		if p.MinImprovement < 0 {
			return fmt.Errorf("decision_rule.primary.min_improvement must be >= 0, got %g", p.MinImprovement)
		}
	}
	if g := d.Guardrail; g != nil {
		if g.Arm == "" {
			g.Arm = ArmTreatment
		}
		if g.Vs == "" {
			g.Vs = ArmControl
		}
		if err := checkArms("guardrail", g.Arm, g.Vs); err != nil {
			return err
		}
		if err := ruleMetricKnown("guardrail", g.Metric); err != nil {
			return err
		}
		dir, err := ruleDirection("guardrail", g.Metric, g.Direction)
		if err != nil {
			return err
		}
		g.Direction = dir
	}
	return nil
}

// armOptionResolver resolves only the arm's literal options — an
// absent key reports unknown so load-time validation can't flag what
// flags.json might enable.
func armOptionResolver(arm Arm) func(string) (any, bool) {
	return func(opt string) (any, bool) {
		v, ok := arm.Config.Options[opt]
		return v, ok
	}
}

// checkUnderPressureGate rejects notebook_generate=under_pressure
// where the pressure gate resolves off — the latch is the only
// SetPressure caller, so generation can never run and the arm is a
// silent never. An undeclared context_window degenerates the same
// way, but the window lives on the model manifest, not the arm —
// uncheckable here.
func checkUnderPressureGate(armName string, resolve func(string) (any, bool)) error {
	g, _ := resolve("notebook_generate")
	if s, _ := g.(string); s != "under_pressure" {
		return nil
	}
	pg, known := resolve("notebook_pressure_gate")
	if b, _ := pg.(bool); !known || b {
		return nil
	}
	return fmt.Errorf("arm %q: notebook_generate=under_pressure needs notebook_pressure_gate on — the gate can never latch, so generation never runs", armName)
}

// checkArmStarvation rejects min_ predicates that can't measure what
// they claim — flag-gated fields whose gating option resolves off,
// and question_* counters: the question tool is interactive-only, so
// headless eval calls only ever register as is_error tool-not-found
// attempts — a min_ asserts hallucination, not firing. resolve
// reports (value, known); rules pass unknown options so the check
// only rejects what it can prove starves.
func checkArmStarvation(armName, key, op, field string, resolve func(string) (any, bool)) error {
	if op != "min" {
		return nil
	}
	if strings.HasPrefix(field, "call_metrics.question_") {
		return fmt.Errorf("arm %q coverage %q: the question tool is interactive-only — headless calls only register as is_error, so a min_ asserts a hallucination", armName, key)
	}
	for _, req := range armStarvationRules(field) {
		if !req.ok(resolve) {
			return fmt.Errorf("arm %q coverage %q: %s needs %s — every run starves", armName, key, field, req.desc)
		}
	}
	return nil
}

// flagCodeDefaults mirror the Options helper defaults for the flag-
// gated coverage counters — the last resolution step when neither the
// arm nor the flags manifest names the key. Keep in sync with the
// config defaults — the parity test asserts it (a shipped default
// flip that misses this map silently mislabels baseline keys and
// under-rejects gated predicates; the #205 notebook flip did both
// until the 10-09 review caught the drift).
var flagCodeDefaults = map[string]bool{
	"notebook_enabled":         false,
	"notebook_stub_superseded": false,
	"fold_turns":               false,
	"fold_segments":            false,
	"notebook_checkpoint":      false,
	"notebook_hydration":       true,
	"notebook_pressure_gate":   true,
	"project_index":            false,
	"ambiguity_clarification":  false,
	"enforce_context_window":   false,
	"disable_auto_summarize":   false,
	// failure_memory_edges defaults on — without this entry an
	// unnamed flag resolves nil=true (off) and reconcile's firing
	// rules would wrongly starve arms that omit it.
	"failure_memory_edges": true,
}

// ValidateArmCoverageResolved re-runs the starvation check against
// fully resolved options — arm option, then flags.json default, then
// the code default. This catches the likelier footgun the load-time
// check can't see: a firing assertion on an arm that omits the flag
// entirely (notebook_stub_superseded defaults false).
func ValidateArmCoverageResolved(e *Experiment, manifest *FlagsManifest) error {
	resolveFor := func(arm Arm) func(string) (any, bool) {
		return func(opt string) (any, bool) {
			if v, ok := arm.Config.Options[opt]; ok {
				return v, true
			}
			if manifest != nil {
				if v, ok := manifest.Defaults[opt]; ok {
					return v, true
				}
			}
			if d, ok := flagCodeDefaults[opt]; ok {
				return d, true
			}
			// An unnamed flag resolves to its code default — off
			// for bools, verbatim for notebook_prior_turns — and
			// either way the gated counter is unreachable.
			return nil, true
		}
	}
	// A flag-gated primary on an arm where the gate resolves off
	// produces structurally-zero samples — the reported Δ measures
	// whether the flag exists, not whether it helped.
	if e.Primary != nil {
		for _, req := range armStarvationRules(e.Primary.Metric) {
			for name, arm := range e.Arms {
				if !req.ok(resolveFor(arm)) {
					return fmt.Errorf("primary metric %q needs %s on arm %q — its samples are structural zeros, not a comparison", e.Primary.Metric, req.desc, name)
				}
			}
		}
	}
	for name, arm := range e.Arms {
		if err := checkUnderPressureGate(name, resolveFor(arm)); err != nil {
			return err
		}
		for key := range arm.Coverage {
			op, field, err := ParseArmCoverageKey(key)
			if err != nil {
				return fmt.Errorf("arm %q coverage %q: %w", name, key, err)
			}
			if err := checkArmStarvation(name, key, op, field, resolveFor(arm)); err != nil {
				return err
			}
		}
	}
	return nil
}

// coverageTurnCeiling gives the deterministic maximum a coverage field
// can reach on a trajectory of n TASK turns — (ceil, true, why) when a
// bound is expressible in turn count, false when it isn't. The bound
// is deterministic, not structural: edge repair retries persist as
// user messages, each gets its own Run, and a repair after the last
// task turn has Before=n — so the session can produce up to ~3n
// collapsible turns. Repair firing is model-dependent, so a min_
// predicate can never rely on it: the ceiling rejects what the task
// turns alone can't guarantee.
func coverageTurnCeiling(field string, turns int) (ceil int, bounded bool, why string) {
	switch field {
	case "prior_turns.turns_collapsed":
		// A turn collapses only at a LATER run's frozen render — the
		// last task turn has no guaranteed later run. Summarize mode
		// lowers the practical ceiling further (a covered turn with
		// no entries renders verbatim), but the count can't see
		// entry-emptiness.
		return max(turns-1, 0), true, "the last task turn has no guaranteed later run (repair turns can render it but min_ can't rely on them)"
	case "digests.written":
		// The run-end pass digests the just-finished turn too, so
		// every task turn is digestible. The HasFinishedToolCall
		// floor — a tool-free turn never digests — is invisible to
		// the count.
		return turns, true, "one digest per turn (repair turns can add more but aren't guaranteed)"
	case "prior_turns.events_collapsed", "digests.rendered", "checkpoints.rendered", "recalls.prior_turn_result":
		// Not turn-bounded above zero, but with fewer than two task
		// turns no GUARANTEED prior turn exists — a repair retry on
		// a 1-turn trajectory creates one, but a min_ predicate
		// can't rely on it. Any positive min_ starves.
		if turns < 2 {
			return 0, true, "no guaranteed prior turn below 2 task turns (repair retries can create one but min_ can't rely on them)"
		}
	}
	return 0, false, ""
}

// ValidateArmCoverageVsCorpus rejects min_ predicates that exceed what
// a selected trajectory can ever produce — the starvation class
// checkArmStarvation can't see because trajectory turn counts only
// exist after corpus selection. A ceiling violation starves every run
// of that trajectory into inconclusive, forever.
func ValidateArmCoverageVsCorpus(e *Experiment, trajs []*Trajectory) error {
	var problems []string
	for _, t := range trajs {
		n := len(t.Task.Turns)
		for name, arm := range e.Arms {
			for key, v := range arm.Coverage {
				op, field, err := ParseArmCoverageKey(key)
				if err != nil {
					continue // Load-time validation reports the bad key.
				}
				if strings.HasPrefix(field, "warm_start.") && len(t.PriorSessions) == 0 && len(t.SeedCommands) == 0 {
					problems = append(problems, fmt.Sprintf("arm %q coverage %q: warm_start.* requires seeding on trajectory %q — a cold run carries no seeding ledger", name, key, t.ID))
					continue
				}
				if op != "min" {
					continue
				}
				ceil, bounded, why := coverageTurnCeiling(field, n)
				if !bounded || v <= float64(ceil) {
					continue
				}
				problems = append(problems, fmt.Sprintf("arm %q coverage %s=%v exceeds trajectory %q ceiling %d (%d turns; %s)", name, key, v, t.ID, ceil, n, why))
			}
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("coverage unachievable: %s", strings.Join(problems, "; "))
	}
	return nil
}

// corpusRefineRe parses a "@key<op>N" selector refinement.
var corpusRefineRe = regexp.MustCompile(`^(min_turns|max_turns)(>=|<=)(\d+)$`)

// parseCorpusSelector splits a corpus selector into its base — a glob
// or "band:<name>" — and any turn-count refinements. "@min_turns>=N"
// and "@max_turns<=N" filter the base's matches by trajectory turn
// count, so a broad selector like "*" stays usable when short
// trajectories would starve an arm's min_ predicate against
// ValidateArmCoverageVsCorpus (#113). Unknown keys or wrong-direction
// operators are errors: a silently ignored refinement would select
// trajectories the experiment can't run.
func parseCorpusSelector(sel string) (base string, minTurns, maxTurns int, err error) {
	minTurns, maxTurns = -1, -1
	parts := strings.Split(sel, "@")
	base = parts[0]
	for _, clause := range parts[1:] {
		m := corpusRefineRe.FindStringSubmatch(clause)
		if m == nil {
			return "", 0, 0, fmt.Errorf("corpus selector %q: unsupported refinement %q — want @min_turns>=N or @max_turns<=N", sel, clause)
		}
		n, _ := strconv.Atoi(m[3])
		switch m[1] {
		case "min_turns":
			if m[2] != ">=" {
				return "", 0, 0, fmt.Errorf("corpus selector %q: min_turns takes >=, not %s", sel, m[2])
			}
			minTurns = n
		case "max_turns":
			if m[2] != "<=" {
				return "", 0, 0, fmt.Errorf("corpus selector %q: max_turns takes <=, not %s", sel, m[2])
			}
			maxTurns = n
		}
	}
	return base, minTurns, maxTurns, nil
}

// turnCountOK reports whether a trajectory's turn count satisfies the
// selector refinements; -1 marks an unset bound.
func turnCountOK(t *Trajectory, minTurns, maxTurns int) bool {
	n := len(t.Task.Turns)
	return (minTurns < 0 || n >= minTurns) && (maxTurns < 0 || n <= maxTurns)
}

// SelectCorpus resolves the corpus selector against loaded trajectories
// and band state. Quarantined trajectories are excluded even under "*".
func SelectCorpus(corpus map[string]*Trajectory, bands *Bands, selectors []string) ([]*Trajectory, error) {
	return selectCorpus(corpus, bands, selectors, false)
}

// selectCorpus with includeQuarantined=true is used by the quarantine
// pass itself — a quarantined trajectory must be selectable for
// re-validation; it just can't be gated on.
func selectCorpus(corpus map[string]*Trajectory, bands *Bands, selectors []string, includeQuarantined bool) ([]*Trajectory, error) {
	want := make(map[string]bool)
	for _, sel := range selectors {
		base, minTurns, maxTurns, err := parseCorpusSelector(sel)
		if err != nil {
			return nil, err
		}
		if rest, ok := strings.CutPrefix(base, "band:"); ok {
			band := Band(rest)
			for id, t := range corpus {
				if bands.Band(id) == band && (band != BandQuarantined || includeQuarantined) && turnCountOK(t, minTurns, maxTurns) {
					want[id] = true
				}
			}
			continue
		}
		// Glob over trajectory ids. "matched" tracks the base glob —
		// a refinement that empties the selection is a valid result,
		// not a selector typo.
		matched := false
		for id, t := range corpus {
			ok, err := filepath.Match(base, id)
			if err != nil {
				return nil, fmt.Errorf("corpus selector %q: %w", sel, err)
			}
			if ok {
				matched = true
				if turnCountOK(t, minTurns, maxTurns) {
					want[id] = true
				}
			}
		}
		if !matched && base != "*" {
			return nil, fmt.Errorf("corpus selector %q matched no trajectories", sel)
		}
	}
	var out []*Trajectory
	for id, t := range corpus {
		if bands.Band(id) == BandQuarantined && !includeQuarantined {
			continue
		}
		if want[id] {
			out = append(out, t)
		}
	}
	slices.SortFunc(out, func(a, b *Trajectory) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// ContentHash scopes samples to the corpus revision: p̂ is conditional
// on check.sh, trajectory.json, the fixture, and the patches as much as
// on the model. Any change re-keys the baseline like a re-pin. Refs are
// the trajectory's declared external content — a fixture dir or check
// script shared via "../" lives outside the trajectory dir but is part
// of the scored revision, so the hash follows the reference. Refs
// resolving inside trajDir are already covered and dedupe away.
func ContentHash(trajDir string, refs ...string) (string, error) {
	h := sha256.New()
	var files []string
	seen := map[string]bool{}
	add := func(root string) error {
		info, err := os.Stat(root)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			if !seen[root] {
				seen[root] = true
				files = append(files, root)
			}
			return nil
		}
		return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || seen[path] {
				return nil
			}
			seen[path] = true
			files = append(files, path)
			return nil
		})
	}
	if err := add(trajDir); err != nil {
		return "", fmt.Errorf("walk trajectory dir: %w", err)
	}
	for _, ref := range refs {
		if err := add(ref); err != nil {
			return "", fmt.Errorf("hash referenced path %s: %w", ref, err)
		}
	}
	slices.Sort(files)
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return "", fmt.Errorf("hash %s: %w", f, err)
		}
		rel, _ := filepath.Rel(trajDir, f)
		h.Write([]byte(rel))
		h.Write([]byte{0})
		h.Write(data)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}

// trajContentRefs resolves a trajectory's declared external content —
// the fixture dir and check script — to paths ContentHash can fold in.
// Declared paths are relative to the trajectory dir and may escape it
// via "../" when cells share one fixture and one check.
func trajContentRefs(trajDir string, t *Trajectory) []string {
	var refs []string
	if t.StartState.FixtureDir != "" {
		refs = append(refs, filepath.Join(trajDir, t.StartState.FixtureDir))
	}
	if t.Check.Script != "" {
		refs = append(refs, filepath.Join(trajDir, t.Check.Script))
	}
	if t.Check.SeedScript != "" {
		refs = append(refs, filepath.Join(trajDir, t.Check.SeedScript))
	}
	return refs
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
