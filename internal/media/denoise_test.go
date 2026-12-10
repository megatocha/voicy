// SPDX-License-Identifier: Apache-2.0
package media

import (
	"context"
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/asterfield-dev/voicy/internal/dpdfnet"
)

// fakeFFmpeg writes an executable stand-in for ffmpeg. The body runs after
// $src and $dst are bound from the argument list (-i <src> ... <dst>), which
// is the shape Denoise invokes ffmpeg with.
func fakeFFmpeg(t *testing.T, body string) string {
	t.Helper()
	parse := `
src=""
prev=""
for a in "$@"; do
  if [ "$prev" = "-i" ]; then src="$a"; fi
  prev="$a"
done
dst="$prev"
`
	path := filepath.Join(t.TempDir(), "fake-ffmpeg")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+parse+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSetDenoiseFilterAcceptsKnownFilters(t *testing.T) {
	e := NewExtractor(fakeFFmpeg(t, "exit 0\n"))
	for _, tc := range []struct {
		name string
		want string
	}{
		{"", ""},
		{"off", ""},
		{"afftdn", "afftdn"},
		{" AFFTDN ", "afftdn"},
	} {
		if err := e.SetDenoiseFilter(tc.name); err != nil {
			t.Fatalf("SetDenoiseFilter(%q): %v", tc.name, err)
		}
		if got := e.DenoiseFilter(); got != tc.want {
			t.Fatalf("SetDenoiseFilter(%q): filter = %q, want %q", tc.name, got, tc.want)
		}
		if enabled := e.DenoiseEnabled(); enabled != (tc.want != "") {
			t.Fatalf("SetDenoiseFilter(%q): enabled = %v, want %v", tc.name, enabled, tc.want != "")
		}
	}
	if err := e.SetDenoiseFilter("off"); err != nil {
		t.Fatal(err)
	}
	if got := e.DenoiseVariantSuffix(); got != "" {
		t.Fatalf("variant suffix with denoising off = %q", got)
	}
	// arnndn (RNNoise) needs an .rnnn model file Voicy does not ship, anlmdn
	// cut speech, and dpdfnet without its model would fail every retry.
	for _, name := range []string{"arnndn", "anlmdn", "rnnoise", "afftdn=nr=20", "dpdfnet"} {
		if err := e.SetDenoiseFilter(name); err == nil {
			t.Fatalf("SetDenoiseFilter(%q) must be rejected", name)
		}
	}
	if err := e.SetDenoiseFilter("afftdn"); err != nil {
		t.Fatal(err)
	}
	if got := e.DenoiseVariantSuffix(); got != "-dn1" {
		t.Fatalf("afftdn variant suffix = %q, want -dn1", got)
	}
	var absent *Extractor
	if err := absent.SetDenoiseFilter("afftdn"); err != nil {
		t.Fatalf("a nil extractor must accept and stay inert, got %v", err)
	}
	if absent.DenoiseEnabled() {
		t.Fatal("a nil extractor must never claim denoising")
	}
}

func TestDenoiseRunsFFmpegWithTheConfiguredFilter(t *testing.T) {
	src := filepath.Join(t.TempDir(), "voice.ogg")
	if err := os.WriteFile(src, []byte("noisy"), 0o600); err != nil {
		t.Fatal(err)
	}
	e := NewExtractor(fakeFFmpeg(t, "cp \"$src\" \"$dst\"\nprintf 'clean' >> \"$dst\"\n"))
	if err := e.SetDenoiseFilter("afftdn"); err != nil {
		t.Fatal(err)
	}
	dst, err := e.Denoise(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(dst, ".denoised.wav") {
		t.Fatalf("cleaned file = %q, want a .denoised.wav next to the source", dst)
	}
	body, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "noisyclean" {
		t.Fatalf("denoiser output = %q", body)
	}
}

func TestDenoiseFailureLeavesNoOutputBehind(t *testing.T) {
	src := filepath.Join(t.TempDir(), "voice.ogg")
	if err := os.WriteFile(src, []byte("noisy"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The output path Denoise would write, next to the source it was given.
	wantDst := strings.TrimSuffix(src, filepath.Ext(src)) + ".denoised.wav"
	for name, body := range map[string]string{
		"exits non-zero": "printf partial > \"$dst\"\necho broken-filter >&2\nexit 1\n",
		"writes nothing": "exit 0\n",
	} {
		t.Run(name, func(t *testing.T) {
			e := NewExtractor(fakeFFmpeg(t, body))
			if err := e.SetDenoiseFilter("afftdn"); err != nil {
				t.Fatal(err)
			}
			if _, err := e.Denoise(context.Background(), src); err == nil {
				t.Fatalf("expected an error, got a cleaned file")
			}
			if _, err := os.Stat(wantDst); !os.IsNotExist(err) {
				t.Fatalf("output survived a failed denoise at %s: %v", wantDst, err)
			}
		})
	}
}

func TestDenoiseDisabledIsAnError(t *testing.T) {
	src := filepath.Join(t.TempDir(), "voice.ogg")
	if err := os.WriteFile(src, []byte("noisy"), 0o600); err != nil {
		t.Fatal(err)
	}
	e := NewExtractor(fakeFFmpeg(t, "exit 0\n"))
	if _, err := e.Denoise(context.Background(), src); err == nil {
		t.Fatal("denoising with no filter configured must fail, so the caller falls back")
	}
}

// The whole dpdfnet path with the real ffmpeg and model: decode a recording,
// clean it in Go, write a WAV Deepgram can take. Skipped unless both exist.
func TestDenoiseWithDPDFNet(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	path := os.Getenv("VOICY_DPDFNET_MODEL")
	if path == "" {
		t.Skip("VOICY_DPDFNET_MODEL not set")
	}
	model, err := dpdfnet.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "voice.wav")
	tone := make([]float32, dpdfnet.SampleRate)
	for i := range tone {
		tone[i] = float32(0.3*math.Sin(2*math.Pi*220*float64(i)/dpdfnet.SampleRate)) + float32(0.05*math.Sin(float64(i*i)))
	}
	if err := writeWAV(src, tone, dpdfnet.SampleRate); err != nil {
		t.Fatal(err)
	}
	e := NewExtractor(ffmpeg)
	if err := e.SetDenoiser("dpdfnet", model); err != nil {
		t.Fatal(err)
	}
	if got := e.DenoiseVariantSuffix(); got != "-dpd1" {
		t.Fatalf("dpdfnet variant suffix = %q, want -dpd1", got)
	}
	dst, err := e.Denoise(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(dst)
	b, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(b[:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		t.Fatal("output is not a WAV file")
	}
	if rate := binary.LittleEndian.Uint32(b[24:]); rate != dpdfnet.SampleRate {
		t.Fatalf("output rate %d", rate)
	}
	if n := (len(b) - 44) / 2; n != dpdfnet.SampleRate {
		t.Fatalf("output has %d samples, want %d", n, dpdfnet.SampleRate)
	}
}

func TestWriteWAVClipsOutOfRangeSamples(t *testing.T) {
	path := filepath.Join(t.TempDir(), "clip.wav")
	if err := writeWAV(path, []float32{2, -2, 0.5}, 16000); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := []int16{
		int16(binary.LittleEndian.Uint16(b[44:])),
		int16(binary.LittleEndian.Uint16(b[46:])),
		int16(binary.LittleEndian.Uint16(b[48:])),
	}
	if got[0] != 32767 || got[1] != -32768 || got[2] != 16384 {
		t.Fatalf("samples = %v", got)
	}
}
