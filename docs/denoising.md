# Denoising Retry

Voicy can clean a recording with an ffmpeg denoising filter and transcribe
it again — but only when the first transcription gives it a reason to. This
document says when, how the winner is picked, and what was measured to
justify both.

## Enabling

Set `DENOISE_FILTER` to `afftdn` or `anlmdn`; unset or `off` (the default)
disables the retry. The filter runs with the ffmpeg Voicy already ships in
its image, next to audio extraction (`media.Extractor.Denoise`), so turning
the feature on is a configuration change that works everywhere Voicy runs:
no extra binary, no Python, no CGO, and the build stays `CGO_ENABLED=0`.
Both filters are model-free; `arnndn` (RNNoise) is deliberately not offered
because it needs an `.rnnn` model file shipped in the image.

Measured on the corpus below, `afftdn` preserves speech where `anlmdn`
cuts segments out (see the table notes), so `afftdn` is the one to try
first; `anlmdn` remains available for noise shapes it handles better.

## When the retry runs

After a successful transcription, the result is *distrusted* when it is empty
or Deepgram's confidence is below `MinHintConfidence` (0.85) — the same
threshold that already sends a named-language run back with automatic
detection. Only then is the recording cleaned and transcribed a second time,
with the same options. Both runs count toward the billed daily allowance,
and the retry is skipped entirely when what remains of the allowance after
the first run cannot cover a second one.

A denoising failure, or a failed retry, never fails the job: the first
transcript is delivered.

The winner is decided by `deepgram.PickBetter`:

- an empty side always loses;
- the denoised transcript wins when it is more confident **and keeps at
  least ~80% of the original's word count** — a hair more confidence must
  not be allowed to trade away the last minute of a long recording;
- it also wins when the original caught only a fragment (≤2 words) and the
  cleaned run recovered at least three times as many — one confident word
  must not beat recovered speech;
- otherwise the original stands: a longer but less confident cleaned
  transcript can be Deepgram inventing words over denoising artifacts, and
  length alone is not evidence.

While a filter is configured, transcripts are cached under a variant with
the `-dn1` suffix, because a retry can change what a distrusted recording
transcribes to — the same reason a named language forks the cache. Turning
the filter on therefore misses the existing `file_id` cache once.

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
"after" is decoded to 16 kHz mono, cleaned with ffmpeg's `afftdn` filter at
its defaults, and transcribed again — exactly the run the retry performs.
Confidence is Deepgram's average word confidence; there is no reference
transcript for the author's own messages, so these are divergence and
confidence figures, not word-error rates. Every file below is reproducible
from the corpus named in the table without the development prototype this
feature was first explored with (an ONNX DPDFNet wrapper, since dropped:
it cannot run in the production image, and its numbers do not transfer to
ffmpeg filters).

Author's voice messages:

| Recording | Before | After (`afftdn`) | Verdict |
|---|---|---|---|
| 46 s, quiet room | 0.980, 65 words | 0.979, 67 words | no benefit |
| 127 s, train, loud background | 0.934, 169 words | 0.942, 166 words | no benefit; both fine, words preserved |
| 17 s, quiet room | 0.972, 36 words | 0.969, 37 words | no benefit |
| 21 s, quiet room | 0.974, 48 words | 0.951, 48 words | words preserved, confidence slightly lower |
| 21 s, quiet recording | empty, 0 words | 0.989, 34 words | recovered (simple re-encode alone: 0.54, 13 words) |

Deliberately hard samples from the fast-dpdfnet repository (8.9 s each,
16 kHz WAV):

| Recording | Before | After (`afftdn`) |
|---|---|---|
| competing background voices | 0.37, 4 words | 0.60, 4 words ("Halo? Kon boleh? Halo?") — partial only |
| heavy traffic + dual-tone horns | 1 word ("Alo.") | 15 words at 0.45, but a wrong-language transcript — not intelligible |

`anlmdn` on the same corpus truncates speech (17 s quiet-room file: 11 words
at 0.71; the quiet recording above: 13 words at 0.54), which is why the docs
steer to `afftdn` first and why `PickBetter` refuses a more-confident
transcript that lost a fifth of the words.

Clean recordings pay nothing and gain nothing — the retry does not run on
them (all four confident rows above stay on the first transcript). `afftdn`
is a spectral filter over stationary noise: it cleans the constant-noise
cases (train rumble, the quiet recording's hiss) and does not remove
competing voices or horns, as the last two rows show. Only distrusted
recordings are cleaned at all, and a one-minute recording costs one extra
ffmpeg pass over audio already on disk.

## Limits

- The retry triggers on low confidence, so it cannot improve a recording
  Deepgram is confidently wrong about. The train sample above is the nearby
  case: noisy, confidently transcribed, and neither helped nor harmed.
- Confidence is a proxy, not accuracy. With a reference transcript the
  honest metric is word error rate; these measurements use confidence and
  word recovery because the samples carried no transcripts.
- `afftdn` suppresses stationary noise; it does not separate competing
  voices (see the competing-voices row above). Such a recording may stay
  distrusted after cleaning, in which case the original is delivered.
- When the remaining daily allowance cannot cover a second transcription,
  the retry is skipped and the distrusted transcript stands.
