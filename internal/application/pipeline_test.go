package application

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/leaviiiiing/vocalchat-go/internal/domain"
	"github.com/leaviiiiing/vocalchat-go/internal/domain/agentloop"
)

// ---- 测试替身 ----

// fakeRound 脚本化模型的一轮响应。
type fakeRound struct {
	content   string            // 本轮正文，分片回调
	toolCalls []domain.ToolCall // 本轮要求调用的工具
	err       error             // 直接以该错误失败
	block     bool              // 回调完正文后挂起直到 ctx 取消：模拟"正在生成时被打断"
}

// fakeLLM 脚本化模型：按调用顺序返回预设响应，实现流式接口。
type fakeLLM struct {
	mu       sync.Mutex
	rounds   []fakeRound
	calls    int
	canceled int    // 观察到 ctx 取消的调用次数
	question string // 最近一次请求里用户说的话
}

func (f *fakeLLM) Chat(ctx context.Context, req domain.ChatRequest) (domain.ChatResponse, error) {
	return f.ChatStream(ctx, req, nil)
}

func (f *fakeLLM) ChatStream(ctx context.Context, req domain.ChatRequest, onDelta func(string)) (domain.ChatResponse, error) {
	f.mu.Lock()
	idx := f.calls
	f.calls++
	round := f.rounds[min(idx, len(f.rounds)-1)]
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == domain.RoleUser {
			f.question = req.Messages[i].Content
			break
		}
	}
	f.mu.Unlock()

	for _, piece := range splitRunes(round.content, 2) {
		if onDelta != nil {
			onDelta(piece)
		}
	}
	if round.err != nil {
		return domain.ChatResponse{}, round.err
	}
	if round.block {
		<-ctx.Done()
		f.mu.Lock()
		f.canceled++
		f.mu.Unlock()
		return domain.ChatResponse{}, ctx.Err()
	}
	return domain.ChatResponse{FinishReason: "stop", Content: round.content, ToolCalls: round.toolCalls}, nil
}

// splitRunes 把文本按每 n 个 rune 一片切开，模拟 LLM 的分片输出。
func splitRunes(s string, n int) []string {
	var out []string
	runes := []rune(s)
	for i := 0; i < len(runes); i += n {
		out = append(out, string(runes[i:min(i+n, len(runes))]))
	}
	return out
}

const fakeSpeechBytes = 3200 // fakeTTS 每句合成 100ms 的 16k 静音

// fakeTTS 每句合成固定长度的静音，并记录收到的文本。
type fakeTTS struct {
	mu     sync.Mutex
	calls  []string
	failOn int  // 第几次调用失败（1 起）；0 表示都不失败
	block  bool // 阻塞直到 ctx 取消：模拟"合成进行到一半被打断"
}

func (f *fakeTTS) Synthesize(ctx context.Context, text string) (domain.Speech, error) {
	f.mu.Lock()
	f.calls = append(f.calls, text)
	n, block := len(f.calls), f.block
	f.mu.Unlock()

	if n == f.failOn {
		return domain.Speech{}, errors.New("tts engine exploded")
	}
	if block {
		<-ctx.Done()
		return domain.Speech{}, ctx.Err()
	}
	return domain.Speech{PCM: make([]byte, fakeSpeechBytes), SampleRate: 16000}, nil
}

func (f *fakeTTS) texts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// fakeASR 把任何音频都识别成同一句话。
type fakeASR struct{ text string }

func (a fakeASR) Transcribe(context.Context, []byte) (string, error) { return a.text, nil }

// echoTool 原样返回参数里的 text，用于验证工具调用轮。
type echoTool struct {
	mu   sync.Mutex
	seen string
}

func (*echoTool) Name() string        { return "echo" }
func (*echoTool) Description() string { return "原样返回" }
func (*echoTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}}
}
func (t *echoTool) Execute(_ context.Context, args map[string]any) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.seen, _ = args["text"].(string)
	return t.seen, nil
}

// testStore 进程内的会话历史存储。
type testStore struct {
	mu   sync.Mutex
	msgs map[string][]domain.Message
}

