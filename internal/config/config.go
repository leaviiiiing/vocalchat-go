// Package config 加载服务配置。
// 全部配置来自环境变量，默认值面向"本地 Ollama 开箱即用"场景：
// 装好 Ollama、拉好模型后直接 go run ./cmd/server 即可对话。
package config

import (
	"os"
	"strconv"
)

type Config struct {
	Addr           string  // HTTP/WS 监听地址
	LLMBaseURL     string  // OpenAI 兼容端点，Ollama 默认 http://127.0.0.1:11434/v1
	LLMAPIKey      string  // Ollama 不校验 Key，填占位值即可
	LLMModel       string  // 模型名，如 qwen2.5:7b / llama3.2
	LLMTemperature float64 // 采样温度，作用于全部 LLM 调用（AgentLoop 无法分轮设温）；默认 0.2，减少工具参数幻觉
	MaxIterations  int     // AgentLoop 最大迭代轮数
	SystemPrompt   string  // 默认助手人设
	ASRProvider    string  // 语音识别提供方：fake（MVP）/ tencent（待实现）
	TTSProvider    string  // 语音合成提供方：fake（默认，蜂鸣音）/ sherpa（本地 sherpa-onnx，见 deploy/tts_server.py）
	TTSSherpaAddr  string  // TTS_PROVIDER=sherpa 时的 TTS 服务地址
	Store          string  // 会话存储：sqlite（默认，本地持久化）/ memory
	DBPath         string  // Store=sqlite 时的数据库文件路径
}

func Load() Config {
	return Config{
		Addr:           getenv("ADDR", ":8080"),
		LLMBaseURL:     getenv("LLM_BASE_URL", "http://127.0.0.1:11434/v1"),
		LLMAPIKey:      getenv("LLM_API_KEY", "ollama"),
		LLMModel:       getenv("LLM_MODEL", "qwen2.5:7b"),
		LLMTemperature: getenvFloat("LLM_TEMPERATURE", 0.2),
		MaxIterations:  getenvInt("AGENT_MAX_ITERATIONS", 10),
		SystemPrompt:   getenv("SYSTEM_PROMPT", "你是一个乐于助人的语音助手，回答简洁、准确。需要计算或查询时优先调用工具。"),
		ASRProvider:    getenv("ASR_PROVIDER", "fake"),
		TTSProvider:    getenv("TTS_PROVIDER", "fake"),
		TTSSherpaAddr:  getenv("TTS_SHERPA_ADDR", "http://127.0.0.1:6006"),
		Store:          getenv("STORE", "sqlite"),
		DBPath:         getenv("DB_PATH", "vocalchat.db"),
	}
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func getenvFloat(key string, def float64) float64 {
	if v := os.Getenv(key); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

func getenvInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}
