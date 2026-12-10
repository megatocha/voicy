# Denoising Retry

Voicy can clean a recording and transcribe it again, but only when the first
transcription gives it a reason to. This document says when, with what, how
the winner is picked, and what was measured to justify each choice.

## Enabling

| `DENOISE_FILTER` | What runs | Cost |
|---|---|---|
| unset or `off` | nothing; the default | none |
| `dpdfnet` | Ceva's DPDFNet speech-enhancement network, run by Voicy in Go | ~0.3× real time on one core |
| `afftdn` | ffmpeg's FFT denoiser | negligible |

`dpdfnet` is the one that recovers speech. It is the `baseline` model from
[Ceva-IP/DPDFNet](https://huggingface.co/Ceva-IP/DPDFNet) (Apache-2.0): a
DeepFilterNet2-style streaming network of about 2.3 M parameters that takes
one 10 ms STFT frame and its recurrent state and returns the cleaned
spectrum. The image ships the ONNX file at
`/app/models/dpdfnet-baseline.onnx`, pinned to one Hugging Face revision and
checked by digest at build time; `DENOISE_MODEL` overrides the path. If the
filter is `dpdfnet` and the model does not load, Voicy refuses to start.

Voicy runs that file itself. `internal/dpdfnet` is a small ONNX interpreter
for exactly the operators the graph uses, plus the STFT framing of
fast-dpdfnet's reference runner, so the service stays one `CGO_ENABLED=0`
binary with no ONNX runtime and no Python. Its output matches onnxruntime's
to 4e-7 (125 dB) over 150 frames, on arm64 and amd64; the test runs in CI
against the same pinned model. On WS04's i5-10600 it cleans one second of
audio in 0.30 s on one core, so a one-minute voice message costs about 18 s
more, and only when the first run was distrusted.

`afftdn` removes steady noise (hiss, hum) and nothing else. It is there for
a deployment that wants the retry without the model's CPU cost.

## When the retry runs

After a successful transcription the result is *distrusted* when it is empty
or Deepgram's confidence is below `MinHintConfidence` (0.85), the same
threshold that sends a named-language run back with automatic detection.
Only then is the recording cleaned and transcribed a second time, with the
same options. It is not retried when:

- it is longer than ten minutes (`media.MaxDenoiseSeconds`);
- what is left of the person's daily allowance cannot cover a second run.

Both Deepgram runs count toward the allowance. A denoising failure or a
failed retry never fails the job: the first transcript is delivered.

## Which transcript is delivered

`deepgram.PickBetter` decides:

1. An empty cleaned transcript loses.
2. The cleaned transcript wins when it is more confident **and** keeps at
   least 80% of the original's words: a hair more confidence must not trade
   away the last minute of a long recording.
3. Otherwise the cleaned transcript can only win as *recovered speech*, when
   the original was empty or a fragment of at most two words. Then it needs
   at least three words and three times the original's, confidence of at
   least 0.4 (`MinRecoveredConfidence`), and at least 0.5 words per second
   of audio (`MinRecoveredWordsPerSecond`).
4. In every other case the original stands.

The floors in rule 3 exist because a denoiser fed a recording with no
recoverable speech produces something, and Deepgram transcribes it. On the
corpus below that came out as one word at 0.14–0.18, or five words of
"Polish" at 0.66 over 18 seconds of Ukrainian. Real recoveries came out at
0.45–0.61 confidence and 1.1–1.5 words per second. "Nothing recognised" is a
better answer than noise presented as a transcript.

While a denoiser is configured, transcripts are cached under a variant with
a per-denoiser suffix (`-dpd1` for dpdfnet, `-dn1` for afftdn), because a
retry can change what a distrusted recording transcribes to. Turning a
denoiser on, or switching it, misses the existing `file_id` cache once.

Metrics: `voicy_denoise_retries_total` counts retries,
`voicy_denoise_wins_total` the ones whose cleaned transcript was delivered.

## Why the transcript decides, not the audio

Measuring the noise first and denoising loud recordings up front was tried
and rejected as the sole gate. Estimating SNR as the spread between the 95th
and 10th percentile of 30 ms frame levels:

| Recording | Estimate | First transcript |
|---|---:|---|
| quiet-room voice messages (3 files) | 18–24 dB | conf 0.97–0.98 |
| voice message from a train | 10 dB | conf 0.93–0.95, cleaning changed nothing |
| street traffic + horns | 9 dB | 1 word |
| competing background voices | 35 dB | conf 0.37, 4 words |

Competing voices do not show in the estimate (the pauses are silent), and the
train looks noisy yet transcribes fine. The transcript itself catches all of
these and costs nothing when the first run is good.

## Measurements

All runs use the options Voicy sends (`nova-3`, smart format, paragraphs,
language detection). Deepgram returned identical results when the same file
was sent twice.

### Hard noise samples

Two 8.9 s samples from the fast-dpdfnet repository, encoded to Opus as a
Telegram voice message is, then cleaned exactly as the retry does. The
DPDFNet column is Voicy's Go implementation.

| Recording | Untouched | `afftdn` | DPDFNet | Delivered by the bot |
|---|---|---|---|---|
| competing background voices | 0.78, 4 words | 0.81, 4 words, same text | 0.61, 10 words | untouched: the cleaned run is less confident and the original is not a fragment |
| traffic + dual-tone horns | 0.75, 1 word ("Alo.") | 0.70, 4 words | 0.46, 11 words: "Halo, dulu ya. Ada berapa, Bu? Di sini ada lagi. Halo?" | DPDFNet |

For comparison on the same inputs: RNNoise through ffmpeg's `arnndn` (five
models) did no better than `afftdn` and, with one model, returned a confident
transcript in a language nobody spoke; DeepFilterNet3's `deep-filter` gave 4
and 1 words.

