package domain

// Role 消息角色，对齐 OpenAI Chat Completions 协议。
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// Message 领域层的对话消息。
type Message struct {
	Role       Role
	Content    string
	ToolCallID string // 仅 RoleTool 消息使用，用于把工具结果关联回某次 tool_call
}
