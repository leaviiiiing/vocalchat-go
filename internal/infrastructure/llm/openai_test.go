package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/leaviiiiing/vocalchat-go/internal/domain"
)

// ---- 脚本化 SSE ----

// chunk 生成一行 data: 分片。delta 为分片里的 delta 字段；finishReason 为 nil 表示本轮尚未结束。
func chunk(delta map[string]any, finishReason *string) string {
	b, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finishReason}},
	})
	return "data: " + string(b)
}

func content(s string) string {
	return chunk(map[string]any{"content": s}, nil)
}

// toolCall 生成一片工具调用分片。首片带 id/name，后续分片只带需要追加的 arguments。
func toolCall(index int, id, name, args string) string {
	fn := map[string]any{"arguments": args}
	if name != "" {
		fn["name"] = name
	}
	tc := map[string]any{"index": index, "function": fn}
	if id != "" {
		tc["id"] = id
	}
	return chunk(map[string]any{"tool_calls": []any{tc}}, nil)
}

func finish(reason string) string {
	return chunk(map[string]any{}, &reason)
}

// requestLog 记录服务端收到的请求，供断言请求体形状。
type requestLog struct {
	auth string
	body chatRequest
}

// sseServer 用脚本化的 SSE 行应答 /chat/completions，并记录收到的请求。
func sseServer(t *testing.T, lines ...string) (*OpenAIClient, *requestLog) {
	t.Helper()
	logged := &requestLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		logged.auth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&logged.body)

		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		for _, l := range lines {
			_, _ = io.WriteString(w, l+"\n\n")
			fl.Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return NewOpenAIClient(srv.URL+"/v1", "test-key", "test-model"), logged
}

func streamOnce(t *testing.T, client *OpenAIClient) (deltas []string, resp domain.ChatResponse, err error) {
	t.Helper()
	resp, err = client.ChatStream(context.Background(),
		domain.ChatRequest{Messages: []domain.ChatMessage{{Role: domain.RoleUser, Content: "hi"}}},
		func(d string) { deltas = append(deltas, d) })
	return deltas, resp, err
}

type fakeTool struct{}

func (fakeTool) Name() string        { return "calculator" }
func (fakeTool) Description() string { return "计算" }
func (fakeTool) Parameters() map[string]any {
	return map[string]any{"type": "object"}
}
func (fakeTool) Execute(context.Context, map[string]any) (string, error) { return "", nil }

// ---- 测试 ----

func TestChatStreamContent(t *testing.T) {
	client, logged := sseServer(t,
		content(""), // 首片通常只有空的 content
		content("你好"),
		"event: message",       // 非 data 行应被跳过
		": keep-alive comment", // 注释行
		"",                     // 空行
		"data:{\"choices\":[{\"index\":0,\"delta\":{\"content\":\"，世界\"},\"finish_reason\":null}]}", // data: 后没有空格
		finish("stop"),
		"data: [DONE]",
		content("[DONE] 之后的内容不应被读取"),
	)

	deltas, resp, err := streamOnce(t, client)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := []string{"你好", "，世界"}; !reflect.DeepEqual(deltas, want) {
		t.Fatalf("deltas = %q, want %q", deltas, want)
	}
	if resp.Content != "你好，世界" {
		t.Fatalf("Content = %q", resp.Content)
	}
	if resp.FinishReason != "stop" {
		t.Fatalf("FinishReason = %q, want stop", resp.FinishReason)
	}
	if logged.body.Stream != true {
		t.Errorf("请求体未带 stream=true: %+v", logged.body)
	}
	if logged.auth != "Bearer test-key" {
		t.Errorf("Authorization = %q", logged.auth)
	}
}

