package domain

import "context"

// Tool AgentLoop 可调用的工具。
//
// 安全边界：LLM 只负责"决策"（输出 tool_calls），真正的执行由程序完成；
// 工具是白名单注册的，参数由 Execute 自行校验。
type Tool interface {
	Name() string
	Description() string
	// Parameters 返回 OpenAI function calling 的参数 JSON Schema。
	Parameters() map[string]any
	Execute(ctx context.Context, args map[string]any) (string, error)
}
