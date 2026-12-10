// SPDX-License-Identifier: Apache-2.0

package dpdfnet

import (
	"fmt"
	"math"
)

// tensor is a dense row-major tensor. Data tensors are float32; the int64
// form only carries constant shapes, axes and indices. Tensors are never
// mutated after an op returns them, so reshaping ops share the data slice.
type tensor struct {
	shape []int
	f     []float32
	i     []int64
}

func numel(shape []int) int {
	n := 1
	for _, d := range shape {
		n *= d
	}
	return n
}

func stridesOf(shape []int) []int {
	s := make([]int, len(shape))
	acc := 1
	for d := len(shape) - 1; d >= 0; d-- {
		s[d] = acc
		acc *= shape[d]
	}
	return s
}

func normAxis(axis, rank int) (int, error) {
	if axis < 0 {
		axis += rank
	}
	if axis < 0 || axis >= rank {
		return 0, fmt.Errorf("axis %d out of range for rank %d", axis, rank)
	}
	return axis, nil
}

func ints(t *tensor) ([]int, error) {
	if t == nil || t.i == nil {
		return nil, fmt.Errorf("expected a constant int64 tensor")
	}
	out := make([]int, len(t.i))
	for k, v := range t.i {
		out[k] = int(clampInt64(v))
	}
	return out, nil
}

// clampInt64 keeps INT64_MAX-style "to the end" slice bounds inside int.
func clampInt64(v int64) int64 {
	const lim = 1 << 40
	if v > lim {
		return lim
	}
	if v < -lim {
		return -lim
	}
	return v
}

// gatherStrided copies a strided view of src into a new dense slice: element
// idx of the output (row-major over shape) is src[base + Σ idx[d]*str[d]].
func gatherStrided(src []float32, base int, str, shape []int) []float32 {
	n := numel(shape)
	out := make([]float32, n)
	if n == 0 {
		return out
	}
	r := len(shape)
	if r == 0 {
		out[0] = src[base]
		return out
	}
	idx := make([]int, r)
	off := base
	last := r - 1
	for o := 0; o < n; {
		// Run the innermost dimension as a tight loop.
		s, step := off, str[last]
		for k := 0; k < shape[last]; k++ {
			out[o] = src[s]
			o++
			s += step
		}
		d := last - 1
		for ; d >= 0; d-- {
			idx[d]++
			off += str[d]
			if idx[d] < shape[d] {
				break
			}
			off -= str[d] * shape[d]
			idx[d] = 0
		}
		if d < 0 {
			break
		}
	}
	return out
}

// broadcastShape applies numpy broadcasting to two shapes.
func broadcastShape(a, b []int) ([]int, error) {
	r := max(len(a), len(b))
	out := make([]int, r)
	for k := 0; k < r; k++ {
		da, db := 1, 1
		if j := len(a) - r + k; j >= 0 {
			da = a[j]
		}
		if j := len(b) - r + k; j >= 0 {
			db = b[j]
		}
		switch {
		case da == db, db == 1:
			out[k] = da
		case da == 1:
			out[k] = db
		default:
			return nil, fmt.Errorf("cannot broadcast %v with %v", a, b)
		}
	}
	return out, nil
}

// broadcastStrides gives src's strides aligned to out, with 0 where src is
// broadcast.
func broadcastStrides(src, out []int) []int {
	s := stridesOf(src)
	res := make([]int, len(out))
	for k := range out {
		j := len(src) - len(out) + k
		if j >= 0 && src[j] != 1 {
			res[k] = s[j]
		}
	}
	return res
}

func elementwise(a, b *tensor, f func(x, y float32) float32) (*tensor, error) {
	if a.f == nil || b.f == nil {
		return nil, fmt.Errorf("elementwise op on non-float tensor")
	}
	if len(b.f) == 1 && len(a.shape) >= len(b.shape) {
		y := b.f[0]
		out := make([]float32, len(a.f))
		for k, x := range a.f {
			out[k] = f(x, y)
		}
		return &tensor{shape: a.shape, f: out}, nil
	}
	if sameShape(a.shape, b.shape) {
		out := make([]float32, len(a.f))
		for k, x := range a.f {
			out[k] = f(x, b.f[k])
		}
		return &tensor{shape: a.shape, f: out}, nil
	}
	shape, err := broadcastShape(a.shape, b.shape)
	if err != nil {
		return nil, err
	}
	as, bs := broadcastStrides(a.shape, shape), broadcastStrides(b.shape, shape)
	n := numel(shape)
	out := make([]float32, n)
	r := len(shape)
	idx := make([]int, r)
	ao, bo := 0, 0
	for o := 0; o < n; o++ {
		out[o] = f(a.f[ao], b.f[bo])
		for d := r - 1; d >= 0; d-- {
			idx[d]++
			ao += as[d]
			bo += bs[d]
			if idx[d] < shape[d] {
				break
			}
			ao -= as[d] * shape[d]
			bo -= bs[d] * shape[d]
			idx[d] = 0
		}
	}
	return &tensor{shape: shape, f: out}, nil
}

