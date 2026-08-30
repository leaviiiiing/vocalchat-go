package application

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/leaviiiiing/vocalchat-go/internal/domain"
)

// PipelineEvent 语音管线事件，WS 层会将其转成协议 Event 推送。
type PipelineEvent struct {
	Type  string
	Data  string
	Audio []byte
}

// VoiceSession 一路语音会话：audioIn 接收 WS 二进制帧，
// out 向外推送管线事件，done 关闭会话。
type VoiceSession struct {
	ID     string
	UserID string

	audioIn   chan []byte
	out       chan PipelineEvent
	done      chan struct{}
	once      sync.Once
	outClosed atomic.Bool

	mu     sync.Mutex
	cancel context.CancelFunc // 当前轮生成任务（ASR→LLM→TTS）的取消函数
}

// Pipeline 语音会话管线：ASR → AgentLoop(LLM) → TTS。
//
// 与实习里的 Go channel 事件驱动架构同构：
//   - audioIn / out 两条通道做事件路由（对应 processEvent 分发）
//   - context 取消实现打断（barge-in），及时终止断开会话的生成任务，减少 Token 浪费
type Pipeline struct {
	asr      domain.ASR
	tts      domain.TTS
	chat     *ChatService
	sessions sync.Map // userID -> *VoiceSession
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
		out:     out,
		done:    make(chan struct{}),
	}
	p.sessions.Store(userID, s)
	go p.run(s)
	return s
}

// Close 结束语音会话并释放资源。
func (p *Pipeline) Close(s *VoiceSession) {
	s.once.Do(func() { close(s.done) })
	p.sessions.Delete(s.UserID)
}

// FeedAudio 接收来自 WS 二进制帧的音频数据。
func (p *Pipeline) FeedAudio(s *VoiceSession, audio []byte) {
	select {
	case s.audioIn <- audio:
	default: // 队列满则丢弃，避免阻塞 WS 读循环
	}
}

// Interrupt 打断当前轮生成任务（barge-in）：
// 取消正在进行的 LLM/TTS，管线回到可接收新音频的状态。
func (p *Pipeline) Interrupt(s *VoiceSession) {
	s.mu.Lock()
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.send(PipelineEvent{Type: "tts.interrupted", Data: "用户打断"})
}

func (p *Pipeline) run(s *VoiceSession) {
	defer func() {
		s.outClosed.Store(true)
		close(s.out)
	}()
	for {
		select {
		case <-s.done:
			return
		case audio := <-s.audioIn:
			p.handleTurn(s, audio)
		}
	}
}

// handleTurn 处理一轮"音频帧 → ASR → AgentLoop → TTS"。
func (p *Pipeline) handleTurn(s *VoiceSession, audio []byte) {
	turnCtx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.cancel = cancel
	s.mu.Unlock()
	defer func() {
		// run 循环串行处理每轮 turn，不会出现并发轮次覆盖；
		// 这里只需要把当前轮的取消函数摘掉，避免 Interrupt 取消到已完成的任务。
		s.mu.Lock()
		s.cancel = nil
		s.mu.Unlock()
		cancel()
	}()

	s.send(PipelineEvent{Type: "pipeline.state", Data: "asr.started"})
	text, err := p.asr.Transcribe(turnCtx, audio)
	if err != nil {
		s.send(PipelineEvent{Type: "error", Data: "ASR 失败: " + err.Error()})
		return
	}
	if text == "" {
		return
	}
	s.send(PipelineEvent{Type: "asr.final", Data: text})

	answer, err := p.chat.StreamChat(turnCtx, s.UserID, text, func(ce ChatEvent) {
		s.send(PipelineEvent{Type: "llm." + ce.Type, Data: ce.Data})
	})
	if err != nil {
		if errors.Is(turnCtx.Err(), context.Canceled) {
			s.send(PipelineEvent{Type: "llm.interrupted", Data: "生成任务已打断"})
		} else {
			s.send(PipelineEvent{Type: "error", Data: "LLM 失败: " + err.Error()})
		}
		return
	}

	s.send(PipelineEvent{Type: "tts.started"})
	audioOut, err := p.tts.Synthesize(turnCtx, answer)
	if err != nil {
		s.send(PipelineEvent{Type: "error", Data: "TTS 失败: " + err.Error()})
		return
	}
	s.send(PipelineEvent{Type: "tts.ended", Audio: audioOut})
}

// send 非阻塞推送事件；out 关闭后不再发送（避免 send on closed channel）。
func (s *VoiceSession) send(e PipelineEvent) {
	if s.outClosed.Load() {
		return
	}
	select {
	case s.out <- e:
	default:
	}
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
