package message

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/google"
	"charm.land/fantasy/providers/openai"
	"github.com/stretchr/testify/require"
)

func makeTestAttachments(n int, contentSize int) []Attachment {
	attachments := make([]Attachment, n)
	content := []byte(strings.Repeat("x", contentSize))
	for i := range n {
		attachments[i] = Attachment{
			FilePath: fmt.Sprintf("/path/to/file%d.txt", i),
			MimeType: "text/plain",
			Content:  content,
		}
	}
	return attachments
}

// Reasoning replays on part presence, not text: strict
// OpenAI-compatible providers (DeepSeek, Kimi) reject a tool-call
// turn replayed without the reasoning_content field, so an
// empty-thinking part must still emit — the field serializes as "".
// Every reasoning part emits too: a collapse-stripped shell ahead of
// a signed part must not shadow its signature.
func TestToAIMessage_ReasoningEmitsOnPresence(t *testing.T) {
	t.Parallel()

	msg := &Message{
		Role: Assistant,
		Parts: []ContentPart{
			ReasoningContent{Thinking: "", StartedAt: 1, FinishedAt: 2},
			ReasoningContent{Thinking: "signed", ThoughtSignature: "sig", ToolID: "call_1"},
			ToolCall{ID: "call_1", Name: "bash", Input: `{"command":"ls"}`, Finished: true},
		},
	}

	messages := msg.ToAIMessage()
	require.Len(t, messages, 1)
	var reasoning []fantasy.ReasoningPart
	callIdx := -1
	for i, p := range messages[0].Content {
		if rp, ok := p.(fantasy.ReasoningPart); ok {
			reasoning = append(reasoning, rp)
		}
		if tc, ok := p.(fantasy.ToolCallPart); ok && tc.ToolCallID == "call_1" {
			callIdx = i
		}
	}
	require.Len(t, reasoning, 2)
	require.Empty(t, reasoning[0].Text)
	require.Empty(t, reasoning[0].ProviderOptions)
	require.Equal(t, "signed", reasoning[1].Text)
	// The bound part emits directly before its call — google signs
	// the next emitted part positionally.
	require.Equal(t, callIdx-1, 1)
}

func TestToAIMessage_CorruptedMediaData(t *testing.T) {
	t.Parallel()

	msg := &Message{
		Role: Tool,
		Parts: []ContentPart{
			ToolResult{
				ToolCallID: "call_123",
				Name:       "screenshot",
				Content:    "Loaded image/png content",
				Data:       "abc\x80def",
				MIMEType:   "image/png",
			},
		},
	}

	messages := msg.ToAIMessage()
	require.Len(t, messages, 1)
	require.Len(t, messages[0].Content, 1)

	part, ok := messages[0].Content[0].(fantasy.ToolResultPart)
	require.True(t, ok)

	require.Equal(t, "call_123", part.ToolCallID)

	textContent, ok := part.Output.(fantasy.ToolResultOutputContentText)
	require.True(t, ok, "corrupted media should be downgraded to text")
	require.Equal(t, mediaLoadFailedPlaceholder, textContent.Text)
}

func TestToAIMessage_ValidMediaData(t *testing.T) {
	t.Parallel()

	validBase64 := base64.StdEncoding.EncodeToString([]byte{0x89, 0x50, 0x4E, 0x47})

	msg := &Message{
		Role: Tool,
		Parts: []ContentPart{
			ToolResult{
				ToolCallID: "call_456",
				Name:       "screenshot",
				Content:    "Loaded image/png content",
				Data:       validBase64,
				MIMEType:   "image/png",
			},
		},
	}

	messages := msg.ToAIMessage()
	require.Len(t, messages, 1)
	require.Len(t, messages[0].Content, 1)

	part, ok := messages[0].Content[0].(fantasy.ToolResultPart)
	require.True(t, ok)

	require.Equal(t, "call_456", part.ToolCallID)

	mediaContent, ok := part.Output.(fantasy.ToolResultOutputContentMedia)
	require.True(t, ok, "valid media should remain as media")
	require.Equal(t, validBase64, mediaContent.Data)
	require.Equal(t, "image/png", mediaContent.MediaType)
}

