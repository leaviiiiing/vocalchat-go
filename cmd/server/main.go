// VocalChat Go 版入口。
//
// 启动前准备（本地 Ollama 开箱即用）：
//  1. 安装 Ollama：winget install Ollama.Ollama
//  2. 拉取模型：ollama run qwen2.5:7b
//  3. 运行本服务：go run ./cmd/server
//
// 云端模型：设置 LLM_BASE_URL / LLM_MODEL / LLM_API_KEY 三个环境变量。
package main

import (
	"log"
	"os"

	"github.com/gin-gonic/gin"
	"github.com/leaviiiiing/vocalchat-go/internal/api/http"
	"github.com/leaviiiiing/vocalchat-go/internal/api/ws"
	"github.com/leaviiiiing/vocalchat-go/internal/application"
	"github.com/leaviiiiing/vocalchat-go/internal/config"
	"github.com/leaviiiiing/vocalchat-go/internal/domain"
	"github.com/leaviiiiing/vocalchat-go/internal/domain/agentloop"
	"github.com/leaviiiiing/vocalchat-go/internal/infrastructure/llm"
	"github.com/leaviiiiing/vocalchat-go/internal/infrastructure/media"
	"github.com/leaviiiiing/vocalchat-go/internal/infrastructure/store"
	"github.com/leaviiiiing/vocalchat-go/internal/infrastructure/tools"
)

func main() {
	cfg := config.Load()

	// ---- 装配（依赖注入） ----
	llmClient := llm.NewOpenAIClient(cfg.LLMBaseURL, cfg.LLMAPIKey, cfg.LLMModel)
	loop := agentloop.New(llmClient, tools.Registry(), cfg.MaxIterations, cfg.LLMTemperature)

	// 存储装配：默认 SQLite 本地持久化，STORE=memory 切回内存实现
	var dialogueStore domain.DialogueStore
	if cfg.Store == "memory" {
		dialogueStore = store.NewMemoryDialogueStore()
	} else {
		s, err := store.NewSQLiteDialogueStore(cfg.DBPath)
		if err != nil {
			log.Fatalf("初始化 SQLite 存储失败: %v", err)
		}
		defer s.Close()
		dialogueStore = s
		log.Printf("会话历史持久化到 %s（STORE=memory 可切回内存）", cfg.DBPath)
	}

	assistant := domain.DefaultAssistant(cfg.LLMModel, cfg.SystemPrompt)

	chat := application.NewChatService(assistant, dialogueStore, loop)

	// 语音合成装配：默认 fake（蜂鸣音，不依赖任何模型）；
	// TTS_PROVIDER=sherpa 时连本地 sherpa-onnx TTS 服务（部署见 deploy/tts_server.py）
	tts, err := media.NewTTS(cfg.TTSProvider, cfg.TTSSherpaAddr)
	if err != nil {
		log.Fatalf("装配 TTS 失败: %v", err)
	}
	pipeline := application.NewPipeline(media.FakeASR{}, tts, chat)

	router := gin.Default()
	http.New(chat).Register(router)
	router.GET("/ws/chat", ws.NewServer(pipeline).Handle)

	// 演示页由服务端一并托管（在仓库根目录启动时 demo 目录才在）：从别的设备打开
	// http://<本机地址>:8080/ 即可使用，页面里的接口地址跟随页面来源、不写死 127.0.0.1。
	if _, err := os.Stat("demo"); err == nil {
		router.GET("/", func(c *gin.Context) { c.Redirect(302, "/demo/") })
		router.Static("/demo", "./demo")
	}

	log.Printf("vocalchat-go 启动：http://127.0.0.1%s", cfg.Addr)
	log.Printf("LLM 端点 %s 模型 %s（Agent 最大迭代 %d 轮）", cfg.LLMBaseURL, cfg.LLMModel, cfg.MaxIterations)
	ttsDesc := cfg.TTSProvider
	if cfg.TTSProvider == "sherpa" {
		ttsDesc += "（" + cfg.TTSSherpaAddr + "）"
	}
	log.Printf("语音合成：%s（TTS_PROVIDER 可选 fake / sherpa）", ttsDesc)
	if err := router.Run(cfg.Addr); err != nil {
		log.Fatalf("服务退出: %v", err)
	}
}
