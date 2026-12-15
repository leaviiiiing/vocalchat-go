package media

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// pythonCandidates 按优先级排列的 Python 3 启动方式（Windows 上通常是 python 或 py -3）。
var pythonCandidates = []struct {
	exe  string
	args []string
}{
	{"python", nil},
	{"python3", nil},
	{"py", []string{"-3"}},
}

// findPython 找一个可用的 Python 3 解释器。
func findPython() (exe string, args []string, ok bool) {
	for _, c := range pythonCandidates {
		out, err := exec.Command(c.exe, append(c.args, "--version")...).CombinedOutput()
		if err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "Python 3") {
			return c.exe, c.args, true
		}
	}
	return "", nil, false
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("分配临时端口失败: %v", err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// startSidecar 用假的 sherpa_onnx 驱动 deploy/tts_server.py，等它就绪后返回地址。
// 找不到 Python 3 时返回 ok=false。
func startSidecar(t *testing.T) (addr string, ok bool) {
	t.Helper()
	exe, args, found := findPython()
	if !found {
		return "", false
	}

	script, err := filepath.Abs(filepath.Join("..", "..", "..", "deploy", "tts_server.py"))
	if err != nil {
		t.Fatalf("定位 sidecar 脚本失败: %v", err)
	}
	port := freePort(t)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	// -I 隔离模式，不加载用户的 site-packages；-B 不写字节码缓存，免得在 deploy/ 下留下 __pycache__
	cmd := exec.CommandContext(ctx, exe, append(args, "-I", "-B", "testdata/fake_tts_server.py", script, strconv.Itoa(port))...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatalf("获取 sidecar 输出管道失败: %v", err)
	}
	cmd.Stderr = os.Stderr // 脚本出错时能看到 Python 的 traceback
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("启动 sidecar 失败: %v", err)
	}
	t.Cleanup(func() {
		cancel()       // 先终止进程
		_ = cmd.Wait() // 再回收，顺序不能反
	})

	ready := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if sc.Text() == "READY" {
				ready <- nil
				return
			}
		}
		ready <- fmt.Errorf("sidecar 提前退出: %v", sc.Err())
	}()
	select {
	case err := <-ready:
		if err != nil {
			t.Fatalf("sidecar 没能启动: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("等待 sidecar 就绪超时")
	}
	return "http://127.0.0.1:" + strconv.Itoa(port), true
}

// TestSherpaTTSAgainstSidecar 验证 Go 客户端与 deploy/tts_server.py 的接口契约。
//
// 两端是分别实现的，只有真正跑一次对得上，才能确认请求体、WAV 编码、错误约定都没问题。
// 假模型返回 440Hz 正弦波（22050Hz，每个字 50ms，振幅 0.5），波形可以逐点核对。
// 需要本机有 Python 3，没有则跳过。
func TestSherpaTTSAgainstSidecar(t *testing.T) {
	addr, ok := startSidecar(t)
	if !ok {
		t.Skip("未找到 Python 3，跳过与 sidecar 的契约测试")
	}

	// 存活检查
	resp, err := http.Get(addr + "/health")
	if err != nil {
		t.Fatalf("/health 请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/health 状态码 = %d", resp.StatusCode)
	}

	// 正常合成："你好" 两个字 → 2 × 50ms = 2205 个采样点
	speech, err := NewSherpaTTS(addr).Synthesize(context.Background(), "你好")
	if err != nil {
		t.Fatalf("合成失败: %v", err)
	}
	const (
		rate          = 22050
		wantSamples   = 2205
		wantAmplitude = 0.5
	)
	if speech.SampleRate != rate {
		t.Fatalf("SampleRate = %d, want %d", speech.SampleRate, rate)
	}
	if got := len(speech.PCM) / 2; got != wantSamples {
		t.Fatalf("采样点数 = %d, want %d", got, wantSamples)
	}

	// 波形逐点核对：字节序、量化方式、帧长任何一处对不上都会在这里暴露
	var peak int16
	for i := 0; i < 200; i++ {
		got := int16(binary.LittleEndian.Uint16(speech.PCM[i*2:]))
		want := int(wantAmplitude * math.Sin(2*math.Pi*440*float64(i)/rate) * 32767)
		if diff := int(got) - want; diff > 1 || diff < -1 {
			t.Fatalf("第 %d 个采样点 = %d, want %d", i, got, want)
		}
	}
	for i := 0; i < wantSamples; i++ {
		if v := int16(binary.LittleEndian.Uint16(speech.PCM[i*2:])); v > peak {
			peak = v
		}
	}
	if got, want := float64(peak), wantAmplitude*32767; got < want-4 || got > want+1 {
		t.Errorf("振幅峰值 = %d, want ≈ %.0f", peak, want)
	}

	// 错误约定：空文本 → 400 + JSON error，且错误信息要透传到 Go 这边
	_, err = NewSherpaTTS(addr).Synthesize(context.Background(), "   ")
	if err == nil || !strings.Contains(err.Error(), "400") || !strings.Contains(err.Error(), "text is empty") {
		t.Fatalf("空文本的 err = %v, want 400 且带服务端错误信息", err)
	}
}

// TestSidecarRejectsNonJSON 验证 sidecar 对格式错误的请求体返回 400，而不是挂住或 500。
func TestSidecarRejectsNonJSON(t *testing.T) {
	addr, ok := startSidecar(t)
	if !ok {
		t.Skip("未找到 Python 3，跳过与 sidecar 的契约测试")
	}
	resp, err := http.Post(addr+"/tts", "application/json", bytes.NewReader([]byte("this is not json")))
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("非 JSON 请求体的状态码 = %d, want 400", resp.StatusCode)
	}
}
