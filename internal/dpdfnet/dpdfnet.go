// SPDX-License-Identifier: Apache-2.0

// Package dpdfnet runs Ceva's DPDFNet speech-enhancement model in pure Go.
//
// The model is the upstream ONNX export (Ceva-IP/DPDFNet, "baseline",
// Apache-2.0): a streaming network that takes one 10 ms STFT frame plus its
// recurrent state and returns the cleaned spectrum. This package carries a
// small ONNX interpreter for exactly the operators that graph uses, so the
// service needs neither CGO nor an ONNX runtime, and the STFT framing around
// it reproduces fast-dpdfnet's reference runner.
package dpdfnet

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
)

// SampleRate is the only rate the baseline model accepts.
const SampleRate = 16000

const (
	nFFT  = 320
	hop   = 160
	nBins = nFFT/2 + 1
)

// Model is a loaded DPDFNet graph. It is immutable and safe for concurrent
// use: every Enhance call carries its own recurrent state.
type Model struct {
	g         *graph
	stateSize int
	initState []float32
	window    [nFFT]float32
	cos, sin  [nBins][nFFT]float64
}

// Load reads an ONNX DPDFNet model from path.
func Load(path string) (*Model, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

// Parse builds a model from the bytes of its ONNX file.
func Parse(b []byte) (*Model, error) {
	m, err := parseModel(b)
	if err != nil {
		return nil, err
	}
	if m.opset < 13 {
		return nil, fmt.Errorf("dpdfnet: opset %d is older than the 13 this interpreter implements", m.opset)
	}
	md := m.metadata
	for key, want := range map[string]string{
		"sample_rate": strconv.Itoa(SampleRate), "n_fft": strconv.Itoa(nFFT),
		"hop_length": strconv.Itoa(hop), "window_type": "vorbis",
	} {
		if md[key] != want {
			return nil, fmt.Errorf("dpdfnet: metadata %s = %q, want %q", key, md[key], want)
		}
	}
	size, err := strconv.Atoi(md["state_size"])
	if err != nil || size <= 0 {
		return nil, fmt.Errorf("dpdfnet: bad state_size %q", md["state_size"])
	}
	erb, err := floatList(md["erb_norm_init"])
	if err != nil {
		return nil, fmt.Errorf("dpdfnet: erb_norm_init: %w", err)
	}
	spec, err := floatList(md["spec_norm_init"])
	if err != nil {
		return nil, fmt.Errorf("dpdfnet: spec_norm_init: %w", err)
	}
	if len(erb)+len(spec) > size {
		return nil, errors.New("dpdfnet: normaliser state larger than state_size")
	}
	g, err := compile(m)
	if err != nil {
		return nil, fmt.Errorf("dpdfnet: %w", err)
	}
	for _, name := range []string{"spec", "state_in"} {
		if _, ok := g.inputs[name]; !ok {
			return nil, fmt.Errorf("dpdfnet: graph has no input %q", name)
		}
	}
	for _, name := range []string{"spec_e", "state_out"} {
		if _, ok := g.outputs[name]; !ok {
			return nil, fmt.Errorf("dpdfnet: graph has no output %q", name)
		}
	}
	mod := &Model{g: g, stateSize: size, initState: make([]float32, size)}
	copy(mod.initState, erb)
	copy(mod.initState[len(erb):], spec)
	for i := range mod.window {
		s := math.Sin(math.Pi * (float64(i) + 0.5) / nFFT)
		mod.window[i] = float32(math.Sin(0.5 * math.Pi * s * s))
	}
	for k := 0; k < nBins; k++ {
		for t := 0; t < nFFT; t++ {
			a := 2 * math.Pi * float64(k*t%nFFT) / nFFT
			mod.cos[k][t], mod.sin[k][t] = math.Cos(a), math.Sin(a)
		}
	}
	return mod, nil
}

func floatList(s string) ([]float32, error) {
	parts := strings.Split(s, ",")
	out := make([]float32, len(parts))
	for k, p := range parts {
		v, err := strconv.ParseFloat(strings.TrimSpace(p), 32)
		if err != nil {
			return nil, err
		}
		out[k] = float32(v)
	}
	return out, nil
}

// Enhance returns the cleaned version of pcm, 16 kHz mono samples in
// [-1, 1]. The output has len(pcm) rounded down to whole 10 ms frames and is
// delayed by one hop, exactly like the reference runner the model was
// measured with; neither matters for transcription. It runs at roughly 0.3x
// real time on one core and checks ctx once a second of audio.
func (m *Model) Enhance(ctx context.Context, pcm []float32) ([]float32, error) {
	frames := len(pcm) / hop
	padded := make([]float32, hop+frames*hop)
	copy(padded[hop:], pcm[:frames*hop])
	ola := make([]float32, (frames+1)*hop)

	state := &tensor{shape: []int{m.stateSize}, f: append([]float32(nil), m.initState...)}
	vals := make([]*tensor, m.g.slots)
	specIn := make([]float32, nBins*2)
	var frame [nFFT]float64
	var out [nFFT]float32
	specSlot, stateSlot := m.g.outputs["spec_e"], m.g.outputs["state_out"]

	for f := 0; f < frames; f++ {
		if f%100 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		for t := 0; t < nFFT; t++ {
			frame[t] = float64(padded[f*hop+t] * m.window[t])
		}
		m.rfft(&frame, specIn)
		feeds := map[string]*tensor{
			"spec":     {shape: []int{1, 1, nBins, 2}, f: specIn},
			"state_in": state,
		}
		if err := m.g.run(vals, feeds); err != nil {
			return nil, fmt.Errorf("dpdfnet: frame %d: %w", f, err)
		}
		spec := vals[specSlot]
		if len(spec.f) != nBins*2 {
			return nil, fmt.Errorf("dpdfnet: spec_e has %d values, want %d", len(spec.f), nBins*2)
		}
		state = vals[stateSlot]
		m.irfft(spec.f, &out)
		dst := ola[f*hop:]
		for t := 0; t < nFFT; t++ {
			dst[t] += out[t] * m.window[t]
		}
		// The graph reads specIn during run only, but keep frames independent.
		specIn = make([]float32, nBins*2)
	}
	return ola[:frames*hop], nil
}

// rfft writes the interleaved (re, im) spectrum of a 320-sample frame. A
// direct DFT over precomputed tables costs about 100k multiply-adds per
// frame, a fraction of the network itself, and needs no mixed-radix FFT.
func (m *Model) rfft(x *[nFFT]float64, dst []float32) {
	for k := 0; k < nBins; k++ {
		var re, im float64
		c, s := &m.cos[k], &m.sin[k]
		for t := 0; t < nFFT; t++ {
			re += x[t] * c[t]
			im -= x[t] * s[t]
		}
		dst[2*k], dst[2*k+1] = float32(re), float32(im)
	}
}

// irfft inverts a 161-bin spectrum to 320 real samples, ignoring the
// imaginary parts of the DC and Nyquist bins as numpy.fft.irfft does.
func (m *Model) irfft(spec []float32, dst *[nFFT]float32) {
	var acc [nFFT]float64
	dc, ny := float64(spec[0]), float64(spec[2*(nBins-1)])
	for t := 0; t < nFFT; t++ {
		v := dc
		if t%2 == 0 {
			v += ny
		} else {
			v -= ny
		}
		acc[t] = v
	}
	for k := 1; k < nBins-1; k++ {
		re, im := 2*float64(spec[2*k]), 2*float64(spec[2*k+1])
		c, s := &m.cos[k], &m.sin[k]
		for t := 0; t < nFFT; t++ {
			acc[t] += re*c[t] - im*s[t]
		}
	}
	for t := range dst {
		dst[t] = float32(acc[t] / nFFT)
	}
}