func sameShape(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if a[k] != b[k] {
			return false
		}
	}
	return true
}

func unary(a *tensor, f func(x float32) float32) *tensor {
	out := make([]float32, len(a.f))
	for k, x := range a.f {
		out[k] = f(x)
	}
	return &tensor{shape: a.shape, f: out}
}

func sigmoid(x float32) float32 { return float32(1 / (1 + math.Exp(-float64(x)))) }

func reshape(a *tensor, spec []int, allowZero bool) (*tensor, error) {
	shape := make([]int, len(spec))
	infer := -1
	known := 1
	for k, d := range spec {
		switch {
		case d == 0 && !allowZero:
			if k >= len(a.shape) {
				return nil, fmt.Errorf("reshape: 0 at %d beyond input rank", k)
			}
			shape[k] = a.shape[k]
		case d == -1:
			if infer >= 0 {
				return nil, fmt.Errorf("reshape: two -1 dimensions")
			}
			infer = k
			continue
		default:
			shape[k] = d
		}
		known *= shape[k]
	}
	n := numel(a.shape)
	if infer >= 0 {
		if known == 0 || n%known != 0 {
			return nil, fmt.Errorf("reshape: cannot infer %v from %v", spec, a.shape)
		}
		shape[infer] = n / known
	}
	if numel(shape) != n {
		return nil, fmt.Errorf("reshape: %v does not fit %v", shape, a.shape)
	}
	return &tensor{shape: shape, f: a.f, i: a.i}, nil
}

func transpose(a *tensor, perm []int) (*tensor, error) {
	r := len(a.shape)
	if len(perm) == 0 {
		perm = make([]int, r)
		for k := range perm {
			perm[k] = r - 1 - k
		}
	}
	if len(perm) != r {
		return nil, fmt.Errorf("transpose: perm %v for rank %d", perm, r)
	}
	in := stridesOf(a.shape)
	shape := make([]int, r)
	str := make([]int, r)
	for k, p := range perm {
		shape[k] = a.shape[p]
		str[k] = in[p]
	}
	return &tensor{shape: shape, f: gatherStrided(a.f, 0, str, shape)}, nil
}

func slice(a *tensor, starts, ends, axes, steps []int) (*tensor, error) {
	r := len(a.shape)
	if axes == nil {
		axes = make([]int, len(starts))
		for k := range axes {
			axes[k] = k
		}
	}
	begin := make([]int, r)
	step := make([]int, r)
	shape := append([]int(nil), a.shape...)
	for k := range step {
		step[k] = 1
	}
	for k, ax := range axes {
		ax, err := normAxis(ax, r)
		if err != nil {
			return nil, err
		}
		dim := a.shape[ax]
		st := 1
		if steps != nil {
			st = steps[k]
		}
		if st == 0 {
			return nil, fmt.Errorf("slice: zero step")
		}
		s, e := starts[k], ends[k]
		if s < 0 {
			s += dim
		}
		if e < 0 {
			e += dim
		}
		var n int
		if st > 0 {
			s = min(max(s, 0), dim)
			e = min(max(e, 0), dim)
			n = max(0, (e-s+st-1)/st)
		} else {
			s = min(max(s, -1), dim-1)
			e = min(max(e, -1), dim-1)
			n = max(0, (s-e-st-1)/(-st))
		}
		begin[ax], step[ax], shape[ax] = s, st, n
	}
	in := stridesOf(a.shape)
	base := 0
	str := make([]int, r)
	for k := range in {
		base += begin[k] * in[k]
		str[k] = in[k] * step[k]
	}
	return &tensor{shape: shape, f: gatherStrided(a.f, base, str, shape)}, nil
}

