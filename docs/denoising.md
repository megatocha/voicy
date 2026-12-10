# Denoising Retry

Voicy can clean a recording with an external speech-enhancement program and
transcribe it again — but only when the first transcription gives it a reason
to. This document says when, how the winner is picked, and what was measured
to justify both.

## Enabling

Set `DENOISE_PATH` to an executable that the process can run as
`<binary> <input-audio> <output.wav>`. The input is the audio Voicy already
prepared for Deepgram (any format ffmpeg understands); the output must be a
WAV file. Unset — the default — disables the retry entirely, and the binary
is deliberately not shipped in Voicy's image: the Go service stays free of
an ONNX runtime and its model weights, and the operator chooses the denoiser
the way they choose ffmpeg's replacement.

The program is the operator's choice and is not shipped here: any executable
honouring the contract works, for example a small wrapper around
[fast-dpdfnet](https://github.com/suyash-singh101/fast-dpdfnet) (the optimized
Ceva DPDFNet checkpoints, Apache-2.0) installed on the host. The measurements
below were taken with exactly such a wrapper during development; it is not
part of this change, because a Go port would mean an ONNX runtime (CGO) and
model weights in the image — the two things this design exists to avoid.

## When the retry runs

After a successful transcription, the result is *distrusted* when it is empty
or Deepgram's confidence is below `MinHintConfidence` (0.85) — the same
threshold that already sends a named-language run back with automatic
detection. Only then is the recording cleaned and transcribed a second time,
with the same options. Both runs count toward the billed daily allowance.

A denoiser failure, or a failed retry, never fails the job: the first
transcript is delivered.

The winner is decided by `deepgram.PickBetter`:

- an empty side always loses;
- the denoised transcript wins when it is more confident;
- it also wins when the original caught only a fragment (≤2 words) and the
  cleaned run recovered at least three times as many — one confident word
  must not beat recovered speech;
- otherwise the original stands: a longer but less confident cleaned
  transcript can be Deepgram inventing words over denoising artifacts, and
  length alone is not evidence.

While a denoiser is configured, transcripts are cached under a variant with
the `-dn1` suffix, because a retry can change what a distrusted recording
transcribes to — the same reason a named language forks the cache.

Metrics: `voicy_denoise_retries_total` counts retries,
`voicy_denoise_wins_total` the subset delivered.

## Why not decide from the audio before transcribing?

The obvious alternative — measure the noise floor in pauses and denoise
loud recordings up front — was measured and rejected as the *sole* gate.
Estimating SNR as (95th-percentile frame level − 10th-percentile frame level)
over 30 ms frames:

| Recording | Estimate | First transcript |
|---|---:|---|
| quiet-room voice messages (3 files) | 18–24 dB | conf 0.97–0.98 |
| voice message from a train | 10 dB | conf 0.93–0.95, denoising changed nothing |
| street traffic + horns (fast-dpdfnet sample) | 9 dB | 1 word |
| competing background voices (fast-dpdfnet sample) | 35 dB | conf 0.37, 4 words |

Constant noise shows up in the estimate, but competing voices do not — the
pauses are silent while the *speech* frames contain two speakers. And the
train recording looks noisy by energy yet transcribes fine. The outcome of
the transcription itself (empty, or confidence under the calibrated 0.85)
catches all of these and costs nothing when the first run is good, which is
the overwhelmingly common case.

## Measured behaviour

Same Deepgram options Voicy sends everywhere (`nova-3`, smart format,
paragraphs, language detection). "Before" is the recording untouched,
"after" is decoded to 16 kHz mono, cleaned with the fast-dpdfnet t1 FP32
checkpoint, and transcribed again. Confidence is Deepgram's average word
confidence; there is no reference transcript for the author's own messages,
so these are divergence and confidence figures, not word-error rates.

Author's voice messages:

| Recording | Before | After | Verdict |
|---|---|---|---|
| 46 s, quiet room | 0.980, 65 words | 0.963, 64 words | no benefit |
| 127 s, train, loud background | 0.934, 169 words | 0.943, 159 words | no benefit; both fine |
| 17 s, quiet room | 0.972, 36 words | 0.978, 36 words | no benefit |
| 21 s, quiet room | 0.974, 48 words | 0.959, 43 words | denoised worse: words changed, tail lost |
| 21 s, quiet recording | empty, 0 words | 0.61, 32 words | recovered (simple re-encode alone: 0.54, 13 words) |

Deliberately hard samples from the fast-dpdfnet repository (8.9 s each,
16 kHz WAV):

| Recording | Before | After |
|---|---|---|
| competing background voices | 0.37, 4 words | 0.51, 10 words, full sentences |
| heavy traffic + dual-tone horns | 1 word ("Alo.") | 12 words, full sentences |

On the traffic sample, the development prototype (the fast-dpdfnet t1
checkpoint run frame by frame) reproduces the recovery: 12 words of coherent
transcript from a recording whose untouched form Deepgram answered with a
single word.

Clean recordings pay nothing and gain nothing — the retry does not run on
them. The denoiser itself measured a real-time factor of 0.10–0.13 (one
thread, frame-by-frame t1 runner) on the author's files: a one-minute
recording cleans in a few seconds, and only distrusted ones are cleaned at
all.

## Limits

- The retry triggers on low confidence, so it cannot improve a recording
  Deepgram is confidently wrong about. The train sample above is the nearby
  case: noisy, confidently transcribed, and neither helped nor harmed.
- Confidence is a proxy, not accuracy. With a reference transcript the
  honest metric is word error rate; these measurements use confidence and
  word recovery because the samples carried no transcripts.
- A denoiser removes competing voices as well as noise. For a voice message
  that is one person speaking, that is the point; for a recording of two
  people it may remove the quieter one. The retry only runs when the first
  transcription already failed to make sense of the recording.
