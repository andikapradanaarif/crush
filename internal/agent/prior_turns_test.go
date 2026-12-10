package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"charm.land/catwalk/v3/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/csync"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/notebook"
	"github.com/stretchr/testify/require"
)

// renderedCall returns the rendered tool-call part for id.
func renderedCall(t *testing.T, history []fantasy.Message, id string) fantasy.ToolCallPart {
	t.Helper()
	for _, m := range history {
		for _, p := range m.Content {
			if tc, ok := p.(fantasy.ToolCallPart); ok && tc.ToolCallID == id {
				return tc
			}
		}
	}
	t.Fatalf("tool call %s missing from rendered history", id)
	return fantasy.ToolCallPart{}
}

// renderedResult returns the rendered result part paired with call id.
func renderedResult(t *testing.T, history []fantasy.Message, id string) fantasy.ToolResultPart {
	t.Helper()
	for _, m := range history {
		for _, p := range m.Content {
			if tr, ok := p.(fantasy.ToolResultPart); ok && tr.ToolCallID == id {
				return tr
			}
		}
	}
	t.Fatalf("tool result %s missing from rendered history", id)
	return fantasy.ToolResultPart{}
}

// renderedResultText returns the rendered text (or error text) of the
// tool result paired with call id.
func renderedResultText(t *testing.T, history []fantasy.Message, id string) string {
	t.Helper()
	for _, m := range history {
		for _, p := range m.Content {
			tr, ok := p.(fantasy.ToolResultPart)
			if !ok || tr.ToolCallID != id {
				continue
			}
			switch out := tr.Output.(type) {
			case fantasy.ToolResultOutputContentText:
				return out.Text
			case fantasy.ToolResultOutputContentError:
				return out.Error.Error()
			}
		}
	}
	t.Fatalf("tool result %s missing from rendered history", id)
	return ""
}

// renderedText concatenates every rendered text part.
func renderedText(history []fantasy.Message) string {
	var out string
	for _, m := range history {
		for _, p := range m.Content {
			if tp, ok := p.(fantasy.TextPart); ok {
				out += tp.Text + "\n"
			}
		}
	}
	return out
}

// renderedReasoning concatenates every rendered reasoning part.
func renderedReasoning(history []fantasy.Message) string {
	var out string
	for _, m := range history {
		for _, p := range m.Content {
			if rp, ok := p.(fantasy.ReasoningPart); ok {
				out += rp.Text + "\n"
			}
		}
	}
	return out
}

// reasoningPartsForCall returns the reasoning parts rendered on the
// assistant message carrying tool call id.
func reasoningPartsForCall(t *testing.T, history []fantasy.Message, id string) []fantasy.ReasoningPart {
	t.Helper()
	for _, m := range history {
		var parts []fantasy.ReasoningPart
		for _, p := range m.Content {
			if rp, ok := p.(fantasy.ReasoningPart); ok {
				parts = append(parts, rp)
			}
			if tc, ok := p.(fantasy.ToolCallPart); ok && tc.ToolCallID == id {
				return parts
			}
		}
	}
	t.Fatalf("tool call %s missing from rendered history", id)
	return nil
}

// failEntryGen keeps segments unprocessed forever — the persistent
// small-model outage the collapse gate must degrade through.
type failEntryGen struct{}

func (failEntryGen) Generate(context.Context, string, []notebook.EntryInput) ([]notebook.GeneratedEntry, error) {
	return nil, errors.New("generation failed")
}

func (failEntryGen) GenerateCheckpoint(context.Context, string, string) (notebook.GeneratedEntry, error) {
	return notebook.GeneratedEntry{}, errors.New("generation failed")
}

func (failEntryGen) GenerateDigest(context.Context, string, string) (notebook.GeneratedEntry, error) {
	return notebook.GeneratedEntry{}, errors.New("generation failed")
}

// priorTurnFixture stores turn 0 — a user prompt, an assistant step
// with reasoning plus a bash pair and a question pair, and a closing
// answer — followed by the next turn's user message.
func priorTurnFixture(t *testing.T, svc message.Service, sessionID string) []message.Message {
	t.Helper()
	mkMsg(t, svc, sessionID, message.User, message.TextContent{Text: "first prompt"})
	mkMsg(t, svc, sessionID, message.Assistant,
		message.TextContent{Text: "investigating"},
		message.ReasoningContent{Thinking: "deep thoughts", ThoughtSignature: "sig", ToolID: "tc-bash"},
		message.ReasoningContent{Thinking: "signed for question", ThoughtSignature: "sig-q", ToolID: "tc-q"},
		message.ToolCall{ID: "tc-bash", Name: "bash", Input: `{"command":"cat big.go"}`, Finished: true},
		message.ToolCall{ID: "tc-q", Name: "question", Input: `{"questions":[{"type":"yes_no","question":"proceed?"}]}`, Finished: true},
		message.ToolCall{ID: "tc-web", Name: "web_search", Input: `{"query":"golang generics"}`, ProviderExecuted: true, Finished: true},
		message.ToolCall{ID: "tc-shot", Name: "view", Input: `{"file_path":"shot.png"}`, Finished: true},
	)
	mkMsg(t, svc, sessionID, message.Tool,
		message.ToolResult{ToolCallID: "tc-bash", Name: "bash", Content: bigContent(), IsError: true},
		message.ToolResult{ToolCallID: "tc-q", Name: "question", Content: "yes — proceed"},
		message.ToolResult{ToolCallID: "tc-web", Name: "web_search", Content: "search result payload"},
		message.ToolResult{ToolCallID: "tc-shot", Name: "view", Content: "screenshot", Data: "aGVsbG8=", MIMEType: "image/png"},
	)
	// A reasoning-only assistant message: collapse must drop it whole
	// rather than emit an empty bubble.
	mkMsg(t, svc, sessionID, message.Assistant,
		message.ReasoningContent{Thinking: "unsigned musing"})
	mkMsg(t, svc, sessionID, message.Assistant, message.TextContent{Text: "turn zero answer"})
	mkMsg(t, svc, sessionID, message.User, message.TextContent{Text: "second prompt"})
	msgs, err := svc.List(t.Context(), sessionID)
	require.NoError(t, err)
	return msgs
}

// A runtime disabled_tools: [recall] strips the recovery path the
// collapse stubs point at — the render must degrade to verbatim rather
// than emit recall("result:<id>") pointers to a tool the agent lacks.
func TestPreparePrompt_NoCollapseWithoutRecall(t *testing.T) {
	t.Parallel()

	a, svc, _, sessionID := newSegmentTestAgent(t, echoEntryGen{})
	a.priorTurns = priorTurnsStub
	// The fixture seeds recall+search; strip both like a live reload
	// disabling them.
	a.tools = csync.NewSliceFrom([]fantasy.AgentTool{&fakeTool{name: "view"}})
	msgs := priorTurnFixture(t, svc, sessionID)
	ctx := t.Context()
	a.detectSegments(ctx, sessionID, msgs)

	collapse := a.newTurnCollapse(1)
	history, _ := a.preparePrompt(ctx, msgs, false, false, collapse, false)

	// Pin eligibility: turn 0 IS covered — the verbatim render must
	// come from the recall gate, not an empty collapse set.
	require.NotEmpty(t, collapse.Set)
	res := renderedResultText(t, history, "tc-bash")
	require.NotContains(t, res, `notebook_recall("result:`)
	require.Contains(t, res, "file content line")
	call := renderedCall(t, history, "tc-bash")
	require.NotContains(t, call.Input, "_collapsed")
}

