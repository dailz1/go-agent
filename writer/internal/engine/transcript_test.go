//go:build linux

package engine

import (
	"slices"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/tool"
)

func TestTranscriptReplaysDurableConversationInOrder(t *testing.T) {
	t.Parallel()
	const brief = "写一篇 Go 博客"
	const reader = "会写 Go，没用过 runtime.Goexit"
	const firstComment, secondComment = "先给示例。", "再强调限制。"
	const steer = "补一条可操作建议。"
	revised := strings.ReplaceAll(demoOutline, "Intro", "New title")
	var fastCalls int
	cfg := fixtureConfig(t)
	cfg.Providers = []llm.Provider{
		draftProbe{name: cfg.Fast.Provider, reply: func(
			_ []llm.Message, _ []tool.ToolInfo, _ llm.Options,
		) ([]llm.Chunk, error) {
			fastCalls++
			switch fastCalls {
			case 1:
				// A terminal model reply without a submission must also replay.
				return []llm.Chunk{
					&llm.TextDeltaChunk{Text: "先想想。"}, &llm.DoneChunk{FinishReason: "stop"},
				}, nil
			case 2:
				return transcriptToolReply("第一版。", "submit_outline", outlineArgs{Markdown: demoOutline}), nil
			case 3:
				return transcriptToolReply("按意见调整。", "submit_outline", outlineArgs{Markdown: demoOutline}), nil
			default:
				return transcriptToolReply("补上边界。", "submit_outline", outlineArgs{Markdown: revised}), nil
			}
		}},
		draftProbe{name: cfg.Strong.Provider, reply: func(
			_ []llm.Message, tools []tool.ToolInfo, _ llm.Options,
		) ([]llm.Chunk, error) {
			if len(tools) == 0 {
				return []llm.Chunk{
					&llm.TextDeltaChunk{Text: passingReview}, &llm.DoneChunk{FinishReason: "stop"},
				}, nil
			}
			if tools[0].Name == "save_section" {
				// The wrong section produces a durable soft error before retrying.
				if fastCalls == 4 {
					fastCalls++
					return transcriptToolReply("开始写。", "save_section", sectionArgs{ID: "wrong", Markdown: "Body"}), nil
				}
			}
			return transcriptToolReply("已写好。", "save_section", sectionArgs{ID: "first", Markdown: "保留正文。"}), nil
		}},
	}
	e, slug := createArticle(t, cfg, WithResearchBrief(brief))
	if _, err := collect(e.Run(t.Context(), slug, WithAudience(reader))); err == nil {
		t.Fatal("a text-only reply unexpectedly completed the research job")
	}
	run := func(opts ...RunOption) {
		t.Helper()
		if _, err := collect(e.Run(t.Context(), slug, opts...)); err != nil {
			t.Fatal(err)
		}
	}
	run()
	run(WithComment(firstComment))
	if _, err := e.Steer(t.Context(), slug, "steer", steer); err != nil {
		t.Fatal(err)
	}
	run(WithComment(secondComment))
	if _, err := e.Approve(t.Context(), slug); err != nil {
		t.Fatal(err)
	}
	run()
	run()

	reopened, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	turns, err := reopened.Transcript(t.Context(), slug)
	if err != nil {
		t.Fatal(err)
	}
	want := []Turn{
		{Role: TurnUser, Text: brief},
		{Role: TurnAssistant, Text: AudienceQuestion},
		{Role: TurnUser, Text: reader},
		{Role: TurnAssistant, Text: "先想想。"},
		{Role: TurnAssistant, Text: "第一版。"},
		{Role: TurnTool, Text: "submit_outline"},
		{Role: TurnUser, Text: firstComment},
		{Role: TurnAssistant, Text: "按意见调整。"},
		{Role: TurnTool, Text: "submit_outline"},
		{Role: TurnUser, Text: steer},
		{Role: TurnUser, Text: secondComment},
		{Role: TurnAssistant, Text: "补上边界。"},
		{Role: TurnTool, Text: "submit_outline"},
		{Role: TurnArtifact, Artifact: ArtifactOutline, Text: revised},
		{Role: TurnAssistant, Text: "开始写。"},
		{Role: TurnTool, Text: "save_section"},
		{Role: TurnError, Text: "工具未能完成本次调用。"},
		{Role: TurnAssistant, Text: "已写好。"},
		{Role: TurnTool, Text: "save_section"},
		{Role: TurnArtifact, Artifact: ArtifactSection, Text: "保留正文。", Heading: "第 1 节", SectionID: "first"},
	}
	last := len(turns) - 1
	if last != len(want) || !slices.Equal(turns[:last], want) {
		t.Fatalf("replayed turns:\n%+v\nwant:\n%+v followed by the review report", turns, want)
	}
	if turn := turns[last]; turn.Role != TurnArtifact || turn.Artifact != ArtifactReview ||
		!strings.Contains(turn.Text, "语法：") {
		t.Fatalf("missing formatted latest review: %+v", turn)
	}
}

func transcriptToolReply(text, name string, args any) []llm.Chunk {
	chunks, _ := toolReply(name, "call", args)
	return append([]llm.Chunk{&llm.TextDeltaChunk{Text: text}}, chunks...)
}
