package ws

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/leaviiiiing/vocalchat-go/internal/application"
	"github.com/leaviiiiing/vocalchat-go/internal/domain"
	"github.com/leaviiiiing/vocalchat-go/internal/domain/agentloop"
	"github.com/leaviiiiing/vocalchat-go/internal/infrastructure/llm"
	"github.com/leaviiiiing/vocalchat-go/internal/infrastructure/media"
	"github.com/leaviiiiing/vocalchat-go/internal/infrastructure/store"
)

const readTimeout = 5 * time.Second

// fakeLLMServer 扮演 OpenAI 兼容的流式模型：把预设回答分片写成 SSE。
// 除了它，被测链路上的每一环（WS 层 → Pipeline → ChatService → AgentLoop → 流式客户端）都是真的。
type fakeLLMServer struct {
	answer     string
	chunkRunes int             // 每片包含的字符数
	delays     []time.Duration // 每次调用的分片间隔（不足时沿用最后一个），用来模拟"还在生成"

	mu           sync.Mutex
	calls        int
	lastQuestion string
}

func (f *fakeLLMServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	f.mu.Lock()
	call := f.calls
	f.calls++
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "user" {
			f.lastQuestion = req.Messages[i].Content
			break
		}
	}
	var delay time.Duration
	if len(f.delays) > 0 {
		delay = f.delays[min(call, len(f.delays)-1)]
	}
	f.mu.Unlock()

	w.Header().Set("Content-Type", "text/event-stream")
	flusher := w.(http.Flusher)
	write := func(v any) bool {
		b, _ := json.Marshal(v)
		_, err := fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
		return err == nil
	}
	for _, piece := range splitRunes(f.answer, f.chunkRunes) {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return // 客户端取消（被打断）后停止生成
		}
		if !write(map[string]any{"choices": []any{map[string]any{
			"index": 0, "delta": map[string]any{"content": piece}, "finish_reason": nil,
		}}}) {
			return
		}
	}
	write(map[string]any{"choices": []any{map[string]any{
		"index": 0, "delta": map[string]any{}, "finish_reason": "stop",
	}}})
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func (f *fakeLLMServer) question() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastQuestion
}

func splitRunes(s string, n int) []string {
	var out []string
	runes := []rune(s)
	for i := 0; i < len(runes); i += n {
		out = append(out, string(runes[i:min(i+n, len(runes))]))
	}
	return out
}

// newTestServer 搭起完整的服务端：真实路由 + 真实管线，只把 LLM 换成假的流式服务。
func newTestServer(t *testing.T, fake *fakeLLMServer) *httptest.Server {
	t.Helper()
	gin.SetMode(gin.TestMode)

	llmSrv := httptest.NewServer(fake)
	t.Cleanup(llmSrv.Close)

	loop := agentloop.New(llm.NewOpenAIClient(llmSrv.URL+"/v1", "", "fake-model"), nil, 5, 0.2)
	chat := application.NewChatService(domain.DefaultAssistant("fake-model", "你是测试助手"), store.NewMemoryDialogueStore(), loop)
	pipeline := application.NewPipeline(media.FakeASR{}, media.FakeTTS{}, chat)

	router := gin.New()
	router.GET("/ws/chat", NewServer(pipeline).Handle)

	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)
	return srv
}

// frame 客户端收到的一条消息：要么是协议事件，要么是二进制音频帧。
type frame struct {
	event   string
	seq     int64
	payload map[string]any

	index int    // 音频帧所属的句序号
	pcm   []byte // 音频帧的 PCM 负载
}

func (f frame) isAudio() bool { return f.event == "" && f.pcm != nil }