// TestChatStreamToolCallsMerge 验证工具调用分片按 index 合并、arguments 逐片追加，
// 且出现工具调用后正文不再回调（此前的前导文本已实时发出，不回滚）。
func TestChatStreamToolCallsMerge(t *testing.T) {
	client, _ := sseServer(t,
		content("我来算算"),
		toolCall(0, "call_a", "calculator", ""),
		toolCall(1, "call_b", "get_time", ""),
		toolCall(0, "", "", `{"expr":"237`),
		toolCall(1, "", "", "{}"),
		toolCall(0, "", "", `*48"}`),
		content("工具调用之后的正文"),
		finish("tool_calls"),
		"data: [DONE]",
	)

	deltas, resp, err := streamOnce(t, client)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := []string{"我来算算"}; !reflect.DeepEqual(deltas, want) {
		t.Fatalf("deltas = %q, want %q（工具调用出现后不再回调）", deltas, want)
	}
	if resp.Content != "我来算算工具调用之后的正文" {
		t.Errorf("Content = %q, want 全文", resp.Content)
	}
	want := []domain.ToolCall{
		{ID: "call_a", Name: "calculator", Arguments: `{"expr":"237*48"}`},
		{ID: "call_b", Name: "get_time", Arguments: `{}`},
	}
	if !reflect.DeepEqual(resp.ToolCalls, want) {
		t.Fatalf("ToolCalls = %+v, want %+v", resp.ToolCalls, want)
	}
	if resp.FinishReason != "tool_calls" {
		t.Errorf("FinishReason = %q, want tool_calls", resp.FinishReason)
	}
}

// TestChatStreamToolCallsWithoutIndex 验证不填 index 的实现：
// 多次调用都报 index=0，需要靠新出现的 id 区分，不能拼成一个。
func TestChatStreamToolCallsWithoutIndex(t *testing.T) {
	client, _ := sseServer(t,
		toolCall(0, "call_a", "calculator", `{"a":`),
		toolCall(0, "", "", "1}"),
		toolCall(0, "call_b", "get_time", "{}"),
		finish("tool_calls"),
		"data: [DONE]",
	)

	_, resp, err := streamOnce(t, client)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []domain.ToolCall{
		{ID: "call_a", Name: "calculator", Arguments: `{"a":1}`},
		{ID: "call_b", Name: "get_time", Arguments: `{}`},
	}
	if !reflect.DeepEqual(resp.ToolCalls, want) {
		t.Fatalf("ToolCalls = %+v, want %+v", resp.ToolCalls, want)
	}
}

// TestChatStreamToolCallsWithoutID 验证完全不带 id 的实现会被补上占位 id，
// 保证回放上下文时 tool 消息能配对。
func TestChatStreamToolCallsWithoutID(t *testing.T) {
	client, _ := sseServer(t,
		toolCall(0, "", "calculator", "{}"),
		toolCall(1, "", "get_time", "{}"),
		finish("tool_calls"),
		"data: [DONE]",
	)

	_, resp, err := streamOnce(t, client)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(resp.ToolCalls) != 2 || resp.ToolCalls[0].ID == "" || resp.ToolCalls[1].ID == "" ||
		resp.ToolCalls[0].ID == resp.ToolCalls[1].ID {
		t.Fatalf("ToolCalls = %+v, want 两个带不同占位 id 的调用", resp.ToolCalls)
	}
}

// TestChatStreamEndsWithoutDONE 验证流不以 [DONE] 结尾、靠连接关闭结束时也能正常返回。
func TestChatStreamEndsWithoutDONE(t *testing.T) {
	client, _ := sseServer(t, content("好的"), finish("stop"))

	deltas, resp, err := streamOnce(t, client)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.Content != "好的" || len(deltas) != 1 {
		t.Fatalf("resp = %+v, deltas = %q", resp, deltas)
	}
}

func TestChatStreamHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"rate limited"}}`)
	}))
	t.Cleanup(srv.Close)

	_, _, err := streamOnce(t, NewOpenAIClient(srv.URL, "k", "m"))
	if err == nil || !strings.Contains(err.Error(), "llm status 429") || !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("err = %v, want llm status 429 且带错误正文", err)
	}
}

// TestChatStreamInBandError 验证部分实现在 200 的流里以 error 对象报错。
func TestChatStreamInBandError(t *testing.T) {
	client, _ := sseServer(t, `data: {"error":{"message":"insufficient quota"}}`)

	_, _, err := streamOnce(t, client)
	if err == nil || !strings.Contains(err.Error(), "insufficient quota") {
		t.Fatalf("err = %v, want 流内错误被上报", err)
	}
}

func TestChatStreamEmptyChoices(t *testing.T) {
	client, _ := sseServer(t, `data: {"choices":[]}`, "data: [DONE]")

	_, _, err := streamOnce(t, client)
	if err == nil || !strings.Contains(err.Error(), "empty choices") {
		t.Fatalf("err = %v, want llm empty choices", err)
	}
}

func TestChatStreamMalformedData(t *testing.T) {
	client, _ := sseServer(t, content("好"), "data: {不是 JSON")

	_, _, err := streamOnce(t, client)
	if err == nil || !strings.Contains(err.Error(), "解析失败") {
		t.Fatalf("err = %v, want 解析失败", err)
	}
}

// TestChatStreamCanceled 验证调用方取消时返回的错误能用 errors.Is 识别为 context.Canceled。
// 取消后服务端往往随之断开，这里同时覆盖"读到 EOF"的情况，确保截断的流不会被当成成功。
func TestChatStreamCanceled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, content("第一片")+"\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done() // 等客户端取消后再断开
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var got []string
	_, err := NewOpenAIClient(srv.URL, "k", "m").ChatStream(ctx,
		domain.ChatRequest{Messages: []domain.ChatMessage{{Role: domain.RoleUser, Content: "hi"}}},
		func(d string) {
			got = append(got, d)
			cancel() // 收到第一片就取消
		})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if !reflect.DeepEqual(got, []string{"第一片"}) {
		t.Fatalf("取消后不应继续回调: %q", got)
	}
}

// TestChatIsNonStreamingWrapper 验证 Chat 复用同一条流式代码路径，只是不回调增量。
func TestChatIsNonStreamingWrapper(t *testing.T) {
	client, logged := sseServer(t, content("甲"), content("乙"), finish("stop"), "data: [DONE]")

	resp, err := client.Chat(context.Background(), domain.ChatRequest{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.Content != "甲乙" {
		t.Fatalf("Content = %q", resp.Content)
	}
	if logged.body.Stream != true {
		t.Errorf("底层应统一走流式, got stream=%v", logged.body.Stream)
	}
}

// TestChatRequestShape 验证领域请求到 OpenAI 协议的映射：模型回退、消息与工具调用回放、工具清单。
func TestChatRequestShape(t *testing.T) {
	client, logged := sseServer(t, finish("stop"), "data: [DONE]")

	_, err := client.Chat(context.Background(), domain.ChatRequest{
		Temperature: 0.3,
		Messages: []domain.ChatMessage{
			{Role: domain.RoleSystem, Content: "s"},
			{Role: domain.RoleUser, Content: "q"},
			{Role: domain.RoleAssistant, ToolCalls: []domain.ToolCall{{ID: "c1", Name: "calculator", Arguments: "{}"}}},
			{Role: domain.RoleTool, ToolCallID: "c1", Content: "42"},
		},
		Tools: []domain.Tool{fakeTool{}},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	body := logged.body
	if body.Model != "test-model" {
		t.Errorf("Model = %q, want 客户端默认模型", body.Model)
	}
	if body.Temperature != 0.3 {
		t.Errorf("Temperature = %v, want 0.3", body.Temperature)
	}
	if len(body.Tools) != 1 || body.Tools[0].Function.Name != "calculator" || body.Tools[0].Type != "function" {
		t.Errorf("Tools = %+v", body.Tools)
	}
	if len(body.Messages) != 4 {
		t.Fatalf("Messages 数量 = %d, want 4", len(body.Messages))
	}
	assistant := body.Messages[2]
	if len(assistant.ToolCalls) != 1 || assistant.ToolCalls[0].ID != "c1" ||
		assistant.ToolCalls[0].Function.Name != "calculator" || assistant.ToolCalls[0].Type != "function" {
		t.Errorf("assistant.tool_calls 回放错误: %+v", assistant)
	}
	if tool := body.Messages[3]; tool.Role != "tool" || tool.ToolCallID != "c1" {
		t.Errorf("tool 消息映射错误: %+v", tool)
	}
}

func TestSSEData(t *testing.T) {
	tests := []struct {
		line string
		data string
		ok   bool
	}{
		{"data: {\"a\":1}", `{"a":1}`, true},
		{"data:{\"a\":1}", `{"a":1}`, true},
		{"data: [DONE]", "[DONE]", true},
		{"data:  两个空格只去一个", " 两个空格只去一个", true},
		{"", "", false},
		{"event: message", "", false},
		{": comment", "", false},
		{"{\"choices\":[]}", "", false},
	}
	for _, tt := range tests {
		data, ok := sseData(tt.line)
		if data != tt.data || ok != tt.ok {
			t.Errorf("sseData(%q) = (%q, %v), want (%q, %v)", tt.line, data, ok, tt.data, tt.ok)
		}
	}
}
