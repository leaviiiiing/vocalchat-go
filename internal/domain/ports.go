package domain

import "context"

// ---- LLM 端口 ----

// LLMClient 大模型客户端端口。MVP 实现见 infrastructure/llm（OpenAI 兼容协议，
// 一份客户端同时支持 Ollama / Qwen DashScope / DeepSeek）。
type LLMClient interface {
	// Chat 非流式对话，返回完整响应。
	Chat(ctx context.Context, req ChatRequest) (ChatResponse, error)
	// ChatStream 流式对话：正文增量实时经 onDelta 回调（可传 nil），
	// 返回值与 Chat 一致——Content 为完整正文，ToolCalls 为合并后的工具调用。
	ChatStream(ctx context.Context, req ChatRequest, onDelta func(string)) (ChatResponse, error)
}

// ToolCall 模型决策出的工具调用。Arguments 为 JSON 字符串，由工具自行解析。
type ToolCall struct {
	ID        string
	Name      string
	Arguments string
}

// ChatMessage LLM 协议层的消息（比领域 Message 多携带 ToolCalls，
// 用于把"模型决策调用工具"这个事实回放进上下文）。
type ChatMessage struct {
	Role       Role
	Content    string
	ToolCallID string
	ToolCalls  []ToolCall
}

type ChatRequest struct {
	Model       string
	Messages    []ChatMessage
	Tools       []Tool
	Temperature float64
}

type ChatResponse struct {
	// FinishReason: "stop" | "tool_calls" | "length" | 其他模型自定义值
	FinishReason string
	Content      string
	ToolCalls    []ToolCall
}

// ---- 语音端口 ----

// ASR 语音识别端口。MVP 用 fake 实现保证管线可跑，
// 接腾讯云时替换为 tencentcloud-sdk-go 的实时识别适配器。
type ASR interface {
	Transcribe(ctx context.Context, audio []byte) (string, error)
}

// Speech 一段合成语音：16bit 小端单声道 PCM，时长 = len(PCM) / 2 / SampleRate。
type Speech struct {
	PCM        []byte
	SampleRate int
}

// TTS 语音合成端口。采样率由具体模型决定（各不相同），所以随语音一起返回，
// 经 WS 下发时告知客户端，而不是写死在协议里。
type TTS interface {
	Synthesize(ctx context.Context, text string) (Speech, error)
}

// ---- 存储端口 ----

// DialogueStore 会话历史存储端口。
// MVP 用内存实现；后续接 MySQL/Redis 时替换 infrastructure 实现即可。
type DialogueStore interface {
	Append(userID string, msgs ...Message)
	History(userID string) []Message
	Reset(userID string)
}
