// Package media 语音识别 / 语音合成的实现。
//
//   - FakeASR：任意音频帧都返回同一句占位文本（用于联调管线），真实识别待接入
//   - FakeTTS：不依赖任何模型，生成可播放的蜂鸣音（16k PCM），用于在没有 TTS
//     服务的机器上联调"逐句合成 → 二进制下发 → 播放"整条链路
//   - SherpaTTS：sherpa-onnx TTS 服务（deploy/tts_server.py）的 HTTP 客户端
//
// 都实现 domain 端口，由 NewTTS 按配置选择后注入 main，上层代码零改动；
// 后续接腾讯云时新增 TencentASR / TencentTTS（tencentcloud-sdk-go）并加入选择分支即可。
package media

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"
	"unicode/utf8"

	"github.com/leaviiiiing/vocalchat-go/internal/domain"
)

// NewTTS 按 TTS_PROVIDER 装配语音合成实现：fake（默认）/ sherpa。
func NewTTS(provider, sherpaAddr string) (domain.TTS, error) {
	switch provider {
	case "", "fake":
		return FakeTTS{}, nil
	case "sherpa":
		if sherpaAddr == "" {
			return nil, errors.New("TTS_PROVIDER=sherpa 时必须同时配置 TTS_SHERPA_ADDR")
		}
		return NewSherpaTTS(sherpaAddr), nil
	default:
		return nil, fmt.Errorf("未知的 TTS_PROVIDER %q（可选 fake / sherpa）", provider)
	}
}

type FakeASR struct{}

func (FakeASR) Transcribe(_ context.Context, audio []byte) (string, error) {
	if len(audio) == 0 {
		return "", errors.New("音频帧为空")
	}
	return "帮我算一下 237 乘以 48，并告诉我现在几点", nil
}

// FakeSampleRate FakeTTS 输出音频的采样率。
const FakeSampleRate = 16000

type FakeTTS struct{}

// Synthesize 生成一段蜂鸣音：时长随文本长度增长（有上下限），句尾留一小段静音，
// 便于听出回答是逐句合成、逐句下发的。
func (FakeTTS) Synthesize(_ context.Context, text string) (domain.Speech, error) {
	duration := time.Duration(utf8.RuneCountInString(text)) * 120 * time.Millisecond
	if duration < 300*time.Millisecond {
		duration = 300 * time.Millisecond
	} else if duration > 1500*time.Millisecond {
		duration = 1500 * time.Millisecond
	}
	return domain.Speech{
		PCM:        tone(FakeSampleRate, duration, 150*time.Millisecond),
		SampleRate: FakeSampleRate,
	}, nil
}

// tone 生成一段 440Hz 正弦波（时长 duration），结尾接 gap 时长的静音；s16le 单声道。
func tone(sampleRate int, duration, gap time.Duration) []byte {
	n := samples(sampleRate, duration)
	pcm := make([]byte, (n+samples(sampleRate, gap))*2) // 静音即 0 值
	for i := 0; i < n; i++ {
		v := math.MaxInt16 * 0.3 * math.Sin(2*math.Pi*440*float64(i)/float64(sampleRate))
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(int16(v)))
	}
	return pcm
}

// samples 把时长换算成给定采样率下的采样点数。
func samples(sampleRate int, d time.Duration) int {
	return int(d * time.Duration(sampleRate) / time.Second)
}

// 编译期断言：各实现满足领域端口。
var (
	_ domain.ASR = FakeASR{}
	_ domain.TTS = FakeTTS{}
	_ domain.TTS = (*SherpaTTS)(nil)
)
