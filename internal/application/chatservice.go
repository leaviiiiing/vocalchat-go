// Package application 应用层编排。
package application

import (
	"context"
	"fmt"

	"github.com/leaviiiiing/vocalchat-go/internal/domain"
	"github.com/leaviiiiing/vocalchat-go/internal/domain/agentloop"
)

// ChatEvent 对话过程中的一个事件（SSE / WS 统一用这个结构）。
type ChatEvent struct {
	Type string `json:"type"` // thinking | agent | token | error | done
	Data string `json:"data"`
}

// ChatService 文本对话编排：
// 维护会话历史 → AgentLoop 决策/执行/反馈 → 最终回答逐 token 实时推送。
type ChatService struct {
	assistant domain.Assistant
	store     domain.DialogueStore
	loop      *agentloop.Loop
}

func NewChatService(assistant domain.Assistant, store domain.DialogueStore, loop *agentloop.Loop) *ChatService {
	return &ChatService{assistant: assistant, store: store, loop: loop}
}

// StreamChat 处理一轮用户提问，过程与结果通过 onEvent 回调返回。
// 返回最终回答全文，供 TTS 等下游使用。
func (s *ChatService) StreamChat(ctx context.Context, userID, question string, onEvent func(ChatEvent)) (string, error) {
	s.store.Append(userID, domain.Message{Role: domain.RoleUser, Content: question})
	history := s.store.History(userID)

	emit(onEvent, ChatEvent{Type: "thinking", Data: "开始思考..."})

	answer, err := s.loop.Run(ctx, s.assistant.SystemPrompt, history,
		func(e agentloop.Event) {
			emit(onEvent, ChatEvent{
				Type: "agent",
				Data: fmt.Sprintf("[第 %d 轮 · %s] %s", e.Iteration, e.Stage, e.Detail),
			})
		},
		func(delta string) {
			emit(onEvent, ChatEvent{Type: "token", Data: delta})
		},
	)
	if err != nil {
		emit(onEvent, ChatEvent{Type: "error", Data: err.Error()})
		return "", err
	}

	s.store.Append(userID, domain.Message{Role: domain.RoleAssistant, Content: answer})
	return answer, nil
}

func emit(onEvent func(ChatEvent), e ChatEvent) {
	if onEvent != nil {
		onEvent(e)
	}
}
