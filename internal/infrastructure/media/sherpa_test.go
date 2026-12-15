package media

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// ---- WAV 构造（与 Python wave 模块写出的布局一致）----

func riffChunk(id string, body []byte) []byte {
	buf := make([]byte, 8+len(body))
	copy(buf, id)
	binary.LittleEndian.PutUint32(buf[4:], uint32(len(body)))
	copy(buf[8:], body)
	return buf
}

func fmtChunk(sampleRate, channels, format, bits int) []byte {
	body := make([]byte, 16)
	binary.LittleEndian.PutUint16(body[0:2], uint16(format)) // 1 = PCM
	binary.LittleEndian.PutUint16(body[2:4], uint16(channels))
	binary.LittleEndian.PutUint32(body[4:8], uint32(sampleRate))
	binary.LittleEndian.PutUint32(body[8:12], uint32(sampleRate*channels*bits/8))
	binary.LittleEndian.PutUint16(body[12:14], uint16(channels*bits/8))
	binary.LittleEndian.PutUint16(body[14:16], uint16(bits))
	return riffChunk("fmt ", body)
}

// buildWAV 拼出一个 WAV 文件：12 字节 RIFF 头（RIFF + 长度 + WAVE）+ 依次排列的各个块。
func buildWAV(chunks ...[]byte) []byte {
	var body []byte
	for _, c := range chunks {
		body = append(body, c...)
	}
	out := make([]byte, 12+len(body))
	copy(out, "RIFF")
	binary.LittleEndian.PutUint32(out[4:], uint32(4+len(body)))
	copy(out[8:], "WAVE")
	copy(out[12:], body)
	return out
}

// dropTail 砍掉末尾 n 字节，用来构造被截断的响应。
func dropTail(b []byte, n int) []byte {
	return b[:len(b)-n]
}

var testPCM = []byte{0x01, 0x02, 0x03, 0x04, 0xf0, 0x7f, 0x00, 0x80}

func TestParseWAV(t *testing.T) {
	tests := []struct {
		name    string
		wav     []byte
		wantPCM []byte
		wantHz  int
		wantErr string
	}{
		{
			name:    "标准布局",
			wav:     buildWAV(fmtChunk(22050, 1, 1, 16), riffChunk("data", testPCM)),
			wantPCM: testPCM,
			wantHz:  22050,
		},
		{
			name:    "中间夹着 LIST 等非音频块",
			wav:     buildWAV(fmtChunk(44100, 1, 1, 16), riffChunk("LIST", []byte("INFOxxxx")), riffChunk("data", testPCM)),
			wantPCM: testPCM,
			wantHz:  44100,
		},
		{
			name:    "奇数长度的块后面有 1 字节填充",
			wav:     buildWAV(riffChunk("junk", []byte("abc")), []byte{0}, fmtChunk(16000, 1, 1, 16), riffChunk("data", testPCM)),
			wantPCM: testPCM,
			wantHz:  16000,
		},
		{
			name:    "data 块排在 fmt 之前",
			wav:     buildWAV(riffChunk("data", testPCM), fmtChunk(48000, 1, 1, 16)),
			wantPCM: testPCM,
			wantHz:  48000,
		},
		{
			name:    "data 块声明的长度超过实际数据时能取多少取多少",
			wav:     dropTail(buildWAV(fmtChunk(16000, 1, 1, 16), riffChunk("data", testPCM)), 4),
			wantPCM: testPCM[:4],
			wantHz:  16000,
		},
		{name: "缺少 RIFF/WAVE 头", wav: []byte("RIFxxxxxWAVExxxxxxxx"), wantErr: "RIFF/WAVE"},
		{name: "不是 PCM（浮点采样）", wav: buildWAV(fmtChunk(16000, 1, 3, 32), riffChunk("data", testPCM)), wantErr: "只支持 PCM"},
		{name: "双声道", wav: buildWAV(fmtChunk(16000, 2, 1, 16), riffChunk("data", testPCM)), wantErr: "只支持单声道"},
		{name: "8bit 采样", wav: buildWAV(fmtChunk(16000, 1, 1, 8), riffChunk("data", testPCM)), wantErr: "只支持 16bit"},
		{name: "缺少 fmt 块", wav: buildWAV(riffChunk("data", testPCM)), wantErr: "缺少 fmt"},
		{name: "data 块为空", wav: buildWAV(fmtChunk(16000, 1, 1, 16), riffChunk("data", nil)), wantErr: "data 块为空"},
		{name: "根本没有块", wav: buildWAV(), wantErr: "缺少 fmt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseWAV(tt.wav)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want 含 %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if string(got.PCM) != string(tt.wantPCM) {
				t.Errorf("PCM = %x, want %x", got.PCM, tt.wantPCM)
			}
			if got.SampleRate != tt.wantHz {
				t.Errorf("SampleRate = %d, want %d", got.SampleRate, tt.wantHz)
			}
		})
	}
}

