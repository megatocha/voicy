// SPDX-License-Identifier: Apache-2.0

package dpdfnet

import (
	"fmt"
	"math"
)

// graph is a compiled ONNX graph: every value name is a slot index, constant
// initializers sit in their slots from the start, and each node is a closure
// over its parsed attributes. Shapes in this model are static, so nothing is
// re-planned between frames.
type graph struct {
	slots   int
	consts  map[int]*tensor
	steps   []step
	inputs  map[string]int
	outputs map[string]int
}

type step struct {
	op  string
	in  []int // -1 for an omitted optional input
	out []int
	run func(in []*tensor) ([]*tensor, error)
}

func compile(m *modelProto) (*graph, error) {
	g := &graph{consts: map[int]*tensor{}, inputs: map[string]int{}, outputs: map[string]int{}}
	ids := map[string]int{}
	id := func(name string) int {
		if name == "" {
			return -1
		}
		if v, ok := ids[name]; ok {
			return v
		}
		ids[name] = g.slots
		g.slots++
		return ids[name]
	}
	for name, t := range m.inits {
		g.consts[id(name)] = t
	}
	for _, name := range m.inputs {
		if _, isConst := m.inits[name]; !isConst {
			g.inputs[name] = id(name)
		}
	}
	for _, n := range m.nodes {
		run, err := kernel(n, m.inits)
		if err != nil {
			return nil, fmt.Errorf("node %s (%s): %w", n.name, n.op, err)
		}
		s := step{op: n.op, run: run}
		for _, in := range n.inputs {
			s.in = append(s.in, id(in))
		}
		for _, out := range n.outputs {
			s.out = append(s.out, id(out))
		}
		g.steps = append(g.steps, s)
	}
	for _, name := range m.outputs {
		v, ok := ids[name]
		if !ok {
			return nil, fmt.Errorf("graph output %q is never produced", name)
		}
		g.outputs[name] = v
	}
	return g, nil
}

// run evaluates the graph on feeds and returns the named outputs. vals is
// scratch the caller reuses across frames.
func (g *graph) run(vals []*tensor, feeds map[string]*tensor) error {
	for k, t := range g.consts {
		vals[k] = t
	}
	for name, t := range feeds {
		slot, ok := g.inputs[name]
		if !ok {
			return fmt.Errorf("unknown graph input %q", name)
		}
		vals[slot] = t
	}
	in := make([]*tensor, 0, 8)
	for _, s := range g.steps {
		in = in[:0]
		for _, k := range s.in {
			if k < 0 {
				in = append(in, nil)
				continue
			}
			if vals[k] == nil {
				return fmt.Errorf("%s: input slot %d not computed", s.op, k)
			}
			in = append(in, vals[k])
		}
		outs, err := s.run(in)
		if err != nil {
			return fmt.Errorf("%s: %w", s.op, err)
		}
		if len(outs) != len(s.out) {
			return fmt.Errorf("%s: %d outputs, want %d", s.op, len(outs), len(s.out))
		}
		for k, slot := range s.out {
			if slot >= 0 {
				vals[slot] = outs[k]
			}
		}
	}
	return nil
}

func one(t *tensor, err error) ([]*tensor, error) {
	if err != nil {
		return nil, err
	}
	return []*tensor{t}, nil
}

// constInts reads an optional constant int input of a node at compile time.
func constInts(n node, inits map[string]*tensor, k int) ([]int, error) {
	if k >= len(n.inputs) || n.inputs[k] == "" {
		return nil, nil
	}
	t, ok := inits[n.inputs[k]]
	if !ok {
		return nil, fmt.Errorf("input %d (%s) must be a constant", k, n.inputs[k])
	}
	return ints(t)
}

func attrInt(n node, name string, def int) int {
	if a, ok := n.attrs[name]; ok {
		return int(a.i)
	}
	return def
}

func attrFloat(n node, name string, def float32) float32 {
	if a, ok := n.attrs[name]; ok {
		return a.f
	}
	return def
}

func attrInts(n node, name string) []int {
	a, ok := n.attrs[name]
	if !ok {
		return nil
	}
	out := make([]int, len(a.ints))
	for k, v := range a.ints {
		out[k] = int(v)
	}
	return out
}

