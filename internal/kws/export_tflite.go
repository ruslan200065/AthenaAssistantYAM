package kws

import flatbuffers "github.com/google/flatbuffers/go"

// BuiltinOperator and BuiltinOptions discriminators from the stable LiteRT
// schema. Only float inference kernels are needed for an openWakeWord head.
// https://github.com/tensorflow/tensorflow/blob/master/tensorflow/compiler/mlir/lite/schema/schema.fbs
type liteOperator struct {
	code    int32
	options byte
}

var liteOperators = map[string]liteOperator{
	"Add":        {0, 11},
	"Gemm":       {9, 8},
	"Sigmoid":    {14, 0},
	"Mul":        {18, 21},
	"Relu":       {19, 0},
	"Reshape":    {22, 17},
	"ReduceMean": {40, 27},
	"Sub":        {41, 28},
	"Rsqrt":      {76, 0},
}

func (g *wakeGraph) tflite() []byte {
	b := flatbuffers.NewBuilder(4096)
	buffers := []flatbuffers.UOffsetT{liteBuffer(b, nil)}
	tensors := make([]flatbuffers.UOffsetT, len(g.tensors))
	for id, tensor := range g.tensors {
		var buffer uint32
		if data := tensor.liteData(); len(data) > 0 {
			buffer = uint32(len(buffers))
			buffers = append(buffers, liteBuffer(b, data))
		}
		shape := liteIntVector(b, tensor.shape)
		name := b.CreateString(g.name(id))
		b.StartObject(4)
		b.PrependUOffsetTSlot(0, shape, 0)
		if tensor.integers != nil {
			b.PrependInt8Slot(1, 2, 0) // TensorType_INT32, default FLOAT32.
		}
		b.PrependUint32Slot(2, buffer, 0)
		b.PrependUOffsetTSlot(3, name, 0)
		tensors[id] = b.EndObject()
	}

	opIndices := make(map[string]uint32)
	var opCodes, operators []flatbuffers.UOffsetT
	for _, op := range g.nodes {
		kernel := liteOperators[op.op]
		index, exists := opIndices[op.op]
		if !exists {
			index = uint32(len(opCodes))
			opIndices[op.op] = index
			b.StartObject(4)
			b.PrependInt8Slot(0, int8(kernel.code), 0)
			b.PrependInt32Slot(3, kernel.code, 0)
			opCodes = append(opCodes, b.EndObject())
		}
		inputs := liteIntVector(b, op.inputs)
		outputs := liteIntVector(b, []int{op.output})
		var options flatbuffers.UOffsetT
		switch op.op {
		case "ReduceMean":
			b.StartObject(1)
			b.PrependBoolSlot(0, true, false)
			options = b.EndObject()
		case "Reshape":
			shape := liteIntVector(b, g.tensors[op.output].shape)
			b.StartObject(1)
			b.PrependUOffsetTSlot(0, shape, 0)
			options = b.EndObject()
		default:
			if kernel.options != 0 {
				b.StartObject(0) // Defaults: no fused activation or special weights.
				options = b.EndObject()
			}
		}
		b.StartObject(5)
		b.PrependUint32Slot(0, index, 0)
		b.PrependUOffsetTSlot(1, inputs, 0)
		b.PrependUOffsetTSlot(2, outputs, 0)
		b.PrependByteSlot(3, kernel.options, 0)
		b.PrependUOffsetTSlot(4, options, 0)
		operators = append(operators, b.EndObject())
	}

	tensorVector := liteOffsets(b, tensors)
	operationVector := liteOffsets(b, operators)
	input := liteIntVector(b, []int{0})
	output := liteIntVector(b, []int{g.output})
	graphName := b.CreateString("openWakeWord classifier")
	b.StartObject(5)
	b.PrependUOffsetTSlot(0, tensorVector, 0)
	b.PrependUOffsetTSlot(1, input, 0)
	b.PrependUOffsetTSlot(2, output, 0)
	b.PrependUOffsetTSlot(3, operationVector, 0)
	b.PrependUOffsetTSlot(4, graphName, 0)
	graph := b.EndObject()

	graphs := liteOffsets(b, []flatbuffers.UOffsetT{graph})
	codes := liteOffsets(b, opCodes)
	constants := liteOffsets(b, buffers)
	description := b.CreateString("Athena wake classifier for openWakeWord embeddings [1,16,96]")
	b.StartObject(5)
	b.PrependUint32Slot(0, 3, 0)
	b.PrependUOffsetTSlot(1, codes, 0)
	b.PrependUOffsetTSlot(2, graphs, 0)
	b.PrependUOffsetTSlot(3, description, 0)
	b.PrependUOffsetTSlot(4, constants, 0)
	b.FinishWithFileIdentifier(b.EndObject(), []byte("TFL3"))
	return b.FinishedBytes()
}

func liteBuffer(b *flatbuffers.Builder, data []byte) flatbuffers.UOffsetT {
	var value flatbuffers.UOffsetT
	if len(data) != 0 {
		// Buffer.data is declared force_align: 16 in the official schema.
		b.Prep(4, len(data))
		b.Prep(16, len(data))
		value = b.CreateByteVector(data)
	}
	b.StartObject(1)
	b.PrependUOffsetTSlot(0, value, 0)
	return b.EndObject()
}

func liteIntVector(b *flatbuffers.Builder, values []int) flatbuffers.UOffsetT {
	b.StartVector(4, len(values), 4)
	for i := len(values) - 1; i >= 0; i-- {
		b.PrependInt32(int32(values[i]))
	}
	return b.EndVector(len(values))
}

func liteOffsets(b *flatbuffers.Builder, values []flatbuffers.UOffsetT) flatbuffers.UOffsetT {
	b.StartVector(4, len(values), 4)
	for i := len(values) - 1; i >= 0; i-- {
		b.PrependUOffsetT(values[i])
	}
	return b.EndVector(len(values))
}
