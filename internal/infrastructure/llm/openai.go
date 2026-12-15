// Package llm 提供 OpenAI 兼容协议的 Chat Completions 客户端。
// 同一份客户端同时支持：
//   - Ollama（本地免费）：http://127.0.0.1:11434/v1
//   - Qwen DashScope（兼容模式）：https://dashscope.aliyuncs.com/compatible-mode/v1
//   - DeepSeek：https://api.deepseek.com/v1
//
// 底层统一走流式（stream: true）：正文每生成一片就经 onDelta 实时回调，
// 三家的流式分片格式一致（delta.content / delta.tool_calls），一份解析代码通用。
package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/leaviiiiing/vocalchat-go/internal/domain"
)

// maxSSELineBytes 单行 SSE 的上限。流式分片通常很小，留足余量即可。
const maxSSELineBytes = 1 << 20

type OpenAIClient struct {
	baseURL string
	apiKey  string
	model   string
	http    *http.Client
}

func NewOpenAIClient(baseURL, apiKey, model string) *OpenAIClient {
	return &OpenAIClient{
		baseURL: baseURL,
		apiKey:  apiKey,
		model:   model,
		http:    &http.Client{Timeout: 120 * time.Second},
	}
}

// ---- 协议结构 ----

type apiToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type apiToolCall struct {
	ID       string              `json:"id"`
	Type     string              `json:"type"`
	Function apiToolCallFunction `json:"function"`
}

