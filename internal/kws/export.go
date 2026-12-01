package kws

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxPortableModelBytes applies to both uploaded files and uncompressed
// model data. Portable archives never contain audio or station configuration.
const MaxPortableModelBytes = 2 << 20

const portableModelFormat = "athena-wakeword"

type portableManifest struct {
	Format   string `json:"format"`
	Version  int    `json:"version"`
	Frontend string `json:"frontend"`
	Model    string `json:"model"`
}

var wakeManifest = portableManifest{portableModelFormat, 1, "openwakeword-16x96", "model.json"}

// ReadPortableModel accepts either a native Athena classifier or its versioned
// wakeword package. ONNX and LiteRT exports are inference interchange files
// and cannot replace a native classifier via this endpoint.
func ReadPortableModel(data []byte, archive bool) (*Model, error) {
	if len(data) > MaxPortableModelBytes {
		return nil, errors.New("файл модели слишком большой")
	}
	if archive {
		z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil || len(z.File) != 2 {
			return nil, errors.New("недействительный архив Athena .wakeword")
		}
		var manifest portableManifest
		var model []byte
		for _, entry := range z.File {
			limit := uint64(MaxPortableModelBytes)
			switch entry.Name {
			case "manifest.json":
				limit = 2048
			case "model.json":
			default:
				return nil, errors.New("лишний файл в архиве модели")
			}
			if entry.UncompressedSize64 > limit {
				return nil, errors.New("файл в архиве слишком большой")
			}
			file, err := entry.Open()
			if err != nil {
				return nil, err
			}
			content, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
			_ = file.Close()
			if err != nil || uint64(len(content)) > limit {
				return nil, errors.New("не удалось прочитать архив модели")
			}
			if entry.Name == "manifest.json" {
				if err := json.Unmarshal(content, &manifest); err != nil {
					return nil, errors.New("не удалось прочитать манифест модели")
				}
			} else {
				model = content
			}
		}
		if manifest != wakeManifest || len(model) == 0 {
			return nil, errors.New("неподдерживаемый тип или версия пакета .wakeword")
		}
		data = model
	}
	m, err := ReadModel(data)
	if err != nil {
		return nil, err
	}
	m.Name = strings.TrimSpace(m.Name)
	if err := validatePortableModel(m); err != nil {
		return nil, err
	}
	return m, nil
}

func validatePortableModel(m *Model) error {
	if m == nil || (m.Head == nil) == (m.MLP == nil) {
		return errors.New("нужен один классификатор Athena")
	}
	if m.Name == "" || utf8.RuneCountInString(m.Name) > 80 || strings.ContainsFunc(m.Name, unicode.IsControl) {
		return errors.New("имя модели должно содержать от 1 до 80 символов")
	}
	if !(m.Threshold >= .05 && m.Threshold <= .99) {
		return errors.New("порог модели должен лежать между 0.05 и 0.99")
	}
	if m.Head != nil {
		return m.Head.Validate()
	}
	if len(m.MLP.Layers) > 8 {
		return errors.New("слишком много слоёв модели")
	}
	if err := m.MLP.Validate(); err != nil {
		return err
	}
	for _, layer := range m.MLP.Layers {
		if layer.Out > 512 {
			return errors.New("слишком широкий слой модели")
		}
	}
	return nil
}

// ExportWakeModel serializes a compatible Athena/openWakeWord classifier for
// another station or inference runtime. The exported ONNX and TFLite graphs
// consume openWakeWord embeddings, not PCM or ESPHome microWakeWord features.
func ExportWakeModel(m *Model, format string) ([]byte, error) {
	if err := validatePortableModel(m); err != nil {
		return nil, err
	}
	switch format {
	case "json":
		return json.Marshal(m)
	case "wakeword":
		var zipData bytes.Buffer
		z := zip.NewWriter(&zipData)
		for _, entry := range []struct {
			name  string
			value any
		}{{"manifest.json", wakeManifest}, {"model.json", m}} {
			file, err := z.Create(entry.name)
			if err != nil {
				return nil, err
			}
			if err := json.NewEncoder(file).Encode(entry.value); err != nil {
				return nil, err
			}
		}
		if err := z.Close(); err != nil {
			return nil, err
		}
		return zipData.Bytes(), nil
	case "onnx", "tflite":
		g := buildWakeGraph(m)
		if format == "onnx" {
			return g.onnx(m), nil
		}
		return g.tflite(), nil
	case "microwakeword":
		return nil, errors.New("microWakeWord требует отдельного обучения на своём аудиофронтенде ESPHome")
	default:
		return nil, fmt.Errorf("неизвестный формат модели %q", format)
	}
}