func TestPreparePrompt_CollapsesCoveredPriorTurn(t *testing.T) {
	t.Parallel()

	a, svc, _, sessionID := newSegmentTestAgent(t, echoEntryGen{})
	a.priorTurns = priorTurnsStub
	msgs := priorTurnFixture(t, svc, sessionID)
	ctx := t.Context()
	// First pass fires coverage; the render's own pass observes the
	// committed rows.
	a.detectSegments(ctx, sessionID, msgs)

	// A run starting turn 1: only turn 0 is eligible for collapse.
	collapse := a.newTurnCollapse(1)
	history, _ := a.preparePrompt(ctx, msgs, false, false, collapse, false)

	// Call side: still a valid JSON object, never prose.
	call := renderedCall(t, history, "tc-bash")
	require.JSONEq(t, `{"_collapsed":"prior turn 0"}`, call.Input)
	require.Equal(t, "bash", call.ToolName)

	// Result side: constant stub text naming the turn and the recall
	// pointer — never claiming a digest exists.
	res := renderedResultText(t, history, "tc-bash")
	require.Contains(t, res, "prior turn 0")
	require.Contains(t, res, `notebook_recall("result:tc-bash")`)
	require.NotContains(t, res, "file content line")

	// The stub is informational — the replaced result's IsError flag
	// must not render it as an error.
	require.IsType(t, fantasy.ToolResultOutputContentText{},
		renderedResult(t, history, "tc-bash").Output)

	// A media result collapses to the text stub — the base64 payload
	// must not leak through as ToolResultOutputContentMedia.
	require.IsType(t, fantasy.ToolResultOutputContentText{},
		renderedResult(t, history, "tc-shot").Output)

	// A reasoning-only assistant message in a collapsed turn emits no
	// empty bubble.
	for _, m := range history {
		if m.Role == fantasy.MessageRoleAssistant {
			require.NotEmpty(t, m.Content)
		}
	}
	require.NotContains(t, renderedReasoning(history), "unsigned musing")

	// Reasoning bound to a collapsed call strips to presence — text
	// and signature shed with the turn, but the part itself stays so
	// strict OpenAI-compatible providers still see the
	// reasoning_content field. Reasoning bound to the exempt question
	// call keeps both thinking and signature: replaying a signed call
	// without its thought signature is a rejection mode.
	reasoning := renderedReasoning(history)
	require.NotContains(t, reasoning, "deep thoughts")
	require.Contains(t, reasoning, "signed for question")
	shell := false
	for _, rp := range reasoningPartsForCall(t, history, "tc-bash") {
		if rp.Text == "" && len(rp.ProviderOptions) == 0 {
			shell = true
		}
	}
	require.True(t, shell, "a presence-stripped reasoning part must ride the stubbed calls")

	// Provider-executed calls stay verbatim — typed server-tool inputs
	// may be schema-validated on replay.
	require.JSONEq(t, `{"query":"golang generics"}`, renderedCall(t, history, "tc-web").Input)
	require.Equal(t, "search result payload", renderedResultText(t, history, "tc-web"))

	// The conversation plane stays verbatim: user messages, assistant
	// text, and the question pair.
	text := renderedText(history)
	require.Contains(t, text, "first prompt")
	require.Contains(t, text, "second prompt")
	require.Contains(t, text, "turn zero answer")
	require.JSONEq(t, `{"questions":[{"type":"yes_no","question":"proceed?"}]}`,
		renderedCall(t, history, "tc-q").Input)
	require.Equal(t, "yes — proceed", renderedResultText(t, history, "tc-q"))

	// Stored events are untouched — the recall pointer can resolve.
	stored, err := svc.List(ctx, sessionID)
	require.NoError(t, err)
	var original string
	for _, m := range stored {
		for _, tr := range m.ToolResults() {
			if tr.ToolCallID == "tc-bash" {
				original = tr.Content
			}
		}
	}
	require.Contains(t, original, "file content line")
}

// The strict-provider contract end to end: a collapsed tool-call
// turn must serialize with reasoning_content present — DeepSeek and
// Kimi 400 the request when the field is missing, which is the
// multi-turn failure in #348.
func TestPreparePrompt_CollapsedTurnReasoningContentOnWire(t *testing.T) {
	t.Parallel()

	a, svc, _, sessionID := newSegmentTestAgent(t, echoEntryGen{})
	a.priorTurns = priorTurnsStub
	msgs := priorTurnFixture(t, svc, sessionID)
	ctx := t.Context()
	a.detectSegments(ctx, sessionID, msgs)

	collapse := a.newTurnCollapse(1)
	history, _ := a.preparePrompt(ctx, msgs, false, false, collapse, false)

	wire, _ := openaicompat.ToPromptFunc(fantasy.Prompt(history), "", "")
	seen := false
	for _, wmsg := range wire {
		raw, err := json.Marshal(wmsg)
		require.NoError(t, err)
		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &fields))
		if _, ok := fields["tool_calls"]; !ok {
			continue
		}
		seen = true
		require.Contains(t, fields, "reasoning_content")
		require.NotEqual(t, "null", strings.TrimSpace(string(fields["reasoning_content"])))
	}
	require.True(t, seen, "expected a collapsed assistant tool-call message")
}

// Stub collapse keeps every call — so every reasoning part survives
// too, stripped to presence: strict OpenAI-compatible providers
// reject a replayed tool-call turn missing reasoning_content, and the
// signatures bound to stubbed inputs must not replay falsified.
func TestCollapseAssistantForTurn_ReasoningStrippedToPresence(t *testing.T) {
	t.Parallel()

	m := message.Message{
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.ReasoningContent{Thinking: "unsigned turn thinking"},
			message.ReasoningContent{Thinking: "google-bound", ThoughtSignature: "gsig", ToolID: "tc-bash"},
			message.ReasoningContent{Thinking: "anthropic-bound", Signature: "asig", ToolID: "tc-bash"},
			message.ReasoningContent{Thinking: "exempt-bound", ThoughtSignature: "qsig", ToolID: "tc-q"},
			message.ToolCall{ID: "tc-bash", Name: "bash", Input: `{"command":"cat big.go"}`, Finished: true},
			message.ToolCall{ID: "tc-q", Name: "question", Input: `{"questions":[]}`, Finished: true},
		},
	}

	out, n := collapseAssistantForTurn(m, foldLabel(0, -1), priorTurnsStub)
	require.Equal(t, 1, n)
	rcs := make([]message.ReasoningContent, 0)
	for _, part := range out.Parts {
		if rc, ok := part.(message.ReasoningContent); ok {
			rcs = append(rcs, rc)
		}
	}
	require.Len(t, rcs, 4)
	// Unbound and non-exempt-bound parts keep their shell only.
	require.Empty(t, rcs[0].Thinking)
	require.Empty(t, rcs[1].Thinking)
	require.Empty(t, rcs[1].ThoughtSignature)
	require.Empty(t, rcs[1].ToolID)
	require.Empty(t, rcs[2].Thinking)
	require.Empty(t, rcs[2].Signature)
	// The exempt question call's bound reasoning stays verbatim —
	// replaying the signed call without it is a rejection mode.
	require.Equal(t, "exempt-bound", rcs[3].Thinking)
	require.Equal(t, "qsig", rcs[3].ThoughtSignature)
}

// Summarize drops non-question calls whole, but turn-level reasoning
// must ride any surviving question call stripped to presence — the
// strict-provider field contract applies there too.
func TestSummarizeAssistantForTurn_TurnLevelReasoningPresence(t *testing.T) {
	t.Parallel()

	m := message.Message{
		Role: message.Assistant,
		Parts: []message.ContentPart{
			message.ReasoningContent{Thinking: "turn thinking"},
			message.ReasoningContent{Thinking: "bound to dropped call", ToolID: "tc-bash"},
			message.ReasoningContent{Thinking: "signed for question", ThoughtSignature: "qsig", ToolID: "tc-q"},
			message.ToolCall{ID: "tc-bash", Name: "bash", Input: `{"command":"ls"}`, Finished: true},
			message.ToolCall{ID: "tc-q", Name: "question", Input: `{"questions":[]}`, Finished: true},
		},
	}

	out, n := summarizeAssistantForTurn(m)
	require.Equal(t, 1, n)
	rcs := make([]message.ReasoningContent, 0)
	calls := make([]message.ToolCall, 0)
	for _, part := range out.Parts {
		switch p := part.(type) {
		case message.ReasoningContent:
			rcs = append(rcs, p)
		case message.ToolCall:
			calls = append(calls, p)
		}
	}
	require.Len(t, calls, 1)
	require.Equal(t, "tc-q", calls[0].ID)
	// The unbound part and the part bound to the dropped call both
	// ride the surviving question call stripped to presence.
	require.Len(t, rcs, 3)
	require.Empty(t, rcs[0].Thinking)
	require.Empty(t, rcs[1].Thinking)
	require.Equal(t, "signed for question", rcs[2].Thinking)

	// No surviving call, no contract — turn-level reasoning drops
	// with the turn.
	m.Parts = m.Parts[:4]
	out, _ = summarizeAssistantForTurn(m)
	for _, part := range out.Parts {
		_, isRC := part.(message.ReasoningContent)
		require.False(t, isRC)
	}
}

