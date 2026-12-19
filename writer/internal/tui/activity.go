package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/llm/codex/auth"
	"github.com/dailz1/go-agent/writer/internal/engine"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

func stageName(stage manuscript.Stage) string {
	switch stage {
	case manuscript.StageResearch:
		return "资料研究"
	case manuscript.StageOutlined:
		return "大纲已就绪"
	case manuscript.StageDrafting:
		return "章节写作"
	case manuscript.StageReviewing:
		return "冷读审校"
	case manuscript.StageNeedsReview:
		return "待人工检查"
	case manuscript.StageDone:
		return "文章已交付"
	default:
		return "待开始"
	}
}

func sectionProgress(s engine.Status) (done, next int) {
	for i, section := range s.Sections {
		if section.Completed {
			done++
		} else if next == 0 {
			next = i + 1
		}
	}
	return done, next
}

func (m model) runLine() string {
	switch m.status.Stage {
	case manuscript.StageResearch:
		return "正在研究资料"
	case manuscript.StageOutlined:
		if m.pending.action == revise {
			return "正在修改大纲"
		}
		return "正在刷新大纲"
	case manuscript.StageDrafting:
		if _, next := sectionProgress(m.status); next > 0 {
			return fmt.Sprintf("正在写第 %d 节", next)
		}
		return "正在整理已保存的章节"
	case manuscript.StageReviewing, manuscript.StageNeedsReview, manuscript.StageDone:
		return "冷读审校中"
	default:
		return "正在准备"
	}
}

func toolLabel(name string) string {
	switch name {
	case "evidence_list":
		return "列出已有证据"
	case "evidence_add":
		return "保存证据"
	case "read_excerpt":
		return "读取本地资料"
	case "submit_outline":
		return "提交大纲"
	case "save_section":
		return "保存章节"
	default:
		if strings.HasPrefix(name, "search__") {
			return "查找资料"
		}
		return "使用辅助工具"
	}
}

func reviewLine(round int, pass bool) string {
	if pass {
		return fmt.Sprintf("冷读第 %d 轮通过", round)
	}
	return fmt.Sprintf("冷读第 %d 轮未通过", round)
}

func reviewIssue(reason string) string {
	switch reason {
	case manuscript.ReasonRoundsExhausted:
		return "冷读仍未通过，请先检查稿件"
	case manuscript.ReasonFilesChanged:
		return "稿件文件有改动，请先检查再重新审校"
	case manuscript.ReasonPreflightFailed:
		return "稿件未通过交付检查，请先检查再重新审校"
	case "invalid_review":
		return "冷读没有给出可用结果，请按 F5 重新审校"
	default:
		return "稿件需要人工检查"
	}
}

func (m *model) noteError(err error, fallback string) {
	m.setError(humanError(err, fallback), err.Error())
}

func (m *model) setError(line, detail string) {
	m.errorDetail, m.detailOffset = detail, 0
	m.addTurn(engine.Turn{Role: engine.TurnError, Text: line})
}

func humanError(err error, fallback string) string {
	if parse, ok := errors.AsType[*manuscript.ParseError](err); ok {
		detail := "不符合大纲格式"
		switch {
		case strings.HasPrefix(parse.Msg, "证据 references"):
			detail = "『证据』栏引用了不存在的证据编号"
		case strings.HasPrefix(parse.Msg, "证据 lists"):
			detail = "『证据』栏有重复的证据编号"
		case strings.HasPrefix(parse.Msg, "证据"):
			detail = "『证据』栏需要有效的证据编号"
		case strings.Contains(parse.Msg, "carries no 缺口"):
			detail = "没有证据时，请在『缺口』栏写明原因"
		case strings.Contains(parse.Msg, "has no 论点"), parse.Msg == "论点 is empty":
			detail = "需要填写『论点』"
		case strings.Contains(parse.Msg, "has no 承接"), parse.Msg == "承接 is empty":
			detail = "需要填写『承接』"
		}
		return fmt.Sprintf("大纲格式有问题：第 %d 行%s。", parse.Line, detail)
	}
	switch {
	case errors.Is(err, manuscript.ErrOutlineChanged):
		return "大纲文件已变化，请按 F5 刷新后再批准。"
	case errors.Is(err, manuscript.ErrTargetChanged):
		return "章节文件已变化，请先检查稿件。"
	case errors.Is(err, auth.ErrLoginRequired):
		return "模型服务需要重新登录，请退出后运行 writer login。"
	case errors.Is(err, context.Canceled):
		return "本次操作已取消。"
	case errors.Is(err, context.DeadlineExceeded):
		return "本次操作超时，请重试。"
	case errors.Is(err, engine.ErrNoSubmission):
		return "模型没有提交可保存的内容，请按 F5 继续。"
	}
	if _, ok := errors.AsType[*llm.APIError](err); ok || strings.Contains(err.Error(), "provider request failed") {
		return "模型服务暂时不可用，请按 F5 继续。"
	}
	return fallback
}
