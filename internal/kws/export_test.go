package kws

import (
	"encoding/json"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
)

func TestPortableWakeModel(t *testing.T) {
	rng := rand.New(rand.NewPCG(317, 923))
	randomFloats := func(size int, scale float32) []float32 {
		result := make([]float32, size)
		for i := range result {
			result[i] = (rng.Float32()*2 - 1) * scale
		}
		return result
	}
	features := randomFloats(Ctx*EmbDim, 1)
	for name, model := range map[string]*Model{
		"head": {Name: "Проверка", Threshold: .8, Head: newHead(rng)},
		"mlp": {Name: "Проверка", Threshold: .8, MLP: &MLP{
			Sigmoid: true,
			Layers: []MLPLayer{
				{In: Ctx * EmbDim, Out: 8, W: randomFloats(Ctx*EmbDim*8, .05), B: randomFloats(8, .1),
					Gamma: randomFloats(8, 1), Beta: randomFloats(8, .1), Eps: .001, Relu: true},
				{In: 8, Out: 1, W: randomFloats(8, 1), B: randomFloats(1, .1)},
			},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			for _, format := range []string{"json", "wakeword", "onnx", "tflite"} {
				data, err := ExportWakeModel(model, format)
				if err != nil {
					t.Fatalf("export %s: %v", format, err)
				}
				if format == "onnx" || format == "tflite" {
					if dir := os.Getenv("ATHENA_WAKE_VERIFY_DIR"); dir != "" {
						if err := os.WriteFile(filepath.Join(dir, name+"."+format), data, 0o600); err != nil {
							t.Fatal(err)
						}
					}
					continue
				}
				other, err := ReadPortableModel(data, format == "wakeword")
				if err != nil || other.Name != model.Name || other.Score(features) != model.Score(features) {
					t.Fatalf("round trip %s: %+v %v", format, other, err)
				}
			}
			if dir := os.Getenv("ATHENA_WAKE_VERIFY_DIR"); dir != "" {
				report, _ := json.Marshal(map[string]any{"input": features, "score": model.Score(features)})
				if err := os.WriteFile(filepath.Join(dir, name+".json"), report, 0o600); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
