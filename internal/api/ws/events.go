// Package ws WebSocket 协议层。
// 协议设计对齐 Java 版 VocalChat 的 docs/WS_PROTOCOL.md：
// 统一信封（event/command + seq + payload），Jackson 多态路由的 Go 版用
// 字段判别 + switch 实现。
//
// 服务端 → 客户端有两种帧：
//   - Text 帧：协议 Event（JSON 信封），seq 由 1 起严格递增
//   - Binary 帧：音频。格式为 [4 字节大端句序号][PCM s16le 单声道]，
//     采样率见紧邻其前的 tts.sentence.started 事件。同一句的帧按序到达，
//     夹在 tts.sentence.started 与 tts.sentence.ended 之间，客户端拼回整句后播放
package ws

import "encoding/json"

// Event 服务端 → 客户端事件信封。
type Event struct {
	Event   string `json:"event"`
	Seq     int64  `json:"seq"`
	Payload any    `json:"payload"`
}

// Command 客户端 → 服务端命令信封。
type Command struct {
	Command string          `json:"command"`
	Seq     int64           `json:"seq"`
	Payload json.RawMessage `json:"payload"`
}

// 事件名常量。
const (
	EvSessionStarted   = "voice.session.started"
	EvSessionEnded     = "voice.session.ended"
	EvAsrFinal         = "asr.final"
	EvLlmThinking      = "llm.thinking"
	EvLlmAgent         = "llm.agent"
	EvLlmToken         = "llm.token"
	EvLlmInterrupted   = "llm.interrupted"
	EvPipelineState    = "pipeline.state"
	EvTtsStarted       = "tts.started"
	EvTtsEnded         = "tts.ended"
	EvTtsInterrupted   = "tts.interrupted"
	EvTtsSentenceStart = "tts.sentence.started"
	EvTtsSentenceEnded = "tts.sentence.ended"
	EvTurnCompleted    = "turn.completed"
	EvError            = "error"
	EvMuted            = "voice.muted"
	EvUnmuted          = "voice.unmuted"
)

// 命令名常量。
const (
	CmdSessionJoin  = "voice.session.join"
	CmdSessionLeave = "voice.session.leave"
	CmdInterrupt    = "voice.interrupt"
	CmdTextInput    = "voice.text_input" // payload: {"text": "..."}，不经 ASR 直接触发一轮回答
	CmdMute         = "voice.mute"
	CmdUnmute       = "voice.unmute"
)