func TestPreparePrompt_UncoveredPriorTurnStaysRaw(t *testing.T) {
	t.Parallel()

	// Generation always fails — the outage path must degrade to
	// verbatim, never to stubs with no entries behind them.
	a, svc, _, sessionID := newSegmentTestAgent(t, failEntryGen{})
	a.priorTurns = priorTurnsStub
	msgs := priorTurnFixture(t, svc, sessionID)

	history, _ := a.preparePrompt(t.Context(), msgs, false, false, a.newTurnCollapse(1), false)
	require.Equal(t, `{"command":"cat big.go"}`, renderedCall(t, history, "tc-bash").Input)
	require.Contains(t, renderedResultText(t, history, "tc-bash"), "file content line")
	require.Contains(t, renderedReasoning(history), "deep thoughts")
}

func TestPreparePrompt_CollapseSetFrozenForRun(t *testing.T) {
	t.Parallel()

	a, svc, _, sessionID := newSegmentTestAgent(t, echoEntryGen{})
	a.priorTurns = priorTurnsStub
	msgs := priorTurnFixture(t, svc, sessionID)
	ctx := t.Context()

	collapse := a.newTurnCollapse(1)
	// The first render fires coverage but reads the registry
	// pre-commit, so turn 0 resolves uncovered. An empty set must not
	// freeze — the pressure gate engages before generation catches
	// up, and freezing {} would lock collapse out for the whole run.
	h1, _ := a.preparePrompt(ctx, msgs, false, false, collapse, false)
	require.Equal(t, `{"command":"cat big.go"}`, renderedCall(t, h1, "tc-bash").Input)
	require.Nil(t, collapse.Set)

	// The next render sees the committed coverage and freezes {0} —
	// at most one raw→stub flip per run, then byte-stable for the
	// rest of it.
	h2, _ := a.preparePrompt(ctx, msgs, false, false, collapse, false)
	require.JSONEq(t, `{"_collapsed":"prior turn 0"}`, renderedCall(t, h2, "tc-bash").Input)
	require.Equal(t, map[int64]bool{0: true}, collapse.Set)

	// A fresh pipeline — the next run — sees the committed coverage.
	h3, _ := a.preparePrompt(ctx, msgs, false, false, a.newTurnCollapse(1), false)
	require.JSONEq(t, `{"_collapsed":"prior turn 0"}`, renderedCall(t, h3, "tc-bash").Input)
}

func TestPreparePrompt_MidRunFoldCannotCollapseRunEvents(t *testing.T) {
	t.Parallel()

	a, svc, _, sessionID := newSegmentTestAgent(t, echoEntryGen{})
	a.priorTurns = priorTurnsStub
	msgs := priorTurnFixture(t, svc, sessionID)
	ctx := t.Context()
	a.detectSegments(ctx, sessionID, msgs)

	collapse := a.newTurnCollapse(1)
	history, _ := a.preparePrompt(ctx, msgs, false, false, collapse, false)
	require.JSONEq(t, `{"_collapsed":"prior turn 0"}`, renderedCall(t, history, "tc-bash").Input)

	// The active run produces its own tool pair (turn 1), then a queued
	// prompt folds mid-run — a new user message that advances the
	// positional turn count to 2 under the same run.
	mkMsg(t, svc, sessionID, message.Assistant,
		message.ToolCall{ID: "tc-live", Name: "bash", Input: `{"command":"ls"}`, Finished: true})
	mkMsg(t, svc, sessionID, message.Tool,
		message.ToolResult{ToolCallID: "tc-live", Name: "bash", Content: "live output"})
	mkMsg(t, svc, sessionID, message.User, message.TextContent{Text: "folded follow-up"})
	mkMsg(t, svc, sessionID, message.Assistant,
		message.ToolCall{ID: "tc-folded", Name: "bash", Input: `{"command":"pwd"}`, Finished: true})
	mkMsg(t, svc, sessionID, message.Tool,
		message.ToolResult{ToolCallID: "tc-folded", Name: "bash", Content: "folded output"})
	msgs, err := svc.List(ctx, sessionID)
	require.NoError(t, err)

	// The rebuild uses the run's frozen collapse state — the predicate
	// compares against the run-start turn, not the advanced count, so
	// neither the pre-fold nor the post-fold pair can collapse.
	history, _ = a.preparePrompt(ctx, msgs, false, false, collapse, false)
	require.Equal(t, `{"command":"ls"}`, renderedCall(t, history, "tc-live").Input)
	require.Equal(t, `{"command":"pwd"}`, renderedCall(t, history, "tc-folded").Input)
	require.Equal(t, "live output", renderedResultText(t, history, "tc-live"))
	require.JSONEq(t, `{"_collapsed":"prior turn 0"}`, renderedCall(t, history, "tc-bash").Input)
}

func TestPreparePrompt_CollapsedTurnOrphanCallKeepsPairing(t *testing.T) {
	t.Parallel()

	a, svc, _, sessionID := newSegmentTestAgent(t, echoEntryGen{})
	a.priorTurns = priorTurnsStub
	mkMsg(t, svc, sessionID, message.User, message.TextContent{Text: "go"})
	mkMsg(t, svc, sessionID, message.Assistant,
		message.ToolCall{ID: "tc-orph", Name: "bash", Input: `{"command":"sleep 99"}`, Finished: false})
	// The run was interrupted — no result ever landed for the call.
	mkMsg(t, svc, sessionID, message.User, message.TextContent{Text: "next"})
	msgs, err := svc.List(t.Context(), sessionID)
	require.NoError(t, err)

	ctx := t.Context()
	a.detectSegments(ctx, sessionID, msgs)
	history, _ := a.preparePrompt(ctx, msgs, false, false, a.newTurnCollapse(1), false)

	call := renderedCall(t, history, "tc-orph")
	require.JSONEq(t, `{"_collapsed":"prior turn 0"}`, call.Input)

	// The synthetic interrupted-result still pairs with the collapsed
	// call — strict-adjacency providers keep a valid wire shape.
	for i, m := range history {
		for _, p := range m.Content {
			tc, ok := p.(fantasy.ToolCallPart)
			if !ok || tc.ToolCallID != "tc-orph" {
				continue
			}
			require.Less(t, i+1, len(history))
			next := history[i+1]
			require.Equal(t, fantasy.MessageRoleTool, next.Role)
			require.NotEmpty(t, renderedResultText(t, history[i:i+2], "tc-orph"))
		}
	}
}

func TestPreparePrompt_OpenTailCoverage(t *testing.T) {
	t.Parallel()

	a, svc, _, sessionID := newSegmentTestAgent(t, echoEntryGen{})
	a.priorTurns = priorTurnsStub
	// A single-turn session: the tail is still open — it closes only
	// when the next user message lands — but run-end generation has
	// already committed its coverage.
	mkMsg(t, svc, sessionID, message.User, message.TextContent{Text: "only prompt"})
	mkMsg(t, svc, sessionID, message.Assistant,
		message.ToolCall{ID: "tc-0", Name: "bash", Input: `{"command":"cat big.go"}`, Finished: true})
	mkMsg(t, svc, sessionID, message.Tool,
		message.ToolResult{ToolCallID: "tc-0", Name: "bash", Content: bigContent()})
	msgs, err := svc.List(t.Context(), sessionID)
	require.NoError(t, err)

	segs := segmentBoundaries(msgs, a.segTokenBudget(), a.segMaxSteps())
	require.True(t, segs[len(segs)-1].open, "tail must still be open for this scenario")

	ctx := t.Context()
	a.generateRunEndSegments(ctx, sessionID, msgs, 0, msgs[1].ID)

	// No active run, so every completed turn is prior — the horizon
	// sits one past the last user turn.
	collapse := a.newTurnCollapse(int64(countUserMessages(msgs)))
	history, _ := a.preparePrompt(ctx, msgs, false, false, collapse, false)
	require.JSONEq(t, `{"_collapsed":"prior turn 0"}`, renderedCall(t, history, "tc-0").Input)
}

func TestNewTurnCollapse_Gates(t *testing.T) {
	t.Parallel()

	a, _, _, _ := newSegmentTestAgent(t, echoEntryGen{})
	require.Nil(t, a.newTurnCollapse(0), "unset mode must be off")
	a.priorTurns = priorTurnsVerbatim
	require.Nil(t, a.newTurnCollapse(0), "verbatim mode must be off")
	a.priorTurns = priorTurnsStub
	require.NotNil(t, a.newTurnCollapse(0))
	a.notebookEnabled = false
	require.Nil(t, a.newTurnCollapse(0), "notebook off coerces verbatim")
}

