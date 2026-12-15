#!/usr/bin/env python3
"""本地 TTS 服务：把 sherpa-onnx 的语音合成包成 HTTP 接口，供 vocalchat-go 调用。

为什么要多这一个进程：sherpa-onnx 只提供 C++ / Python 等语言的库，没有官方的服务端程序；
而把 onnxruntime 以 cgo 的方式链进 Go 服务会丢掉"纯 Go、免编译"的部署优势。所以让它
单独跑在这里，Go 那边只做 HTTP 调用。

接口（与 internal/infrastructure/media/sherpa.go 对应）：
    GET  /health          存活检查
    POST /tts             {"text": "要合成的文本"}  ->  audio/wav（16bit 单声道）

依赖（预编译 wheel，无需编译器；Windows / Linux / macOS 均有）：
    pip install sherpa-onnx sherpa-onnx-bin
    # 国内网络装不上时：
    pip install --verbose sherpa_onnx_bin sherpa_onnx_core sherpa_onnx --no-index -f https://k2-fsa.github.io/sherpa/onnx/cpu-cn.html

用法示例（vits-melo-tts-zh_en，中英混合）：
    python deploy/tts_server.py --port 6006 \\
        --vits-model ./vits-melo-tts-zh_en/model.onnx \\
        --vits-lexicon ./vits-melo-tts-zh_en/lexicon.txt \\
        --vits-tokens ./vits-melo-tts-zh_en/tokens.txt \\
        --tts-rule-fsts ./vits-melo-tts-zh_en/date.fst,./vits-melo-tts-zh_en/number.fst

模型与参数的对应关系见 README「本地 TTS」。参数名与官方示例
python-api-examples/offline-tts.py 保持一致。
"""

import argparse
import array
import io
import json
import sys
import threading
import wave
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import sherpa_onnx


def get_args():
    parser = argparse.ArgumentParser(
        formatter_class=argparse.ArgumentDefaultsHelpFormatter,
        description="sherpa-onnx TTS HTTP 服务",
    )
    add_vits_args(parser)
    add_matcha_args(parser)
    add_kokoro_args(parser)
    add_kitten_args(parser)
    parser.add_argument("--tts-rule-fsts", type=str, default="", help="逗号分隔的 rule.fst 路径")
    parser.add_argument("--sid", type=int, default=0, help="说话人 ID，仅多说话人模型有效")
    parser.add_argument("--speed", type=float, default=1.0, help="语速，越大越快")
    parser.add_argument(
        "--provider", type=str, default="cpu", choices=("cpu", "cuda"),
        help="cuda 需要安装支持 CUDA 的 sherpa-onnx，见官方安装文档",
    )
    parser.add_argument("--num-threads", type=int, default=2, help="神经网络计算的线程数")
    parser.add_argument("--max-num-sentences", type=int, default=1, help="单批合成的最大句数")
    parser.add_argument("--host", type=str, default="127.0.0.1", help="监听地址")
    parser.add_argument("--port", type=int, default=6006, help="监听端口")
    return parser.parse_args()


def add_vits_args(parser):
    parser.add_argument("--vits-model", type=str, default="", help="Path to vits model.onnx")
    parser.add_argument("--vits-lexicon", type=str, default="", help="Path to lexicon.txt")
    parser.add_argument("--vits-tokens", type=str, default="", help="Path to tokens.txt")


def add_matcha_args(parser):
    parser.add_argument("--matcha-acoustic-model", type=str, default="", help="Path to model.onnx for matcha")
    parser.add_argument("--matcha-vocoder", type=str, default="", help="Path to vocoder for matcha")
    parser.add_argument("--matcha-lexicon", type=str, default="", help="Path to lexicon.txt")
    parser.add_argument("--matcha-tokens", type=str, default="", help="Path to tokens.txt")


def add_kokoro_args(parser):
    parser.add_argument("--kokoro-model", type=str, default="", help="Path to model.onnx for kokoro")
    parser.add_argument("--kokoro-voices", type=str, default="", help="Path to voices.bin for kokoro")
    parser.add_argument("--kokoro-tokens", type=str, default="", help="Path to tokens.txt for kokoro")
    parser.add_argument("--kokoro-lexicon", type=str, default="", help="Needed only by multilingual kokoro")


def add_kitten_args(parser):
    parser.add_argument("--kitten-model", type=str, default="", help="Path to model.onnx for kitten")
    parser.add_argument("--kitten-voices", type=str, default="", help="Path to voices.bin for kitten")
    parser.add_argument("--kitten-tokens", type=str, default="", help="Path to tokens.txt")
    parser.add_argument("--kitten-lexicon", type=str, default="", help="Path to lexicon.txt")


