// SPDX-License-Identifier: Apache-2.0

package dpdfnet

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// This file reads the subset of the ONNX protobuf format the DPDFNet model
// uses: a graph of nodes, constant initializers stored as raw little-endian
// data, string metadata and a handful of attribute types. Reading it by hand
// keeps the module free of a protobuf dependency for ~150 lines of decoding.

// ONNX TensorProto data types the model uses.
const (
	dtFloat = 1
	dtInt64 = 7
)

type attr struct {
	f    float32
	i    int64
	ints []int64
}

type node struct {
	op      string
	name    string
	inputs  []string
	outputs []string
	attrs   map[string]attr
}

type modelProto struct {
	nodes    []node
	inits    map[string]*tensor
	inputs   []string
	outputs  []string
	metadata map[string]string
	opset    int64
}

// pbReader walks one protobuf message.
type pbReader struct {
	b   []byte
	err error
}

func (r *pbReader) more() bool { return r.err == nil && len(r.b) > 0 }

func (r *pbReader) varint() uint64 {
	v, n := binary.Uvarint(r.b)
	if n <= 0 {
		r.fail("bad varint")
		return 0
	}
	r.b = r.b[n:]
	return v
}

func (r *pbReader) fail(msg string) {
	if r.err == nil {
		r.err = errors.New("onnx: " + msg)
	}
	r.b = nil
}

// next returns the field number and wire type of the next field.
func (r *pbReader) next() (int, int) {
	key := r.varint()
	return int(key >> 3), int(key & 7)
}

func (r *pbReader) bytes() []byte {
	n := r.varint()
	if r.err != nil || n > uint64(len(r.b)) {
		r.fail("truncated field")
		return nil
	}
	v := r.b[:n]
	r.b = r.b[n:]
	return v
}

func (r *pbReader) fixed32() uint32 {
	if len(r.b) < 4 {
		r.fail("truncated fixed32")
		return 0
	}
	v := binary.LittleEndian.Uint32(r.b)
	r.b = r.b[4:]
	return v
}

func (r *pbReader) skip(wire int) {
	switch wire {
	case 0:
		r.varint()
	case 1:
		if len(r.b) < 8 {
			r.fail("truncated fixed64")
			return
		}
		r.b = r.b[8:]
	case 2:
		r.bytes()
	case 5:
		r.fixed32()
	default:
		r.fail(fmt.Sprintf("unsupported wire type %d", wire))
	}
}

// int64s reads a repeated int64 field in either packed or unpacked form.
func (r *pbReader) int64s(wire int, dst []int64) []int64 {
	if wire == 0 {
		return append(dst, int64(r.varint()))
	}
	p := pbReader{b: r.bytes()}
	for p.more() {
		dst = append(dst, int64(p.varint()))
	}
	if p.err != nil {
		r.fail(p.err.Error())
	}
	return dst
}

func parseModel(b []byte) (*modelProto, error) {
	m := &modelProto{inits: map[string]*tensor{}, metadata: map[string]string{}}
	r := pbReader{b: b}
	for r.more() {
		field, wire := r.next()
		switch {
		case field == 7 && wire == 2:
			if err := parseGraph(r.bytes(), m); err != nil {
				return nil, err
			}
		case field == 8 && wire == 2: // opset_import
			p := pbReader{b: r.bytes()}
			var domain string
			var version int64
			for p.more() {
				f, w := p.next()
				switch {
				case f == 1 && w == 2:
					domain = string(p.bytes())
				case f == 2 && w == 0:
					version = int64(p.varint())
				default:
					p.skip(w)
				}
			}
			if domain == "" {
				m.opset = version
			}
		case field == 14 && wire == 2: // metadata_props
			k, v := parseStringPair(r.bytes())
			m.metadata[k] = v
		default:
			r.skip(wire)
		}
	}
	if r.err != nil {
		return nil, r.err
	}
	if len(m.nodes) == 0 {
		return nil, errors.New("onnx: model has no graph nodes")
	}
	return m, nil
}

func parseStringPair(b []byte) (string, string) {
	r := pbReader{b: b}
	var k, v string
	for r.more() {
		f, w := r.next()
		switch {
		case f == 1 && w == 2:
			k = string(r.bytes())
		case f == 2 && w == 2:
			v = string(r.bytes())
		default:
			r.skip(w)
		}
	}
	return k, v
}