func TestToAIMessage_ASCIIButInvalidBase64(t *testing.T) {
	t.Parallel()

	msg := &Message{
		Role: Tool,
		Parts: []ContentPart{
			ToolResult{
				ToolCallID: "call_789",
				Name:       "screenshot",
				Content:    "Loaded image/png content",
				Data:       "not-valid-base64!!!",
				MIMEType:   "image/png",
			},
		},
	}

	messages := msg.ToAIMessage()
	require.Len(t, messages, 1)
	require.Len(t, messages[0].Content, 1)

	part, ok := messages[0].Content[0].(fantasy.ToolResultPart)
	require.True(t, ok)

	require.Equal(t, "call_789", part.ToolCallID)

	textContent, ok := part.Output.(fantasy.ToolResultOutputContentText)
	require.True(t, ok, "ASCII but invalid base64 should be downgraded to text")
	require.Equal(t, mediaLoadFailedPlaceholder, textContent.Text)
}

func BenchmarkPromptWithTextAttachments(b *testing.B) {
	cases := []struct {
		name        string
		numFiles    int
		contentSize int
	}{
		{"1file_100bytes", 1, 100},
		{"5files_1KB", 5, 1024},
		{"10files_10KB", 10, 10 * 1024},
		{"20files_50KB", 20, 50 * 1024},
	}

	for _, tc := range cases {
		attachments := makeTestAttachments(tc.numFiles, tc.contentSize)
		prompt := "Process these files"

		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				_ = PromptWithTextAttachments(prompt, attachments)
			}
		})
	}
}

func TestResetStreamedContent(t *testing.T) {
	t.Parallel()

	msg := &Message{}
	msg.AddImageURL("https://example.com/img.png", "high")
	msg.AppendContent("partial answer")
	msg.AppendReasoningContent("", "thinking...")
	msg.AddToolCall(ToolCall{ID: "1", Name: "bash"})
	msg.AddToolResult(ToolResult{ToolCallID: "1", Content: "output"})
	msg.AddFinish(FinishReasonError, "boom", "stream died")

	msg.ResetStreamedContent()

	// Streamed parts are gone.
	require.Empty(t, msg.Content().Text, "text should be cleared")
	require.Empty(t, msg.ReasoningContent().Thinking, "reasoning should be cleared")
	require.Empty(t, msg.ToolCalls(), "tool calls should be cleared")
	require.Nil(t, msg.FinishPart(), "finish should be cleared")

	// Non-streamed parts survive.
	require.Len(t, msg.ImageURLContent(), 1, "image should survive")
	require.Len(t, msg.ToolResults(), 1, "tool results should survive")
}

func TestResetStreamedContentEmpty(t *testing.T) {
	t.Parallel()

	// Reset on an empty message is a no-op and must not panic.
	msg := &Message{}
	msg.ResetStreamedContent()
	require.Empty(t, msg.Parts)
}

