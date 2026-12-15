package application

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"

	"github.com/leaviiiiing/vocalchat-go/internal/domain"
)

// 语音管线产生的协议事件名（与 ws/events.go 中的常量一一对应）。
const (
	evPipelineState    = "pipeline.state"
	evAsrFinal         = "asr.final"
	evLLMThinking      = "llm.thinking"
	evLLMAgent         = "llm.agent"
	evLLMToken         = "llm.token"
	evLLMInterrupted   = "llm.interrupted"
	evTTSStarted       = "tts.started"
	evTTSSentenceStart = "tts.sentence.started"
	evTTSSentenceEnd   = "tts.sentence.ended"
	evTTSEnded         = "tts.ended"
	evTTSInterrupted   = "tts.interrupted"
	evTurnCompleted    = "turn.completed"
	evError            = "error"
)

// AudioChunk 一段待下发的音频：一轮回答里的第 Index 句，PCM 16bit 小端单声道。
// WS 层按帧拆开、加上句序号头，以二进制消息写出。
type AudioChunk struct {
	Index      int
	SampleRate int
	PCM        []byte
}

// PipelineEvent 语音管线事件，WS 层会把它转成协议 Event（JSON）或二进制音频帧推送。
type PipelineEvent struct {
	Type   string
	Data   string         // 文本内容
	Fields map[string]any // 随事件下发的结构化字段（句序号、采样率等）
	Audio  *AudioChunk    // 非 nil 时这是一条音频，WS 层以二进制帧写出
}

// VoiceSession 一路语音会话：audioIn / textIn 接收 WS 侧的输入，
// out 向外推送管线事件，done 关闭会话。
type VoiceSession struct {
	ID     string
	UserID string

	audioIn chan []byte
	textIn  chan string
	out     chan PipelineEvent
	done    chan struct{}
	once    sync.Once

	mu          sync.Mutex
	cancel      context.CancelFunc // 当前轮生成任务（ASR→LLM→TTS）的取消函数；空闲时为 nil
	interrupted bool               // 当前轮是否被 Interrupt / Close 打断过
}

// Pipeline 语音会话管线：ASR → AgentLoop(LLM) → 分句 → 逐句 TTS。
//
// 与实习里的 Go channel 事件驱动架构同构：
//   - audioIn / textIn / out 三条通道做事件路由（对应 processEvent 分发）
//   - context 取消实现打断（barge-in），及时终止断开会话的生成任务，减少 Token 浪费
type Pipeline struct {
	asr      domain.ASR
	tts      domain.TTS
	chat     *ChatService
	sessions sync.Map // sessionID -> *VoiceSession
}

func NewPipeline(asr domain.ASR, tts domain.TTS, chat *ChatService) *Pipeline {
	return &Pipeline{asr: asr, tts: tts, chat: chat}
}

// Open 为用户开启一路语音会话；事件经 out 通道交给调用方（WS 写出协程）。
func (p *Pipeline) Open(userID string, out chan PipelineEvent) *VoiceSession {
	s := &VoiceSession{
		ID:      newID(),
		UserID:  userID,
		audioIn: make(chan []byte, 8),
		textIn:  make(chan string, 1),
		out:     out,
		done:    make(chan struct{}),
	}
	p.sessions.Store(s.ID, s)
	go p.run(s)
	return s
}

// Close 结束语音会话：打断仍在进行的生成（客户端已经走了，没必要继续花 token），
// 并释放登记。
func (p *Pipeline) Close(s *VoiceSession) {
	s.cancelTurn()
	s.once.Do(func() { close(s.done) })
	p.sessions.Delete(s.ID)
}

// FeedAudio 接收来自 WS 二进制帧的音频数据。
func (p *Pipeline) FeedAudio(s *VoiceSession, audio []byte) {
	select {
	case s.audioIn <- audio:
	default: // 队列满则丢弃，避免阻塞 WS 读循环
	}
}

// FeedText 接收一段文字作为一轮输入：不经过 ASR，直接进入"LLM 回答 → 逐句 TTS"。
// 这是没有麦克风 / 语音识别时验证整条下行链路的入口。
//
// 若当前正在生成就先打断它——新输入取而代之；排队位置只有一个，后到的覆盖先到的。
func (p *Pipeline) FeedText(s *VoiceSession, text string) {
	if text == "" {
		return
	}
	select {
	case s.textIn <- text:
	default:
		select { // 已有一条在排队：丢弃旧的，换成最新的
		case <-s.textIn:
		default:
		}
		s.textIn <- text
	}
	s.cancelTurn()
}

// Interrupt 打断当前轮生成任务（barge-in）：取消正在进行的 ASR / LLM / TTS。
// 随后的 tts.interrupted 由被取消的那一轮在收尾时自行发出；空闲时调用本方法不做任何事。
func (p *Pipeline) Interrupt(s *VoiceSession) {
	s.cancelTurn()
}

