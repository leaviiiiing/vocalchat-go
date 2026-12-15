# vocalchat-go

实时语音对话助手的后端服务（MVP），支持
「音频帧 → ASR 识别 → **自研 AgentLoop**（LLM 决策/工具执行/反馈）→ 逐句 TTS 合成」全链路，
文本对话走 SSE，语音管线走 WebSocket（文字增量与音频都以二进制帧实时下发）。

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
`LLM_TEMPERATURE`（0.2，作用于全部 LLM 调用）、`AGENT_MAX_ITERATIONS`（10）、`SYSTEM_PROMPT`、
`ASR_PROVIDER`（fake）、`TTS_PROVIDER`（fake / sherpa，见[本地 TTS](#本地-ttssherpa-onnx)）、
`TTS_SHERPA_ADDR`（默认 `http://127.0.0.1:6006`）、
`STORE`（sqlite/memory，默认 sqlite）、`DB_PATH`（默认 `vocalchat.db`）。

## 文本对话（REST + SSE）

```bash
curl -N -X POST http://127.0.0.1:8080/api/chat \
  -H 'Content-Type: application/json' \
  -d '{"user_id":"alice","question":"帮我算一下 237*48，并告诉我现在几点"}'
```

SSE 事件流：`thinking` → `agent`（AgentLoop 每轮决策/执行/反馈）→ `token`（LLM 实时增量，逐 token 推送）→ `done`。

## 语音管线（WebSocket）

不需要麦克风就能验证整条下行链路——语音会话里可以直接发文字：

```js
const ws = new WebSocket("ws://127.0.0.1:8080/ws/chat?user=alice");
ws.binaryType = "arraybuffer";                            // 收音频帧必须是 arraybuffer
ws.onmessage = e => {
  if (typeof e.data === "string") { console.log(JSON.parse(e.data)); return; } // Text 帧 = 协议事件
  // Binary 帧 = 音频：[4 字节大端句序号][PCM 16bit 小端单声道]
  const sentenceIndex = new DataView(e.data).getUint32(0);
  const samples = new Int16Array(e.data, 4);
};
ws.send(JSON.stringify({command:"voice.session.join", payload:{}}));
ws.send(JSON.stringify({command:"voice.text_input", payload:{text:"给我讲个三句话的小故事"}}));
ws.send(JSON.stringify({command:"voice.interrupt"}));    // 打断当前这轮
```

一轮回答的事件顺序：

```
llm.thinking → llm.agent…（模型决定调工具时）→ llm.token …
  → tts.started
  → tts.sentence.started → [二进制音频帧 …] → tts.sentence.ended    ← 每闭合一句就合成一句、下发一句
  → …（后面句子的音频与 llm.token 交错到达）
  → tts.ended → turn.completed
```

- **音频走二进制帧**：`[4 字节大端句序号][PCM 16bit 小端单声道]`，每帧 20ms。采样率写在紧邻其前的
  `tts.sentence.started` 事件里（`sampleRate`）——fake 是 16000，不同 TTS 模型各不相同，客户端不要写死。
  同一句的帧夹在 `tts.sentence.started` 与 `tts.sentence.ended` 之间，拼回整句后播放。
- **一轮回答以且仅以三个事件之一结束**：`turn.completed`（正常）、`error`（失败）、`tts.interrupted`
  （被打断）。收到其中任何一个就可以认定本轮已经结束，之后不会再有这一轮的事件。
- **打断**：`voice.interrupt` 取消当前轮的 LLM / TTS，空闲时调用不做任何事；
  发新的 `voice.text_input` 同样会打断当前轮并取而代之。
- 上行仍是 MVP 形态：二进制帧 = 一段音频，由 fake ASR 识别成固定文本（VAD 断句 + 真实识别见路线图）。

## 演示页

自带的单页演示前端（纯 HTML+JS，无构建工具）：

1. 启动后端：`go run ./cmd/server`（在仓库根目录执行，演示页由服务端一并托管）
2. 用浏览器打开 `http://127.0.0.1:8080/`（直接双击 `demo/index.html` 也可以）
3. 文本框发消息，看 AgentLoop 的完整过程（decision → action → observation → token）
4. 点"连接语音会话"，在最下方的输入框发一句话：默认 TTS 用"嘟——"的蜂鸣音**逐句**播放回答
   （每响一下 = 一句话合成完毕）；点"打断"立即静音；再发一句会取代正在进行的那一轮。
   也可以发二进制音频帧（fake ASR），走完整的"音频 → 识别 → 回答"路径

服务部署在别的机器上时，能访问到那台机器的浏览器打开 `http://<它的地址>:8080/` 即可——
页面里的接口地址跟随页面来源，不写死本机（该机器的防火墙需放行对应端口）。

## 本地 TTS（sherpa-onnx）

默认的 TTS 是占位实现（蜂鸣音）。想要真人声，可以用 [sherpa-onnx](https://github.com/k2-fsa/sherpa-onnx)
在本机合成：纯 CPU、不占显存、断网可用。

sherpa-onnx 只提供各种语言的库，没有官方的服务端程序。所以这里用一个 Python 脚本把它包成 HTTP 服务
（[`deploy/tts_server.py`](deploy/tts_server.py)），Go 服务通过 HTTP 调用它——onnxruntime 留在独立进程里，
本服务保持纯 Go、免编译。

```bash
# 1. 安装（预编译 wheel，无需编译器；Windows / Linux / macOS 都有）
pip install sherpa-onnx sherpa-onnx-bin
#    国内网络装不上时改用官方镜像页：
#    pip install --verbose sherpa_onnx_bin sherpa_onnx_core sherpa_onnx --no-index -f https://k2-fsa.github.io/sherpa/onnx/cpu-cn.html

# 2. 下载模型（二选一，见下表）
curl -LO https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/vits-melo-tts-zh_en.tar.bz2
tar xvf vits-melo-tts-zh_en.tar.bz2

# 3. 启动 TTS 服务
python deploy/tts_server.py \
  --vits-model ./vits-melo-tts-zh_en/model.onnx \
  --vits-lexicon ./vits-melo-tts-zh_en/lexicon.txt \
  --vits-tokens ./vits-melo-tts-zh_en/tokens.txt \
  --tts-rule-fsts ./vits-melo-tts-zh_en/date.fst,./vits-melo-tts-zh_en/number.fst

# 4. 自检：生成一段音频试听，确认模型和速度符合预期
curl http://127.0.0.1:6006/tts -d '{"text":"你好，我是语音助手"}' -o hello.wav

# 5. 让 Go 服务连上它（PowerShell 用 $env:TTS_PROVIDER = "sherpa"）
TTS_PROVIDER=sherpa go run ./cmd/server
```

| 模型 | 大小 | 语言 | 说话人 | 采样率 | 合成速度* |
|---|---|---|---|---|---|
| `vits-melo-tts-zh_en` | 163 MB | 中文 + 英文混合 | 1 | 44100 Hz | 慢 |
| `sherpa-onnx-vits-zh-ll` | 115 MB | 仅中文 | 5（`--sid` 选音色） | 16000 Hz | 快约 1.6 倍 |

\* 合成速度用 RTF（合成耗时 ÷ 音频时长，小于 1 才快于实时）衡量。官方只给了**树莓派 4B** 上的数据
（melo 2.5～6.7，vits-zh-ll 1.6～4.3）；桌面 / 笔记本 CPU 会快得多，但没有官方数字，请以第 4 步的自检为准。

`sherpa-onnx-vits-zh-ll` 的启动命令只需换掉第 3 步的参数：

```bash
python deploy/tts_server.py \
  --vits-model ./sherpa-onnx-vits-zh-ll/model.onnx \
  --vits-lexicon ./sherpa-onnx-vits-zh-ll/lexicon.txt \
  --vits-tokens ./sherpa-onnx-vits-zh-ll/tokens.txt \
  --tts-rule-fsts ./sherpa-onnx-vits-zh-ll/phone.fst,./sherpa-onnx-vits-zh-ll/date.fst,./sherpa-onnx-vits-zh-ll/number.fst \
  --sid 2
```

更多模型（含 kokoro、matcha）见[官方模型列表](https://github.com/k2-fsa/sherpa-onnx/releases/tag/tts-models)，
参数与官方示例 `python-api-examples/offline-tts.py` 一致。

目前的样子：

- 合成是**整句返回**的：一句话的文本闭合后才开始合成，合成完才开始播放，所以首句有一定的等待。
- 打断能立刻让 Go 服务停止下发，但 TTS 服务里**已经在合成的那一句会算完才停**（没有取消机制）。
- 显卡也能跑（`--provider cuda`），需要另装支持 CUDA 的 wheel，见
  [官方安装文档](https://k2-fsa.github.io/sherpa/onnx/python/install.html)。

## 架构

```
demo/                 # 单页演示前端（文本 SSE + 语音 WS + 音频播放 + 打断）
deploy/tts_server.py  # 本地 TTS 服务：把 sherpa-onnx 包成 HTTP 接口（可选，见「本地 TTS」）
cmd/server            # 入口 + 依赖装配
internal/
├── api/
│   ├── http/         # REST/SSE（/api/health /api/chat）
│   └── ws/           # WebSocket 协议（命令/事件信封、seq、二进制音频帧、静音、打断；单写者）
├── application/      # 编排：ChatService（历史+AgentLoop）、Pipeline（channel 事件管线）、
│                     #       SentenceSplitter（流式分句）
├── domain/
│   ├── agentloop/    # ★ 自研 AgentLoop：决策→执行→反馈（含单测）
│   └── ports.go      # LLM/ASR/TTS/存储端口（接口化，替换实现零改动）
└── infrastructure/
    ├── llm/          # OpenAI 兼容客户端（Ollama/Qwen/DeepSeek），底层统一走流式 SSE
    ├── tools/        # 内置工具：calculator（递归下降求值）/get_time/echo
    ├── media/        # fake ASR/TTS（TTS 产出可播放的蜂鸣音）+ sherpa TTS 的 HTTP 客户端
    └── store/        # 会话历史：SQLite 本地持久化（默认）/ 内存（STORE=memory）
docs/vocalchat-go/    # 讲解文档（位于 jianli 仓库 docs 下：技术选型说明 / AgentLoop 设计 / WS 协议）
```

## 测试

```bash
go test ./...
go test -race ./...      # 涉及多协程的管线与 WS 层，建议带竞态检测跑一遍
# AgentLoop 用 scripted fake LLM 验证循环逻辑（工具调用→最终回答 / maxIterations / 未知工具 / token 实时推送）
# calculator 验证递归下降求值器（含除零、语法错误）
# LLM 客户端用 httptest 喂脚本化 SSE 流（正文增量 / tool_calls 分片合并 / 取消 / 各类错误）
# 分句器：表驱动边界用例 + 分片粒度不变性（逐字符送入与整体送入结果相同）
# Pipeline：逐句下发的事件顺序、生成中/合成中打断、TTS 故障中止、断连取消生成、背压不丢事件
# WS 层：gorilla 客户端端到端连真实服务端（seq 严格递增、二进制帧拼回原音频、leave 正常关闭）
# 与 TTS 服务的契约：Go 客户端真的去请求 deploy/tts_server.py（需要 Python 3，没有则跳过）
```

## 路线图

- [x] 前端演示页（demo/index.html：文本 SSE + 语音 WS 事件 + 打断）
- [x] Dockerfile + docker-compose（本地部署文件已提供）
- [x] 本地 SQLite 持久化（默认落盘 vocalchat.db，重启不丢历史；STORE=memory 可切回内存）
- [x] LLM 真·流式输出（底层统一走 OpenAI stream 模式，token 随模型生成实时推送）
- [x] 语音下行：流式分句 → 逐句 TTS → WS 二进制音频帧（打断语义修正、`voice.text_input` 免麦克风联调）
- [x] 本地 TTS（sherpa-onnx，`deploy/tts_server.py` + `TTS_PROVIDER=sherpa`）
- [ ] 语音上行：VAD 断句 + 流式 ASR（官方有 Python 版 WebSocket 识别服务端 `non_streaming_server.py` / `streaming_server.py` 可复用）+ 说话打断
- [ ] JWT 鉴权 + 用户体系
- [ ] 腾讯云 ASR/TTS 适配器（接口已就绪，只换实现）
- [ ] RAG 知识库（文件解析 + 向量检索，复用 domain 端口）
- [ ] MySQL/Redis 存储（GORM + go-redis 替换内存实现）
- [ ] 前端完整版（Vue3，多设备接入）
- [ ] 多智能体编排（需要时引 Eino，只改 infrastructure 层）