func concat(ts []*tensor, axis int) (*tensor, error) {
	r := len(ts[0].shape)
	axis, err := normAxis(axis, r)
	if err != nil {
		return nil, err
	}
	shape := append([]int(nil), ts[0].shape...)
	shape[axis] = 0
	for _, t := range ts {
		if len(t.shape) != r || t.f == nil {
			return nil, fmt.Errorf("concat: mismatched inputs")
		}
		shape[axis] += t.shape[axis]
	}
	outer := numel(shape[:axis])
	out := make([]float32, 0, numel(shape))
	for o := 0; o < outer; o++ {
		for _, t := range ts {
			inner := numel(t.shape[axis:])
			out = append(out, t.f[o*inner:(o+1)*inner]...)
		}
	}
	return &tensor{shape: shape, f: out}, nil
}

func split(a *tensor, axis int, sizes []int, n int) ([]*tensor, error) {
	r := len(a.shape)
	axis, err := normAxis(axis, r)
	if err != nil {
		return nil, err
	}
	dim := a.shape[axis]
	if sizes == nil {
		if dim%n != 0 {
			return nil, fmt.Errorf("split: %d not divisible into %d", dim, n)
		}
		sizes = make([]int, n)
		for k := range sizes {
			sizes[k] = dim / n
		}
	}
	outer := numel(a.shape[:axis])
	inner := numel(a.shape[axis+1:])
	outs := make([]*tensor, len(sizes))
	off := 0
	for k, sz := range sizes {
		shape := append([]int(nil), a.shape...)
		shape[axis] = sz
		data := make([]float32, 0, outer*sz*inner)
		for o := 0; o < outer; o++ {
			start := (o*dim + off) * inner
			data = append(data, a.f[start:start+sz*inner]...)
		}
		outs[k] = &tensor{shape: shape, f: data}
		off += sz
	}
	return outs, nil
}

func gather(a, idx *tensor, axis int) (*tensor, error) {
	r := len(a.shape)
	axis, err := normAxis(axis, r)
	if err != nil {
		return nil, err
	}
	dim := a.shape[axis]
	shape := append(append(append([]int(nil), a.shape[:axis]...), idx.shape...), a.shape[axis+1:]...)
	outer := numel(a.shape[:axis])
	inner := numel(a.shape[axis+1:])
	out := make([]float32, 0, numel(shape))
	for o := 0; o < outer; o++ {
		for _, v := range idx.i {
			j := int(v)
			if j < 0 {
				j += dim
			}
			if j < 0 || j >= dim {
				return nil, fmt.Errorf("gather: index %d out of range %d", v, dim)
			}
			start := (o*dim + j) * inner
			out = append(out, a.f[start:start+inner]...)
		}
	}
	return &tensor{shape: shape, f: out}, nil
}

func unsqueeze(a *tensor, axes []int) (*tensor, error) {
	r := len(a.shape) + len(axes)
	mark := make([]bool, r)
	for _, ax := range axes {
		ax, err := normAxis(ax, r)
		if err != nil {
			return nil, err
		}
		mark[ax] = true
	}
	shape := make([]int, 0, r)
	j := 0
	for k := 0; k < r; k++ {
		if mark[k] {
			shape = append(shape, 1)
		} else {
			shape = append(shape, a.shape[j])
			j++
		}
	}
	return &tensor{shape: shape, f: a.f}, nil
}

func squeeze(a *tensor, axes []int) (*tensor, error) {
	r := len(a.shape)
	drop := make([]bool, r)
	if axes == nil {
		for k, d := range a.shape {
			drop[k] = d == 1
		}
	}
	for _, ax := range axes {
		ax, err := normAxis(ax, r)
		if err != nil {
			return nil, err
		}
		if a.shape[ax] != 1 {
			return nil, fmt.Errorf("squeeze: axis %d has size %d", ax, a.shape[ax])
		}
		drop[ax] = true
	}
	shape := make([]int, 0, r)
	for k, d := range a.shape {
		if !drop[k] {
			shape = append(shape, d)
		}
	}
	return &tensor{shape: shape, f: a.f}, nil
}

func flatten(a *tensor, axis int) (*tensor, error) {
	r := len(a.shape)
	if axis < 0 {
		axis += r
	}
	if axis < 0 || axis > r {
		return nil, fmt.Errorf("flatten: axis %d for rank %d", axis, r)
	}
	return &tensor{shape: []int{numel(a.shape[:axis]), numel(a.shape[axis:])}, f: a.f}, nil
}