func TestReasoningMutators_PreserveProviderFields(t *testing.T) {
	t.Parallel()

	// Every reasoning mutator is copy-and-mutate: provider metadata
	// written mid-stream survives the delta → end → finish sequence.
	t.Run("google thought signature", func(t *testing.T) {
		t.Parallel()
		msg := &Message{}
		msg.AppendReasoningContent("b1", "thinking ")
		msg.AppendThoughtSignature("b1", "gsig", "call-1")
		msg.AppendReasoningContent("b1", "more")
		msg.FinishThinking("b1")

		got := msg.ReasoningContent()
		require.Equal(t, "thinking more", got.Thinking)
		require.Equal(t, "gsig", got.ThoughtSignature)
		require.Equal(t, "call-1", got.ToolID)
		require.NotZero(t, got.FinishedAt)
	})

	t.Run("anthropic signature", func(t *testing.T) {
		t.Parallel()
		msg := &Message{}
		msg.AppendReasoningContent("b1", "thinking")
		msg.AppendReasoningSignature("b1", "asig")
		msg.AppendReasoningContent("b1", " more")
		msg.FinishThinking("b1")

		got := msg.ReasoningContent()
		require.Equal(t, "thinking more", got.Thinking)
		require.Equal(t, "asig", got.Signature)
		require.NotZero(t, got.FinishedAt)
	})

	t.Run("openai responses metadata", func(t *testing.T) {
		t.Parallel()
		data := &openai.ResponsesReasoningMetadata{ItemID: "rs_1"}
		msg := &Message{}
		msg.AppendReasoningContent("b1", "thinking")
		msg.SetReasoningResponsesData("b1", data)
		msg.AppendReasoningContent("b1", " more")
		msg.FinishThinking("b1")

		got := msg.ReasoningContent()
		require.Equal(t, "thinking more", got.Thinking)
		require.Same(t, data, got.ResponsesData)
		require.NotZero(t, got.FinishedAt)
	})

	t.Run("all providers on one part", func(t *testing.T) {
		t.Parallel()
		data := &openai.ResponsesReasoningMetadata{ItemID: "rs_1"}
		msg := &Message{}
		msg.AppendReasoningContent("b1", "thinking")
		msg.AppendReasoningSignature("b1", "asig")
		msg.AppendThoughtSignature("b1", "gsig", "call-1")
		msg.SetReasoningResponsesData("b1", data)
		msg.FinishThinking("b1")
		msg.AppendReasoningContent("b1", "more")

		got := msg.ReasoningContent()
		require.Equal(t, "thinkingmore", got.Thinking)
		require.Equal(t, "asig", got.Signature)
		require.Equal(t, "gsig", got.ThoughtSignature)
		require.Equal(t, "call-1", got.ToolID)
		require.Same(t, data, got.ResponsesData)
	})
}

func TestReasoningMutators_MultiBlockAddressing(t *testing.T) {
	t.Parallel()

	// Interleaved blocks keep their ids: deltas, signatures, and finish
	// land on the addressed part, never first-part-everything.
	msg := &Message{}
	msg.AppendReasoningContent("a", "ta ")
	msg.AppendReasoningContent("b", "tb ")
	msg.AppendReasoningContent("a", "more-a")
	msg.AppendThoughtSignature("a", "gsig-a", "call-a")
	msg.AppendReasoningSignature("b", "asig-b")
	msg.FinishThinking("a")
	msg.AppendReasoningContent("b", "more-b")

	var a, b ReasoningContent
	for _, part := range msg.Parts {
		if c, ok := part.(ReasoningContent); ok {
			switch c.ID {
			case "a":
				a = c
			case "b":
				b = c
			}
		}
	}
	require.Equal(t, "a", a.ID)
	require.Equal(t, "b", b.ID)
	require.Equal(t, "ta more-a", a.Thinking)
	require.Equal(t, "gsig-a", a.ThoughtSignature)
	require.Equal(t, "call-a", a.ToolID)
	require.NotZero(t, a.FinishedAt)
	require.Equal(t, "tb more-b", b.Thinking)
	require.Equal(t, "asig-b", b.Signature)
	require.Zero(t, b.FinishedAt, "FinishThinking(\"a\") must not close block b")
}

func TestReasoningMutators_EmptyIDFallback(t *testing.T) {
	t.Parallel()

	// Id-less streams accumulate on one part: deltas append to the
	// last-open part, finish closes it, and a later block's deltas merge
	// into it rather than spawn a part ReasoningContent() cannot see.
	msg := &Message{}
	msg.AppendReasoningContent("", "one")
	msg.FinishThinking("")
	msg.AppendReasoningContent("", " two")
	msg.AppendReasoningSignature("", "sig")

	count := 0
	for _, part := range msg.Parts {
		if _, ok := part.(ReasoningContent); ok {
			count++
		}
	}
	require.Equal(t, 1, count, "id-less stream must stay single-part")
	got := msg.ReasoningContent()
	require.Equal(t, "one two", got.Thinking)
	require.Equal(t, "sig", got.Signature)
	require.NotZero(t, got.FinishedAt)
}

