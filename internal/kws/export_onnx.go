package kws

import (
	"encoding/binary"
	"math"
	"strconv"

	"google.golang.org/protobuf/encoding/protowire"
)

// The exporter only uses the stable core fields of the public ONNX schema:
// https://github.com/onnx/onnx/blob/main/onnx/onnx.proto3
type onnxMessage []byte

func (m *onnxMessage) number(field protowire.Number, value uint64) {
	*m = protowire.AppendVarint(protowire.AppendTag(*m, field, protowire.VarintType), value)
}

func (m *onnxMessage) bytes(field protowire.Number, value []byte) {
	*m = protowire.AppendBytes(protowire.AppendTag(*m, field, protowire.BytesType), value)
}

func (m *onnxMessage) text(field protowire.Number, value string) { m.bytes(field, []byte(value)) }

func (g *wakeGraph) onnx(model *Model) []byte {
	var graph onnxMessage
	used := make([]bool, len(g.tensors))
	for _, op := range g.nodes {
		out := g.name(op.output)
		inputs := make([]string, len(op.inputs))
		for i, id := range op.inputs {
			inputs[i] = g.name(id)
			if op.op != "ReduceMean" || i == 0 {
				used[id] = true
			}
		}
		switch op.op {
		case "Rsqrt":
			sqrt := out + "_sqrt"
			graph.bytes(1, onnxNode("Sqrt", inputs, sqrt))
			graph.bytes(1, onnxNode("Reciprocal", []string{sqrt}, out))
		case "ReduceMean":
			// In opset 13 the reduction axes are an attribute, not an input.
			graph.bytes(1, onnxNode("ReduceMean", inputs[:1], out, onnxAttr("axes", 8, 7, 1)))
		case "Gemm":
			graph.bytes(1, onnxNode("Gemm", inputs, out, onnxAttr("transB", 3, 2, 1)))
		default:
			graph.bytes(1, onnxNode(op.op, inputs, out))
		}
	}
	graph.text(2, "openWakeWord classifier")
	for id, tensor := range g.tensors {
		if used[id] && (tensor.floats != nil || tensor.integers != nil) {
			graph.bytes(5, tensor.onnx(g.name(id)))
		}
	}
	graph.bytes(11, g.tensors[0].onnxValue(g.name(0)))
	graph.bytes(12, g.tensors[g.output].onnxValue(g.name(g.output)))
	var onnx, opset onnxMessage
	onnx.number(1, 7) // ONNX IR version
	onnx.text(2, "Athena")
	onnx.bytes(7, graph)
	opset.number(2, 13)
	onnx.bytes(8, opset)
	for _, entry := range [][2]string{
		{"wake_word", model.Name},
		{"threshold", strconv.FormatFloat(float64(model.Threshold), 'f', -1, 32)},
		{"input_features", wakeManifest.Frontend},
	} {
		var metadata onnxMessage
		metadata.text(1, entry[0])
		metadata.text(2, entry[1])
		onnx.bytes(14, metadata)
	}
	return onnx
}

func onnxNode(op string, inputs []string, out string, attributes ...onnxMessage) onnxMessage {
	var n onnxMessage
	for _, input := range inputs {
		n.text(1, input)
	}
	n.text(2, out)
	n.text(4, op)
	for _, attr := range attributes {
		n.bytes(5, attr)
	}
	return n
}

func onnxAttr(name string, field protowire.Number, attrType, value uint64) onnxMessage {
	var a onnxMessage
	a.text(1, name)
	a.number(field, value)
	a.number(20, attrType)
	return a
}

func (t wakeTensor) onnx(name string) onnxMessage {
	var tensor onnxMessage
	for _, dim := range t.shape {
		tensor.number(1, uint64(dim))
	}
	var data []byte
	if t.integers != nil {
		tensor.number(2, 7) // INT64, required by ONNX Reshape.
		for _, value := range t.integers {
			data = binary.LittleEndian.AppendUint64(data, uint64(int64(value)))
		}
	} else {
		tensor.number(2, 1) // FLOAT
		data = t.liteData()
	}
	tensor.text(8, name)
	tensor.bytes(9, data)
	return tensor
}

func (t wakeTensor) onnxValue(name string) onnxMessage {
	var value, typeProto, tensorType, shape onnxMessage
	for _, n := range t.shape {
		var dim onnxMessage
		dim.number(1, uint64(n))
		shape.bytes(1, dim)
	}
	tensorType.number(1, 1)
	tensorType.bytes(2, shape)
	typeProto.bytes(1, tensorType)
	value.text(1, name)
	value.bytes(2, typeProto)
	return value
}

func (t wakeTensor) liteData() []byte {
	data := make([]byte, 0, 4*(len(t.floats)+len(t.integers)))
	for _, value := range t.floats {
		data = binary.LittleEndian.AppendUint32(data, math.Float32bits(value))
	}
	for _, value := range t.integers {
		data = binary.LittleEndian.AppendUint32(data, uint32(value))
	}
	return data
}