func dial(t *testing.T, srv *httptest.Server, user string) *websocket.Conn {
	t.Helper()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/chat?user=" + user
	c, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func sendCmd(t *testing.T, c *websocket.Conn, command string, payload any) {
	t.Helper()
	raw, _ := json.Marshal(payload)
	_ = c.SetWriteDeadline(time.Now().Add(readTimeout))
	if err := c.WriteJSON(Command{Command: command, Payload: raw}); err != nil {
		t.Fatalf("发送 %s 失败: %v", command, err)
	}
}

func sendRaw(t *testing.T, c *websocket.Conn, text string) {
	t.Helper()
	_ = c.SetWriteDeadline(time.Now().Add(readTimeout))
	if err := c.WriteMessage(websocket.TextMessage, []byte(text)); err != nil {
		t.Fatalf("发送原始文本失败: %v", err)
	}
}

func readFrame(t *testing.T, c *websocket.Conn) frame {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(readTimeout))
	messageType, data, err := c.ReadMessage()
	if err != nil {
		t.Fatalf("读消息失败: %v", err)
	}
	switch messageType {
	case websocket.TextMessage:
		var ev struct {
			Event   string         `json:"event"`
			Seq     int64          `json:"seq"`
			Payload map[string]any `json:"payload"`
		}
		if err := json.Unmarshal(data, &ev); err != nil {
			t.Fatalf("事件不是合法 JSON: %v (%s)", err, data)
		}
		return frame{event: ev.Event, seq: ev.Seq, payload: ev.Payload}
	case websocket.BinaryMessage:
		if len(data) <= audioHeaderBytes {
			t.Fatalf("二进制帧过短: %d 字节", len(data))
		}
		return frame{index: int(binary.BigEndian.Uint32(data)), pcm: data[audioHeaderBytes:]}
	}
	t.Fatalf("意外的消息类型 %d", messageType)
	return frame{}
}

// readUntil 读取到指定事件（含）为止。
func readUntil(t *testing.T, c *websocket.Conn, stop string) []frame {
	t.Helper()
	var frames []frame
	for i := 0; i < 4096; i++ {
		f := readFrame(t, c)
		frames = append(frames, f)
		if f.event == stop {
			return frames
		}
	}
	t.Fatalf("读了 4096 条仍未见 %s", stop)
	return nil
}

func eventNames(frames []frame) []string {
	var out []string
	for _, f := range frames {
		if f.isAudio() {
			out = append(out, fmt.Sprintf("audio#%d", f.index))
		} else {
			out = append(out, f.event)
		}
	}
	return out
}

// assertSeqIncreasing 校验协议事件的 seq 从 1 起逐一递增（二进制帧不占序号）。
func assertSeqIncreasing(t *testing.T, frames []frame) {
	t.Helper()
	want := int64(1)
	for i, f := range frames {
		if f.isAudio() {
			continue
		}
		if f.seq != want {
			t.Fatalf("第 %d 条事件 %s 的 seq = %d, want %d（完整序列: %v）", i, f.event, f.seq, want, eventNames(frames))
		}
		want++
	}
}

// checkSentences 校验句子三连的结构：started → 若干音频帧 → ended，
// 且每句拼回的 PCM 与 FakeTTS 对该句的输出一致、音频帧不超过单帧上限。
// 返回每句的文本。
func checkSentences(t *testing.T, frames []frame) []string {
	t.Helper()
	tts := media.FakeTTS{}
	frameLimit := media.FakeSampleRate * 2 * audioFrameMs / 1000

	var texts []string
	for i := 0; i < len(frames); i++ {
		if frames[i].event != EvTtsSentenceStart {
			continue
		}
		start := frames[i]
		index, _ := start.payload["index"].(float64)
		if start.payload["sampleRate"] != float64(media.FakeSampleRate) || start.payload["format"] != "pcm_s16le" {
			t.Errorf("tts.sentence.started 未声明音频格式: %v", start.payload)
		}
		want, _ := tts.Synthesize(nil, start.payload["data"].(string))

		var got []byte
		j := i + 1
		for ; j < len(frames) && frames[j].isAudio(); j++ {
			if frames[j].index != int(index) {
				t.Errorf("第 %d 句里混入了句序号 %d 的音频帧", int(index), frames[j].index)
			}
			if len(frames[j].pcm) > frameLimit {
				t.Errorf("音频帧 %d 字节，超过单帧上限 %d", len(frames[j].pcm), frameLimit)
			}
			if len(frames[j].pcm) < frameLimit && j+1 < len(frames) && frames[j+1].isAudio() {
				t.Errorf("第 %d 句的音频帧只有最后一帧可以短于上限", int(index))
			}
		}
		if j >= len(frames) || frames[j].event != EvTtsSentenceEnded || frames[j].payload["index"] != float64(index) {
			t.Fatalf("第 %d 句的音频帧之后应为 tts.sentence.ended（下标 %d）", int(index), j)
		}
		for k := i + 1; k < j; k++ {
			got = append(got, frames[k].pcm...)
		}
		if string(got) != string(want.PCM) {
			t.Errorf("第 %d 句拼回的音频与 TTS 输出不一致: %d 字节 vs %d 字节", int(index), len(got), len(want.PCM))
		}
		texts = append(texts, start.payload["data"].(string))
		i = j
	}
	return texts
}