func newTestStore() *testStore { return &testStore{msgs: map[string][]domain.Message{}} }
func (s *testStore) Append(userID string, msgs ...domain.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msgs[userID] = append(s.msgs[userID], msgs...)
}
func (s *testStore) History(userID string) []domain.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]domain.Message(nil), s.msgs[userID]...)
}
func (s *testStore) Reset(userID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.msgs, userID)
}

func newTestPipeline(llm domain.LLMClient, tts domain.TTS, tools ...domain.Tool) *Pipeline {
	loop := agentloop.New(llm, tools, 5, 0.2)
	chat := NewChatService(domain.DefaultAssistant("fake", "你是测试助手"), newTestStore(), loop)
	return NewPipeline(fakeASR{text: "帮我算一下 237 乘以 48"}, tts, chat)
}

// ---- 事件收集 ----

// typeOf 返回事件的简名：音频事件记作 "audio"。
func typeOf(ev PipelineEvent) string {
	if ev.Audio != nil {
		return "audio"
	}
	return ev.Type
}

func typesOf(events []PipelineEvent) []string {
	out := make([]string, len(events))
	for i, ev := range events {
		out[i] = typeOf(ev)
	}
	return out
}

// countOf 统计某种简名的事件个数。
func countOf(events []PipelineEvent, kind string) int {
	n := 0
	for _, ev := range events {
		if typeOf(ev) == kind {
			n++
		}
	}
	return n
}

// waitFor 读取事件直到遇到指定简名的事件，返回到此为止（含该事件）的全部事件。
func waitFor(t *testing.T, out <-chan PipelineEvent, kind string) []PipelineEvent {
	t.Helper()
	var events []PipelineEvent
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-out:
			events = append(events, ev)
			if typeOf(ev) == kind {
				return events
			}
		case <-deadline:
			t.Fatalf("等待 %s 超时，已收到: %v", kind, typesOf(events))
		}
	}
}

// drainTurn 读取一轮的事件，直到遇到终止事件（turn.completed / tts.interrupted / error）为止。
func drainTurn(t *testing.T, out <-chan PipelineEvent) []PipelineEvent {
	t.Helper()
	var events []PipelineEvent
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-out:
			events = append(events, ev)
			switch ev.Type {
			case evTurnCompleted, evTTSInterrupted, evError:
				return events
			}
		case <-deadline:
			t.Fatalf("等待轮次结束超时，已收到: %v", typesOf(events))
		}
	}
}

// assertQuiet 断言接下来的一小段时间内不再有任何事件。
func assertQuiet(t *testing.T, out <-chan PipelineEvent) {
	t.Helper()
	select {
	case ev := <-out:
		t.Fatalf("不应再有事件，却收到 %v: %+v", typeOf(ev), ev)
	case <-time.After(150 * time.Millisecond):
	}
}

func audioIndexes(events []PipelineEvent) []int {
	var out []int
	for _, ev := range events {
		if ev.Audio != nil {
			out = append(out, ev.Audio.Index)
		}
	}
	return out
}

func joinedTokens(events []PipelineEvent) string {
	var b strings.Builder
	for _, ev := range events {
		if ev.Type == evLLMToken {
			b.WriteString(ev.Data)
		}
	}
	return b.String()
}

// ---- 测试 ----

