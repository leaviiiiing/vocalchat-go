# vocalchat-go

VocalChat 的 Go 重写版（MVP）：实时语音对话助手的后端服务，支持
「音频帧 → ASR 识别 → **自研 AgentLoop**（LLM 决策/工具执行/反馈）→ TTS 合成」全链路，
文本对话走 SSE，语音管线走 WebSocket。

> 参考 Java 版 [Hunger61/Intelligent-voice-chat-assistant](https://github.com/Hunger61/Intelligent-voice-chat-assistant)
> 的 DDD 分层与 WS 协议设计。讲解文档统一放在 jianli 仓库的
> [docs/vocalchat-go/](../../docs/vocalchat-go/技术选型说明.md)（技术选型说明 / AgentLoop 设计 / WS 协议）。

## 快速开始（本地 Ollama，开箱即用）

```powershell
# 1. 安装 Ollama 并拉取模型
winget install Ollama.Ollama
ollama run qwen2.5:7b          # 或 llama3.2

# 2. 启动服务（默认连 127.0.0.1:11434）
go run ./cmd/server
```

无需任何 API Key。切云端模型（Qwen DashScope / DeepSeek）只改环境变量：

```powershell
$env:LLM_BASE_URL = "https://dashscope.aliyuncs.com/compatible-mode/v1"
$env:LLM_MODEL    = "qwen-plus"
$env:LLM_API_KEY  = "你的 Key"
```

完整环境变量：`ADDR`（默认 `:8080`）、`LLM_BASE_URL`、`LLM_API_KEY`、`LLM_MODEL`、
`LLM_TEMPERATURE`（0.7）、`AGENT_MAX_ITERATIONS`（10）、`SYSTEM_PROMPT`、`ASR_PROVIDER`/`TTS_PROVIDER`（fake）。

## 文本对话（REST + SSE）

```bash
curl -N -X POST http://127.0.0.1:8080/api/chat \
  -H 'Content-Type: application/json' \
  -d '{"user_id":"alice","question":"帮我算一下 237*48，并告诉我现在几点"}'
```

SSE 事件流：`thinking` → `agent`（AgentLoop 每轮决策/执行/反馈）→ `token`（分块输出）→ `done`。

## 语音管线（WebSocket）

```js
// wscat 或浏览器控制台
const ws = new WebSocket("ws://127.0.0.1:8080/ws/chat?user=alice");
ws.onmessage = e => console.log(JSON.parse(e.data));   // 协议见 ../../docs/vocalchat-go/WS_PROTOCOL.md
ws.send(JSON.stringify({command:"voice.session.join", payload:{}}));
ws.send(new Uint8Array([...]));                        // Binary 帧 = 音频（MVP 用 fake ASR）
ws.send(JSON.stringify({command:"voice.interrupt"}));  // 打断当前生成
```

## 架构

```
cmd/server            # 入口 + 依赖装配
internal/
├── api/
│   ├── http/         # REST/SSE（/api/health /api/chat）
│   └── ws/           # WebSocket 协议（命令/事件信封、seq、静音、打断）
├── application/      # 编排：ChatService（历史+AgentLoop）、Pipeline（channel 事件管线）
├── domain/
│   ├── agentloop/    # ★ 自研 AgentLoop：决策→执行→反馈（含单测）
│   └── ports.go      # LLM/ASR/TTS/存储端口（接口化，替换实现零改动）
└── infrastructure/
    ├── llm/          # OpenAI 兼容客户端（Ollama/Qwen/DeepSeek）
    ├── tools/        # 内置工具：calculator（递归下降求值）/get_time/echo
    ├── media/        # fake ASR/TTS（腾讯云适配器 TODO）
    └── store/        # 内存会话历史（MySQL/Redis TODO）
docs/vocalchat-go/    # 讲解文档（位于 jianli 仓库 docs 下：技术选型说明 / AgentLoop 设计 / WS 协议）
```

## 测试

```bash
go test ./...
# AgentLoop 用 scripted fake LLM 验证循环逻辑（工具调用→最终回答 / maxIterations / 未知工具）
# calculator 验证递归下降求值器（含除零、语法错误）
```

## 路线图

- [ ] LLM 真·流式输出（当前为回答完成后分块推送，替换为 OpenAI stream 模式逐 token）
- [ ] JWT 鉴权 + 用户体系（对齐 Java 版）
- [ ] 腾讯云 ASR/TTS 适配器（接口已就绪，只换实现）
- [ ] RAG 知识库（文件解析 + 向量检索，复用 domain 端口）
- [ ] MySQL/Redis 存储（GORM + go-redis 替换内存实现）
- [ ] Docker Compose 一键部署（Ollama + 本服务）
- [ ] 前端（Vue3，参考 Java 版）
- [ ] 多智能体编排（需要时引 Eino，只改 infrastructure 层）