func (p *Pipeline) run(s *VoiceSession) {
	for {
		select {
		case <-s.done:
			return
		case audio := <-s.audioIn:
			p.handleAudio(s, audio)
		case text := <-s.textIn:
			p.respondTurn(s, text)
		}
	}
}

// handleAudio 处理一轮"音频帧 → ASR → 回答"。
func (p *Pipeline) handleAudio(s *VoiceSession, audio []byte) {
	t := p.beginTurn(s)

	s.send(PipelineEvent{Type: evPipelineState, Data: "asr.started"})
	text, err := p.asr.Transcribe(t.ctx, audio)
	switch {
	case err != nil:
		if t.ctx.Err() == nil {
			t.fail("ASR 失败: " + err.Error())
		}
	case text == "":
		// 没识别到内容：本轮正常结束，什么都不说
	default:
		s.send(PipelineEvent{Type: evAsrFinal, Data: text})
		p.respond(t, text)
	}
	t.finish()
}

// respondTurn 处理一轮"文字输入 → 回答"。
func (p *Pipeline) respondTurn(s *VoiceSession, text string) {
	t := p.beginTurn(s)
	p.respond(t, text)
	t.finish()
}

// turn 一轮"理解输入 → 流式回答 → 逐句 TTS 下发"的过程状态。
// 全部字段只由 run 协程（即这一轮所在的协程）读写，无需加锁。
type turn struct {
	pipeline *Pipeline
	session  *VoiceSession
	ctx      context.Context
	cancel   context.CancelFunc
	end      func() bool // 摘掉本轮的取消登记，并报告本轮是否被打断过

	// failure 本轮首个失败原因；非空则本轮以 error 事件结束。
	// 失败原因只在这里记下，error 事件由 finish 在轮次末尾统一发出。
	failure string

	splitter   SentenceSplitter
	ttsStarted bool

	sentences  int // 已下发的句数
	audioBytes int // 已下发的音频总字节数
}

func (p *Pipeline) beginTurn(s *VoiceSession) *turn {
	ctx, cancel, end := s.beginTurn()
	return &turn{pipeline: p, session: s, ctx: ctx, cancel: cancel, end: end}
}

// fail 记录本轮的失败原因，只保留第一个（后续的失败多半是同一个故障的连锁反应）。
func (t *turn) fail(msg string) {
	if t.failure == "" {
		t.failure = msg
	}
}

// respond 执行"LLM 流式回答 → 分句 → 逐句 TTS 下发"。
//
// 合成是在 LLM 流的回调里同步做的：实现简单，且所有事件都出自同一个协程、天然有序。
// 代价是合成期间 LLM 流被暂停（数据先攒在连接上），对逐句播放的体验没有影响。
func (p *Pipeline) respond(t *turn, question string) {
	s := t.session
	_, err := p.chat.StreamChat(t.ctx, s.UserID, question, t.onChatEvent)
	switch {
	case t.failure != "":
		// TTS 已在回调里失败并中止了本轮，收尾交给 finish
	case err != nil:
		if t.ctx.Err() != nil {
			s.send(PipelineEvent{Type: evLLMInterrupted, Data: "生成任务已打断"})
		} else {
			t.fail("LLM 失败: " + err.Error())
		}
	default:
		t.speak(t.splitter.Flush()) // 收尾：缓冲区里没有句末标点的最后一句也要说出来
	}
}

// onChatEvent 把对话过程事件转成管线事件；正文增量先分句，闭合一句就合成一句。
func (t *turn) onChatEvent(ce ChatEvent) {
	switch ce.Type {
	case "token":
		// 文字先到、声音后到：客户端先把字显示出来，再播对应的语音
		t.session.send(PipelineEvent{Type: evLLMToken, Data: ce.Data})
		for _, sentence := range t.splitter.Feed(ce.Data) {
			t.speak(sentence)
		}
	case "agent":
		// 模型停下来调工具了，它这一轮说的话（"我来帮你查查。"）到此为止。
		// 句末标点多半正好落在流末尾、还在等下一片确认，这里主动把它说完再执行工具，
		// 否则要等工具跑完、下一轮回答开口，这句本该立即给的反馈才会出声。
		t.speak(t.splitter.Flush())
		t.session.send(PipelineEvent{Type: evLLMAgent, Data: ce.Data})
	case "thinking":
		t.session.send(PipelineEvent{Type: evLLMThinking, Data: ce.Data})
	}
	// error 不在这里转发：StreamChat 返回的 err 已由 respond 统一上报，避免同一次失败报两遍
}

