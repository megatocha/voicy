// SPDX-License-Identifier: Apache-2.0

package dpdfnet

import (
	"context"
	"encoding/binary"
	"math"
	"os"
	"testing"
)

// The parity fixtures were produced by onnxruntime running the upstream
// Ceva-IP/DPDFNet baseline.onnx frame by frame, with the same STFT framing
// as Enhance, on a synthetic 1.5 s voiced signal plus white noise.
//
// The model file itself is not in the repository. Point
// VOICY_DPDFNET_MODEL at baseline.onnx to run these tests.
func loadTestModel(t testing.TB) *Model {
	t.Helper()
	path := os.Getenv("VOICY_DPDFNET_MODEL")
	if path == "" {
		t.Skip("VOICY_DPDFNET_MODEL not set")
	}
	m, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func readS16(t testing.TB, path string) []float32 {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]float32, len(b)/2)
	for i := range out {
		out[i] = float32(int16(binary.LittleEndian.Uint16(b[2*i:]))) / 32768
	}
	return out
}

func readF32(t testing.TB, path string) []float32 {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]float32, len(b)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return out
}

func TestEnhanceMatchesOnnxRuntime(t *testing.T) {
	m := loadTestModel(t)
	in := readS16(t, "testdata/input.s16")
	want := readF32(t, "testdata/expected.f32")

	got, err := m.Enhance(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("output has %d samples, want %d", len(got), len(want))
	}
	var maxDiff, errPow, refPow float64
	for i := range got {
		d := math.Abs(float64(got[i] - want[i]))
		maxDiff = max(maxDiff, d)
		errPow += d * d
		refPow += float64(want[i]) * float64(want[i])
	}
	snr := 10 * math.Log10(refPow/max(errPow, 1e-30))
	t.Logf("max |diff| = %.3g, parity SNR = %.1f dB", maxDiff, snr)
	// One 16-bit LSB is 3e-5. Float32 summation order differs from
	// onnxruntime's kernels, and the recurrent state carries that across
	// 150 frames, so the bar is "inaudible", not bit-exact.
	if maxDiff > 1e-3 || snr < 60 {
		t.Fatalf("Go output diverges from onnxruntime: max diff %.3g, SNR %.1f dB", maxDiff, snr)
	}
}

func TestFirstFrameMatchesOnnxRuntime(t *testing.T) {
	m := loadTestModel(t)
	in := readS16(t, "testdata/input.s16")
	want := readF32(t, "testdata/frame0_spec_e.f32")

	var frame [nFFT]float64
	for i := hop; i < nFFT; i++ {
		frame[i] = float64(in[i-hop] * m.window[i])
	}
	spec := make([]float32, nBins*2)
	m.rfft(&frame, spec)
	vals := make([]*tensor, m.g.slots)
	state := &tensor{shape: []int{m.stateSize}, f: append([]float32(nil), m.initState...)}
	if err := m.g.run(vals, map[string]*tensor{"spec": {shape: []int{1, 1, nBins, 2}, f: spec}, "state_in": state}); err != nil {
		t.Fatal(err)
	}
	got := vals[m.g.outputs["spec_e"]].f
	var maxDiff float64
	for i := range want {
		maxDiff = max(maxDiff, math.Abs(float64(got[i]-want[i])))
	}
	if maxDiff > 1e-5 {
		t.Fatalf("frame 0 spec_e max diff %.3g", maxDiff)
	}
}

func TestEnhanceStopsOnCancel(t *testing.T) {
	m := loadTestModel(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Enhance(ctx, make([]float32, SampleRate)); err == nil {
		t.Fatal("a cancelled context must stop enhancement")
	}
}

func TestParseRejectsGarbage(t *testing.T) {
	if _, err := Parse([]byte("not a model")); err == nil {
		t.Fatal("garbage parsed as a model")
	}
}

func BenchmarkEnhanceOneSecond(b *testing.B) {
	m := loadTestModel(b)
	in := make([]float32, SampleRate)
	for i := range in {
		in[i] = float32(0.1 * math.Sin(float64(i)*0.05))
	}
	b.ResetTimer()
	for b.Loop() {
		if _, err := m.Enhance(context.Background(), in); err != nil {
			b.Fatal(err)
		}
	}
}