def build_tts(args):
    """按命令行参数构造合成器。字段名与官方示例 offline-tts.py 一致。"""
    model_kwargs = dict(
        vits=sherpa_onnx.OfflineTtsVitsModelConfig(
            model=args.vits_model, lexicon=args.vits_lexicon, tokens=args.vits_tokens,
        ),
        matcha=sherpa_onnx.OfflineTtsMatchaModelConfig(
            acoustic_model=args.matcha_acoustic_model, vocoder=args.matcha_vocoder,
            lexicon=args.matcha_lexicon, tokens=args.matcha_tokens,
        ),
        kokoro=sherpa_onnx.OfflineTtsKokoroModelConfig(
            model=args.kokoro_model, voices=args.kokoro_voices,
            tokens=args.kokoro_tokens, lexicon=args.kokoro_lexicon,
        ),
        provider=args.provider,
        debug=False,
        num_threads=args.num_threads,
    )
    # kitten 是较新的模型类型，旧版 sherpa-onnx 没有对应的配置类
    kitten_cls = getattr(sherpa_onnx, "OfflineTtsKittenModelConfig", None)
    if kitten_cls is not None:
        model_kwargs["kitten"] = kitten_cls(
            model=args.kitten_model, voices=args.kitten_voices,
            tokens=args.kitten_tokens, lexicon=args.kitten_lexicon,
        )

    config = sherpa_onnx.OfflineTtsConfig(
        model=sherpa_onnx.OfflineTtsModelConfig(**model_kwargs),
        rule_fsts=args.tts_rule_fsts,
        max_num_sentences=args.max_num_sentences,
    )
    if not config.validate():
        raise SystemExit("TTS 配置无效，请检查模型路径与参数（见 --help）")
    return sherpa_onnx.OfflineTts(config)


def build_generation_config(args):
    gen = sherpa_onnx.GenerationConfig()
    gen.sid = args.sid
    gen.speed = args.speed
    gen.silence_scale = 0.2
    return gen


def encode_wav(samples, sample_rate):
    """把浮点采样编码成 16bit 小端单声道 WAV。只用标准库，不引入额外依赖。"""
    pcm = array.array("h", (int(max(-1.0, min(1.0, s)) * 32767) for s in samples))
    if sys.byteorder == "big":
        pcm.byteswap()  # WAV 规定小端
    buf = io.BytesIO()
    with wave.open(buf, "wb") as wav:
        wav.setnchannels(1)
        wav.setsampwidth(2)
        wav.setframerate(sample_rate)
        wav.writeframes(pcm.tobytes())
    return buf.getvalue()


class TTSHandler(BaseHTTPRequestHandler):
    """合成逻辑放在类属性上，便于在不动 HTTP 层的前提下替换实现（测试时注入假的合成器）。"""

    tts = None
    gen_config = None
    tts_lock = threading.Lock()  # 合成是计算密集操作：串行执行，避免并发请求互相拖慢
    protocol_version = "HTTP/1.1"  # 配合 Content-Length，让调用方复用连接

    def do_GET(self):
        if self.path == "/health":
            self._send(200, b'{"status":"ok"}')
        else:
            self._send(404, b'{"error":"not found"}')

    def do_POST(self):
        if self.path != "/tts":
            self._send(404, b'{"error":"not found"}')
            return
        try:
            length = int(self.headers.get("Content-Length", 0))
            text = str(json.loads(self.rfile.read(length) or b"{}").get("text", "")).strip()
        except (ValueError, AttributeError):
            self._send(400, b'{"error":"body must be JSON: {\\"text\\":\\"...\\"}"}')
            return
        if not text:
            self._send(400, b'{"error":"text is empty"}')
            return

        try:
            with TTSHandler.tts_lock:
                audio = TTSHandler.tts.generate(text, TTSHandler.gen_config)
        except Exception as e:  # 合成失败要如实告诉调用方，而不是让连接挂住
            self._send(500, json.dumps({"error": str(e)}, ensure_ascii=False).encode("utf-8"))
            return
        if len(audio.samples) == 0:
            self._send(500, b'{"error":"no audio generated"}')
            return
        self._send(200, encode_wav(audio.samples, audio.sample_rate), content_type="audio/wav")

    def _send(self, status, body, content_type="application/json"):
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


def main():
    args = get_args()
    TTSHandler.tts = build_tts(args)
    TTSHandler.gen_config = build_generation_config(args)

    server = ThreadingHTTPServer((args.host, args.port), TTSHandler)
    print(f"TTS 服务已启动：http://{args.host}:{args.port}（provider={args.provider}）")
    print(f'自检：curl http://{args.host}:{args.port}/tts -d \'{{"text":"你好"}}\' -o hello.wav')
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        server.server_close()


if __name__ == "__main__":
    main()
