package tui

import (
	"strings"
	"testing"
)

func TestArticleTitle(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, brief, want string
	}{
		{name: "extract topic", brief: "写一篇 数据库锁等待 的博客，先给排查步骤", want: "数据库锁等待"},
		{name: "keep plain topic", brief: " 锁等待排查\n给一段 SQL", want: "锁等待排查"},
		{name: "bound long title by rune", brief: strings.Repeat("锁", 50), want: strings.Repeat("锁", 48) + "…"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := articleTitle(tt.brief); got != tt.want {
				t.Errorf("articleTitle() = %q; want %q", got, tt.want)
			}
		})
	}
}
