// SPDX-License-Identifier: Apache-2.0
package denoise

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewRunnerRequiresAPresentBinary(t *testing.T) {
	if NewRunner("") != nil {
		t.Fatal("no binary configured must mean no runner")
	}
	if NewRunner(filepath.Join(t.TempDir(), "nope")) != nil {
		t.Fatal("a missing binary must mean no runner, so startup can warn once")
	}
	var absent *Runner
	if absent.Available() {
		t.Fatal("a nil runner must never claim work")
	}
}

// script writes an executable shell denoiser with the given body, standing in
// for whatever program DENOISE_PATH names in production.
func script(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-denoiser")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestEnhanceRunsTheBinaryOnTheFile(t *testing.T) {
	src := filepath.Join(t.TempDir(), "voice.ogg")
	if err := os.WriteFile(src, []byte("noisy"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := NewRunner(script(t, "cp \"$1\" \"$2\"\nprintf 'clean' >> \"$2\"\n"))
	if !r.Available() {
		t.Fatal("runner over an existing script must be available")
	}
	dst, err := r.Enhance(context.Background(), src)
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

func TestEnhanceFailureLeavesNoOutputBehind(t *testing.T) {
	src := filepath.Join(t.TempDir(), "voice.ogg")
	if err := os.WriteFile(src, []byte("noisy"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"exits non-zero": "printf partial > \"$2\"\necho broken-model >&2\nexit 1\n",
		"writes nothing": "exit 0\n",
	} {
		t.Run(name, func(t *testing.T) {
			r := NewRunner(script(t, body))
			dst, err := r.Enhance(context.Background(), src)
			if err == nil {
				t.Fatalf("expected an error, got cleaned file %q", dst)
			}
			if _, statErr := os.Stat(filepath.Join(t.TempDir(), "voice.denoised.wav")); !os.IsNotExist(statErr) {
				t.Fatalf("partial output survived a failed enhancement: %v", statErr)
			}
		})
	}
}
