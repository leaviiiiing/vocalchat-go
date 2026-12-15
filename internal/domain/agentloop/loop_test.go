package agentloop

import (
	"context"
	"strings"
	"testing"

	"github.com/leaviiiiing/vocalchat-go/internal/domain"
)

// fakeLLM 脚本化模型：按调用顺序返回预设响应，用于测试 AgentLoop 的循环逻辑。
type fakeLLM struct {
	calls     int
	responses []domain.ChatResponse
}

func (f *fakeLLM) Chat(_ context.Context, _ domain.ChatRequest) (domain.ChatResponse, error) {
	idx := f.calls
	if idx >= len(f.responses) {
		idx = len(f.responses) - 1
	}
	f.calls++
	return f.responses[idx], nil
}

// ChatStream 把预设响应的正文按 rune 逐片回调，模拟流式输出。
func (f *fakeLLM) ChatStream(ctx context.Context, req domain.ChatRequest, onDelta func(string)) (domain.ChatResponse, error) {
	resp, err := f.Chat(ctx, req)
	if err == nil && onDelta != nil {
		for _, r := range resp.Content {
			onDelta(string(r))
		}
	}
	return resp, err
}

// recordingTool 记录执行参数的工具。
type recordingTool struct {
	args map[string]any
}

func (t *recordingTool) Name() string        { return "recorder" }
func (t *recordingTool) Description() string { return "记录参数" }
func (t *recordingTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"k": map[string]any{"type": "string"},
		},
	}
}
func (t *recordingTool) Execute(_ context.Context, args map[string]any) (string, error) {
	t.args = args
	return "工具结果 42", nil
}

// TestRunToolThenStop 验证主流程：决策→执行→反馈→最终回答。
func TestRunToolThenStop(t *testing.T) {
	tool := &recordingTool{}
	llm := &fakeLLM{responses: []domain.ChatResponse{
		{FinishReason: "tool_calls", ToolCalls: []domain.ToolCall{{ID: "call-1", Name: "recorder", Arguments: `{"k":"v"}`}}},
		{FinishReason: "stop", Content: "最终回答"},
	}}
	loop := New(llm, []domain.Tool{tool}, 10, 0.2)

	var stages []Stage
	answer, err := loop.Run(context.Background(), "system", nil, func(e Event) {
		stages = append(stages, e.Stage)
	}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if answer != "最终回答" {
		t.Fatalf("answer = %q, want 最终回答", answer)
	}
	if tool.args == nil || tool.args["k"] != "v" {
		t.Fatalf("tool args = %v, want k=v", tool.args)
	}
	// 事件顺序：decision → action → observation → complete
	if len(stages) != 4 {
		t.Fatalf("stages = %v, want 4 个阶段", stages)
	}
	if stages[0] != StageDecision || stages[len(stages)-1] != StageComplete {
		t.Fatalf("stages 顺序错误: %v", stages)
	}
}

// TestRunMaxIterations 验证循环上限：模型一直要求调工具时按 maxIterations 终止。
func TestRunMaxIterations(t *testing.T) {
	llm := &fakeLLM{responses: []domain.ChatResponse{
		{FinishReason: "tool_calls", ToolCalls: []domain.ToolCall{{ID: "c", Name: "recorder", Arguments: `{}`}}},
	}}
	loop := New(llm, []domain.Tool{&recordingTool{}}, 3, 0.2)

	_, err := loop.Run(context.Background(), "s", nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "最大迭代次数") {
		t.Fatalf("err = %v, want 达到最大迭代次数", err)
	}
	if llm.calls != 3 {
		t.Fatalf("calls = %d, want 3", llm.calls)
	}
}

// TestRunUnknownTool 验证未知工具以错误反馈回填，模型有机会修正。
func TestRunUnknownTool(t *testing.T) {
	llm := &fakeLLM{responses: []domain.ChatResponse{
		{FinishReason: "tool_calls", ToolCalls: []domain.ToolCall{{ID: "c1", Name: "not_exist", Arguments: `{}`}}},
		{FinishReason: "stop", Content: "我换一种方式回答"},
	}}
	loop := New(llm, []domain.Tool{&recordingTool{}}, 10, 0.2)

	answer, err := loop.Run(context.Background(), "s", nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if answer != "我换一种方式回答" {
		t.Fatalf("answer = %q", answer)
	}
}

// TestRunStreamsTokens 验证最终回答以增量形式按序实时推出。
func TestRunStreamsTokens(t *testing.T) {
	llm := &fakeLLM{responses: []domain.ChatResponse{
		{FinishReason: "stop", Content: "现在是十二点"},
	}}
	loop := New(llm, nil, 10, 0.2)

	var tokens []string
	answer, err := loop.Run(context.Background(), "s", nil, nil, func(delta string) {
		tokens = append(tokens, delta)
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := strings.Join(tokens, ""); got != answer {
		t.Fatalf("tokens 拼接 = %q, want %q", got, answer)
	}
	if len(tokens) != len([]rune(answer)) {
		t.Fatalf("共 %d 个增量, want %d", len(tokens), len([]rune(answer)))
	}
}

// TestRunStreamsPreamble 验证决策轮夹带的前导文本同样实时推出、不回滚：
// 流式下模型是中途才决定调工具的，此前已发出的文本收不回来。
func TestRunStreamsPreamble(t *testing.T) {
	llm := &fakeLLM{responses: []domain.ChatResponse{
		{FinishReason: "tool_calls", Content: "我来算算。",
			ToolCalls: []domain.ToolCall{{ID: "c", Name: "recorder", Arguments: `{}`}}},
		{FinishReason: "stop", Content: "结果是 42"},
	}}
	loop := New(llm, []domain.Tool{&recordingTool{}}, 10, 0.2)

	var tokens []string
	if _, err := loop.Run(context.Background(), "s", nil, nil, func(d string) { tokens = append(tokens, d) }); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := strings.Join(tokens, ""); got != "我来算算。结果是 42" {
		t.Fatalf("tokens 拼接 = %q, want 前导文本 + 最终回答", got)
	}
}

// TestRunToolCallsWithStopFinishReason 验证轮次判定以"是否带工具调用"为准：
// 部分实现（如某些版本的 Ollama）在工具调用轮仍报 finish_reason=stop。
func TestRunToolCallsWithStopFinishReason(t *testing.T) {
	tool := &recordingTool{}
	llm := &fakeLLM{responses: []domain.ChatResponse{
		{FinishReason: "stop", ToolCalls: []domain.ToolCall{{ID: "c", Name: "recorder", Arguments: `{"k":"v"}`}}},
		{FinishReason: "stop", Content: "最终回答"},
	}}
	loop := New(llm, []domain.Tool{tool}, 10, 0.2)

	answer, err := loop.Run(context.Background(), "s", nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if answer != "最终回答" {
		t.Fatalf("answer = %q, want 最终回答", answer)
	}
	if tool.args == nil || tool.args["k"] != "v" {
		t.Fatalf("工具未被调用: args = %v", tool.args)
	}
}

// TestRunFinishReasonToolCallsWithoutCalls 验证只有 finish_reason 声称调工具、
// 却没有给出任何调用时报错，而不是把空正文当最终回答。
func TestRunFinishReasonToolCallsWithoutCalls(t *testing.T) {
	llm := &fakeLLM{responses: []domain.ChatResponse{{FinishReason: "tool_calls"}}}
	loop := New(llm, nil, 10, 0.2)

	_, err := loop.Run(context.Background(), "s", nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "没有返回任何工具调用") {
		t.Fatalf("err = %v, want 没有任何工具调用", err)
	}
}