func TestReasoningMutators_UnknownIDCreatesPart(t *testing.T) {
	t.Parallel()

	// A signature for a block whose start never streamed still lands —
	// dropped metadata is worse than a carrier part.
	msg := &Message{}
	msg.AppendThoughtSignature("late", "gsig", "call-9")

	got := msg.ReasoningContent()
	require.Equal(t, "late", got.ID)
	require.Equal(t, "gsig", got.ThoughtSignature)
	require.Equal(t, "call-9", got.ToolID)
}

func TestToolCallMutators_PreserveProviderExecuted(t *testing.T) {
	t.Parallel()

	msg := &Message{}
	msg.AddToolCall(ToolCall{ID: "t1", Name: "web_search", ProviderExecuted: true, Input: "{"})
	msg.AppendToolCallInput("t1", `"q":"x"}`)
	msg.FinishToolCall("t1")

	calls := msg.ToolCalls()
	require.Len(t, calls, 1)
	require.True(t, calls[0].ProviderExecuted, "provider-executed flag must survive input/finish rebuilds")
	require.Equal(t, `{"q":"x"}`, calls[0].Input)
	require.True(t, calls[0].Finished)
}

func TestFinishThinking_UnmatchedIDClosesOpenPart(t *testing.T) {
	t.Parallel()

	// An end event no part claims still closes whatever is open — a
	// signature-minted carrier must not linger absorbing id-less events.
	msg := &Message{}
	msg.AppendThoughtSignature("x", "sig", "call-1")
	msg.FinishThinking("y")

	got := msg.ReasoningContent()
	require.Equal(t, "x", got.ID)
	require.Equal(t, "sig", got.ThoughtSignature)
	require.NotZero(t, got.FinishedAt)
}

func TestParseSubAgentReportPromptRoundTrips(t *testing.T) {
	t.Parallel()

	want := SubAgentReport{Label: `odd "label"`, Output: "line one\n</subagent-report>\nline three"}
	got, ok := ParseSubAgentReportPrompt(want.PromptText())
	require.True(t, ok)
	require.Equal(t, want, got)

	_, ok = ParseSubAgentReportPrompt("just a prompt")
	require.False(t, ok)
}

func TestParseJobReportPromptRoundTrips(t *testing.T) {
	t.Parallel()

	want := SubAgentReport{Job: "07A", Label: `go test "./..."`, Output: "Exit code 1\n</job-report>\nFAIL"}
	require.True(t, strings.HasPrefix(want.PromptText(), `<job-report id="07A"`))
	got, ok := ParseSubAgentReportPrompt(want.PromptText())
	require.True(t, ok)
	require.Equal(t, want, got)
}

func TestSubAgentReportMidTurn(t *testing.T) {
	t.Parallel()

	report := SubAgentReport{Label: "betty-review", Output: "two findings"}
	folded := report
	folded.MidTurn = true

	require.True(t, strings.HasPrefix(folded.PromptText(), report.PromptText()+"\n\n<system_reminder>"))
	require.Contains(t, folded.PromptText(), `subagent "betty-review" arrived while you were working`)
	require.NotContains(t, report.PromptText(), "system_reminder")
	require.True(t, report.SameReport(folded))
	require.False(t, report.SameReport(SubAgentReport{Label: "betty-review", Output: "other"}))
}

func TestToAIMessage_SignedReasoningReplayed(t *testing.T) {
	t.Parallel()

	msg := &Message{
		Role: Assistant,
		Parts: []ContentPart{
			ReasoningContent{Signature: "sig"},
			TextContent{Text: "hello"},
		},
	}

	messages := msg.ToAIMessage()
	require.Len(t, messages, 1)
	require.Len(t, messages[0].Content, 2)

	// Text emits first; the unbound signed reasoning part rides the
	// turn right after it.
	reasoning, ok := messages[0].Content[1].(fantasy.ReasoningPart)
	require.True(t, ok)
	require.Empty(t, reasoning.Text)
	require.NotNil(t, reasoning.ProviderOptions)

	// Anthropic rejects blank text blocks; signed reasoning must survive.
	msg.Parts[1] = TextContent{Text: " \t\n\u2003"}
	replayed := msg.ToAIMessage()
	require.Len(t, replayed, 1)
	require.Equal(t, messages[0].Content[1:], replayed[0].Content)
}