func reduceSum(a *tensor, axes []int, keep bool) (*tensor, error) {
	r := len(a.shape)
	red := make([]bool, r)
	if len(axes) == 0 {
		for k := range red {
			red[k] = true
		}
	}
	for _, ax := range axes {
		ax, err := normAxis(ax, r)
		if err != nil {
			return nil, err
		}
		red[ax] = true
	}
	kept := make([]int, r) // output shape with reduced dims as 1
	for k, d := range a.shape {
		kept[k] = d
		if red[k] {
			kept[k] = 1
		}
	}
	os := broadcastStrides(kept, a.shape)
	out := make([]float32, numel(kept))
	idx := make([]int, r)
	oo := 0
	for _, x := range a.f {
		out[oo] += x
		for d := r - 1; d >= 0; d-- {
			idx[d]++
			oo += os[d]
			if idx[d] < a.shape[d] {
				break
			}
			oo -= os[d] * a.shape[d]
			idx[d] = 0
		}
	}
	shape := kept
	if !keep {
		shape = make([]int, 0, r)
		for k, d := range kept {
			if !red[k] {
				shape = append(shape, d)
			}
		}
	}
	return &tensor{shape: shape, f: out}, nil
}

// matmul follows numpy semantics, including batch broadcasting.
func matmul(a, b *tensor) (*tensor, error) {
	as, bs := a.shape, b.shape
	if len(as) == 1 {
		as = []int{1, as[0]}
	}
	if len(bs) == 1 {
		bs = []int{bs[0], 1}
	}
	m, k := as[len(as)-2], as[len(as)-1]
	k2, n := bs[len(bs)-2], bs[len(bs)-1]
	if k != k2 {
		return nil, fmt.Errorf("matmul: %v x %v", a.shape, b.shape)
	}
	batch, err := broadcastShape(as[:len(as)-2], bs[:len(bs)-2])
	if err != nil {
		return nil, err
	}
	abs, bbs := broadcastStrides(as[:len(as)-2], batch), broadcastStrides(bs[:len(bs)-2], batch)
	nb := numel(batch)
	out := make([]float32, nb*m*n)
	idx := make([]int, len(batch))
	ao, bo := 0, 0
	for p := 0; p < nb; p++ {
		mm(a.f[ao*m*k:], b.f[bo*k*n:], out[p*m*n:], m, k, n)
		for d := len(batch) - 1; d >= 0; d-- {
			idx[d]++
			ao += abs[d]
			bo += bbs[d]
			if idx[d] < batch[d] {
				break
			}
			ao -= abs[d] * batch[d]
			bo -= bbs[d] * batch[d]
			idx[d] = 0
		}
	}
	shape := append(append([]int(nil), batch...), m, n)
	if len(a.shape) == 1 {
		shape = append(shape[:len(shape)-2], n)
	}
	if len(b.shape) == 1 {
		shape = shape[:len(shape)-1]
	}
	return &tensor{shape: shape, f: out}, nil
}

// mm computes c[m×n] = a[m×k] · b[k×n], all row-major.
func mm(a, b, c []float32, m, k, n int) {
	for i := 0; i < m; i++ {
		row := c[i*n : (i+1)*n]
		for p := 0; p < k; p++ {
			x := a[i*k+p]
			if x == 0 {
				continue
			}
			brow := b[p*n : (p+1)*n]
			for j, y := range brow {
				row[j] += x * y
			}
		}
	}
}

func gemm(a, b, c *tensor, alpha, beta float32, transA, transB bool) (*tensor, error) {
	if len(a.shape) != 2 || len(b.shape) != 2 {
		return nil, fmt.Errorf("gemm: wants 2-D inputs, got %v and %v", a.shape, b.shape)
	}
	m, k := a.shape[0], a.shape[1]
	if transA {
		m, k = k, m
	}
	kb, n := b.shape[0], b.shape[1]
	if transB {
		kb, n = n, kb
	}
	if k != kb {
		return nil, fmt.Errorf("gemm: %v x %v", a.shape, b.shape)
	}
	at := func(i, p int) float32 {
		if transA {
			return a.f[p*m+i]
		}
		return a.f[i*k+p]
	}
	out := make([]float32, m*n)
	for i := 0; i < m; i++ {
		for j := 0; j < n; j++ {
			var s float32
			if transB {
				brow := b.f[j*k : (j+1)*k]
				if !transA {
					arow := a.f[i*k : (i+1)*k]
					s = dot(arow, brow)
				} else {
					for p := 0; p < k; p++ {
						s += at(i, p) * brow[p]
					}
				}
			} else {
				for p := 0; p < k; p++ {
					s += at(i, p) * b.f[p*n+j]
				}
			}
			out[i*n+j] = alpha * s
		}
	}
	if c != nil && beta != 0 {
		cb, err := elementwise(&tensor{shape: []int{m, n}, f: out}, &tensor{shape: c.shape, f: scaled(c.f, beta)}, func(x, y float32) float32 { return x + y })
		if err != nil {
			return nil, err
		}
		return cb, nil
	}
	return &tensor{shape: []int{m, n}, f: out}, nil
}