func TestBuildAgent_PriorTurnsCoercesWhenRecallDisabled(t *testing.T) {
	// disabled_tools: [recall] removes the recovery path the stubs
	// advertise — collapse (and supersession stubbing, same pointer)
	// must coerce off even with the option set.
	coord := newSummaryTestCoordinator(t, `{
  "options": {"disable_default_providers": true, "disable_provider_auto_update": true,
    "notebook_enabled": true, "notebook_prior_turns": "stub", "notebook_stub_superseded": true,
    "disabled_tools": ["notebook_recall"]},
  "providers": {"mock": {"id": "mock", "name": "Mock", "type": "openai",
    "base_url": "http://127.0.0.1:9/v1", "api_key": "test-key",
    "models": [{"id": "mock-model", "name": "Mock", "context_window": 8192, "default_max_tokens": 128}]}},
  "models": {"large": {"provider": "mock", "model": "mock-model"},
             "small": {"provider": "mock", "model": "mock-model"}}
}`)
	a, ok := coord.agents[config.AgentCoder].(*sessionAgent)
	require.True(t, ok)
	require.Equal(t, "verbatim", a.priorTurns)
	require.False(t, a.stubSuperseded)

	// Recall present → stub mode flows through.
	coord = newSummaryTestCoordinator(t, `{
  "options": {"disable_default_providers": true, "disable_provider_auto_update": true,
    "notebook_enabled": true, "notebook_prior_turns": "stub"},
  "providers": {"mock": {"id": "mock", "name": "Mock", "type": "openai",
    "base_url": "http://127.0.0.1:9/v1", "api_key": "test-key",
    "models": [{"id": "mock-model", "name": "Mock", "context_window": 8192, "default_max_tokens": 128}]}},
  "models": {"large": {"provider": "mock", "model": "mock-model"},
             "small": {"provider": "mock", "model": "mock-model"}}
}`)
	a, ok = coord.agents[config.AgentCoder].(*sessionAgent)
	require.True(t, ok)
	require.Equal(t, "stub", a.priorTurns)
}

func TestPreparePrompt_WriteClassStubText(t *testing.T) {
	t.Parallel()

	a, svc, _, sessionID := newSegmentTestAgent(t, echoEntryGen{})
	a.priorTurns = priorTurnsStub
	mkMsg(t, svc, sessionID, message.User, message.TextContent{Text: "first"})
	mkMsg(t, svc, sessionID, message.Assistant,
		message.ToolCall{ID: "tc-edit", Name: "edit", Input: `{"file_path":"a.go","old_string":"x","new_string":"y"}`, Finished: true},
		message.ToolCall{ID: "tc-view", Name: "view", Input: `{"file_path":"a.go"}`, Finished: true},
		message.ToolCall{ID: "tc-rm", Name: "bash", Input: `{"command":"rm tmp.txt"}`, Finished: true})
	mkMsg(t, svc, sessionID, message.Tool,
		message.ToolResult{ToolCallID: "tc-edit", Name: "edit", Content: "edited a.go"},
		message.ToolResult{ToolCallID: "tc-view", Name: "view", Content: "package a"},
		message.ToolResult{ToolCallID: "tc-rm", Name: "bash", Content: "removed tmp.txt"})
	mkMsg(t, svc, sessionID, message.User, message.TextContent{Text: "second"})
	msgs, err := svc.List(t.Context(), sessionID)
	require.NoError(t, err)

	ctx := t.Context()
	a.detectSegments(ctx, sessionID, msgs)
	history, _ := a.preparePrompt(ctx, msgs, false, false, a.newTurnCollapse(1), false)

	// File-write calls: the payload was the input itself — result:
	// recall can't recover it — so both stubs lead with re-view; the
	// result stub keeps a qualified recall pointer (the result is
	// still recallable, it just holds only the confirmation).
	require.JSONEq(t, `{"_collapsed":"prior turn 0 — write args dropped; re-view the file to reconstruct"}`,
		renderedCall(t, history, "tc-edit").Input)
	editRes := renderedResultText(t, history, "tc-edit")
	require.Contains(t, editRes, "prior turn 0")
	require.Contains(t, editRes, "re-view the file")
	require.Contains(t, editRes, `notebook_recall("result:tc-edit") holds only the confirmation`)

	// Read-class keeps the generic marker and the recall pointer.
	require.JSONEq(t, `{"_collapsed":"prior turn 0"}`, renderedCall(t, history, "tc-view").Input)
	require.Contains(t, renderedResultText(t, history, "tc-view"), `notebook_recall("result:tc-view")`)

	// A mutating bash call is mutating but not file-write — there is
	// no single file to re-view, and its output stays recallable, so
	// it keeps the generic marker and pointer.
	require.JSONEq(t, `{"_collapsed":"prior turn 0"}`, renderedCall(t, history, "tc-rm").Input)
	require.Contains(t, renderedResultText(t, history, "tc-rm"), `notebook_recall("result:tc-rm")`)
}

func TestRecordCollapsedTurns_PersistsAndDedupes(t *testing.T) {
	t.Parallel()

	a, svc, nb, sessionID := newSegmentTestAgent(t, echoEntryGen{})
	a.priorTurns = priorTurnsStub
	msgs := priorTurnFixture(t, svc, sessionID)
	ctx := t.Context()
	a.detectSegments(ctx, sessionID, msgs)

	history, _ := a.preparePrompt(ctx, msgs, false, false, a.newTurnCollapse(1), false)
	require.JSONEq(t, `{"_collapsed":"prior turn 0"}`, renderedCall(t, history, "tc-bash").Input)

	// Turn 0 persisted once; tc-bash + tc-shot collapsed while the
	// exempt question and provider-executed pairs stayed verbatim.
	stats, ok := a.stubStats.Get(sessionID)
	require.True(t, ok)
	require.Equal(t, 1, stats.TurnsCollapsed)
	require.Equal(t, 2, stats.EventsCollapsed)

	// Re-renders collapse the same turn every step — the recorded set
	// and the persisted row keep the counters flat.
	_, _ = a.preparePrompt(ctx, msgs, false, false, a.newTurnCollapse(1), false)
	stats, _ = a.stubStats.Get(sessionID)
	require.Equal(t, 1, stats.TurnsCollapsed)
	require.Equal(t, 2, stats.EventsCollapsed)

	// The row itself is the cross-process dedupe: a fresh agent's
	// insert reports nothing new.
	inserted, err := nb.RecordCollapsedTurn(ctx, sessionID, 0, 99)
	require.NoError(t, err)
	require.False(t, inserted)
}

func TestRecordCollapsedTurns_SkipsAllExemptTurn(t *testing.T) {
	t.Parallel()

	a, svc, nb, sessionID := newSegmentTestAgent(t, echoEntryGen{})
	a.priorTurns = priorTurnsStub
	// Turn 0 carries only an exempt call — the turn is covered and
	// eligible, but collapse finds nothing to stub inside it.
	mkMsg(t, svc, sessionID, message.User, message.TextContent{Text: "first"})
	mkMsg(t, svc, sessionID, message.Assistant,
		message.ToolCall{ID: "tc-q", Name: "question", Input: `{"questions":[{"type":"yes_no","question":"go?"}]}`, Finished: true})
	mkMsg(t, svc, sessionID, message.Tool,
		message.ToolResult{ToolCallID: "tc-q", Name: "question", Content: "yes"})
	mkMsg(t, svc, sessionID, message.User, message.TextContent{Text: "second"})
	msgs, err := svc.List(t.Context(), sessionID)
	require.NoError(t, err)

	ctx := t.Context()
	// Commit coverage directly — generation emits no entries for an
	// exempt-only turn, so detectSegments would leave it uncovered.
	segs := segmentBoundaries(msgs, a.segTokenBudget(), a.segMaxSteps())
	covered := make([]notebook.ProcessedSegment, 0, len(segs))
	for _, s := range segs {
		covered = append(covered, notebook.ProcessedSegment{
			TurnNumber:    s.turn,
			SegmentNumber: s.number,
			StartIndex:    int64(s.start),
			EndIndex:      int64(s.end),
			State:         notebook.SegmentProcessed,
		})
	}
	require.NoError(t, nb.MarkSegmentsProcessed(ctx, sessionID, covered))

	history, _ := a.preparePrompt(ctx, msgs, false, false, a.newTurnCollapse(1), false)
	// The exempt pair renders verbatim even inside a covered turn.
	require.JSONEq(t, `{"questions":[{"type":"yes_no","question":"go?"}]}`,
		renderedCall(t, history, "tc-q").Input)

	// Nothing collapsed, so nothing records — a covered-but-untouched
	// turn must not inflate the counters.
	stats, _ := a.stubStats.Get(sessionID)
	require.Equal(t, 0, stats.TurnsCollapsed)
	require.Equal(t, 0, stats.EventsCollapsed)
	inserted, err := nb.RecordCollapsedTurn(ctx, sessionID, 0, 0)
	require.NoError(t, err)
	require.True(t, inserted, "turn 0 must not have been recorded")
}