func TestToAIMessage_RedactedReasoningReplayed(t *testing.T) {
	t.Parallel()

	msg := &Message{Role: Assistant}
	msg.AppendReasoningContent("r1", "")
	msg.AppendRedactedReasoning("r1", "opaque")
	msg.FinishThinking("r1")

	encoded, err := marshalParts(msg.Parts)
	require.NoError(t, err)
	parts, err := unmarshalParts(encoded)
	require.NoError(t, err)
	msg.Parts = parts

	messages := msg.ToAIMessage()
	require.Len(t, messages, 1)
	require.Len(t, messages[0].Content, 1)
	part, ok := messages[0].Content[0].(fantasy.ReasoningPart)
	require.True(t, ok)
	require.Equal(t, &anthropic.ReasoningOptionMetadata{RedactedData: "opaque"}, part.ProviderOptions[anthropic.Name])
}

func TestToAIMessage_RedactedBlocksStayApart(t *testing.T) {
	t.Parallel()

	reasoningOptions := func(t *testing.T, msg *Message) []fantasy.ReasoningPart {
		t.Helper()
		encoded, err := marshalParts(msg.Parts)
		require.NoError(t, err)
		parts, err := unmarshalParts(encoded)
		require.NoError(t, err)
		msg.Parts = parts

		var out []fantasy.ReasoningPart
		for _, part := range msg.ToAIMessage()[0].Content {
			if reasoning, ok := part.(fantasy.ReasoningPart); ok {
				out = append(out, reasoning)
			}
		}
		return out
	}

	t.Run("two redacted blocks", func(t *testing.T) {
		t.Parallel()
		msg := &Message{Role: Assistant}
		msg.AppendReasoningContent("r1", "")
		msg.AppendRedactedReasoning("r1", "first")
		msg.FinishThinking("r1")
		msg.AppendReasoningContent("r2", "")
		msg.AppendRedactedReasoning("r2", "second")
		msg.FinishThinking("r2")

		parts := reasoningOptions(t, msg)
		require.Len(t, parts, 2)
		require.Equal(t, &anthropic.ReasoningOptionMetadata{RedactedData: "first"}, parts[0].ProviderOptions[anthropic.Name])
		require.Equal(t, &anthropic.ReasoningOptionMetadata{RedactedData: "second"}, parts[1].ProviderOptions[anthropic.Name])
	})

	t.Run("thinking then redacted", func(t *testing.T) {
		t.Parallel()
		msg := &Message{Role: Assistant}
		msg.AppendReasoningContent("r1", "hmm")
		msg.AppendReasoningSignature("r1", "sig")
		msg.FinishThinking("r1")
		msg.AppendReasoningContent("r2", "")
		msg.AppendRedactedReasoning("r2", "opaque")
		msg.FinishThinking("r2")

		parts := reasoningOptions(t, msg)
		require.Len(t, parts, 2)
		require.Equal(t, "hmm", parts[0].Text)
		require.Equal(t, &anthropic.ReasoningOptionMetadata{Signature: "sig"}, parts[0].ProviderOptions[anthropic.Name])
		require.Equal(t, &anthropic.ReasoningOptionMetadata{RedactedData: "opaque"}, parts[1].ProviderOptions[anthropic.Name])
	})

	t.Run("redacted then thinking", func(t *testing.T) {
		t.Parallel()
		msg := &Message{Role: Assistant}
		msg.AppendReasoningContent("r1", "")
		msg.AppendRedactedReasoning("r1", "opaque")
		msg.FinishThinking("r1")
		msg.AppendReasoningContent("r2", "hmm")
		msg.AppendReasoningSignature("r2", "sig")
		msg.FinishThinking("r2")

		parts := reasoningOptions(t, msg)
		require.Len(t, parts, 2)
		require.Equal(t, &anthropic.ReasoningOptionMetadata{RedactedData: "opaque"}, parts[0].ProviderOptions[anthropic.Name])
		require.Equal(t, "hmm", parts[1].Text)
		require.Equal(t, "hmm", msg.ReasoningContent().Thinking, "redacted blocks do not hide visible thinking")
	})
}

