// Package ws WebSocket 协议层。
// 协议设计对齐 Java 版 VocalChat 的 docs/WS_PROTOCOL.md：
// 统一信封（event/command + seq + payload），Jackson 多态路由的 Go 版用
// 字段判别 + switch 实现。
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

// 事件名常量（语音管线部分）。
const (
	EvSessionStarted = "voice.session.started"
	EvSessionEnded   = "voice.session.ended"
	EvAsrFinal       = "asr.final"
	EvLlmThinking    = "llm.thinking"
	EvLlmAgent       = "llm.agent"
	EvLlmToken       = "llm.token"
	EvLlmInterrupted = "llm.interrupted"
	EvPipelineState  = "pipeline.state"
	EvTtsStarted     = "tts.started"
	EvTtsEnded       = "tts.ended"
	EvTtsInterrupted = "tts.interrupted"
	EvError          = "error"
	EvMuted          = "voice.muted"
	EvUnmuted        = "voice.unmuted"
)

// 命令名常量。
const (
	CmdSessionJoin    = "voice.session.join"
	CmdSessionLeave   = "voice.session.leave"
	CmdInterrupt      = "voice.interrupt"
	CmdMute           = "voice.mute"
	CmdUnmute         = "voice.unmute"
)