// TestPipelineStreamsSentences 验证主流程：文字输入 → 流式回答 → 分句 → 逐句合成下发。
func TestPipelineStreamsSentences(t *testing.T) {
	const answer = "第一句话说完了。第二句也说完了！最后一句没有标点"
	llm := &fakeLLM{rounds: []fakeRound{{content: answer}}}
	tts := &fakeTTS{}
	p := newTestPipeline(llm, tts)
	out := make(chan PipelineEvent, 64)
	s := p.Open("alice", out)

	p.FeedText(s, "你好")
	events := drainTurn(t, out)

	got := typesOf(events)
	if got[0] != evLLMThinking {
		t.Errorf("首个事件 = %q, want %q", got[0], evLLMThinking)
	}
	if want := []string{evTTSEnded, evTurnCompleted}; !equal(got[len(got)-2:], want) {
		t.Errorf("结尾事件 = %v, want %v", got[len(got)-2:], want)
	}
	// 三句：每句都是 started → audio → ended 三连，句序号递增
	if want := []int{0, 1, 2}; !equal(audioIndexes(events), want) {
		t.Fatalf("音频句序号 = %v, want %v", audioIndexes(events), want)
	}
	for i, ev := range events {
		if ev.Audio == nil {
			continue
		}
		prev, next := events[i-1], events[i+1]
		if prev.Type != evTTSSentenceStart || next.Type != evTTSSentenceEnd {
			t.Errorf("音频前后应为 started/ended，实际 %q / %q", prev.Type, next.Type)
		}
		if prev.Fields["index"] != ev.Audio.Index || next.Fields["index"] != ev.Audio.Index {
			t.Errorf("第 %d 句：started/ended 的句序号与音频不一致", ev.Audio.Index)
		}
		if prev.Fields["sampleRate"] != 16000 || prev.Fields["format"] != "pcm_s16le" {
			t.Errorf("started 未声明音频格式: %+v", prev.Fields)
		}
	}
	if want := []string{"第一句话说完了。", "第二句也说完了！", "最后一句没有标点"}; !equal(tts.texts(), want) {
		t.Errorf("合成的句子 = %q, want %q", tts.texts(), want)
	}
	if gotText := joinedTokens(events); gotText != answer {
		t.Errorf("token 拼接 = %q, want %q", gotText, answer)
	}
	if n := countOf(events, evTTSStarted); n != 1 {
		t.Errorf("tts.started 出现 %d 次, want 1", n)
	}
	last := events[len(events)-1]
	if last.Fields["sentences"] != 3 {
		t.Errorf("turn.completed = %+v, want 3 句", last.Fields)
	}
	end := events[len(events)-2]
	if end.Fields["sentences"] != 3 || end.Fields["audioBytes"] != 3*fakeSpeechBytes {
		t.Errorf("tts.ended = %+v", end.Fields)
	}
	assertQuiet(t, out)
}

// TestPipelineAudioTurn 验证音频轮：音频帧 → ASR → 回答，识别出的文本原样交给 LLM。
func TestPipelineAudioTurn(t *testing.T) {
	llm := &fakeLLM{rounds: []fakeRound{{content: "这是一句足够长的回答内容。"}}}
	p := newTestPipeline(llm, &fakeTTS{})
	out := make(chan PipelineEvent, 64)
	s := p.Open("alice", out)

	p.FeedAudio(s, []byte{1, 2, 3})
	events := drainTurn(t, out)

	got := typesOf(events)
	if want := []string{evPipelineState, evAsrFinal, evLLMThinking}; !equal(got[:3], want) {
		t.Fatalf("开头事件 = %v, want %v", got[:3], want)
	}
	if events[0].Data != "asr.started" || events[1].Data != "帮我算一下 237 乘以 48" {
		t.Errorf("asr 事件内容: %q / %q", events[0].Data, events[1].Data)
	}
	llm.mu.Lock()
	question := llm.question
	llm.mu.Unlock()
	if question != "帮我算一下 237 乘以 48" {
		t.Errorf("LLM 收到的问题 = %q, want ASR 识别文本", question)
	}
	if got[len(got)-1] != evTurnCompleted {
		t.Errorf("结尾事件 = %v", got[len(got)-1])
	}
}