func TestReasoningMutatorsPreserveReplayData(t *testing.T) {
	t.Parallel()

	data := &openai.ResponsesReasoningMetadata{ItemID: "item"}
	msg := &Message{Role: Assistant}
	msg.AppendReasoningContent("r1", "think")
	msg.AppendReasoningSignature("r1", "sig")
	msg.SetReasoningResponsesData("r1", data)
	msg.AppendThoughtSignature("r1", "thought", "tool-1")
	msg.AppendReasoningContent("r1", "ing")
	msg.FinishThinking("r1")

	reasoning := msg.ReasoningContent()
	require.Equal(t, "thinking", reasoning.Thinking)
	require.Equal(t, "sig", reasoning.Signature)
	require.Equal(t, "thought", reasoning.ThoughtSignature)
	require.Equal(t, "tool-1", reasoning.ToolID)
	require.Same(t, data, reasoning.ResponsesData)
	require.NotZero(t, reasoning.FinishedAt)

	messages := msg.ToAIMessage()
	require.Len(t, messages, 1)
	part, ok := messages[0].Content[0].(fantasy.ReasoningPart)
	require.True(t, ok)
	require.Equal(t, &google.ReasoningMetadata{Signature: "thought", ToolID: "tool-1"}, part.ProviderOptions[google.Name])
}

func TestToAIMessage_UserContextReplayed(t *testing.T) {
	t.Parallel()

	msg := &Message{
		Role: User,
		Parts: []ContentPart{
			TextContent{Text: "  continue  ", Context: "<host_context>x</host_context>\n\n"},
		},
	}

	messages := msg.ToAIMessage()
	require.Len(t, messages, 1)
	part, ok := messages[0].Content[0].(fantasy.TextPart)
	require.True(t, ok)
	require.Equal(t, "<host_context>x</host_context>\n\n  continue  ", part.Text)

	// Omit blank replay text only after composing the stored context.
	content := TextContent{Text: " \t\n\u2003", Context: "<host_context>x</host_context>\n\n"}
	msg.Parts[0] = content
	messages = msg.ToAIMessage()
	require.Len(t, messages, 1)
	require.Equal(t, []fantasy.MessagePart{fantasy.TextPart{Text: content.Context + content.Text}}, messages[0].Content)
	require.Equal(t, content, msg.Content())

	msg.Parts[0] = TextContent{Text: content.Text}
	messages = msg.ToAIMessage()
	require.Len(t, messages, 1)
	require.Empty(t, messages[0].Content)
}

func TestAppendContentKeepsContext(t *testing.T) {
	t.Parallel()

	msg := &Message{Parts: []ContentPart{TextContent{Text: "a", Hidden: true, Context: "ctx"}}}
	msg.AppendContent("b")
	require.Equal(t, TextContent{Text: "ab", Hidden: true, Context: "ctx"}, msg.Content())
}

func TestStartToolCallSurvivesInputUpdates(t *testing.T) {
	t.Parallel()

	var msg Message
	msg.AddToolCall(ToolCall{ID: "1", Name: "bash"})
	require.Zero(t, msg.ToolCalls()[0].StartedAtMs, "a call that only streamed in has not started")

	require.True(t, msg.StartToolCall("1", 42))
	msg.AddToolCall(ToolCall{ID: "1", Name: "bash", Input: "{}", Finished: true})
	msg.FinishToolCall("1")
	require.Equal(t, int64(42), msg.ToolCalls()[0].StartedAtMs)

	require.False(t, msg.StartToolCall("missing", 1))
}

func TestReasoningStatesAreDistinct(t *testing.T) {
	t.Parallel()

	msg := Message{Role: Assistant, Parts: []ContentPart{ReasoningContent{Thinking: "hmm", StartedAt: 1}}}
	require.True(t, msg.IsStreamingReasoning())
	require.True(t, msg.HasReasoningAwaitingAnswer())

	msg.FinishThinking("")
	require.False(t, msg.IsStreamingReasoning(), "the reasoning block closed")
	require.True(t, msg.HasReasoningAwaitingAnswer(), "but no answer has arrived yet")
}