// summarizeCaptureModel records the prompt each Stream call received
// and answers with a minimal summary stream.
type summarizeCaptureModel struct {
	fakeLanguageModel
	prompts []fantasy.Prompt
}

func (m *summarizeCaptureModel) Stream(ctx context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	m.prompts = append(m.prompts, call.Prompt)
	return func(yield func(fantasy.StreamPart) bool) {
		if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "1"}) {
			return
		}
		if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "1", Delta: "summary"}) {
			return
		}
		if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextEnd, ID: "1"}) {
			return
		}
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
	}, nil
}

func TestSummarize_RendersVerbatim(t *testing.T) {
	t.Parallel()

	a, svc, _, sessionID := newSegmentTestAgent(t, echoEntryGen{})
	a.priorTurns = priorTurnsStub
	model := &summarizeCaptureModel{}
	a.models = fixedModels(Model{
		Model:    model,
		ModelCfg: config.SelectedModel{Model: "fake-model", Provider: "fake"},
	}, Model{})
	a.activeRequests = csync.NewMap[string, *activeCancel]()
	a.messageQueue = csync.NewMap[string, []SessionAgentCall]()

	msgs := priorTurnFixture(t, svc, sessionID)
	ctx := t.Context()
	a.detectSegments(ctx, sessionID, msgs)

	require.NoError(t, a.Summarize(ctx, sessionID, Model{
		Model:    model,
		ModelCfg: config.SelectedModel{Model: "fake-model", Provider: "fake"},
	}, "", fantasy.ProviderOptions{}, nil))
	require.NotEmpty(t, model.prompts)

	// The summary's input must be the verbatim transcript: a collapsed
	// turn would render the stub marker instead of the stored content,
	// and the summary seeds the next context window from it.
	var body strings.Builder
	for _, m := range model.prompts[0] {
		for _, p := range m.Content {
			switch part := p.(type) {
			case fantasy.ToolCallPart:
				body.WriteString(part.Input)
			case fantasy.ToolResultPart:
				switch out := part.Output.(type) {
				case fantasy.ToolResultOutputContentText:
					body.WriteString(out.Text)
				case fantasy.ToolResultOutputContentError:
					body.WriteString(out.Error.Error())
				}
			}
		}
	}
	require.Contains(t, body.String(), "file content line")
	require.NotContains(t, body.String(), "_collapsed")
}

// callPresent reports whether any rendered tool-call part carries id.
func callPresent(history []fantasy.Message, id string) bool {
	for _, m := range history {
		for _, p := range m.Content {
			if tc, ok := p.(fantasy.ToolCallPart); ok && tc.ToolCallID == id {
				return true
			}
		}
	}
	return false
}

// resultPresent reports whether any rendered tool-result part answers id.
func resultPresent(history []fantasy.Message, id string) bool {
	for _, m := range history {
		for _, p := range m.Content {
			if tr, ok := p.(fantasy.ToolResultPart); ok && tr.ToolCallID == id {
				return true
			}
		}
	}
	return false
}

// emptyEntryGen marks coverage but produces no entries — the
// summarize mode's zero-entry fallback path.
type emptyEntryGen struct{}

func (emptyEntryGen) Generate(context.Context, string, []notebook.EntryInput) ([]notebook.GeneratedEntry, error) {
	return nil, nil
}

func (emptyEntryGen) GenerateCheckpoint(context.Context, string, string) (notebook.GeneratedEntry, error) {
	return notebook.GeneratedEntry{}, nil
}

func (emptyEntryGen) GenerateDigest(context.Context, string, string) (notebook.GeneratedEntry, error) {
	return notebook.GeneratedEntry{}, nil
}

// Summarize mode replaces the covered turn's executable span with its
// generated entries rendered inline — content, not recall pointers.
// Calls and results drop together so nothing dangles; the question
// pair stays verbatim because its result carries a user decision a
// summary cannot safely compress.
func TestPreparePrompt_SummarizeCollapsesToEntries(t *testing.T) {
	t.Parallel()

	a, svc, _, sessionID := newSegmentTestAgent(t, echoEntryGen{})
	a.priorTurns = priorTurnsSummarize
	msgs := priorTurnFixture(t, svc, sessionID)
	ctx := t.Context()
	a.detectSegments(ctx, sessionID, msgs)

	history, _ := a.preparePrompt(ctx, msgs, false, false, a.newTurnCollapse(1), false)
	text := renderedText(history)

	// The summary stands in for the span and carries real entry
	// content — echoEntryGen embeds the tool result body.
	require.Contains(t, text, "[Summary of turn 0]")
	require.Contains(t, text, "file content line")
	require.NotContains(t, text, `notebook_recall("result:`)

	// Every executable part is gone — calls and results drop
	// together, provider-executed included.
	for _, id := range []string{"tc-bash", "tc-web", "tc-shot"} {
		require.False(t, callPresent(history, id), id)
		require.False(t, resultPresent(history, id), id)
	}

	// The question pair survives verbatim, bound reasoning included —
	// replaying a signed call without its thought signature is a
	// provider rejection mode.
	require.JSONEq(t, `{"questions":[{"type":"yes_no","question":"proceed?"}]}`,
		renderedCall(t, history, "tc-q").Input)
	require.Equal(t, "yes — proceed", renderedResultText(t, history, "tc-q"))
	require.Contains(t, renderedReasoning(history), "signed for question")
	require.NotContains(t, renderedReasoning(history), "deep thoughts")

	// No dangling pairs: every rendered result answers a rendered call.
	for _, m := range history {
		for _, p := range m.Content {
			if tr, ok := p.(fantasy.ToolResultPart); ok {
				require.True(t, callPresent(history, tr.ToolCallID), tr.ToolCallID)
			}
		}
	}

	// Conversation plane verbatim; ordering is prompt → summary →
	// answer.
	require.Contains(t, text, "first prompt")
	require.Contains(t, text, "second prompt")
	require.Contains(t, text, "turn zero answer")
	require.Less(t, strings.Index(text, "first prompt"), strings.Index(text, "[Summary of turn 0]"))
	require.Less(t, strings.Index(text, "[Summary of turn 0]"), strings.Index(text, "turn zero answer"))
}

// Summarize renders entries, not recall pointers — stripping the
// recall tool must not degrade it to verbatim (stub mode's gate).
func TestPreparePrompt_SummarizeWithoutRecallStillCollapses(t *testing.T) {
	t.Parallel()

	a, svc, _, sessionID := newSegmentTestAgent(t, echoEntryGen{})
	a.priorTurns = priorTurnsSummarize
	// Same strip as TestPreparePrompt_NoCollapseWithoutRecall — a live
	// reload disabled recall.
	a.tools = csync.NewSliceFrom([]fantasy.AgentTool{&fakeTool{name: "view"}})
	msgs := priorTurnFixture(t, svc, sessionID)
	ctx := t.Context()
	a.detectSegments(ctx, sessionID, msgs)

	history, _ := a.preparePrompt(ctx, msgs, false, false, a.newTurnCollapse(1), false)
	require.Contains(t, renderedText(history), "[Summary of turn 0]")
	require.False(t, callPresent(history, "tc-bash"))
}