// ---- 测试 ----

func TestWebSocketTextInputStreamsAudio(t *testing.T) {
	const answer = "第一句话说完了。第二句话也说完了！"
	fake := &fakeLLMServer{answer: answer, chunkRunes: 2}
	srv := newTestServer(t, fake)
	c := dial(t, srv, "alice")

	// 连接一建立服务端就推送会话开始
	hello := readFrame(t, c)
	if hello.event != EvSessionStarted || hello.payload["sessionId"] == "" || hello.payload["userId"] != "alice" {
		t.Fatalf("首条事件 = %+v", hello)
	}

	sendCmd(t, c, CmdSessionJoin, map[string]any{})
	sendCmd(t, c, CmdTextInput, map[string]any{"text": "讲两句"})
	frames := append([]frame{hello}, readUntil(t, c, EvTurnCompleted)...)

	assertSeqIncreasing(t, frames)
	if frames[1].event != EvSessionStarted || frames[1].payload["seq"] != float64(0) {
		t.Errorf("join 的应答 = %+v", frames[1])
	}
	if fake.question() != "讲两句" {
		t.Errorf("LLM 收到的问题 = %q", fake.question())
	}

	var tokens strings.Builder
	for _, f := range frames {
		if f.event == EvLlmToken {
			tokens.WriteString(f.payload["data"].(string))
		}
	}
	if tokens.String() != answer {
		t.Errorf("token 拼接 = %q, want %q", tokens.String(), answer)
	}

	if got := checkSentences(t, frames); !equalStrings(got, []string{"第一句话说完了。", "第二句话也说完了！"}) {
		t.Errorf("下发的句子 = %q", got)
	}

	names := eventNames(frames)
	for _, want := range []string{EvLlmThinking, EvTtsStarted, EvTtsEnded, EvTurnCompleted} {
		if !contains(names, want) {
			t.Errorf("缺少事件 %s，完整序列: %v", want, names)
		}
	}
	last := frames[len(frames)-1]
	if last.payload["sentences"] != float64(2) {
		t.Errorf("turn.completed = %v, want 2 句", last.payload)
	}
}

func TestWebSocketAudioInput(t *testing.T) {
	fake := &fakeLLMServer{answer: "识别出来之后回答的这一句话。", chunkRunes: 3}
	srv := newTestServer(t, fake)
	c := dial(t, srv, "alice")
	readFrame(t, c) // voice.session.started

	_ = c.SetWriteDeadline(time.Now().Add(readTimeout))
	if err := c.WriteMessage(websocket.BinaryMessage, []byte{1, 2, 3}); err != nil {
		t.Fatalf("发送音频帧失败: %v", err)
	}
	frames := readUntil(t, c, EvTurnCompleted)

	if len(frames) < 3 {
		t.Fatalf("只收到 %v", eventNames(frames))
	}
	if want := []string{EvPipelineState, EvAsrFinal, EvLlmThinking}; !equalStrings(eventNames(frames)[:3], want) {
		t.Fatalf("开头事件 = %v, want %v", eventNames(frames)[:3], want)
	}
	const recognized = "帮我算一下 237 乘以 48，并告诉我现在几点"
	if frames[1].payload["data"] != recognized {
		t.Errorf("asr.final = %v", frames[1].payload)
	}
	if fake.question() != recognized {
		t.Errorf("LLM 收到的问题 = %q, want ASR 识别文本", fake.question())
	}
}