// speak 合成并下发一句话。
//
// 被打断后一律不再下发（旧轮的音频不能出现在 tts.interrupted 之后）；
// TTS 失败则上报一次并中止本轮——让用户干等半句语音，不如明确告诉他出错了。
func (t *turn) speak(text string) {
	if text == "" || t.failure != "" || t.ctx.Err() != nil {
		return
	}
	if !t.ttsStarted {
		t.ttsStarted = true
		t.session.send(PipelineEvent{Type: evTTSStarted})
	}

	speech, err := t.pipeline.tts.Synthesize(t.ctx, text)
	if err == nil && (speech.SampleRate <= 0 || len(speech.PCM) == 0 || len(speech.PCM)%2 != 0) {
		err = fmt.Errorf("返回了无效的音频（采样率 %d，%d 字节）", speech.SampleRate, len(speech.PCM))
	}

	switch {
	case err != nil && t.ctx.Err() == nil:
		// 真正的 TTS 故障：记下原因并中止本轮。error 事件推迟到 finish 再发，
		// 否则 LLM 流停下之前还会有零星的 token 跟在 error 后面到达。
		t.fail("TTS 失败: " + err.Error())
		t.cancel() // 让还在进行的 LLM 流停下来

	case err == nil && t.ctx.Err() == nil:
		index := t.sentences
		t.sentences++
		t.audioBytes += len(speech.PCM)
		s := t.session
		s.send(PipelineEvent{Type: evTTSSentenceStart, Data: text, Fields: map[string]any{
			"index":      index,
			"sampleRate": speech.SampleRate,
			"format":     "pcm_s16le",
		}})
		s.send(PipelineEvent{Audio: &AudioChunk{Index: index, SampleRate: speech.SampleRate, PCM: speech.PCM}})
		s.send(PipelineEvent{Type: evTTSSentenceEnd, Fields: map[string]any{
			"index":      index,
			"durationMs": len(speech.PCM) * 1000 / (2 * speech.SampleRate),
		}})
	}
	// 其余情况（合成期间被用户打断，err 多半是 context canceled）：这段音频作废，不下发
}

// finish 收尾一轮，发出本轮的终止事件：turn.completed / error / tts.interrupted 三者之一。
//
// 两个要点：
//   - 先摘掉本轮的取消登记，才能确认"这一轮到底有没有被打断"，进而决定发哪一个；
//     而它们都只由本轮所在的协程发出，所以 tts.interrupted 之后不会再冒出这一轮的音频。
//   - error 只在这里发，保证它是本轮的最后一个事件——客户端收到终止事件即可认定本轮结束，
//     不用担心后面还跟着零星的 token。
func (t *turn) finish() {
	if t.end() {
		t.session.send(PipelineEvent{Type: evTTSInterrupted, Data: "用户打断"})
		return
	}
	if t.failure != "" {
		t.session.send(PipelineEvent{Type: evError, Data: t.failure})
		return
	}
	if t.sentences > 0 {
		t.session.send(PipelineEvent{Type: evTTSEnded, Fields: map[string]any{
			"sentences":  t.sentences,
			"audioBytes": t.audioBytes,
		}})
	}
	t.session.send(PipelineEvent{Type: evTurnCompleted, Fields: map[string]any{"sentences": t.sentences}})
}

// ---- VoiceSession 内部：事件下发与轮次取消 ----

// send 把一条事件交给写协程。
//
// 队列满时阻塞等待而不是丢弃：音频帧丢一截就是杂音，tts.interrupted 丢了客户端就停不下来。
// 阻塞带来的背压正是想要的效果——客户端消费不过来时，生成侧随之放缓。
// 会话结束后放弃发送。
func (s *VoiceSession) send(e PipelineEvent) bool {
	// 先单独看一眼是否已结束：下面的 select 在两个 case 同时就绪时是随机选的，
	// 不先拦一道的话，结束后仍会有约一半的概率把事件送进没人消费的队列。
	select {
	case <-s.done:
		return false
	default:
	}
	select {
	case s.out <- e:
		return true
	case <-s.done:
		return false
	}
}

// Push 供 WS 层把会话级事件（voice.session.started、命令应答等）送入同一条下行队列，
// 使连接上只有写协程一个写者、各种事件的先后顺序天然一致。
func (s *VoiceSession) Push(e PipelineEvent) {
	s.send(e)
}

// Done 在会话结束时关闭。
func (s *VoiceSession) Done() <-chan struct{} {
	return s.done
}

// beginTurn 为一轮生成建立可取消的上下文并登记到会话。
//
// 返回的 end 在轮次结束时调用：摘掉登记、释放上下文，并报告这一轮是否被
// Interrupt / Close 打断过。
func (s *VoiceSession) beginTurn() (ctx context.Context, cancel context.CancelFunc, end func() bool) {
	ctx, cancel = context.WithCancel(context.Background())
	s.mu.Lock()
	s.cancel = cancel
	s.interrupted = false
	s.mu.Unlock()

	end = func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		was := s.interrupted
		s.cancel, s.interrupted = nil, false
		cancel()
		return was
	}
	return ctx, cancel, end
}

// cancelTurn 打断当前轮（若有）。空闲时什么都不做。
//
// 只置标记、发取消，不在这里发任何事件：被打断的那一轮会在收尾时读到标记并自行上报，
// 这样"是否被打断"的判定与随后的 tts.interrupted 都出自同一个协程，不会与音频交错。
func (s *VoiceSession) cancelTurn() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel == nil {
		return
	}
	s.interrupted = true
	s.cancel()
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
