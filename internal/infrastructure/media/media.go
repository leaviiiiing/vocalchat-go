// Package media 语音识别 / 语音合成的占位实现。
//
// MVP 用 fake 实现保证"音频帧 → ASR 文本 → LLM → TTS 音频"整条管线可跑：
//   - FakeASR：任意音频帧都返回同一句占位文本（用于联调管线）
//   - FakeTTS：不产出真实音频（返回 nil）
//
// 接腾讯云时新增 TencentASR / TencentTTS 实现（tencentcloud-sdk-go），
// 在 main 中替换注入即可，上层代码零改动。
package media

import (
	"context"
	"errors"
)

type FakeASR struct{}

func (FakeASR) Transcribe(_ context.Context, audio []byte) (string, error) {
	if len(audio) == 0 {
		return "", errors.New("音频帧为空")
	}
	return "帮我算一下 237 乘以 48，并告诉我现在几点", nil
}

type FakeTTS struct{}

func (FakeTTS) Synthesize(_ context.Context, _ string) ([]byte, error) {
	// 占位：不产出真实音频。接入真实 TTS 后返回 PCM/Opus 字节流。
	return nil, nil
}