// TestSherpaTTSSynthesize 验证与 TTS 服务的 HTTP 往返：POST JSON，取回 WAV 并解析。
func TestSherpaTTSSynthesize(t *testing.T) {
	var gotPath, gotMethod, gotContentType string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod, gotContentType = r.URL.Path, r.Method, r.Header.Get("Content-Type")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(buildWAV(fmtChunk(22050, 1, 1, 16), riffChunk("data", testPCM)))
	}))
	t.Cleanup(srv.Close)

	speech, err := NewSherpaTTS(srv.URL+"/").Synthesize(context.Background(), "你好，世界。")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/tts" {
		t.Errorf("请求 = %s %s, want POST /tts", gotMethod, gotPath)
	}
	if gotContentType != "application/json" {
		t.Errorf("Content-Type = %q", gotContentType)
	}
	if gotBody["text"] != "你好，世界。" {
		t.Errorf("请求体 text = %v", gotBody["text"])
	}
	if string(speech.PCM) != string(testPCM) || speech.SampleRate != 22050 {
		t.Errorf("speech = %x @ %dHz", speech.PCM, speech.SampleRate)
	}
}

func TestSherpaTTSServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "model not loaded", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	_, err := NewSherpaTTS(srv.URL).Synthesize(context.Background(), "你好")
	if err == nil || !strings.Contains(err.Error(), "500") || !strings.Contains(err.Error(), "model not loaded") {
		t.Fatalf("err = %v, want 带状态码与服务端错误正文", err)
	}
}

func TestSherpaTTSServiceDown(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := srv.URL
	srv.Close() // 立刻关掉，模拟 TTS 服务没启动

	_, err := NewSherpaTTS(addr).Synthesize(context.Background(), "你好")
	if err == nil || !strings.Contains(err.Error(), "服务是否已启动") {
		t.Fatalf("err = %v, want 提示检查 TTS 服务", err)
	}
}

// TestSherpaTTSCanceled 验证合成进行到一半用户打断时，请求随 ctx 取消而中止，
// 不会一直等到服务端响应。
func TestSherpaTTSCanceled(t *testing.T) {
	var (
		started = make(chan struct{})
		release = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done(): // 客户端取消后断开
		case <-release: // 测试结束，放行以免 Close 一直等这个请求
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) }) // 后注册的先执行：先放行，再关服务

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		<-started // 请求已到达服务端
		cancel()  // 此时才取消：模拟合成进行到一半用户打断
	}()

	begin := time.Now()
	_, err := NewSherpaTTS(srv.URL).Synthesize(ctx, "你好")
	if err == nil {
		t.Fatal("ctx 取消后应返回错误")
	}
	if elapsed := time.Since(begin); elapsed > 5*time.Second {
		t.Fatalf("取消后耗时 %v 才返回，没有随 ctx 中止", elapsed)
	}
}
