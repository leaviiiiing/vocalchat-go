package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/leaviiiiing/vocalchat-go/internal/domain"
)

// maxWAVBytes 单次响应的读取上限。一句话即便按 48kHz 算也只有几 MB，留足余量即可。
const maxWAVBytes = 16 << 20

// SherpaTTS sherpa-onnx TTS 服务（deploy/tts_server.py）的 HTTP 客户端。
//
// sherpa-onnx 只提供 C++ / Python 等语言的库，没有官方的服务端程序；为了不把
// onnxruntime 以 cgo 的方式链进本服务（那会丢掉纯 Go、免编译的部署优势），把它
// 放在独立进程里运行，这里只做 HTTP 调用：POST 一段文本，取回一段 WAV。
type SherpaTTS struct {
	baseURL string
	client  *http.Client
}

func NewSherpaTTS(baseURL string) *SherpaTTS {
	return &SherpaTTS{
		baseURL: strings.TrimRight(baseURL, "/"),
		client:  &http.Client{Timeout: 60 * time.Second},
	}
}

type ttsRequest struct {
	Text string `json:"text"`
}

// Synthesize 合成一句话。ctx 取消（用户打断）时请求随之中止。
func (t *SherpaTTS) Synthesize(ctx context.Context, text string) (domain.Speech, error) {
	raw, err := json.Marshal(ttsRequest{Text: text})
	if err != nil {
		return domain.Speech{}, fmt.Errorf("marshal tts request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.baseURL+"/tts", bytes.NewReader(raw))
	if err != nil {
		return domain.Speech{}, fmt.Errorf("build tts request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := t.client.Do(req)
	if err != nil {
		return domain.Speech{}, fmt.Errorf("TTS 服务请求失败（服务是否已启动？）: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return domain.Speech{}, fmt.Errorf("TTS 服务返回 %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	wav, err := io.ReadAll(io.LimitReader(resp.Body, maxWAVBytes))
	if err != nil {
		return domain.Speech{}, fmt.Errorf("读取 TTS 响应: %w", err)
	}
	return parseWAV(wav)
}

// parseWAV 解析 RIFF/WAVE 数据，取出 16bit 单声道 PCM 与采样率。
//
// 不假设固定的 44 字节头，而是逐个遍历 chunk：fmt 里的采样率是我们需要的
// （不同 TTS 模型各不相同），data 是音频本体；其余 chunk（LIST 等）跳过。
func parseWAV(b []byte) (domain.Speech, error) {
	if len(b) < 12 || string(b[:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return domain.Speech{}, errors.New("不是有效的 WAV 数据（缺少 RIFF/WAVE 头）")
	}

	var (
		speech  domain.Speech
		haveFmt bool
	)
	for pos := 12; pos+8 <= len(b); {
		id := string(b[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(b[pos+4:]))
		body := b[pos+8:]
		if size > len(body) {
			size = len(body) // 数据被截断：能取多少取多少
		}

		switch id {
		case "fmt ":
			if size < 16 {
				return domain.Speech{}, errors.New("WAV 的 fmt 块不完整")
			}
			format := binary.LittleEndian.Uint16(body[0:2])
			channels := binary.LittleEndian.Uint16(body[2:4])
			bitsPerSample := binary.LittleEndian.Uint16(body[14:16])
			if format != 1 {
				return domain.Speech{}, fmt.Errorf("不支持的 WAV 格式 %d（只支持 PCM）", format)
			}
			if channels != 1 {
				return domain.Speech{}, fmt.Errorf("不支持的声道数 %d（只支持单声道）", channels)
			}
			if bitsPerSample != 16 {
				return domain.Speech{}, fmt.Errorf("不支持的采样位深 %d（只支持 16bit）", bitsPerSample)
			}
			speech.SampleRate = int(binary.LittleEndian.Uint32(body[4:8]))
			haveFmt = true
		case "data":
			speech.PCM = append([]byte(nil), body[:size]...)
		}

		pos += 8 + size + size%2 // chunk 之间按 2 字节对齐
	}
	if !haveFmt {
		return domain.Speech{}, errors.New("WAV 数据缺少 fmt 块")
	}
	if len(speech.PCM) == 0 {
		return domain.Speech{}, errors.New("WAV 数据缺少音频（data 块为空）")
	}
	return speech, nil
}
