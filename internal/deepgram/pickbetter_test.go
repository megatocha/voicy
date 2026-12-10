// SPDX-License-Identifier: Apache-2.0
package deepgram

import "testing"

// The denoising retry only runs on a distrusted first transcript, and these
// cases are the measured shapes that motivated the picker: a noisy recording
// Deepgram heard almost nothing of, and a clean-ish one it modestly misheard.
func TestPickBetter(t *testing.T) {
	for _, tc := range []struct {
		name       string
		orig, deno Result
		wantDeno   bool
	}{
		{
			name:     "empty original takes any denoised text",
			orig:     Result{Text: "", Confidence: 0, WordCount: 0},
			deno:     Result{Text: "recovered speech", Confidence: 0.61, WordCount: 32},
			wantDeno: true,
		},
		{
			name:     "empty denoised keeps the original",
			orig:     Result{Text: "something", Confidence: 0.8, WordCount: 30},
			deno:     Result{Text: "", Confidence: 0, WordCount: 0},
			wantDeno: false,
		},
		{
			name:     "more confident denoised wins",
			orig:     Result{Text: "mumbled words here", Confidence: 0.54, WordCount: 13},
			deno:     Result{Text: "clear words here now", Confidence: 0.61, WordCount: 32},
			wantDeno: true,
		},
		{
			// Measured on a traffic-noise sample: the noisy run returned one
			// confident word, the cleaned run a full sentence at lower
			// confidence. The sentence must win.
			name:     "one confident word does not beat a recovered sentence",
			orig:     Result{Text: "Alo.", Confidence: 0.74, WordCount: 1},
			deno:     Result{Text: "Halo, mohon dulu ya. Ada berapa, Bu?", Confidence: 0.58, WordCount: 12},
			wantDeno: true,
		},
		{
			name:     "longer but unsure denoised loses to a substantial original",
			orig:     Result{Text: "a substantial transcript of thirty words or so heard today", Confidence: 0.8, WordCount: 30},
			deno:     Result{Text: "guessed words from artifacts everywhere in this longer text", Confidence: 0.6, WordCount: 40},
			wantDeno: false,
		},
		{
			// The production shape the retry exists for: a long recording at
			// 0.75–0.81 confidence. A cleaned run a hair more confident that
			// lost most of the words must not replace it.
			name:     "marginally more confident but truncated denoised loses",
			orig:     Result{Text: "a long transcript", Confidence: 0.80, WordCount: 310},
			deno:     Result{Text: "only the first minute", Confidence: 0.801, WordCount: 120},
			wantDeno: false,
		},
		{
			name:     "more confident and keeps at least four fifths of the words wins",
			orig:     Result{Text: "a long transcript", Confidence: 0.80, WordCount: 310},
			deno:     Result{Text: "the same long transcript cleaned", Confidence: 0.81, WordCount: 260},
			wantDeno: true,
		},
		{
			// What denoising made of a recording with no recoverable speech:
			// a word of noise in another language. "Nothing recognised" is
			// the honest answer.
			name:     "empty original keeps against unsure noise",
			orig:     Result{Text: "", Confidence: 0, WordCount: 0},
			deno:     Result{Text: "Sim.", Confidence: 0.18, WordCount: 1},
			wantDeno: false,
		},
		{
			name:     "empty original keeps against a single confident word",
			orig:     Result{Text: "", Confidence: 0, WordCount: 0},
			deno:     Result{Text: "Ciao.", Confidence: 0.93, WordCount: 1},
			wantDeno: false,
		},
		{
			// DPDFNet on the traffic sample, through Opus: 11 coherent words
			// at 0.45 from a first run that heard one.
			name:     "recovered sentence at modest confidence beats a fragment",
			orig:     Result{Text: "Alo.", Confidence: 0.75, WordCount: 1},
			deno:     Result{Text: "Halo, dulu ya. Ada berapa, Bu? Di sini ada lagi. Halo?", Confidence: 0.45, WordCount: 11, Duration: 8.9},
			wantDeno: true,
		},
		{
			// DPDFNet on 18 s of speech under loud pink noise that Deepgram
			// could not hear at all: five words in the wrong language.
			name:     "sparse recovery over a long recording is noise",
			orig:     Result{Text: "", Duration: 17.8},
			deno:     Result{Text: "Nie wiem, co to jest.", Confidence: 0.66, WordCount: 5, Duration: 17.8},
			wantDeno: false,
		},
		{
			name:     "dense recovery over a long recording is speech",
			orig:     Result{Text: "", Duration: 21},
			deno:     Result{Text: "recovered speech", Confidence: 0.61, WordCount: 32, Duration: 21},
			wantDeno: true,
		},
		{
			name:     "recovery below the floor keeps the fragment",
			orig:     Result{Text: "Alo.", Confidence: 0.75, WordCount: 1},
			deno:     Result{Text: "many unsure words made of noise and horns", Confidence: 0.3, WordCount: 15},
			wantDeno: false,
		},
		{
			name:     "equal confidence keeps the original",
			orig:     Result{Text: "same words", Confidence: 0.7, WordCount: 10},
			deno:     Result{Text: "same words", Confidence: 0.7, WordCount: 10},
			wantDeno: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, denoWon := PickBetter(tc.orig, tc.deno)
			if denoWon != tc.wantDeno {
				t.Fatalf("denoised chosen = %v, want %v (got %q)", denoWon, tc.wantDeno, got.Text)
			}
			want := tc.orig
			if tc.wantDeno {
				want = tc.deno
			}
			if got.Text != want.Text {
				t.Fatalf("picked %q, want %q", got.Text, want.Text)
			}
		})
	}
}

func TestDistrustedMatchesTheLanguageFallbackThreshold(t *testing.T) {
	for _, tc := range []struct {
		res  Result
		want bool
	}{
		{Result{Text: "", Confidence: 0.99}, true},
		{Result{Text: "clear speech", Confidence: 0.95}, false},
		{Result{Text: "mumbled", Confidence: MinHintConfidence - 0.01}, true},
		{Result{Text: "borderline", Confidence: MinHintConfidence}, false},
	} {
		if got := Distrusted(tc.res); got != tc.want {
			t.Errorf("Distrusted(%+v) = %v, want %v", tc.res, got, tc.want)
		}
	}
}
