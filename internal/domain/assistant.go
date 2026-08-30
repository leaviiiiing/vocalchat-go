package domain

// Assistant AI 助手配置。MVP 只支持单个默认助手，
// 后续可扩展为多助手 CRUD（对齐 Java 版 VocalChat 的 AIAssistant 模块）。
type Assistant struct {
	ID           string
	Name         string
	SystemPrompt string
	Model        string
}

func DefaultAssistant(model, systemPrompt string) Assistant {
	return Assistant{
		ID:           "default",
		Name:         "VocalChat 助手",
		SystemPrompt: systemPrompt,
		Model:        model,
	}
}
