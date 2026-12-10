#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Example DENOISE_PATH program: fast-dpdfnet speech enhancement.

Contract (the same one internal/denoise assumes): invoked as
``denoise.py <input-audio> <output.wav>``; the input may be any audio file
ffmpeg can decode; the output must be a 16 kHz mono WAV.

Requirements on the host that runs it (deliberately not in Voicy's image):

- python3 with ``numpy`` and ``onnxruntime`` (``pip install numpy onnxruntime``)
- ``ffmpeg`` in PATH (Voicy's image already ships it)
- the model, generated once and kept outside git, e.g.::

      pip install fast-dpdfnet onnx
      fast-dpdfnet optimize --mode t1 \
          --model dpdfnet_baseline.onnx --output-dir /opt/voicy-denoise
      DENOISE_MODEL=/opt/voicy-denoise/dpdfnet_baseline_t1_fp32.onnx

The denoising itself is a frame-by-frame run of that optimized ONNX model,
following fast-dpdfnet's own reference runner: DPDFNet consumes a 10 ms
frame plus its recurrent state and emits the cleaned spectrum. Measured on
the test corpus in docs/denoising.md this runs at roughly 0.1x real time on
one CPU thread, so a one-minute recording cleans in a few seconds.

Attribution: the model weights and architecture are Ceva-IP's DPDFNet
(Apache-2.0); the optimized checkpoint is produced by fast-dpdfnet
(Apache-2.0), whose t1 FP32 output is numerically the upstream model
(verified: max difference 1 LSB on 16-bit samples).
"""

import os
import subprocess
import sys
import tempfile
import wave
from pathlib import Path

import numpy as np
import onnxruntime as ort

MODEL = os.environ.get("DENOISE_MODEL", "/opt/voicy-denoise/dpdfnet_baseline_t1_fp32.onnx")


def vorbis_window(n: int) -> np.ndarray:
    # The Vorbis analysis/synthesis window DPDFNet's STFT uses (same
    # construction as fast-dpdfnet's dsp.make_vorbis_window).
    idx = np.arange(n, dtype=np.float32)
    return np.sin(0.5 * np.pi * (np.sin(np.pi * (idx + 0.5) / float(n)) ** 2)).astype(np.float32)


def decode16k(src: str, dst: str) -> None:
    subprocess.run(
        [
            "ffmpeg", "-nostdin", "-loglevel", "error", "-y",
            "-i", src, "-vn", "-ac", "1", "-ar", "16000",
            "-f", "wav", "-c:a", "pcm_s16le", dst,
        ],
        check=True,
    )


def read_wav(path: str) -> np.ndarray:
    with wave.open(path, "rb") as w:
        raw = w.readframes(w.getnframes())
    return np.frombuffer(raw, dtype=np.int16).astype(np.float32) / 32768.0


def write_wav(path: str, audio: np.ndarray) -> None:
    pcm = np.clip(audio * 32768.0, -32768, 32767).astype(np.int16)
    with wave.open(path, "wb") as w:
        w.setnchannels(1)
        w.setsampwidth(2)
        w.setframerate(16000)
        w.writeframes(pcm.tobytes())


def enhance(pcm: np.ndarray, model_path: str) -> np.ndarray:
    opts = ort.SessionOptions()
    opts.intra_op_num_threads = 1
    opts.inter_op_num_threads = 1
    opts.graph_optimization_level = ort.GraphOptimizationLevel.ORT_ENABLE_ALL
    sess = ort.InferenceSession(model_path, opts, providers=["CPUExecutionProvider"])
    meta = sess.get_modelmeta().custom_metadata_map
    state_size = int(meta["state_size"])
    erb_init = np.array([float(x) for x in meta["erb_norm_init"].split(",")], dtype=np.float32)
    spec_init = np.array([float(x) for x in meta["spec_norm_init"].split(",")], dtype=np.float32)

    win = vorbis_window(320)
    n_frames = len(pcm) // 160
    padded = np.pad(pcm[: n_frames * 160], (160, 0), mode="constant")
    state = np.zeros((state_size,), dtype=np.float32)
    state[: len(erb_init)] = erb_init
    state[len(erb_init): len(erb_init) + len(spec_init)] = spec_init
    ola = np.zeros(((n_frames + 1) * 160,), dtype=np.float32)
    for idx in range(n_frames):
        frame = padded[idx * 160: idx * 160 + 320] * win
        spec = np.fft.rfft(frame, n=320)
        spec_in = np.stack(
            [spec.real.astype(np.float32), spec.imag.astype(np.float32)], axis=-1
        )[None, None, :, :]
        spec_e, state = sess.run(None, {"spec": spec_in, "state_in": state})
        cleaned = spec_e[0, 0, :, 0] + 1j * spec_e[0, 0, :, 1]
        ola[idx * 160: idx * 160 + 320] += np.fft.irfft(cleaned, n=320).astype(np.float32) * win
    return ola[: n_frames * 160]


def main(argv: list[str]) -> int:
    if len(argv) != 3:
        print("usage: denoise.py <input-audio> <output.wav>", file=sys.stderr)
        return 2
    src, dst = argv[1], argv[2]
    with tempfile.TemporaryDirectory(prefix="voicy-denoise-") as td:
        decoded = str(Path(td) / "in16k.wav")
        decode16k(src, decoded)
        clean = enhance(read_wav(decoded), MODEL)
    write_wav(dst, clean)
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