// A covered turn with no entries stays verbatim — processed coverage
// alone is not a summary. Coverage is committed straight to the
// registry because an empty generator still yields deterministic
// fallback entries (significantEntries under-production path).
func TestPreparePrompt_SummarizeNoEntriesStaysVerbatim(t *testing.T) {
	t.Parallel()

	a, svc, nb, sessionID := newSegmentTestAgent(t, emptyEntryGen{})
	a.priorTurns = priorTurnsSummarize
	msgs := priorTurnFixture(t, svc, sessionID)
	ctx := t.Context()

	var covered []notebook.ProcessedSegment
	for _, s := range segmentBoundaries(msgs, a.segTokenBudget(), a.segMaxSteps()) {
		if s.open || s.turn != 0 {
			continue
		}
		covered = append(covered, notebook.ProcessedSegment{
			TurnNumber:    s.turn,
			SegmentNumber: s.number,
			StartIndex:    int64(s.start),
			EndIndex:      int64(s.end),
		})
	}
	require.NotEmpty(t, covered)
	require.NoError(t, nb.MarkSegmentsProcessed(ctx, sessionID, covered))

	history, _ := a.preparePrompt(ctx, msgs, false, false, a.newTurnCollapse(1), false)
	require.JSONEq(t, `{"command":"cat big.go"}`, renderedCall(t, history, "tc-bash").Input)
	require.Contains(t, renderedResultText(t, history, "tc-bash"), "file content line")
	require.NotContains(t, renderedText(history), "[Summary of turn 0]")
}

// Digest and checkpoint rows share notebook_entries under
// EventCheckpoint keyed to the same turn — the summary join must
// exclude them or consolidated text lands inside the span.
func TestPreparePrompt_SummarizeExcludesCheckpointRows(t *testing.T) {
	t.Parallel()

	a, svc, nb, sessionID := newSegmentTestAgent(t, echoEntryGen{})
	a.priorTurns = priorTurnsSummarize
	msgs := priorTurnFixture(t, svc, sessionID)
	ctx := t.Context()
	segs, _ := a.detectSegments(ctx, sessionID, msgs)

	// Turn 0's last segment — the digest's coverage key.
	var lastSeg int64
	for _, s := range segs {
		if s.turn == 0 {
			lastSeg = max(lastSeg, s.number)
		}
	}
	ok, err := nb.GenerateTurnDigest(ctx, sessionID, notebook.DigestRequest{
		TurnNumber:    0,
		SegmentNumber: lastSeg,
		Msgs:          msgs[:5],
	})
	require.NoError(t, err)
	require.True(t, ok)

	history, _ := a.preparePrompt(ctx, msgs, false, false, a.newTurnCollapse(1), false)
	text := renderedText(history)
	require.Contains(t, text, "[Summary of turn 0]")
	require.Contains(t, text, "file content line")
	require.NotContains(t, text, "## Turn digest")
}

// A turn can straddle the raw-window boundary: its earlier segments
// evict to the notebook prefix while the rest still renders raw. The
// summary lands at the turn's first rendered index — not its evicted
// start — and emits exactly once.
func TestPreparePrompt_SummarizeStraddledTurn(t *testing.T) {
	t.Parallel()

	a, svc, _, sessionID := newSegmentTestAgent(t, echoEntryGen{})
	a.priorTurns = priorTurnsSummarize
	a.segmentMaxSteps = 2
	// Four steps of ~1000-token messages: segments t0s0/t0s1 of two
	// steps each (~4K tokens apiece), then the next turn's prompt.
	big := strings.Repeat("step ", 800)
	segBuildTurn(t, svc, sessionID, "work", 4, big)
	mkMsg(t, svc, sessionID, message.User, message.TextContent{Text: "next prompt"})
	msgs, err := svc.List(t.Context(), sessionID)
	require.NoError(t, err)
	ctx := t.Context()
	a.detectSegments(ctx, sessionID, msgs)

	// Budget fits t0s1 and the tail but not t0s0 — the boundary lands
	// mid-turn-0, evicting the prompt and first segment.
	a.rawTokenBudget = 4500
	history, _ := a.preparePrompt(ctx, msgs, false, false, a.newTurnCollapse(1), false)
	text := renderedText(history)

	require.Equal(t, 1, strings.Count(text, "[Summary of turn 0]"))
	// The covered prompt's raw message is evicted — the statement
	// survives exactly once, via the intent record's entry.
	require.Equal(t, 1, strings.Count(text, "work"),
		"the covered statement renders only via the intent record, not raw")
	require.Contains(t, text, "next prompt")
	// The rendered remainder of the span still drops — no dangling
	// calls from either segment.
	for _, id := range []string{"tc-work-a", "tc-work-xb", "tc-work-xxc", "tc-work-d"} {
		require.False(t, callPresent(history, id), id)
	}
	require.Less(t, strings.Index(text, "[Summary of turn 0]"), strings.Index(text, "next prompt"))
}

// resolvePriorTurns is the coordinator's construction-time gate —
// stub/digest need the recall tool for their pointers; summarize
// renders entries and needs only the notebook.
func TestResolvePriorTurns_Gates(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		mode       string
		notebookOn bool
		recallOn   bool
		foldTurns  bool
		want       string
	}{
		{"summarize without recall survives", priorTurnsSummarize, true, false, false, priorTurnsSummarize},
		{"stub without recall degrades", priorTurnsStub, true, false, false, priorTurnsVerbatim},
		{"digest without recall degrades", priorTurnsDigest, true, false, false, priorTurnsVerbatim},
		{"summarize with recall", priorTurnsSummarize, true, true, false, priorTurnsSummarize},
		{"stub with recall", priorTurnsStub, true, true, false, priorTurnsStub},
		{"summarize without notebook degrades", priorTurnsSummarize, false, true, false, priorTurnsVerbatim},
		{"verbatim stays verbatim", priorTurnsVerbatim, true, true, false, priorTurnsVerbatim},
		{"fold arm coerces verbatim to stub", priorTurnsVerbatim, true, true, true, priorTurnsStub},
		{"fold arm needs recall", priorTurnsVerbatim, true, false, true, priorTurnsVerbatim},
		{"fold arm needs the notebook", priorTurnsVerbatim, false, true, true, priorTurnsVerbatim},
		{"fold arm keeps an explicit mode", priorTurnsDigest, true, true, true, priorTurnsDigest},
		{"fold arm keeps summarize", priorTurnsSummarize, true, true, true, priorTurnsSummarize},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, resolvePriorTurns(tc.mode, tc.notebookOn, tc.recallOn, tc.foldTurns))
		})
	}
}

// The fold frontier quantizes to whole chunks — the set can only
// grow when a full foldChunkTurns of new turns completes, so the
// folded prefix stays byte-stable for the chunk's interior
// boundaries.
func TestFoldFrontier_Quantizes(t *testing.T) {
	t.Parallel()
	for before, want := range map[int64]int64{
		0: 0, 1: 0, 2: 0,
		3: 3, 4: 3, 5: 3,
		6: 6, 7: 6, 8: 6,
		9: 9,
	} {
		require.Equal(t, want, foldFrontier(before), "before=%d", before)
	}
}

// A covered turn inside the frontier folds; one at or above it waits
// for its chunk — the frontier, not coverage, decides fold timing.
func TestCoveredPriorTurns_FoldFrontier(t *testing.T) {
	t.Parallel()
	// Turns 1..5 all covered — coverage is not the variable under
	// test, the frontier is.
	segs := make([]segment, 0, 5)
	processed := make(map[segmentKey]bool)
	for turn := int64(1); turn <= 5; turn++ {
		segs = append(segs, segment{turn: turn, number: 0})
		processed[segmentKey{turn: turn, segment: 0}] = true
	}

	// before=5 holds the frontier at 3: turns 1-2 fold, 3-5 wait.
	covered := coveredPriorTurns(segs, processed, foldFrontier(5))
	require.Equal(t, map[int64]bool{1: true, 2: true}, covered)

	// before=6 completes the chunk: turns 3-5 join the fold.
	covered = coveredPriorTurns(segs, processed, foldFrontier(6))
	require.Equal(t, map[int64]bool{1: true, 2: true, 3: true, 4: true, 5: true}, covered)

	// The unquantized path folds every covered turn below before —
	// the per-turn frontier the arm replaces.
	covered = coveredPriorTurns(segs, processed, 5)
	require.Equal(t, map[int64]bool{1: true, 2: true, 3: true, 4: true}, covered)
}

