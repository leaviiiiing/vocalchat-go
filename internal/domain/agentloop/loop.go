// Package agentloop 自研 AgentLoop：
//
//	决策（LLM 输出 tool_calls）→ 执行（程序跑工具）→ 反馈（结果回填上下文）
//
// 与框架封装（LangChain AgentExecutor / Eino React Agent）的区别在于：
// 循环逻辑、工具注册、事件推送全部自己掌控，便于定制与讲解。
package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/leaviiiiing/vocalchat-go/internal/domain"
)

// Stage 循环中的阶段，用于向前端实时推送执行过程。
type Stage string

const (
	StageDecision      Stage = "decision"      // LLM 决定调用工具
	StageAction        Stage = "action"        // 程序执行工具
	StageObservation   Stage = "observation"   // 工具结果反馈
	StageComplete      Stage = "complete"      // LLM 输出最终回答
	StageMaxIterations Stage = "max_iterations" // 达到最大迭代次数
)

// Event 循环过程中的一个事件。
type Event struct {
	Stage     Stage
	Iteration int
	Detail    string
}

type Loop struct {
	llm           domain.LLMClient
	tools         map[string]domain.Tool
	maxIterations int
	temperature   float64
}

// New 创建 AgentLoop。temperature 作用于所有 LLM 调用：一次请求发出前无法预知
// 本轮是"决策调工具"还是"输出最终回答"（模型在输出中途才决定），因此不能分轮设温。
func New(llm domain.LLMClient, toolList []domain.Tool, maxIterations int, temperature float64) *Loop {
	tools := make(map[string]domain.Tool, len(toolList))
	for _, t := range toolList {
		tools[t.Name()] = t
	}
	return &Loop{llm: llm, tools: tools, maxIterations: maxIterations, temperature: temperature}
}

// Run 执行 AgentLoop，返回最终回答。
//
// history 为会话历史（不含 system 消息）；onEvent 用于推送每轮决策/执行/反馈，
// onToken 用于推送模型正文的实时增量，传 nil 表示不需要对应的事件。
// 决策轮里夹带的前导文本（"我来帮你算算"）同样会经 onToken 推出，不回滚。
func (l *Loop) Run(ctx context.Context, system string, history []domain.Message, onEvent func(Event), onToken func(string)) (string, error) {
	msgs := []domain.ChatMessage{{Role: domain.RoleSystem, Content: system}}
	for _, m := range history {
		msgs = append(msgs, domain.ChatMessage{
			Role:       m.Role,
			Content:    m.Content,
			ToolCallID: m.ToolCallID,
		})
	}
	toolList := make([]domain.Tool, 0, len(l.tools))
	for _, t := range l.tools {
		toolList = append(toolList, t)
	}

	for i := 1; i <= l.maxIterations; i++ {
		resp, err := l.llm.ChatStream(ctx, domain.ChatRequest{
			Messages:    msgs,
			Tools:       toolList,
			Temperature: l.temperature,
		}, onToken)
		if err != nil {
			return "", fmt.Errorf("第 %d 轮 LLM 调用失败: %w", i, err)
		}

		// 以"是否真的带了工具调用"判定轮次，而不是只看 finish_reason：
		// 各家对工具调用轮的 finish_reason 写法不一（tool_calls / stop）。
		if len(resp.ToolCalls) > 0 {
			emit(onEvent, Event{Stage: StageDecision, Iteration: i, Detail: toolNames(resp.ToolCalls)})

			// 决策回放进上下文（OpenAI 要求 assistant 的 tool_calls 与 tool 结果成对出现）
			msgs = append(msgs, domain.ChatMessage{Role: domain.RoleAssistant, ToolCalls: resp.ToolCalls})

			for _, tc := range resp.ToolCalls {
				result := l.executeTool(ctx, tc, onEvent, i)
				msgs = append(msgs, domain.ChatMessage{
					Role:       domain.RoleTool,
					Content:    result,
					ToolCallID: tc.ID,
				})
			}
			continue
		}
		if resp.FinishReason == "tool_calls" {
			return "", errors.New("finish_reason=tool_calls 但没有返回任何工具调用")
		}

		if resp.FinishReason == "stop" {
			emit(onEvent, Event{Stage: StageComplete, Iteration: i, Detail: "模型输出最终回答"})
		} else {
			// 其他 finish_reason（如 length）不阻塞，按最终回答处理
			emit(onEvent, Event{Stage: StageComplete, Iteration: i, Detail: "finish_reason=" + resp.FinishReason})
		}
		return resp.Content, nil
	}

	emit(onEvent, Event{Stage: StageMaxIterations, Iteration: l.maxIterations})
	return "", fmt.Errorf("达到最大迭代次数 %d，任务未完成", l.maxIterations)
}

// executeTool 执行单个工具调用。工具执行失败也作为反馈回填，
// 让模型在下一轮有机会修正（而不是直接终止循环）。
func (l *Loop) executeTool(ctx context.Context, tc domain.ToolCall, onEvent func(Event), iteration int) string {
	tool, ok := l.tools[tc.Name]
	if !ok {
		result := fmt.Sprintf("错误：未知工具 %s，可用工具：%s", tc.Name, strings.Join(l.toolNamesList(), ", "))
		emit(onEvent, Event{Stage: StageObservation, Iteration: iteration, Detail: result})
		return result
	}

	args, err := parseArgs(tc.Arguments)
	if err != nil {
		result := fmt.Sprintf("错误：工具 %s 参数解析失败：%v", tc.Name, err)
		emit(onEvent, Event{Stage: StageObservation, Iteration: iteration, Detail: result})
		return result
	}

	emit(onEvent, Event{Stage: StageAction, Iteration: iteration, Detail: fmt.Sprintf("执行工具 %s(%s)", tc.Name, tc.Arguments)})
	out, err := tool.Execute(ctx, args)
	if err != nil {
		result := fmt.Sprintf("错误：工具 %s 执行失败：%v", tc.Name, err)
		emit(onEvent, Event{Stage: StageObservation, Iteration: iteration, Detail: result})
		return result
	}
	emit(onEvent, Event{Stage: StageObservation, Iteration: iteration, Detail: out})
	return out
}

func parseArgs(raw string) (map[string]any, error) {
	if raw == "" {
		return map[string]any{}, nil
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return nil, err
	}
	return args, nil
}

func toolNames(calls []domain.ToolCall) string {
	names := make([]string, 0, len(calls))
	for _, c := range calls {
		names = append(names, c.Name)
	}
	return "LLM 决策调用工具: " + join(names)
}

func (l *Loop) toolNamesList() []string {
	names := make([]string, 0, len(l.tools))
	for name := range l.tools {
		names = append(names, name)
	}
	return names
}

func join(s []string) string {
	out := ""
	for i, v := range s {
		if i > 0 {
			out += ", "
		}
		out += v
	}
	return out
}

func emit(onEvent func(Event), e Event) {
	if onEvent != nil {
		onEvent(e)
	}
}
