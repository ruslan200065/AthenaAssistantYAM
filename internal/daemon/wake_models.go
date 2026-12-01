package daemon

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/ruslan200065/AthenaAssistantYAM/internal/kws"
)

var errWakeModelExists = errors.New("такое wake-слово уже установлено")

func (d *Daemon) wakeModelRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/words/{id}/export", d.exportWakeModel)
	mux.HandleFunc("POST /api/words/{id}/training-data", d.exportMicroWakeData)
	mux.HandleFunc("POST /api/models/import", d.importWakeModel)
}

func (d *Daemon) exportWakeModel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if wordID(id) != id {
		httpErr(w, errors.New("неверный идентификатор слова"))
		return
	}
	format := r.URL.Query().Get("format")
	if format == "" {
		format = "wakeword"
	}
	d.mu.Lock()
	var model *kws.Model
	for _, entry := range d.words {
		if entry.ID == id {
			model = entry.Model
			break
		}
	}
	d.mu.Unlock()
	if model == nil {
		http.NotFound(w, r)
		return
	}
	data, err := kws.ExportWakeModel(model, format)
	if err != nil {
		httpErr(w, err)
		return
	}
	contentType := "application/octet-stream"
	if format == "json" {
		contentType = "application/json"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{
		"filename": asciiWakeName(id) + "." + format,
	}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Write(data)
}

func asciiWakeName(id string) string {
	const cyrillic = "абвгдеёжзийклмнопрстуфхцчшщъыьэюя"
	latin := [...]string{"a", "b", "v", "g", "d", "e", "yo", "zh", "z", "i", "y", "k", "l", "m", "n", "o",
		"p", "r", "s", "t", "u", "f", "kh", "ts", "ch", "sh", "shch", "", "y", "", "e", "yu", "ya"}
	letters := []rune(cyrillic)
	var name strings.Builder
	for _, letter := range id {
		if letter < 128 {
			name.WriteRune(letter)
			continue
		}
		for index, candidate := range letters {
			if letter == candidate {
				name.WriteString(latin[index])
				break
			}
		}
	}
	slug := strings.Trim(name.String(), "-")
	if slug == "" {
		return "wake"
	}
	return slug
}

func (d *Daemon) exportMicroWakeData(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if wordID(id) != id || media != "application/json" {
		httpErr(w, errors.New("нужен JSON-запрос с идентификатором записанного слова"))
		return
	}
	data, err := d.microWakeData(id)
	if err != nil {
		httpErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{
		"filename": asciiWakeName(id) + "-microwakeword-training.zip",
	}))
	w.Header().Set("Cache-Control", "no-store")
	w.Write(data)
}

func (d *Daemon) microWakeData(id string) ([]byte, error) {
	d.recordingsMu.Lock()
	defer d.recordingsMu.Unlock()
	dir, err := d.recordingsDir(id)
	if err != nil {
		return nil, err
	}
	takes, err := filepath.Glob(filepath.Join(dir, "take-*.wav"))
	if err != nil || len(takes) == 0 {
		return nil, errors.New("для обучения microWakeWord нужны исходные записи фразы")
	}
	falses, _ := filepath.Glob(filepath.Join(d.wordDir(id), "false-*.wav"))
	background := append([]string{
		filepath.Join(dir, "ambient.wav"), filepath.Join(dir, "speech.wav"), filepath.Join(dir, "noise.wav"),
	}, falses...)
	var data bytes.Buffer
	z := zip.NewWriter(&data)
	used := int64(0)
	const maxRecordingBytes = 16 << 20
	for _, group := range []struct {
		name  string
		files []string
	}{{"positive", takes}, {"negative", background}} {
		for _, path := range group.files {
			info, err := os.Lstat(path)
			if group.name == "negative" && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if !info.Mode().IsRegular() || info.Size() < 44 || info.Size() > maxRecordingBytes-used {
				return nil, errors.New("записи отсутствуют, повреждены или превышают 16 МБ")
			}
			file, err := os.Open(path)
			if err != nil {
				return nil, err
			}
			entry, err := z.Create(group.name + "/" + filepath.Base(path))
			if err == nil {
				var written int64
				written, err = io.CopyN(entry, file, info.Size())
				used += written
			}
			_ = file.Close()
			if err != nil {
				return nil, err
			}
		}
	}
	readme, err := z.Create("README.txt")
	if err != nil {
		return nil, err
	}
	if _, err := fmt.Fprint(readme, "microWakeWord training audio. Positive WAVs contain the wake phrase; negative WAVs contain background or rejected activations.\n"+
		"Keep this archive private if it contains voices. Add representative training and separate validation audio.\n"+
		"Train and export a streaming, quantized model using https://github.com/kahrendt/microWakeWord before using ESPHome.\n"); err != nil {
		return nil, err
	}
	if err := z.Close(); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}

func (d *Daemon) importWakeModel(w http.ResponseWriter, r *http.Request) {
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch media {
	case "application/json", "application/zip", "application/octet-stream":
	default:
		httpErr(w, errors.New("загрузите модель Athena в формате JSON или .wakeword"))
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, kws.MaxPortableModelBytes))
	if err != nil {
		httpErr(w, err)
		return
	}
	archive := media == "application/zip" || bytes.HasPrefix(data, []byte{'P', 'K', 3, 4})
	model, err := kws.ReadPortableModel(data, archive)
	if err != nil {
		httpErr(w, err)
		return
	}
	id, err := d.installWakeModel(model, r.URL.Query().Get("replace") == "true")
	switch {
	case errors.Is(err, errWakeModelExists):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error(), "id": id})
	case err != nil:
		httpErr(w, err)
	default:
		writeJSON(w, map[string]string{"id": id, "name": model.Name})
	}
}

func (d *Daemon) installWakeModel(model *kws.Model, replace bool) (string, error) {
	id := wordID(model.Name)
	payload, err := json.Marshal(model)
	if err != nil {
		return id, err
	}
	d.recordingsMu.Lock()
	defer d.recordingsMu.Unlock()
	d.mu.Lock()
	busy := d.train.Active || d.enroll != nil && d.enroll.ID == id
	d.mu.Unlock()
	if busy {
		return id, errors.New("завершите текущую запись или обучение")
	}

	dir := d.wordDir(id)
	path := filepath.Join(dir, "model.json")
	previous, readErr := os.ReadFile(path)
	exists := readErr == nil
	if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) {
		return id, readErr
	}
	if exists && !replace {
		return id, errWakeModelExists
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return id, err
	}
	if err := writeModelAtomically(path, payload); err != nil {
		return id, err
	}
	if err := d.loadWords(); err != nil {
		if exists {
			err = errors.Join(err, writeModelAtomically(path, previous))
		} else {
			err = errors.Join(err, os.Remove(path))
		}
		return id, errors.Join(err, d.loadWords())
	}
	return id, nil
}

func writeModelAtomically(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".import-wake-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	var syncErr error
	if writeErr == nil {
		syncErr = file.Sync()
	}
	if err := errors.Join(writeErr, syncErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