func TestWebSocketInterrupt(t *testing.T) {
	// 第一次回答出字很慢（模拟还在生成），之后恢复正常速度
	fake := &fakeLLMServer{
		answer:     "这一句已经说完整了。后面的内容还在慢慢生成当中呢",
		chunkRunes: 1,
		delays:     []time.Duration{25 * time.Millisecond, 0},
	}
	srv := newTestServer(t, fake)
	c := dial(t, srv, "alice")
	hello := readFrame(t, c) // voice.session.started

	sendCmd(t, c, CmdTextInput, map[string]any{"text": "说点啥"})
	frames := []frame{hello}
	for {
		f := readFrame(t, c)
		frames = append(frames, f)
		if f.isAudio() {
			break // 第一句的音频到了，此刻打断
		}
	}
	sendCmd(t, c, CmdInterrupt, map[string]any{})
	for {
		f := readFrame(t, c)
		frames = append(frames, f)
		if f.event == EvTtsInterrupted {
			break
		}
	}

	names := eventNames(frames)
	if names[len(names)-1] != EvTtsInterrupted || !contains(names, EvLlmInterrupted) {
		t.Errorf("打断后的结尾 = %v", names)
	}
	if contains(names, EvTurnCompleted) || contains(names, EvError) {
		t.Errorf("被打断的轮次不应出现 turn.completed / error: %v", names)
	}
	// 第一句的音频到了才打断，所以只应有第 0 句；后面那句还没生成就被取消了
	for _, f := range frames {
		if f.isAudio() && f.index != 0 {
			t.Errorf("打断之后不应再下发后续句子的音频，实际收到第 %d 句的音频", f.index)
		}
	}

	// 打断之后连接与会话仍然可用：再问一句，两句话都要完整下发
	sendCmd(t, c, CmdTextInput, map[string]any{"text": "再说一遍"})
	second := readUntil(t, c, EvTurnCompleted)
	assertSeqIncreasing(t, append(frames, second...))
	if got := checkSentences(t, second); len(got) != 2 {
		t.Errorf("第二轮应完整下发 2 句，实际 %q", got)
	}
	if fake.question() != "再说一遍" {
		t.Errorf("第二轮 LLM 收到的问题 = %q", fake.question())
	}
}

func TestWebSocketLeave(t *testing.T) {
	fake := &fakeLLMServer{answer: "随便说一句完整的话。", chunkRunes: 3}
	srv := newTestServer(t, fake)
	c := dial(t, srv, "alice")
	readFrame(t, c)

	sendCmd(t, c, CmdSessionLeave, map[string]any{})

	ended := readFrame(t, c)
	if ended.event != EvSessionEnded || ended.payload["reason"] != "user_left" {
		t.Fatalf("leave 之后应先收到 voice.session.ended，实际 %+v", ended)
	}
	// 随后服务端以正常的关闭帧断开，而不是让客户端看到异常断连
	_ = c.SetReadDeadline(time.Now().Add(readTimeout))
	if _, _, err := c.ReadMessage(); err == nil {
		t.Fatal("leave 之后连接应被服务端关闭")
	} else if ce, ok := err.(*websocket.CloseError); !ok || ce.Code != websocket.CloseNormalClosure {
		t.Fatalf("关闭方式 = %v, want 正常关闭帧（1000）", err)
	}
}

