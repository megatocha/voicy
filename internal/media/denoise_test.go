// SPDX-License-Identifier: Apache-2.0
package media

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

func TestSetDenoiseFilterAcceptsOnlyModelfreeFilters(t *testing.T) {
	e := NewExtractor(fakeFFmpeg(t, "exit 0\n"))
	for _, tc := range []struct {
		name string
		want string
	}{
		{"", ""},
		{"off", ""},
		{"afftdn", "afftdn"},
		{" ANLMDN ", "anlmdn"},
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
	// arnndn (RNNoise) needs an .rnnn model file. Voicy ships no weights, so
	// accepting the name would silently run a filter that always fails.
	for _, name := range []string{"arnndn", "rnnoise", "afftdn=nr=20"} {
		if err := e.SetDenoiseFilter(name); err == nil {
			t.Fatalf("SetDenoiseFilter(%q) must be rejected", name)
		}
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