// TestPipelineToolCallRound 验证工具调用轮：模型先说一句前导文本再调工具，
// 前导文本照常合成下发，工具执行完后的最终回答逐句下发。
func TestPipelineToolCallRound(t *testing.T) {
	tool := &echoTool{}
	llm := &fakeLLM{rounds: []fakeRound{
		{content: "我来复述一下。", toolCalls: []domain.ToolCall{{ID: "c1", Name: "echo", Arguments: `{"text":"你好世界"}`}}},
		{content: "工具返回的是：你好世界。"},
	}}
	tts := &fakeTTS{}
	p := newTestPipeline(llm, tts, tool)
	out := make(chan PipelineEvent, 64)
	s := p.Open("alice", out)

	p.FeedText(s, "帮我复述")
	events := drainTurn(t, out)

	tool.mu.Lock()
	seen := tool.seen
	tool.mu.Unlock()
	if seen != "你好世界" {
		t.Fatalf("工具参数 = %q, want 你好世界", seen)
	}

	// 决策 → 执行 → 反馈 → 完成，四个阶段事件依次出现
	var stages []string
	for _, ev := range events {
		if ev.Type == evLLMAgent {
			for _, stage := range []string{"decision", "action", "observation", "complete"} {
				if strings.Contains(ev.Data, "· "+stage+"]") {
					stages = append(stages, stage)
				}
			}
		}
	}
	if want := []string{"decision", "action", "observation", "complete"}; !equal(stages, want) {
		t.Fatalf("AgentLoop 阶段 = %v, want %v", stages, want)
	}
	// 流式下前导文本在工具执行前就已闭合，所以第一句的音频先于 decision 事件
	wantTexts := []string{"我来复述一下。", "工具返回的是：你好世界。"}
	if got := tts.texts(); !equal(got, wantTexts) {
		t.Fatalf("合成的句子 = %q, want %q", got, wantTexts)
	}
	firstAudio, decision := -1, -1
	for i, ev := range events {
		if ev.Audio != nil && firstAudio < 0 {
			firstAudio = i
		}
		if ev.Type == evLLMAgent && decision < 0 {
			decision = i
		}
	}
	if firstAudio > decision {
		t.Errorf("前导文本的音频（下标 %d）应早于 decision 事件（下标 %d）", firstAudio, decision)
	}
	if got := typesOf(events)[len(events)-1]; got != evTurnCompleted {
		t.Errorf("结尾事件 = %q", got)
	}
}

// TestPipelineInterruptDuringGeneration 验证 LLM 生成过程中打断：
// 已经说出口的句子保留，后面没合成的不再合成，也不再有新的音频。
func TestPipelineInterruptDuringGeneration(t *testing.T) {
	llm := &fakeLLM{rounds: []fakeRound{{
		content: "这是一句已经说完整的话。后面这一句还在生成当中",
		block:   true,
	}}}
	tts := &fakeTTS{}
	p := newTestPipeline(llm, tts)
	out := make(chan PipelineEvent, 64)
	s := p.Open("alice", out)

	p.FeedText(s, "你好")
	before := waitFor(t, out, "audio")
	p.Interrupt(s)
	events := append(before, drainTurn(t, out)...)

	got := typesOf(events)
	if want := []string{evLLMInterrupted, evTTSInterrupted}; !equal(got[len(got)-2:], want) {
		t.Fatalf("打断后的结尾事件 = %v, want %v", got[len(got)-2:], want)
	}
	if n := countOf(events, evTurnCompleted); n != 0 {
		t.Errorf("被打断的轮次不应发 turn.completed")
	}
	if n := countOf(events, evError); n != 0 {
		t.Errorf("打断不是错误，不应发 error 事件")
	}
	if want := []string{"这是一句已经说完整的话。"}; !equal(tts.texts(), want) {
		t.Errorf("合成的句子 = %q, want %q", tts.texts(), want)
	}
	assertQuiet(t, out)
}

// TestPipelineInterruptDuringSynthesis 验证合成进行到一半时打断：
// 这段音频作废、不报错（原实现会把它当成"TTS 失败: context canceled"）。
func TestPipelineInterruptDuringSynthesis(t *testing.T) {
	llm := &fakeLLM{rounds: []fakeRound{{content: "这一句话正在合成。后面的话不说了。"}}}
	tts := &fakeTTS{block: true}
	p := newTestPipeline(llm, tts)
	out := make(chan PipelineEvent, 64)
	s := p.Open("alice", out)

	p.FeedText(s, "你好")
	before := waitFor(t, out, evTTSStarted)
	p.Interrupt(s)
	events := append(before, drainTurn(t, out)...)

	if got := typesOf(events)[len(events)-1]; got != evTTSInterrupted {
		t.Errorf("结尾事件 = %q, want %q", got, evTTSInterrupted)
	}
	if n := countOf(events, "audio"); n != 0 {
		t.Errorf("合成期间被打断，不应下发音频，实际 %d 条", n)
	}
	if n := countOf(events, evError); n != 0 {
		t.Errorf("打断不是错误，实际收到 %d 个 error 事件", n)
	}
	if n := countOf(events, evLLMInterrupted); n != 0 {
		t.Errorf("LLM 已经答完了，不应发 llm.interrupted")
	}
	assertQuiet(t, out)
}