type apiMessage struct {
	Role       string        `json:"role"`
	Content    string        `json:"content,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
	ToolCalls  []apiToolCall `json:"tool_calls,omitempty"`
}

type apiTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	} `json:"function"`
}

type chatRequest struct {
	Model       string       `json:"model"`
	Messages    []apiMessage `json:"messages"`
	Tools       []apiTool    `json:"tools,omitempty"`
	Temperature float64      `json:"temperature"`
	Stream      bool         `json:"stream"`
}

// apiToolCallDelta 流式协议里的工具调用分片：首片带 id/name，
// 后续分片只带 index 与需要追加的 arguments。
type apiToolCallDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// chatChunk 流式响应里的一个分片（data: 后面那行 JSON）。
type chatChunk struct {
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Content   string             `json:"content"`
			ToolCalls []apiToolCallDelta `json:"tool_calls"`
		} `json:"delta"`
		// FinishReason 未结束时分片里是 null，用指针区分"没有"与"空串"。
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// Chat 执行一次非流式对话请求：底层同样走流式，只是不回调增量。
func (c *OpenAIClient) Chat(ctx context.Context, req domain.ChatRequest) (domain.ChatResponse, error) {
	return c.ChatStream(ctx, req, nil)
}

// ChatStream 执行一次流式对话请求：正文增量实时经 onDelta 回调，
// 返回值与 Chat 一致（Content 为完整正文，ToolCalls 为合并后的工具调用）。
//
// 一旦分片里出现工具调用，之后的正文不再回调：模型决定调工具后基本不再输出正文，
// 而此前已经实时发出的前导文本（"我来帮你算算"之类）无法回滚，按过程性发言处理。
func (c *OpenAIClient) ChatStream(ctx context.Context, req domain.ChatRequest, onDelta func(string)) (domain.ChatResponse, error) {
	model := req.Model
	if model == "" {
		model = c.model
	}

	body := chatRequest{
		Model:       model,
		Messages:    toAPIMessages(req.Messages),
		Temperature: req.Temperature,
		Stream:      true,
	}
	for _, t := range req.Tools {
		body.Tools = append(body.Tools, toAPITool(t))
	}

	raw, err := json.Marshal(body)
	if err != nil {
		return domain.ChatResponse{}, fmt.Errorf("marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.baseURL+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return domain.ChatResponse{}, fmt.Errorf("build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return domain.ChatResponse{}, fmt.Errorf("llm request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, maxSSELineBytes))
		return domain.ChatResponse{}, fmt.Errorf("llm status %d: %s", resp.StatusCode, truncate(string(data), 300))
	}
	return c.readStream(ctx, resp.Body, onDelta)
}

// readStream 逐行解析 SSE 响应体，累积正文与工具调用，遇到 [DONE] 或 EOF 结束。
func (c *OpenAIClient) readStream(ctx context.Context, body io.Reader, onDelta func(string)) (domain.ChatResponse, error) {
	var (
		result       domain.ChatResponse
		content      strings.Builder
		toolCalls    []domain.ToolCall
		toolSlot     = map[int]int{} // 分片 index → toolCalls 下标
		toolCallSeen bool
		choiceSeen   bool
	)

	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64*1024), maxSSELineBytes)
	for line := 1; sc.Scan(); line++ {
		data, ok := sseData(sc.Text())
		if !ok {
			continue
		}
		if data == "[DONE]" {
			break
		}

		var chunk chatChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return domain.ChatResponse{}, fmt.Errorf("llm stream 第 %d 行解析失败: %w: %s", line, err, truncate(data, 200))
		}
		if chunk.Error != nil {
			return domain.ChatResponse{}, fmt.Errorf("llm error: %s", chunk.Error.Message)
		}

		for i := range chunk.Choices {
			ch := &chunk.Choices[i]
			if ch.Index != 0 {
				continue // 只取第一个候选（n=1）
			}
			choiceSeen = true
			if ch.FinishReason != nil && *ch.FinishReason != "" {
				result.FinishReason = *ch.FinishReason
			}
			if !toolCallSeen && ch.Delta.Content != "" && onDelta != nil {
				onDelta(ch.Delta.Content)
			}
			content.WriteString(ch.Delta.Content)
			for _, d := range ch.Delta.ToolCalls {
				toolCallSeen = true
				mergeToolCallDelta(&toolCalls, toolSlot, d)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return domain.ChatResponse{}, fmt.Errorf("llm stream: %w", err)
	}
	if err := ctx.Err(); err != nil {
		// 调用方已取消（打断/断连）。取消后服务端往往随之断开，扫描器读到的是 EOF
		// 而不是错误，所以这里必须再看一眼 ctx，不能把截断的流当成完整响应。
		// 统一归一到 ctx 的错误后，上层用 errors.Is(err, context.Canceled) 判断"被打断"。
		return domain.ChatResponse{}, fmt.Errorf("llm stream: %w", err)
	}
	if !choiceSeen {
		return domain.ChatResponse{}, errors.New("llm empty choices")
	}

	for i := range toolCalls {
		if toolCalls[i].ID == "" {
			// 个别实现不带 id；补一个占位，保证回放上下文时 tool 消息能配对
			toolCalls[i].ID = fmt.Sprintf("call_%d", i)
		}
	}
	result.Content = content.String()
	result.ToolCalls = toolCalls
	return result, nil
}

// mergeToolCallDelta 把一个工具调用分片并入累积结果，arguments 逐片追加。
//
// 以 index 归并。对不填 index 的实现（多次调用都报 0），改以"出现新的 id"
// 作为"这是新的一次调用"的依据，避免把两次调用拼成一个。
func mergeToolCallDelta(calls *[]domain.ToolCall, slot map[int]int, d apiToolCallDelta) {
	i, ok := slot[d.Index]
	if ok && d.ID != "" {
		if prev := (*calls)[i].ID; prev != "" && prev != d.ID {
			ok = false
		}
	}
	if !ok {
		*calls = append(*calls, domain.ToolCall{})
		i = len(*calls) - 1
		slot[d.Index] = i
	}
	c := &(*calls)[i]
	if c.ID == "" {
		c.ID = d.ID
	}
	if c.Name == "" {
		c.Name = d.Function.Name
	}
	c.Arguments += d.Function.Arguments
}

// sseData 取出 SSE 行里的 data 负载；空行、event:、注释等非 data 行返回 ok=false。
func sseData(line string) (data string, ok bool) {
	if !strings.HasPrefix(line, "data:") {
		return "", false
	}
	return strings.TrimPrefix(line[len("data:"):], " "), true
}

func toAPIMessages(msgs []domain.ChatMessage) []apiMessage {
	out := make([]apiMessage, 0, len(msgs))
	for _, m := range msgs {
		am := apiMessage{Role: string(m.Role), Content: m.Content, ToolCallID: m.ToolCallID}
		for _, tc := range m.ToolCalls {
			am.ToolCalls = append(am.ToolCalls, apiToolCall{
				ID:   tc.ID,
				Type: "function",
				Function: apiToolCallFunction{
					Name:      tc.Name,
					Arguments: tc.Arguments,
				},
			})
		}
		out = append(out, am)
	}
	return out
}

func toAPITool(t domain.Tool) apiTool {
	at := apiTool{Type: "function"}
	at.Function.Name = t.Name()
	at.Function.Description = t.Description()
	at.Function.Parameters = t.Parameters()
	return at
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