type wakeTensor struct {
	shape    []int
	floats   []float32
	integers []int32
}

type wakeNode struct {
	op     string
	inputs []int
	output int
}

type wakeGraph struct {
	tensors []wakeTensor
	nodes   []wakeNode
	output  int
}

func (g *wakeGraph) tensor(shape []int, floats []float32, ints []int32) int {
	id := len(g.tensors)
	g.tensors = append(g.tensors, wakeTensor{shape, floats, ints})
	return id
}

func (g *wakeGraph) node(op string, shape []int, inputs ...int) int {
	out := g.tensor(shape, nil, nil)
	g.nodes = append(g.nodes, wakeNode{op, inputs, out})
	return out
}

func (g *wakeGraph) reshape(input int, shape ...int) int {
	dims := make([]int32, len(shape))
	for i, dim := range shape {
		dims[i] = int32(dim)
	}
	return g.node("Reshape", shape, input, g.tensor([]int{len(shape)}, nil, dims))
}

func (g *wakeGraph) dense(input, rows, width, out int, weights, bias []float32) int {
	w := g.tensor([]int{out, width}, weights, nil)
	b := g.tensor([]int{out}, bias, nil)
	return g.node("Gemm", []int{rows, out}, input, w, b)
}

func buildWakeGraph(m *Model) wakeGraph {
	var g wakeGraph
	input := g.tensor([]int{1, Ctx, EmbDim}, nil, nil)
	if h := m.Head; h != nil {
		transpose := func(weights []float32, in, out int) []float32 {
			result := make([]float32, len(weights))
			for i := range in {
				for o := range out {
					result[o*in+i] = weights[i*out+o]
				}
			}
			return result
		}
		x := g.reshape(input, Ctx, EmbDim)
		x = g.dense(x, Ctx, EmbDim, H1, transpose(h.W1, EmbDim, H1), h.B1)
		x = g.node("Relu", []int{Ctx, H1}, x)
		x = g.reshape(x, 1, in2)
		x = g.dense(x, 1, in2, H2, transpose(h.W2, in2, H2), h.B2)
		x = g.node("Relu", []int{1, H2}, x)
		x = g.dense(x, 1, H2, 1, h.W3, h.B3)
		g.output = g.node("Sigmoid", []int{1, 1}, x)
		return g
	}

	x := g.reshape(input, 1, Ctx*EmbDim)
	for _, layer := range m.MLP.Layers {
		shape := []int{1, layer.Out}
		x = g.dense(x, 1, layer.In, layer.Out, layer.W, layer.B)
		if len(layer.Gamma) != 0 {
			axis := g.tensor([]int{1}, nil, []int32{1})
			small := []int{1, 1}
			mean := g.node("ReduceMean", small, x, axis)
			delta := g.node("Sub", shape, x, mean)
			squared := g.node("Mul", shape, delta, delta)
			variance := g.node("ReduceMean", small, squared, axis)
			eps := layer.Eps
			if !(eps > 0) || math.IsInf(float64(eps), 0) {
				eps = 1e-5
			}
			stabilized := g.node("Add", small, variance, g.tensor([]int{1}, []float32{eps}, nil))
			inverse := g.node("Rsqrt", small, stabilized)
			normalized := g.node("Mul", shape, delta, inverse)
			scaled := g.node("Mul", shape, normalized, g.tensor([]int{layer.Out}, layer.Gamma, nil))
			x = g.node("Add", shape, scaled, g.tensor([]int{layer.Out}, layer.Beta, nil))
		}
		if layer.Relu {
			x = g.node("Relu", shape, x)
		}
	}
	if m.MLP.Sigmoid {
		x = g.node("Sigmoid", []int{1, 1}, x)
	}
	g.output = x
	return g
}

func (g *wakeGraph) name(id int) string {
	switch id {
	case 0:
		return "embeddings"
	case g.output:
		return "score"
	default:
		return "v" + strconv.Itoa(id)
	}
}
