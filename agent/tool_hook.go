package agent

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/dailz1/go-agent/tool"
)

type ToolHookPhase int

const (
	ToolHookPre ToolHookPhase = iota
	ToolHookPost
)

// ToolHookCall 是一次工具调用在固定时机交给回调的事实。Args 与 Result 是隔离副本，
// 回调改写不影响执行与入史。Post 时工具正常返回则 Result 非 nil、Err 为 nil；
// 工具返回 Go error 则 Err 非 nil、Result 为 nil。
type ToolHookCall struct {
	Phase    ToolHookPhase
	ThreadID string // 临时运行为空
	Round    int    // 零基逻辑轮号，与 RoundContextRequest.Round 同口径
	CallID   string // 模型给出的调用 ID，不作跨运行的持久操作 ID
	Name     string
	Args     json.RawMessage
	Result   *tool.ToolResult // 仅 Post
	Err      error            // 仅 Post
}

type ToolExecutionHook func(context.Context, ToolHookCall) (refusal string, err error)

// WithToolExecutionHook sets a synchronous hook for tools dispatched by this
// Agent. A nil hook leaves the configured tool concurrency unchanged.
func WithToolExecutionHook(fn ToolExecutionHook) Option {
	return func(a *Agent) { a.toolExecutionHook = fn }
}

func (a *Agent) toolRoundIsSerial() bool {
	return a.toolConcurrency == 1 || a.toolExecutionHook != nil
}

func threadOf(sess *persistence) string {
	if sess == nil {
		return ""
	}
	return sess.thread
}

func (a *Agent) callToolExecutionHook(ctx context.Context, call ToolHookCall) (refusal string, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("hook panicked: %v", recovered)
		}
	}()
	return a.toolExecutionHook(ctx, call)
}