### Voice messages from a real phone

Measured by the feature's author on their own messages, before and after
cleaning:

| Recording | Untouched | `afftdn` | DPDFNet |
|---|---|---|---|
| 46 s, quiet room | 0.980, 65 words | 0.979, 67 words | not retried |
| 127 s, train, loud background | 0.934, 169 words | 0.942, 166 words | 0.943, 159 words |
| 21 s, quiet recording Deepgram heard nothing of | empty | 0.989, 34 words | 0.61, 32 words |

Only the last row is retried in production (the others are confident), and
both denoisers recover it.

### Speech with a known text

To measure word error rate rather than confidence: macOS text-to-speech
reading a Russian (21 s) and a Ukrainian (18 s) message, mixed with pink
noise at 0 dB, three overlapping talkers at +3 dB, and street noise (brown
noise, horns, distant talkers) at 0 and −5 dB, encoded to Opus. WER, lower is
better:

| Russian | Untouched | `afftdn` | DPDFNet |
|---|---:|---:|---:|
| pink noise | 0.30 | 1.00 (empty) | 1.00 |
| talkers | 0.34 | 0.30 | 0.47 |
| street | 0.09 | 0.09 | 0.06 |
| street, −5 dB | 0.23 | 1.00 (empty) | 0.28 |

Deepgram's confidence on every untouched Russian file was 0.997 or higher,
so none of them is retried, and the losses in this table never reach a
person. The two Ukrainian files Deepgram returned empty for are retried;
DPDFNet produced one empty result and five words of noise, and rule 3 keeps
"nothing recognised" for both.

What this corpus shows: on synthetic noise neither denoiser improves on
Deepgram when Deepgram is already sure, which is why the retry is gated on
the first transcript. It is synthetic speech in synthetic noise, one file per
condition; the hard samples above are the evidence that DPDFNet recovers
speech Deepgram could not hear.

## Limits

- The retry triggers on low confidence, so it cannot improve a recording
  Deepgram is confidently wrong about; the corpus above has several.
- Confidence is a proxy, not accuracy. Only the synthetic corpus has a
  reference text.
- Rule 2 keeps an original over a cleaned run that heard more but is less
  sure, as on the competing-voices sample. That is the conservative choice:
  length alone is not evidence, since artifacts can make Deepgram invent
  words.
- DPDFNet costs CPU: about 18 s per minute of distrusted audio on one WS04
  core, per concurrent job.
