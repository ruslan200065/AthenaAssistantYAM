//go:build js && wasm

package main

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"syscall/js"
	"time"

	"github.com/ruslan200065/AthenaAssistantYAM/internal/kws"
)

func main() {
	train := js.FuncOf(func(_ js.Value, args []js.Value) any {
		go runTraining(args)
		return nil
	})
	export := js.FuncOf(func(_ js.Value, args []js.Value) any {
		go runExport(args)
		return nil
	})
	js.Global().Set("athenaTrainWake", train)
	js.Global().Set("athenaExportWake", export)
	js.Global().Call("athenaWakeReady")
	select {}
}

func runExport(args []js.Value) {
	report := js.Global().Get("athenaWakeUpdate")
	if len(args) != 2 {
		report.Invoke("error", "Нужна модель и формат экспорта")
		return
	}
	model, err := kws.ReadPortableModel([]byte(args[0].String()), false)
	if err != nil {
		report.Invoke("error", err.Error())
		return
	}
	format := args[1].String()
	data, err := kws.ExportWakeModel(model, format)
	if err != nil {
		report.Invoke("error", err.Error())
		return
	}
	out := js.Global().Get("Uint8Array").New(len(data))
	js.CopyBytesToJS(out, data)
	report.Invoke("file", out, format)
}

func runTraining(args []js.Value) {
	report := js.Global().Get("athenaWakeUpdate")
	defer func() {
		if recovered := recover(); recovered != nil {
			report.Invoke("error", "Ошибка обучения: "+fmt.Sprint(recovered))
		}
	}()
	if len(args) != 2 {
		report.Invoke("error", "Ожидался набор записей и фоновых признаков")
		return
	}
	input, samples := args[0], args[1]
	name := strings.TrimSpace(input.Get("name").String())
	if name == "" || len([]rune(name)) > 80 {
		report.Invoke("error", "Введите название до 80 символов")
		return
	}
	enrollment, err := decodeEnrollment(input)
	if err != nil {
		report.Invoke("error", err.Error())
		return
	}
	if samples.Length() > 32<<20 {
		report.Invoke("error", "Файл фоновых признаков слишком большой")
		return
	}
	raw := make([]byte, samples.Length())
	js.CopyBytesToGo(raw, samples)
	negatives, err := kws.ReadNegatives(raw)
	if err != nil {
		report.Invoke("error", "Не удалось прочитать фоновые признаки")
		return
	}
	lastStage := ""
	lastUpdate := time.Time{}
	model, err := kws.TrainBrowserWord(name, enrollment, negatives, uint64(time.Now().UnixNano()), input.Get("thorough").Bool(), func(stage string, progress float64) {
		if stage != lastStage || progress >= 1 || time.Since(lastUpdate) >= 200*time.Millisecond {
			lastStage, lastUpdate = stage, time.Now()
			report.Invoke("progress", stage, progress)
		}
	})
	if err != nil {
		report.Invoke("error", err.Error())
		return
	}
	payload, err := json.MarshalIndent(model, "", "  ")
	if err != nil {
		report.Invoke("error", err.Error())
		return
	}
	report.Invoke("model", string(payload))
}

func decodeEnrollment(input js.Value) (kws.Enrollment, error) {
	var en kws.Enrollment
	for _, group := range []struct {
		key        string
		target     *[][]int16
		collection *[]int16
		maxClips   int
		maxSeconds int
	}{
		{"takes", &en.Takes, nil, 24, 5},
		{"ambient", nil, &en.Ambient, 8, 45},
		{"speech", nil, &en.Speech, 8, 60},
		{"noise", nil, &en.Noise, 8, 120},
		{"falseHits", &en.False, nil, 12, 8},
	} {
		clips := input.Get(group.key)
		if clips.Length() > group.maxClips {
			return en, errors.New("Слишком много записей в одной группе")
		}
		for i := 0; i < clips.Length(); i++ {
			clip := clips.Index(i)
			if clip.Length() == 0 || clip.Length()%2 != 0 || clip.Length() > 2*group.maxSeconds*kws.SampleRate {
				return en, errors.New("Размер записи выходит за пределы группы")
			}
			raw := make([]byte, clip.Length())
			js.CopyBytesToGo(raw, clip)
			pcm := make([]int16, len(raw)/2)
			for j := range pcm {
				pcm[j] = int16(binary.LittleEndian.Uint16(raw[2*j:]))
			}
			if group.target != nil {
				*group.target = append(*group.target, pcm)
				continue
			}
			if len(*group.collection)+len(pcm) > group.maxSeconds*kws.SampleRate {
				return en, errors.New("Превышена общая длительность фоновых записей")
			}
			*group.collection = append(*group.collection, pcm...)
		}
	}
	return en, nil
}
