"""测试辅助：用假的 sherpa_onnx 驱动 deploy/tts_server.py，验证 Go 客户端与 sidecar 的接口契约。

真实的 sherpa-onnx 要下载模型才能用，单测环境里不可用。这里在导入前把 sherpa_onnx
换成一个假模块：generate 返回 440Hz 正弦波（22050Hz，每个字 50ms，振幅 0.5）。
sidecar 的其余代码路径（HTTP 层、参数解析、WAV 编码）跑的都是真实代码。

用法：python fake_tts_server.py <deploy/tts_server.py 的路径> <端口>
就绪后输出一行 READY。
"""

import argparse
import importlib.util
import math
import sys
import types


class _Config:
    """ sherpa_onnx 里各种 *Config 的替身：只记录关键字参数。"""

    def __init__(self, **kwargs):
        self.kwargs = kwargs


class _OfflineTtsConfig(_Config):
    def validate(self):
        return True


class _OfflineTts:
    def __init__(self, config):
        self.config = config

    def generate(self, text, gen_config):
        rate = 22050
        count = int(rate * 0.05 * len(text))
        samples = [0.5 * math.sin(2 * math.pi * 440 * i / rate) for i in range(count)]
        return types.SimpleNamespace(samples=samples, sample_rate=rate)


def install_fake_sherpa_onnx(with_kitten=True):
    fake = types.ModuleType("sherpa_onnx")
    fake.OfflineTtsVitsModelConfig = _Config
    fake.OfflineTtsMatchaModelConfig = _Config
    fake.OfflineTtsKokoroModelConfig = _Config
    fake.OfflineTtsKittenModelConfig = _Config if with_kitten else None
    fake.OfflineTtsModelConfig = _Config
    fake.OfflineTtsConfig = _OfflineTtsConfig
    fake.OfflineTts = _OfflineTts
    fake.GenerationConfig = _Config
    fake.__version__ = "fake"
    sys.modules["sherpa_onnx"] = fake


def main():
    server_py, port = sys.argv[1], int(sys.argv[2])
    install_fake_sherpa_onnx()

    spec = importlib.util.spec_from_file_location("tts_server", server_py)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)

    # 走一遍真实的构造路径（build_tts / build_generation_config），确认脚本对库的调用方式没问题
    module.TTSHandler.tts = module.build_tts(argparse.Namespace(
        vits_model="", vits_lexicon="", vits_tokens="",
        matcha_acoustic_model="", matcha_vocoder="", matcha_lexicon="", matcha_tokens="",
        kokoro_model="", kokoro_voices="", kokoro_tokens="", kokoro_lexicon="",
        kitten_model="", kitten_voices="", kitten_tokens="", kitten_lexicon="",
        tts_rule_fsts="", sid=0, speed=1.0, provider="cpu", num_threads=2, max_num_sentences=1,
        host="127.0.0.1", port=port,
    ))
    module.TTSHandler.gen_config = module.build_generation_config(argparse.Namespace(sid=0, speed=1.0))

    server = module.ThreadingHTTPServer(("127.0.0.1", port), module.TTSHandler)
    print("READY", flush=True)
    server.serve_forever()


if __name__ == "__main__":
    main()
