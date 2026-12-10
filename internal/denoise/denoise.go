// SPDX-License-Identifier: Apache-2.0

// Package denoise runs an optional external speech-enhancement program over a
// recording whose first transcription came back empty or unsure.
//
// Voicy deliberately knows nothing about the model inside: like ffmpeg
// extraction, enhancement is an external binary with a two-argument file
// contract, `<binary> <input> <output>`, and the output is a WAV file the
// caller sends to Deepgram. That keeps the single Go binary free of an ONNX
// runtime and its weights, lets an operator pick any denoiser (a
// fast-dpdfnet wrapper, an ffmpeg filter script, anything else), and means a
// missing or failing denoiser degrades to the untouched recording instead of
// failing the job. See deploy/denoise/denoise.py for a worked example built
// on fast-dpdfnet, and docs/denoising.md for when a retry is worth it.
package denoise

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ContentType is what Deepgram is told the denoiser produced: the contract
// above requires WAV output.
const ContentType = "audio/wav"

// VariantSuffix forks the transcript cache while a denoiser is configured:
// the same file_id transcribed with and without a denoising retry are two
// different transcripts, and the cache key must say so, exactly as it does
// for a named STT language.
const VariantSuffix = "-dn1"

// Runner is a configured denoiser program. A nil Runner is usable: Available
// reports false and the caller transcribes the recording untouched.
type Runner struct {
	binary string
}

// NewRunner returns a runner, or nil when no binary is configured or present.
func NewRunner(binary string) *Runner {
	if binary == "" {
		return nil
	}
	if _, err := exec.LookPath(binary); err != nil {
		return nil
	}
	return &Runner{binary: binary}
}

// Available reports whether a denoiser program is configured and present.
func (r *Runner) Available() bool { return r != nil && r.binary != "" }

// Enhance runs the denoiser on src and returns the path of the cleaned WAV it
// wrote next to the source. The caller owns that file and removes it.
func (r *Runner) Enhance(ctx context.Context, src string) (string, error) {
	if !r.Available() {
		return "", fmt.Errorf("no denoiser available")
	}
	dst := strings.TrimSuffix(src, filepath.Ext(src)) + ".denoised.wav"
	cmd := exec.CommandContext(ctx, r.binary, src, dst)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		_ = os.Remove(dst)
		detail := strings.TrimSpace(stderr.String())
		if len(detail) > 200 {
			detail = detail[:200]
		}
		if detail == "" {
			return "", fmt.Errorf("denoiser failed: %w", err)
		}
		return "", fmt.Errorf("denoiser failed: %s", strings.Join(strings.Fields(detail), " "))
	}
	info, err := os.Stat(dst)
	if err != nil || info.Size() == 0 {
		_ = os.Remove(dst)
		return "", fmt.Errorf("denoiser produced no audio")
	}
	return dst, nil
}
