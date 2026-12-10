// SPDX-License-Identifier: Apache-2.0
package bot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/asterfield-dev/voicy/internal/deepgram"
	"github.com/asterfield-dev/voicy/internal/denoise"
)

// seqSTT answers successive Transcribe calls from a script, so a test can
// stage "first run distrusted, denoised run clear" without a Deepgram server.
type seqSTT struct {
	results []deepgram.Result
	calls   int
	paths   []string
	ctypes  []string
}

func (s *seqSTT) Transcribe(_ context.Context, path, ctype string, _ deepgram.Options) (deepgram.Result, error) {
	s.paths = append(s.paths, path)
	s.ctypes = append(s.ctypes, ctype)
	res := s.results[s.calls]
	s.calls++
	return res, nil
}

type denoiseFixture struct {
	bot    *Bot
	tg     *fakeTG
	store  *fakeStore
	stt    *seqSTT
	tmp    string
	marker string
}

func newDenoiseFixture(t *testing.T, results []deepgram.Result, scriptBody string) *denoiseFixture {
	t.Helper()
	tmp := t.TempDir()
	marker := filepath.Join(tmp, "denoiser-ran")
	script := filepath.Join(tmp, "fake-denoiser")
	if scriptBody == "" {
		scriptBody = "printf ran > " + marker + "\ncp \"$1\" \"$2\"\n"
	}
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"+scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}
	f := &denoiseFixture{
		tg:     &fakeTG{},
		store:  &fakeStore{},
		stt:    &seqSTT{results: results},
		tmp:    tmp,
		marker: marker,
	}
	f.bot = New(f.store, f.tg, f.stt, logger())
	f.bot.SetMediaTools(nil, tmp, 0)
	f.bot.SetDenoiser(denoise.NewRunner(script))
	return f
}

func (f *denoiseFixture) handle(t *testing.T, updateID int64) {
	t.Helper()
	if err := f.bot.Handle(context.Background(), dmVoice(t, updateID, "F1", "")); err != nil {
		t.Fatal(err)
	}
}

func (f *denoiseFixture) denoiserRan() bool {
	_, err := os.Stat(f.marker)
	return err == nil
}

func (f *denoiseFixture) completedText() string {
	if len(f.store.completed) == 0 {
		return "<no completed job>"
	}
	return f.store.completed[len(f.store.completed)-1].Text
}

// An empty first transcript is the strongest signal there is: on a measured
// voice message Deepgram returned nothing for the original file and a full
// transcript for the cleaned one.
func TestDenoiseRetryRecoversAnEmptyTranscript(t *testing.T) {
	f := newDenoiseFixture(t, []deepgram.Result{
		{Text: "", Confidence: 0, Duration: 21, WordCount: 0},
		{Text: "recovered after cleaning", Confidence: 0.61, Duration: 21, WordCount: 32},
	}, "")
	f.handle(t, 300)

	if f.stt.calls != 2 {
		t.Fatalf("Deepgram calls = %d, want the original plus the retry", f.stt.calls)
	}
	if !strings.HasSuffix(f.stt.paths[1], ".denoised.wav") || f.stt.ctypes[1] != denoise.ContentType {
		t.Fatalf("retry ran on %q (%q), want the cleaned WAV", f.stt.paths[1], f.stt.ctypes[1])
	}
	if got := f.completedText(); got != "recovered after cleaning" {
		t.Fatalf("delivered transcript = %q", got)
	}
	if len(f.store.savedVar) != 1 || !strings.HasSuffix(f.store.savedVar[0], denoise.VariantSuffix) {
		t.Fatalf("saved cache variant = %v, want the denoising suffix", f.store.savedVar)
	}
	// Both runs were billed to Deepgram, so the daily allowance must see both.
	if billed := f.store.completed[0].Billed; billed != 42 {
		t.Fatalf("billed seconds = %v, want 21+21", billed)
	}
	left, _ := os.ReadDir(f.tmp)
	for _, e := range left {
		if strings.HasSuffix(e.Name(), ".denoised.wav") || strings.HasSuffix(e.Name(), ".ogg") {
			t.Fatalf("audio temp file survived the job: %s", e.Name())
		}
	}
}

// A confident first transcript must never pay for the retry: clean recordings
// are the overwhelming majority, and denoising one can only add artifacts.
func TestDenoiseRetrySkippedWhenFirstTranscriptIsConfident(t *testing.T) {
	f := newDenoiseFixture(t, []deepgram.Result{
		{Text: "clear speech", Confidence: 0.95, Duration: 10, WordCount: 2},
	}, "")
	f.handle(t, 301)

	if f.stt.calls != 1 {
		t.Fatalf("Deepgram calls = %d, want 1", f.stt.calls)
	}
	if f.denoiserRan() {
		t.Fatal("denoiser ran on a confident transcript")
	}
	if got := f.completedText(); got != "clear speech" {
		t.Fatalf("delivered transcript = %q", got)
	}
}

// The picker measured on a traffic-noise sample: one confident word from the
// noisy run must not beat a dozen words recovered from the cleaned audio.
func TestDenoiseRetrySparseOriginalLosesToRecoveredSentence(t *testing.T) {
	f := newDenoiseFixture(t, []deepgram.Result{
		{Text: "Alo.", Confidence: 0.74, Duration: 9, WordCount: 1},
		{Text: "Halo, mohon dulu ya. Ada berapa, Bu?", Confidence: 0.58, Duration: 9, WordCount: 12},
	}, "")
	f.handle(t, 302)

	if got := f.completedText(); got != "Halo, mohon dulu ya. Ada berapa, Bu?" {
		t.Fatalf("delivered transcript = %q", got)
	}
}

// A failing denoiser is a bump in the road, not a job failure: the original
// transcript was already paid for and is what the person gets.
func TestDenoiseFailureKeepsTheOriginalTranscript(t *testing.T) {
	f := newDenoiseFixture(t, []deepgram.Result{
		{Text: "mumbled original words", Confidence: 0.5, Duration: 10, WordCount: 13},
	}, "echo broken >&2\nexit 1\n")
	f.handle(t, 303)

	if f.stt.calls != 1 {
		t.Fatalf("Deepgram calls = %d, want 1 (no retry after a failed clean)", f.stt.calls)
	}
	if got := f.completedText(); got != "mumbled original words" {
		t.Fatalf("delivered transcript = %q", got)
	}
}

// Without a configured denoiser the job behaves exactly as it did before the
// retry existed, empty result included, and the cache variant is unchanged.
func TestNoDenoiserNoRetry(t *testing.T) {
	tmp := t.TempDir()
	store := &fakeStore{}
	stt := &seqSTT{results: []deepgram.Result{{Text: "", Confidence: 0, Duration: 10}}}
	b := New(store, &fakeTG{}, stt, logger())
	b.SetMediaTools(nil, tmp, 0)

	if err := b.Handle(context.Background(), dmVoice(t, 304, "F1", "")); err != nil {
		t.Fatal(err)
	}
	if stt.calls != 1 {
		t.Fatalf("Deepgram calls = %d, want 1", stt.calls)
	}
	if store.jobs[304] != "empty" {
		t.Fatalf("job status = %q, want empty", store.jobs[304])
	}
}