func TestPipelineInterruptWhileIdle(t *testing.T) {
	p := newTestPipeline(&fakeLLM{}, &fakeTTS{})
	out := make(chan PipelineEvent, 16)
	s := p.Open("alice", out)

	p.Interrupt(s)
	assertQuiet(t, out) // 没有在生成，就不该有任何打断事件
}

// TestPipelineNewTextInputReplacesActiveTurn 验证新的文字输入会打断当前轮并取而代之。
func TestPipelineNewTextInputReplacesActiveTurn(t *testing.T) {
	llm := &fakeLLM{rounds: []fakeRound{
		{content: "第一轮的回答内容。后面还在继续生成着", block: true},
		{content: "第二轮的回答也很完整。"},
	}}
	p := newTestPipeline(llm, &fakeTTS{})
	out := make(chan PipelineEvent, 64)
	s := p.Open("alice", out)

	p.FeedText(s, "第一个问题")
	first := waitFor(t, out, "audio")

	// 第一轮还卡在生成中；此时发第二条输入，它应打断第一轮并取而代之
	p.FeedText(s, "第二个问题")
	first = append(first, drainTurn(t, out)...)
	if got := typeOf(first[len(first)-1]); got != evTTSInterrupted {
		t.Fatalf("第一轮结尾 = %q, want %q（完整事件: %v）", got, evTTSInterrupted, typesOf(first))
	}

	second := drainTurn(t, out)
	if got := typeOf(second[len(second)-1]); got != evTurnCompleted {
		t.Fatalf("第二轮结尾 = %q, want %q（完整事件: %v）", got, evTurnCompleted, typesOf(second))
	}
	llm.mu.Lock()
	calls, question := llm.calls, llm.question
	llm.mu.Unlock()
	if calls != 2 || question != "第二个问题" {
		t.Errorf("LLM 调用 %d 次，最后一个问题 %q", calls, question)
	}
}

// TestPipelineTTSErrorAbortsTurn 验证 TTS 故障：只报一次错、中止本轮、并让 LLM 流停下来。
func TestPipelineTTSErrorAbortsTurn(t *testing.T) {
	llm := &fakeLLM{rounds: []fakeRound{{content: "这一句合成会失败。后面还有很多话要说。", block: true}}}
	tts := &fakeTTS{failOn: 1}
	p := newTestPipeline(llm, tts)
	out := make(chan PipelineEvent, 64)
	s := p.Open("alice", out)

	p.FeedText(s, "你好")
	events := drainTurn(t, out) // 停在 error

	if got := typeOf(events[len(events)-1]); got != evError {
		t.Fatalf("结尾事件 = %q, want error", got)
	}
	errs := 0
	for _, ev := range events {
		if ev.Type == evError {
			errs++
			if !strings.Contains(ev.Data, "TTS 失败") {
				t.Errorf("error 事件内容 = %q, want TTS 失败", ev.Data)
			}
		}
	}
	if errs != 1 {
		t.Errorf("error 事件 %d 个, want 恰好 1 个", errs)
	}
	if n := countOf(events, "audio"); n != 0 {
		t.Errorf("TTS 失败不应下发音频，实际 %d 条", n)
	}
	// LLM 流应因 TTS 失败被取消
	deadline := time.Now().Add(5 * time.Second)
	for {
		llm.mu.Lock()
		canceled := llm.canceled
		llm.mu.Unlock()
		if canceled == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("TTS 失败后 LLM 流没有被取消")
		}
		time.Sleep(10 * time.Millisecond)
	}
	assertQuiet(t, out)
}