func scaled(x []float32, s float32) []float32 {
	if s == 1 {
		return x
	}
	out := make([]float32, len(x))
	for k, v := range x {
		out[k] = v * s
	}
	return out
}

// dot is the inner loop of every GRU gate; four accumulators let the CPU
// overlap the multiply-adds.
func dot(a, b []float32) float32 {
	b = b[:len(a)]
	var s0, s1, s2, s3 float32
	k := 0
	for ; k+4 <= len(a); k += 4 {
		s0 += a[k] * b[k]
		s1 += a[k+1] * b[k+1]
		s2 += a[k+2] * b[k+2]
		s3 += a[k+3] * b[k+3]
	}
	for ; k < len(a); k++ {
		s0 += a[k] * b[k]
	}
	return (s0 + s1) + (s2 + s3)
}

type convParams struct {
	group     int
	kernel    [2]int
	pads      [4]int // top, left, bottom, right
	strides   [2]int
	dilations [2]int
}

// conv2d is ONNX Conv for N×C×H×W input.
func conv2d(x, w, b *tensor, p convParams) (*tensor, error) {
	if len(x.shape) != 4 || len(w.shape) != 4 {
		return nil, fmt.Errorf("conv: wants 4-D tensors, got %v and %v", x.shape, w.shape)
	}
	nb, c, h, wd := x.shape[0], x.shape[1], x.shape[2], x.shape[3]
	m, cg, kh, kw := w.shape[0], w.shape[1], w.shape[2], w.shape[3]
	g := p.group
	if g <= 0 || c != cg*g || m%g != 0 {
		return nil, fmt.Errorf("conv: channels %d, weight %v, group %d", c, w.shape, g)
	}
	sh, sw := p.strides[0], p.strides[1]
	dh, dw := p.dilations[0], p.dilations[1]
	oh := (h+p.pads[0]+p.pads[2]-dh*(kh-1)-1)/sh + 1
	ow := (wd+p.pads[1]+p.pads[3]-dw*(kw-1)-1)/sw + 1
	if oh <= 0 || ow <= 0 {
		return nil, fmt.Errorf("conv: empty output for %v", x.shape)
	}
	mg := m / g
	out := make([]float32, nb*m*oh*ow)
	for n := 0; n < nb; n++ {
		for oc := 0; oc < m; oc++ {
			grp := oc / mg
			var bias float32
			if b != nil {
				bias = b.f[oc]
			}
			dst := out[((n*m)+oc)*oh*ow:]
			for i := 0; i < oh*ow; i++ {
				dst[i] = bias
			}
			for ic := 0; ic < cg; ic++ {
				src := x.f[((n*c)+grp*cg+ic)*h*wd:]
				ker := w.f[((oc*cg)+ic)*kh*kw:]
				for ki := 0; ki < kh; ki++ {
					for kj := 0; kj < kw; kj++ {
						wv := ker[ki*kw+kj]
						// Output columns whose input column ix = ox*sw - pad + kj*dw
						// falls inside the row, computed once instead of per sample.
						shift := kj*dw - p.pads[1]
						lo := 0
						if shift < 0 {
							lo = (-shift + sw - 1) / sw
						}
						hi := ow
						if last := (wd - 1 - shift) / sw; wd-1-shift < 0 {
							hi = 0
						} else if last+1 < hi {
							hi = last + 1
						}
						if lo >= hi {
							continue
						}
						for oy := 0; oy < oh; oy++ {
							iy := oy*sh - p.pads[0] + ki*dh
							if iy < 0 || iy >= h {
								continue
							}
							srow := src[iy*wd : (iy+1)*wd]
							drow := dst[oy*ow : (oy+1)*ow]
							if sw == 1 {
								s := srow[lo+shift : hi+shift]
								d := drow[lo:hi]
								for k, v := range s {
									d[k] += wv * v
								}
								continue
							}
							ix := lo*sw + shift
							for ox := lo; ox < hi; ox++ {
								drow[ox] += wv * srow[ix]
								ix += sw
							}
						}
					}
				}
			}
		}
	}
	return &tensor{shape: []int{nb, m, oh, ow}, f: out}, nil
}
