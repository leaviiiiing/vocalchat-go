package media

import (
	"context"
	"encoding/binary"
	"strings"
	"testing"
	"time"
)

func TestFakeTTSSynthesize(t *testing.T) {
	tts := FakeTTS{}

	// 时长 = 蜂鸣（随字数变化，限制在 300ms~1500ms）+ 150ms 句尾静音
	tests := []struct {
		text string
		beep time.Duration
	}{
		{"好。", 300 * time.Millisecond},                      // 短文本取下限
		{"这是十个字的文本内容呀。", 12 * 120 * time.Millisecond},       // 中等文本按字数线性
		{strings.Repeat("长", 100), 1500 * time.Millisecond}, // 长文本取上限
	}
	for _, tt := range tests {
		speech, err := tts.Synthesize(context.Background(), tt.text)
		if err != nil {
			t.Fatalf("text=%q unexpected error: %v", tt.text, err)
		}
		if speech.SampleRate != FakeSampleRate {
			t.Errorf("text=%q SampleRate = %d, want %d", tt.text, speech.SampleRate, FakeSampleRate)
		}
		wantBytes := samples(FakeSampleRate, tt.beep+150*time.Millisecond) * 2
		if len(speech.PCM) != wantBytes {
			t.Errorf("text=%q PCM 字节数 = %d, want %d", tt.text, len(speech.PCM), wantBytes)
		}
	}
}

func TestFakeTTSHasSoundThenSilence(t *testing.T) {
	speech, err := FakeTTS{}.Synthesize(context.Background(), "一句话")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	pcm := speech.PCM
	n := len(pcm) / 2
	if n == 0 {
		t.Fatal("没有生成任何采样点")
	}

	// 开头一小段里必须真的有声音
	var peak int16
	for i := 0; i < samples(FakeSampleRate, 100*time.Millisecond); i++ {
		v := int16(binary.LittleEndian.Uint16(pcm[i*2:]))
		if v > peak {
			peak = v
		}
	}
	if peak == 0 {
		t.Error("开头 100ms 全是静音，蜂鸣音没有生成")
	}

	// 结尾的句尾静音必须全为 0
	for i := n - samples(FakeSampleRate, 150*time.Millisecond); i < n; i++ {
		if v := binary.LittleEndian.Uint16(pcm[i*2:]); v != 0 {
			t.Fatalf("句尾静音区第 %d 个采样点非零: %d", i, int16(v))
		}
	}
}

func TestNewTTS(t *testing.T) {
	tests := []struct {
		provider    string
		addr        string
		wantFake    bool   // 期望装配出 FakeTTS
		wantBaseURL string // 期望装配出 SherpaTTS 且地址为此
		wantErr     string
	}{
		{provider: "", addr: "", wantFake: true},
		{provider: "fake", addr: "", wantFake: true},
		{provider: "sherpa", addr: "http://127.0.0.1:6006/", wantBaseURL: "http://127.0.0.1:6006"},
		{provider: "sherpa", addr: "", wantErr: "TTS_SHERPA_ADDR"},
		{provider: "tencent", addr: "", wantErr: "未知的 TTS_PROVIDER"},
	}
	for _, tt := range tests {
		got, err := NewTTS(tt.provider, tt.addr)
		if tt.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("NewTTS(%q, %q) err = %v, want 含 %q", tt.provider, tt.addr, err, tt.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("NewTTS(%q, %q) unexpected error: %v", tt.provider, tt.addr, err)
			continue
		}
		if tt.wantFake {
			if _, ok := got.(FakeTTS); !ok {
				t.Errorf("NewTTS(%q, %q) = %T, want FakeTTS", tt.provider, tt.addr, got)
			}
			continue
		}
		if s, ok := got.(*SherpaTTS); !ok || s.baseURL != tt.wantBaseURL {
			t.Errorf("NewTTS(%q, %q) = %#v, want SherpaTTS 地址 %q", tt.provider, tt.addr, got, tt.wantBaseURL)
		}
	}
}
