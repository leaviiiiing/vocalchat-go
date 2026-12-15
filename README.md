# vocalchat-go

实时语音对话助手的后端服务（MVP），支持
「音频帧 → ASR 识别 → **自研 AgentLoop**（LLM 决策/工具执行/反馈）→ TTS 合成」全链路，
文本对话走 SSE，语音管线走 WebSocket。

> 讲解文档：[技术选型说明](../../docs/vocalchat-go/技术选型说明.md) / [AgentLoop 设计](../../docs/vocalchat-go/AgentLoop设计.md) / [WS 协议](../../docs/vocalchat-go/WS_PROTOCOL.md)。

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
`LLM_TEMPERATURE`（0.2，作用于全部 LLM 调用）、`AGENT_MAX_ITERATIONS`（10）、`SYSTEM_PROMPT`、`ASR_PROVIDER`/`TTS_PROVIDER`（fake）、
`STORE`（sqlite/memory，默认 sqlite）、`DB_PATH`（默认 `vocalchat.db`）。

## 文本对话（REST + SSE）

```bash
curl -N -X POST http://127.0.0.1:8080/api/chat \
  -H 'Content-Type: application/json' \
  -d '{"user_id":"alice","question":"帮我算一下 237*48，并告诉我现在几点"}'
```

SSE 事件流：`thinking` → `agent`（AgentLoop 每轮决策/执行/反馈）→ `token`（LLM 实时增量，逐 token 推送）→ `done`。

## 语音管线（WebSocket）

```js
// wscat 或浏览器控制台
const ws = new WebSocket("ws://127.0.0.1:8080/ws/chat?user=alice");
ws.onmessage = e => console.log(JSON.parse(e.data));   // 协议见 ../../docs/vocalchat-go/WS_PROTOCOL.md
ws.send(JSON.stringify({command:"voice.session.join", payload:{}}));
ws.send(new Uint8Array([...]));                        // Binary 帧 = 音频（MVP 用 fake ASR）
ws.send(JSON.stringify({command:"voice.interrupt"}));  // 打断当前生成
```

## 演示页

自带的单页演示前端（纯 HTML+JS，无构建工具）：

1. 启动后端：`go run ./cmd/server`
2. 用浏览器打开 `demo/index.html`
3. 文本框发消息看 AgentLoop 完整过程（decision → action → observation → token）；"连接语音会话"后发二进制音频帧（fake ASR）、点"打断"验证 barge-in

## 架构

```
demo/                 # 单页演示前端（文本 SSE + 语音 WS + 打断）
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
    ├── llm/          # OpenAI 兼容客户端（Ollama/Qwen/DeepSeek），底层统一走流式 SSE
    ├── tools/        # 内置工具：calculator（递归下降求值）/get_time/echo
    ├── media/        # fake ASR/TTS（腾讯云适配器 TODO）
    └── store/        # 会话历史：SQLite 本地持久化（默认）/ 内存（STORE=memory）
docs/vocalchat-go/    # 讲解文档（位于 jianli 仓库 docs 下：技术选型说明 / AgentLoop 设计 / WS 协议）
```

## 测试

```bash
go test ./...
# AgentLoop 用 scripted fake LLM 验证循环逻辑（工具调用→最终回答 / maxIterations / 未知工具 / token 实时推送）
# calculator 验证递归下降求值器（含除零、语法错误）
# LLM 客户端用 httptest 喂脚本化 SSE 流（正文增量 / tool_calls 分片合并 / 取消 / 各类错误）
```

## 路线图

- [x] 前端演示页（demo/index.html：文本 SSE + 语音 WS 事件 + 打断）
- [x] Dockerfile + docker-compose（本地部署文件已提供）
- [x] 本地 SQLite 持久化（默认落盘 vocalchat.db，重启不丢历史；STORE=memory 可切回内存）
- [x] LLM 真·流式输出（底层统一走 OpenAI stream 模式，token 随模型生成实时推送）
- [ ] JWT 鉴权 + 用户体系
- [ ] 腾讯云 ASR/TTS 适配器（接口已就绪，只换实现）
- [ ] RAG 知识库（文件解析 + 向量检索，复用 domain 端口）
- [ ] MySQL/Redis 存储（GORM + go-redis 替换内存实现）
- [ ] 前端完整版（Vue3，多设备接入）
- [ ] 多智能体编排（需要时引 Eino，只改 infrastructure 层）