func kernel(n node, inits map[string]*tensor) (func([]*tensor) ([]*tensor, error), error) {
	bin := func(f func(x, y float32) float32) func([]*tensor) ([]*tensor, error) {
		return func(in []*tensor) ([]*tensor, error) { return one(elementwise(in[0], in[1], f)) }
	}
	un := func(f func(x float32) float32) func([]*tensor) ([]*tensor, error) {
		return func(in []*tensor) ([]*tensor, error) { return []*tensor{unary(in[0], f)}, nil }
	}
	switch n.op {
	case "Add":
		return bin(func(x, y float32) float32 { return x + y }), nil
	case "Sub":
		return bin(func(x, y float32) float32 { return x - y }), nil
	case "Mul":
		return bin(func(x, y float32) float32 { return x * y }), nil
	case "Div":
		return bin(func(x, y float32) float32 { return x / y }), nil
	case "Pow":
		return bin(func(x, y float32) float32 {
			if y == 2 {
				return x * x
			}
			return float32(math.Pow(float64(x), float64(y)))
		}), nil
	case "Relu":
		return un(func(x float32) float32 { return max(x, 0) }), nil
	case "Sigmoid":
		return un(sigmoid), nil
	case "Tanh":
		return un(func(x float32) float32 { return float32(math.Tanh(float64(x))) }), nil
	case "Sqrt":
		return un(func(x float32) float32 { return float32(math.Sqrt(float64(x))) }), nil
	case "Log":
		return un(func(x float32) float32 { return float32(math.Log(float64(x))) }), nil
	case "Reshape":
		shape, err := constInts(n, inits, 1)
		if err != nil {
			return nil, err
		}
		allowZero := attrInt(n, "allowzero", 0) != 0
		return func(in []*tensor) ([]*tensor, error) { return one(reshape(in[0], shape, allowZero)) }, nil
	case "Transpose":
		perm := attrInts(n, "perm")
		return func(in []*tensor) ([]*tensor, error) { return one(transpose(in[0], perm)) }, nil
	case "Slice":
		var p [4][]int
		for k := range p {
			v, err := constInts(n, inits, k+1)
			if err != nil {
				return nil, err
			}
			p[k] = v
		}
		return func(in []*tensor) ([]*tensor, error) { return one(slice(in[0], p[0], p[1], p[2], p[3])) }, nil
	case "Concat":
		axis := attrInt(n, "axis", 0)
		return func(in []*tensor) ([]*tensor, error) { return one(concat(in, axis)) }, nil
	case "Split":
		sizes, err := constInts(n, inits, 1)
		if err != nil {
			return nil, err
		}
		axis, outs := attrInt(n, "axis", 0), len(n.outputs)
		return func(in []*tensor) ([]*tensor, error) { return split(in[0], axis, sizes, outs) }, nil
	case "Gather":
		idx, ok := inits[n.inputs[1]]
		if !ok || idx.i == nil {
			return nil, fmt.Errorf("indices must be a constant int64 tensor")
		}
		axis := attrInt(n, "axis", 0)
		return func(in []*tensor) ([]*tensor, error) { return one(gather(in[0], idx, axis)) }, nil
	case "Unsqueeze":
		axes, err := constInts(n, inits, 1)
		if err != nil {
			return nil, err
		}
		return func(in []*tensor) ([]*tensor, error) { return one(unsqueeze(in[0], axes)) }, nil
	case "Squeeze":
		axes, err := constInts(n, inits, 1)
		if err != nil {
			return nil, err
		}
		return func(in []*tensor) ([]*tensor, error) { return one(squeeze(in[0], axes)) }, nil
	case "Flatten":
		axis := attrInt(n, "axis", 1)
		return func(in []*tensor) ([]*tensor, error) { return one(flatten(in[0], axis)) }, nil
	case "ReduceSum":
		axes, err := constInts(n, inits, 1)
		if err != nil {
			return nil, err
		}
		if attrInt(n, "noop_with_empty_axes", 0) != 0 {
			return nil, fmt.Errorf("noop_with_empty_axes is not supported")
		}
		keep := attrInt(n, "keepdims", 1) != 0
		return func(in []*tensor) ([]*tensor, error) { return one(reduceSum(in[0], axes, keep)) }, nil
	case "MatMul":
		return func(in []*tensor) ([]*tensor, error) { return one(matmul(in[0], in[1])) }, nil
	case "Gemm":
		alpha, beta := attrFloat(n, "alpha", 1), attrFloat(n, "beta", 1)
		ta, tb := attrInt(n, "transA", 0) != 0, attrInt(n, "transB", 0) != 0
		return func(in []*tensor) ([]*tensor, error) {
			var c *tensor
			if len(in) > 2 {
				c = in[2]
			}
			return one(gemm(in[0], in[1], c, alpha, beta, ta, tb))
		}, nil
	case "Conv":
		p := convParams{group: attrInt(n, "group", 1), strides: [2]int{1, 1}, dilations: [2]int{1, 1}}
		if v := attrInts(n, "kernel_shape"); len(v) == 2 {
			p.kernel = [2]int{v[0], v[1]}
		}
		if v := attrInts(n, "pads"); len(v) == 4 {
			p.pads = [4]int{v[0], v[1], v[2], v[3]}
		}
		if v := attrInts(n, "strides"); len(v) == 2 {
			p.strides = [2]int{v[0], v[1]}
		}
		if v := attrInts(n, "dilations"); len(v) == 2 {
			p.dilations = [2]int{v[0], v[1]}
		}
		return func(in []*tensor) ([]*tensor, error) {
			var b *tensor
			if len(in) > 2 {
				b = in[2]
			}
			return one(conv2d(in[0], in[1], b, p))
		}, nil
	}
	return nil, fmt.Errorf("unsupported op")
}