// TestPipelineLLMError 验证 LLM 故障只上报一次，且不发 turn.completed。
func TestPipelineLLMError(t *testing.T) {
	llm := &fakeLLM{rounds: []fakeRound{{err: errors.New("upstream exploded")}}}
	p := newTestPipeline(llm, &fakeTTS{})
	out := make(chan PipelineEvent, 64)
	s := p.Open("alice", out)

	p.FeedText(s, "你好")
	events := drainTurn(t, out)

	if n := countOf(events, evError); n != 1 {
		t.Fatalf("error 事件 %d 个, want 恰好 1 个: %v", n, typesOf(events))
	}
	for _, ev := range events {
		if ev.Type == evError && !strings.Contains(ev.Data, "LLM 失败") && !strings.Contains(ev.Data, "upstream exploded") {
			t.Errorf("error 事件内容 = %q", ev.Data)
		}
	}
	if n := countOf(events, evTurnCompleted); n != 0 {
		t.Errorf("失败的轮次不应发 turn.completed")
	}
	assertQuiet(t, out)
}

// TestPipelineCloseCancelsActiveTurn 验证客户端断开时，仍在进行的生成被取消，不再白花 token。
func TestPipelineCloseCancelsActiveTurn(t *testing.T) {
	llm := &fakeLLM{rounds: []fakeRound{{content: "先说一句完整的话。后面还在生成", block: true}}}
	p := newTestPipeline(llm, &fakeTTS{})
	out := make(chan PipelineEvent, 64)
	s := p.Open("alice", out)

	p.FeedText(s, "你好")
	waitFor(t, out, "audio")
	p.Close(s)

	deadline := time.Now().Add(5 * time.Second)
	for {
		llm.mu.Lock()
		canceled := llm.canceled
		llm.mu.Unlock()
		if canceled == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Close 之后 LLM 流没有被取消")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, loaded := p.sessions.Load(s.ID); loaded {
		t.Error("Close 之后会话登记应被移除")
	}
}

// TestPipelineSessionsAreIndependent 验证同一用户的多个连接互不影响
// （原先按用户 ID 登记，一个连接断开会带走另一个的登记）。
func TestPipelineSessionsAreIndependent(t *testing.T) {
	p := newTestPipeline(&fakeLLM{}, &fakeTTS{})
	s1 := p.Open("alice", make(chan PipelineEvent, 4))
	s2 := p.Open("alice", make(chan PipelineEvent, 4))

	p.Close(s2)
	if _, ok := p.sessions.Load(s1.ID); !ok {
		t.Error("关闭 s2 之后 s1 的登记不应消失")
	}
	if _, ok := p.sessions.Load(s2.ID); ok {
		t.Error("s2 的登记应被移除")
	}
	p.Close(s1)
}

// TestSessionSendAppliesBackpressure 验证事件队列满时 send 阻塞等待而不是丢弃，
// 以及会话结束后 send 直接放弃。
func TestSessionSendAppliesBackpressure(t *testing.T) {
	out := make(chan PipelineEvent, 1)
	s := &VoiceSession{out: out, done: make(chan struct{})}

	if !s.send(PipelineEvent{Type: "first"}) {
		t.Fatal("队列有空位时 send 应成功")
	}

	sent := make(chan bool, 1)
	go func() { sent <- s.send(PipelineEvent{Type: "second"}) }()
	select {
	case ok := <-sent:
		t.Fatalf("队列已满，send 不应立即返回（got %v）——那样就是丢事件", ok)
	case <-time.After(150 * time.Millisecond):
	}

	if ev := <-out; ev.Type != "first" {
		t.Fatalf("先出队的应是 first, got %q", ev.Type)
	}
	select {
	case ok := <-sent:
		if !ok {
			t.Fatal("腾出位置后 send 应成功")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("腾出位置后 send 仍未返回")
	}
	if ev := <-out; ev.Type != "second" {
		t.Fatalf("后出队的应是 second, got %q", ev.Type)
	}

	close(s.done)
	if s.send(PipelineEvent{Type: "after-close"}) {
		t.Fatal("会话结束后 send 应放弃发送")
	}
}

func equal[T comparable](a, b []T) bool {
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