// A result landing in a collapsed turn whose call sits in a verbatim
// turn must survive — dropping it would strand the rendered tool_use.
// (A user message can interleave between call and result on resume,
// splitting the pair across the collapse boundary.)
func TestSummarizeToolMessage_CrossTurnResultKept(t *testing.T) {
	t.Parallel()

	m := message.Message{Role: message.Tool, Parts: []message.ContentPart{
		message.ToolResult{ToolCallID: "tc-verbatim", Name: "bash", Content: "early"},
		message.ToolResult{ToolCallID: "tc-collapsed", Name: "bash", Content: "late"},
		message.ToolResult{ToolCallID: "tc-question", Name: "question", Content: "yes"},
		message.ToolResult{ToolCallID: "tc-unknown", Name: "bash", Content: "orphan"},
	}}
	callNames := map[string]string{
		"tc-verbatim":  "bash",
		"tc-collapsed": "bash",
		"tc-question":  tools.QuestionToolName,
	}
	callDropped := map[string]bool{"tc-collapsed": true, "tc-question": false, "tc-verbatim": false}

	out, n := summarizeToolMessageForTurn(m, callNames, callDropped)
	require.Equal(t, 2, n)
	kept := map[string]bool{}
	for _, p := range out.Parts {
		tr := p.(message.ToolResult)
		kept[tr.ToolCallID] = true
	}
	require.True(t, kept["tc-verbatim"], "verbatim-turn call's result must survive")
	require.True(t, kept["tc-question"], "question pair survives")
	require.False(t, kept["tc-collapsed"], "dropped call's result drops with it")
	require.False(t, kept["tc-unknown"], "unknown call's result drops (orphan)")
}

// blankEntryGen produces entries with empty text — the all-empty edge
// that must not collapse to a bare [Summary] header.
type blankEntryGen struct{}

func (blankEntryGen) Generate(_ context.Context, _ string, events []notebook.EntryInput) ([]notebook.GeneratedEntry, error) {
	entries := make([]notebook.GeneratedEntry, len(events))
	for i, ev := range events {
		entries[i] = notebook.GeneratedEntry{EventType: ev.EventType, Title: ev.Title}
	}
	return entries, nil
}

func (blankEntryGen) GenerateCheckpoint(context.Context, string, string) (notebook.GeneratedEntry, error) {
	return notebook.GeneratedEntry{EventType: notebook.EventCheckpoint}, nil
}

func (blankEntryGen) GenerateDigest(context.Context, string, string) (notebook.GeneratedEntry, error) {
	return notebook.GeneratedEntry{EventType: notebook.EventCheckpoint}, nil
}

// A covered turn whose entries are all empty stays verbatim — a bare
// header is not a summary. The turn must hold only significant events:
// a trivial one would earn a deterministic exploration entry and make
// the turn non-blank.
func TestPreparePrompt_SummarizeBlankEntriesStayVerbatim(t *testing.T) {
	t.Parallel()

	a, svc, _, sessionID := newSegmentTestAgent(t, blankEntryGen{})
	a.priorTurns = priorTurnsSummarize
	mkMsg(t, svc, sessionID, message.User, message.TextContent{Text: "first prompt"})
	mkMsg(t, svc, sessionID, message.Assistant,
		message.ToolCall{ID: "tc-bash", Name: "bash", Input: `{"command":"cat big.go"}`, Finished: true})
	mkMsg(t, svc, sessionID, message.Tool,
		message.ToolResult{ToolCallID: "tc-bash", Name: "bash", Content: "output body"})
	mkMsg(t, svc, sessionID, message.User, message.TextContent{Text: "second prompt"})
	msgs, err := svc.List(t.Context(), sessionID)
	require.NoError(t, err)
	ctx := t.Context()
	a.detectSegments(ctx, sessionID, msgs)

	history, _ := a.preparePrompt(ctx, msgs, false, false, a.newTurnCollapse(1), false)
	require.JSONEq(t, `{"command":"cat big.go"}`, renderedCall(t, history, "tc-bash").Input)
	require.NotContains(t, renderedText(history), "[Summary of turn 0]")
}

// The resume edge: a call in a covered-but-entryless turn (verbatim)
// whose result landed in the next turn (collapsed) after an
// interleaved user message. The pair must survive — dropping the
// result would strand a rendered tool_use that providers reject.
func TestPreparePrompt_SummarizeCrossTurnResultSurvives(t *testing.T) {
	t.Parallel()

	a, svc, nb, sessionID := newSegmentTestAgent(t, echoEntryGen{})
	a.priorTurns = priorTurnsSummarize
	mkMsg(t, svc, sessionID, message.User, message.TextContent{Text: "p1"})
	mkMsg(t, svc, sessionID, message.Assistant,
		message.ToolCall{ID: "tc-early", Name: "bash", Input: `{"command":"ls"}`, Finished: true})
	mkMsg(t, svc, sessionID, message.User, message.TextContent{Text: "p2"})
	mkMsg(t, svc, sessionID, message.Tool,
		message.ToolResult{ToolCallID: "tc-early", Name: "bash", Content: "early result"})
	mkMsg(t, svc, sessionID, message.Assistant,
		message.ToolCall{ID: "tc-late", Name: "bash", Input: `{"command":"pwd"}`, Finished: true})
	mkMsg(t, svc, sessionID, message.Tool,
		message.ToolResult{ToolCallID: "tc-late", Name: "bash", Content: "late result"})
	mkMsg(t, svc, sessionID, message.User, message.TextContent{Text: "p3"})
	msgs, err := svc.List(t.Context(), sessionID)
	require.NoError(t, err)
	ctx := t.Context()

	// Turn 0 covered but entryless (renders verbatim); turn 1 covered
	// with entries (collapses).
	var coveredNoEntries []notebook.ProcessedSegment
	for _, s := range segmentBoundaries(msgs, a.segTokenBudget(), a.segMaxSteps()) {
		switch {
		case s.open:
		case s.turn == 0:
			coveredNoEntries = append(coveredNoEntries, notebook.ProcessedSegment{
				TurnNumber: s.turn, SegmentNumber: s.number,
				StartIndex: int64(s.start), EndIndex: int64(s.end),
			})
		case s.turn == 1:
			require.NoError(t, nb.GenerateSegmentEntries(ctx, sessionID,
				s.turn, s.number, int64(s.start), int64(s.end), msgs[s.start:s.end]))
		}
	}
	require.NoError(t, nb.MarkSegmentsProcessed(ctx, sessionID, coveredNoEntries))

	history, _ := a.preparePrompt(ctx, msgs, false, false, a.newTurnCollapse(2), false)

	// The tc-early pair is intact: call verbatim in turn 0, result
	// kept inside collapsed turn 1.
	require.Equal(t, `{"command":"ls"}`, renderedCall(t, history, "tc-early").Input)
	require.Equal(t, "early result", renderedResultText(t, history, "tc-early"))
	// tc-late drops with its collapsed turn — call and result both.
	require.False(t, callPresent(history, "tc-late"))
	require.False(t, resultPresent(history, "tc-late"))
	require.Contains(t, renderedText(history), "[Summary of turn 1]")
}

// #509 finding 1, the structural A/A: a Harbor-shaped trajectory is
// ONE user turn with many completed segments, so the fold_turns arm
// has no prior turn to collapse — turns_collapsed must read 0 no
// matter how much foldable work the turn contains. This is the
// measurement fold_segments exists to fix.
func TestPreparePrompt_FoldTurnsSinglePromptCollapsesNoTurns(t *testing.T) {
	t.Parallel()

	a, svc, _, sessionID := newSegmentTestAgent(t, echoEntryGen{})
	a.priorTurns = priorTurnsStub // the shape fold_turns coerces to
	a.foldTurns = true
	a.segmentMaxSteps = 2
	// One user turn, eight tool steps → three closed covered
	// segments plus the open tail.
	msgs := segBuildTurn(t, svc, sessionID, "task", 8, "step payload")
	ctx := t.Context()
	a.detectSegments(ctx, sessionID, msgs)
	segs, processed := a.detectSegments(ctx, sessionID, msgs)
	require.Len(t, segs, 4, "fixture must close three segments inside the one turn")

	collapse := a.newTurnCollapse(0)
	history, _ := a.preparePrompt(ctx, msgs, false, false, collapse, false)

	require.Empty(t, collapse.Set, "a single-prompt run has no prior turn to fold")
	require.NotNil(t, processed)
	for _, m := range history {
		for _, p := range m.Content {
			if tc, ok := p.(fantasy.ToolCallPart); ok {
				require.NotContains(t, tc.Input, "_collapsed")
			}
		}
	}
	s, _ := a.stubStats.Get(sessionID)
	require.Zero(t, s.TurnsCollapsed)
	require.Zero(t, s.SegmentsCollapsed)
}