func parseGraph(b []byte, m *modelProto) error {
	r := pbReader{b: b}
	for r.more() {
		field, wire := r.next()
		switch {
		case field == 1 && wire == 2:
			n, err := parseNode(r.bytes())
			if err != nil {
				return err
			}
			m.nodes = append(m.nodes, n)
		case field == 5 && wire == 2:
			name, t, err := parseTensor(r.bytes())
			if err != nil {
				return err
			}
			m.inits[name] = t
		case field == 11 && wire == 2:
			m.inputs = append(m.inputs, valueInfoName(r.bytes()))
		case field == 12 && wire == 2:
			m.outputs = append(m.outputs, valueInfoName(r.bytes()))
		default:
			r.skip(wire)
		}
	}
	return r.err
}

func valueInfoName(b []byte) string {
	r := pbReader{b: b}
	for r.more() {
		f, w := r.next()
		if f == 1 && w == 2 {
			return string(r.bytes())
		}
		r.skip(w)
	}
	return ""
}

func parseNode(b []byte) (node, error) {
	n := node{attrs: map[string]attr{}}
	r := pbReader{b: b}
	for r.more() {
		field, wire := r.next()
		switch {
		case field == 1 && wire == 2:
			n.inputs = append(n.inputs, string(r.bytes()))
		case field == 2 && wire == 2:
			n.outputs = append(n.outputs, string(r.bytes()))
		case field == 3 && wire == 2:
			n.name = string(r.bytes())
		case field == 4 && wire == 2:
			n.op = string(r.bytes())
		case field == 5 && wire == 2:
			name, a, err := parseAttr(r.bytes())
			if err != nil {
				return n, err
			}
			n.attrs[name] = a
		default:
			r.skip(wire)
		}
	}
	return n, r.err
}

func parseAttr(b []byte) (string, attr, error) {
	var name string
	var a attr
	r := pbReader{b: b}
	for r.more() {
		field, wire := r.next()
		switch {
		case field == 1 && wire == 2:
			name = string(r.bytes())
		case field == 2 && wire == 5:
			a.f = math.Float32frombits(r.fixed32())
		case field == 3 && wire == 0:
			a.i = int64(r.varint())
		case field == 8 && (wire == 0 || wire == 2):
			a.ints = r.int64s(wire, a.ints)
		default:
			r.skip(wire)
		}
	}
	return name, a, r.err
}

func parseTensor(b []byte) (string, *tensor, error) {
	var name string
	var dims []int64
	var dtype int
	var raw []byte
	var floats []float32
	var ints []int64
	r := pbReader{b: b}
	for r.more() {
		field, wire := r.next()
		switch {
		case field == 1 && (wire == 0 || wire == 2):
			dims = r.int64s(wire, dims)
		case field == 2 && wire == 0:
			dtype = int(r.varint())
		case field == 4 && wire == 2:
			p := r.bytes()
			for i := 0; i+4 <= len(p); i += 4 {
				floats = append(floats, math.Float32frombits(binary.LittleEndian.Uint32(p[i:])))
			}
		case field == 4 && wire == 5:
			floats = append(floats, math.Float32frombits(r.fixed32()))
		case field == 7 && (wire == 0 || wire == 2):
			ints = r.int64s(wire, ints)
		case field == 8 && wire == 2:
			name = string(r.bytes())
		case field == 9 && wire == 2:
			raw = r.bytes()
		default:
			r.skip(wire)
		}
	}
	if r.err != nil {
		return "", nil, r.err
	}
	shape := make([]int, len(dims))
	size := 1
	for i, d := range dims {
		shape[i] = int(d)
		size *= int(d)
	}
	t := &tensor{shape: shape}
	switch dtype {
	case dtFloat:
		if raw != nil {
			floats = make([]float32, len(raw)/4)
			for i := range floats {
				floats[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[4*i:]))
			}
		}
		t.f = floats
		if len(t.f) != size {
			return "", nil, fmt.Errorf("onnx: tensor %q has %d floats, shape wants %d", name, len(t.f), size)
		}
	case dtInt64:
		if raw != nil {
			ints = make([]int64, len(raw)/8)
			for i := range ints {
				ints[i] = int64(binary.LittleEndian.Uint64(raw[8*i:]))
			}
		}
		t.i = ints
		if len(t.i) != size {
			return "", nil, fmt.Errorf("onnx: tensor %q has %d ints, shape wants %d", name, len(t.i), size)
		}
	default:
		return "", nil, fmt.Errorf("onnx: tensor %q has unsupported data type %d", name, dtype)
	}
	return name, t, nil
}