func TestWebSocketMute(t *testing.T) {
	fake := &fakeLLMServer{answer: "静音测试的回答内容。", chunkRunes: 3}
	srv := newTestServer(t, fake)
	c := dial(t, srv, "alice")
	readFrame(t, c)

	sendCmd(t, c, CmdMute, map[string]any{})
	_ = c.SetWriteDeadline(time.Now().Add(readTimeout))
	_ = c.WriteMessage(websocket.BinaryMessage, []byte{1, 2, 3})
	time.Sleep(100 * time.Millisecond) // 若静音没生效，识别轮此刻必然已经开始
	sendCmd(t, c, CmdUnmute, map[string]any{})

	// 这两个应答之间不该夹着任何识别轮的事件
	if a, b := readFrame(t, c), readFrame(t, c); a.event != EvMuted || b.event != EvUnmuted {
		t.Fatalf("静音期间收到 %s、%s，want 仅 mute/unmute 应答", a.event, b.event)
	}

	_ = c.SetWriteDeadline(time.Now().Add(readTimeout))
	_ = c.WriteMessage(websocket.BinaryMessage, []byte{1, 2, 3})
	if f := readFrame(t, c); f.event != EvPipelineState || f.payload["data"] != "asr.started" {
		t.Fatalf("取消静音后应开始识别，实际 %+v", f)
	}
	readUntil(t, c, EvTurnCompleted)
}

func TestWebSocketInvalidCommands(t *testing.T) {
	fake := &fakeLLMServer{answer: "用不到的回答。", chunkRunes: 3}
	srv := newTestServer(t, fake)
	c := dial(t, srv, "alice")
	readFrame(t, c)

	tests := []struct {
		name string
		send func()
		want string
	}{
		{"不是 JSON", func() { sendRaw(t, c, "{not json") }, "INVALID_JSON"},
		{"未知命令", func() { sendCmd(t, c, "no_such_command", map[string]any{}) }, "UNKNOWN_COMMAND"},
		{"text_input 的 payload 不是对象", func() { sendCmd(t, c, CmdTextInput, "你好") }, "INVALID_PAYLOAD"},
		{"text_input 的 text 为空", func() { sendCmd(t, c, CmdTextInput, map[string]any{"text": "   "}) }, "EMPTY_TEXT"},
	}
	for _, tt := range tests {
		tt.send()
		if f := readFrame(t, c); f.event != EvError || f.payload["code"] != tt.want {
			t.Errorf("%s: got %+v, want error/%s", tt.name, f, tt.want)
		}
	}

	// 出错的命令不应影响连接：之后仍能正常走完一轮
	sendCmd(t, c, CmdTextInput, map[string]any{"text": "还在吗"})
	if f := readFrame(t, c); f.event != EvLlmThinking {
		t.Fatalf("出错之后连接应仍可用，实际下一条是 %+v", f)
	}
	readUntil(t, c, EvTurnCompleted)
}

// TestWebSocketSameUserTwoConnections 验证同一用户的多个连接互不串线、互不影响。
func TestWebSocketSameUserTwoConnections(t *testing.T) {
	fake := &fakeLLMServer{answer: "第一个连接听到的回答内容。", chunkRunes: 3}
	srv := newTestServer(t, fake)
	c1 := dial(t, srv, "alice")
	c2 := dial(t, srv, "alice")
	readFrame(t, c2) // c2 自己的 voice.session.started

	sendCmd(t, c1, CmdTextInput, map[string]any{"text": "只对第一个连接说"})
	readUntil(t, c1, EvTurnCompleted)
	sendCmd(t, c1, CmdSessionLeave, map[string]any{})
	readFrame(t, c1) // voice.session.ended

	// c1 的一整轮（含几十个音频帧）都不该出现在 c2 上
	sendCmd(t, c2, CmdTextInput, map[string]any{"text": "第二个连接自己说"})
	if a, b := readFrame(t, c2), readFrame(t, c2); a.event != EvLlmThinking || b.event != EvLlmToken {
		t.Fatalf("c2 收到了 %s、%s：连接之间串线了", a.event, b.event)
	}
	readUntil(t, c2, EvTurnCompleted)
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