// The segment frontier quantizes to whole foldChunkTurns chunks of
// CLOSED segments in the open turn — coverage still gates each, and
// the open tail never folds.
func TestCoveredFoldSegments_FrontierQuantization(t *testing.T) {
	t.Parallel()

	segs := []segment{
		{turn: 0, number: 0, start: 0, end: 4},
		{turn: 0, number: 1, start: 4, end: 8},
		{turn: 0, number: 2, start: 8, end: 12},
		{turn: 0, number: 3, start: 12, end: 16},
		{turn: 0, number: 4, start: 16, end: 20, open: true},
		{turn: 1, number: 0, start: 20, end: 24},
	}
	processed := map[segmentKey]bool{
		{turn: 0, segment: 0}: true,
		{turn: 0, segment: 1}: true,
		{turn: 0, segment: 2}: true,
		{turn: 0, segment: 3}: true,
		{turn: 0, segment: 4}: true,
		{turn: 1, segment: 0}: true,
	}

	// Four closed segments hold the frontier at 3: segment 3 waits
	// for its chunk-mates, the open tail and the other turn stay out.
	require.Equal(t, map[segmentKey]bool{
		{turn: 0, segment: 0}: true,
		{turn: 0, segment: 1}: true,
		{turn: 0, segment: 2}: true,
	}, coveredFoldSegments(segs, processed, 0))

	// Fewer than a full chunk folds nothing — the frontier keeps the
	// folded prefix stable instead of chasing each close.
	require.Empty(t, coveredFoldSegments(segs[:2], processed, 0))

	// Six closed segments complete a second chunk.
	segs[4].open = false
	segs[5] = segment{turn: 0, number: 5, start: 20, end: 24}
	segs = append(segs, segment{turn: 0, number: 6, start: 24, end: 28, open: true})
	processed[segmentKey{turn: 0, segment: 5}] = true
	require.Equal(t, map[segmentKey]bool{
		{turn: 0, segment: 0}: true,
		{turn: 0, segment: 1}: true,
		{turn: 0, segment: 2}: true,
		{turn: 0, segment: 3}: true,
		{turn: 0, segment: 4}: true,
		{turn: 0, segment: 5}: true,
	}, coveredFoldSegments(segs, processed, 0))

	// An uncovered segment below the frontier stays verbatim — its
	// stub would point at entries that don't exist.
	delete(processed, segmentKey{turn: 0, segment: 1})
	require.Equal(t, map[segmentKey]bool{
		{turn: 0, segment: 0}: true,
		{turn: 0, segment: 2}: true,
	}, coveredFoldSegments(segs[:4], processed, 0))

	// A different open turn owns no segments here.
	require.Empty(t, coveredFoldSegments(segs, processed, 7))
}

// The fold that replaces the A/A: covered, closed segments inside the
// open turn collapse to recall-backed stubs on the quantized frontier
// — no pressure required, no prior turn required.
func TestPreparePrompt_FoldSegmentsCollapsesInsideOpenTurn(t *testing.T) {
	t.Parallel()

	a, svc, _, sessionID := newSegmentTestAgent(t, echoEntryGen{})
	a.priorTurns = priorTurnsStub // the shape fold_segments coerces to
	a.foldSegments = true
	a.segCollapseRecorded = csync.NewMap[string, *csync.Map[segmentKey, bool]]()
	a.segmentMaxSteps = 2
	msgs := segBuildTurn(t, svc, sessionID, "task", 8, "step payload")
	ctx := t.Context()
	a.detectSegments(ctx, sessionID, msgs)

	collapse := a.newTurnCollapse(0)
	history, _ := a.preparePrompt(ctx, msgs, false, false, collapse, false)

	require.Equal(t, map[segmentKey]bool{
		{turn: 0, segment: 0}: true,
		{turn: 0, segment: 1}: true,
		{turn: 0, segment: 2}: true,
	}, collapse.SegSet, "the three closed segments fold; the open tail stays verbatim")

	// Stub text names the segment inside the still-open turn and
	// carries the same recall pointer contract as the turn fold.
	res := renderedResultText(t, history, "tc-task-a")
	require.Contains(t, res, "prior segment 0 of turn 0")
	require.Contains(t, res, `notebook_recall("result:tc-task-a")`)
	require.NotContains(t, res, "step payload")
	call := renderedCall(t, history, "tc-task-a")
	require.JSONEq(t, `{"_collapsed":"prior segment 0 of turn 0"}`, call.Input)

	// The open tail keeps its live context verbatim.
	tail := renderedResultText(t, history, "tc-task-xh")
	require.Contains(t, tail, "step payload")

	s, _ := a.stubStats.Get(sessionID)
	require.Equal(t, 3, s.SegmentsCollapsed)
	require.Zero(t, s.TurnsCollapsed)
	require.Positive(t, s.EventsCollapsed)

	// A second render recounts nothing — the frontier set is stable
	// and the recorded set dedupes.
	_, _ = a.preparePrompt(ctx, msgs, false, false, a.newTurnCollapse(0), false)
	s, _ = a.stubStats.Get(sessionID)
	require.Equal(t, 3, s.SegmentsCollapsed)
}

// The fold arm runs regardless of pressure engagement — steady-state
// savings, not overflow insurance — so a disengaged gate must not
// freeze the segment set out.
func TestPreparePrompt_FoldSegmentsFiresWithoutPressure(t *testing.T) {
	t.Parallel()

	a, svc, _, sessionID := newSegmentTestAgent(t, echoEntryGen{})
	a.priorTurns = priorTurnsStub
	a.foldSegments = true
	a.segCollapseRecorded = csync.NewMap[string, *csync.Map[segmentKey, bool]]()
	a.segmentMaxSteps = 2
	a.pressureGate = true
	a.models = fixedModels(Model{CatwalkCfg: catwalk.Model{
		ContextWindow:    1_000_000,
		DefaultMaxTokens: 8_000,
	}}, Model{})
	a.reqStats = csync.NewMap[string, requestStats]()
	msgs := segBuildTurn(t, svc, sessionID, "task", 8, "step payload")
	ctx := t.Context()
	a.detectSegments(ctx, sessionID, msgs)

	collapse := a.newTurnCollapse(0)
	history, _ := a.preparePrompt(ctx, msgs, false, false, collapse, false)

	require.Equal(t, 3, len(collapse.SegSet))
	res := renderedResultText(t, history, "tc-task-a")
	require.Contains(t, res, "prior segment 0 of turn 0")
	s, _ := a.stubStats.Get(sessionID)
	require.Equal(t, 3, s.SegmentsCollapsed)
}

// Write-call inputs inside a folded segment keep the re-view stub —
// the args were the input itself, recall can't recover them, and the
// label names the segment.
func TestPreparePrompt_FoldSegmentsWriteArgs(t *testing.T) {
	t.Parallel()

	a, svc, _, sessionID := newSegmentTestAgent(t, echoEntryGen{})
	a.priorTurns = priorTurnsStub
	a.foldSegments = true
	a.segCollapseRecorded = csync.NewMap[string, *csync.Map[segmentKey, bool]]()
	a.segmentMaxSteps = 2
	mkMsg(t, svc, sessionID, message.User, message.TextContent{Text: "task"})
	mkMsg(t, svc, sessionID, message.Assistant,
		message.ToolCall{ID: "tc-write", Name: "write", Input: `{"file_path":"out.go","content":"package x\n\n// 500 lines\n"}`, Finished: true})
	mkMsg(t, svc, sessionID, message.Tool,
		message.ToolResult{ToolCallID: "tc-write", Name: "write", Content: "File created successfully"})
	for i := range 7 {
		mkMsg(t, svc, sessionID, message.Assistant,
			message.ToolCall{ID: "tc-b" + string(rune('a'+i)), Name: "bash", Input: `{"command":"ls"}`, Finished: true})
		mkMsg(t, svc, sessionID, message.Tool,
			message.ToolResult{ToolCallID: "tc-b" + string(rune('a'+i)), Name: "bash", Content: "listing"})
	}
	msgs, err := svc.List(t.Context(), sessionID)
	require.NoError(t, err)
	ctx := t.Context()
	a.detectSegments(ctx, sessionID, msgs)

	history, _ := a.preparePrompt(ctx, msgs, false, false, a.newTurnCollapse(0), false)

	call := renderedCall(t, history, "tc-write")
	require.JSONEq(t,
		`{"_collapsed":"prior segment 0 of turn 0 — write args dropped; re-view the file to reconstruct"}`,
		call.Input)
	res := renderedResultText(t, history, "tc-write")
	require.Contains(t, res, "write args dropped — re-view the file")
	require.Contains(t, res, `notebook_recall("result:tc-write")`)
	require.Contains(t, res, "holds only the confirmation")
}
