package daemon

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ruslan200065/AthenaAssistantYAM/internal/kws"
	"github.com/ruslan200065/AthenaAssistantYAM/internal/wav"
)

// enrollment is the word being recorded in the web UI.
type enrollment struct {
	saving        bool
	ID            string
	Name          string
	Takes         [][]int16
	TakeDurations []float64
	Ambient       []int16
	Speech        []int16
	Noise         []int16 // long background recording (TV, street, room hum)
	Last          []int16 // most recent take, kept or not, for "listen to it"
}

const (
	takeSecs    = 3.0
	takePreSecs = 0.3
	ambientSecs = 8.0
	noiseSecs   = 120.0
	minTakes    = 6
)

type TakeResult struct {
	OK       bool    `json:"ok"`
	Message  string  `json:"message,omitempty"`
	Duration float64 `json:"duration"` // seconds of detected speech
	Level    float64 `json:"level"`    // dBFS of the word
	Takes    int     `json:"takes"`
}

func (d *Daemon) startEnroll(name string) (*enrollment, error) {
	if len([]rune(name)) < 2 || len([]rune(name)) > 40 {
		return nil, errors.New("введите слово (2–40 символов)")
	}
	d.recordingsMu.Lock()
	defer d.recordingsMu.Unlock()
	e := &enrollment{ID: wordID(name), Name: name}
	// Re-enrolling an existing word continues from its recordings.
	dir, err := d.recordingsDir(e.ID)
	if err != nil {
		return nil, err
	}
	takes, _ := filepath.Glob(filepath.Join(dir, "take-*.wav"))
	sort.Strings(takes)
	if pcm, err := readWAVs(takes); err == nil {
		e.Takes = pcm
		for _, take := range pcm {
			start, end, _ := kws.FindSpeech(take)
			e.TakeDurations = append(e.TakeDurations, float64(end-start)/kws.SampleRate)
		}
	}
	if a, err := wav.ReadFile(filepath.Join(dir, "ambient.wav"), kws.SampleRate); err == nil {
		e.Ambient = a
	}
	if s, err := wav.ReadFile(filepath.Join(dir, "speech.wav"), kws.SampleRate); err == nil {
		e.Speech = s
	}
	if n, err := wav.ReadFile(filepath.Join(dir, "noise.wav"), kws.SampleRate); err == nil {
		e.Noise = n
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.train.Active {
		return nil, errors.New("идёт обучение, подождите")
	}
	if d.enroll == nil {
		d.paused++
	}
	d.enroll = e
	return e, nil
}

func (d *Daemon) endEnroll() {
	d.recordingsMu.Lock()
	defer d.recordingsMu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.enroll != nil {
		d.enroll = nil
		d.paused--
	}
}

func (d *Daemon) currentEnroll() (*enrollment, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.enroll == nil || d.enroll.saving {
		return nil, errors.New("запись не начата или сохраняется")
	}
	return d.enroll, nil
}

func dbfs(pcm []int16) float64 {
	var e float64
	for _, s := range pcm {
		e += float64(s) * float64(s)
	}
	return 10*math.Log10(e/float64(max(len(pcm), 1))+1e-9) - 90.3
}

func (d *Daemon) recordAmbient(ctx context.Context) (float64, error) {
	e, err := d.currentEnroll()
	if err != nil {
		return 0, err
	}
	pcm, err := d.record(ctx, ambientSecs, 0)
	if err != nil {
		return 0, err
	}
	d.mu.Lock()
	if d.enroll != e || e.saving {
		d.mu.Unlock()
		return 0, errors.New("сессия записи уже завершена")
	}
	e.Ambient = pcm
	d.mu.Unlock()
	return dbfs(pcm), nil
}

func (d *Daemon) recordTake(ctx context.Context) (TakeResult, error) {
	e, err := d.currentEnroll()
	if err != nil {
		return TakeResult{}, err
	}
	pcm, err := d.record(ctx, takeSecs, takePreSecs)
	if err != nil {
		return TakeResult{}, err
	}
	r := TakeResult{}
	s, end, ok := kws.FindSpeech(pcm)
	switch {
	case !ok:
		r.Message = "не услышала слово — скажите громче или ближе к станции"
	default:
		r.Duration = float64(end-s) / kws.SampleRate
		r.Level = dbfs(pcm[s:end])
		switch {
		case r.Duration < 0.2:
			r.Message = "слишком коротко — это был щелчок или шум?"
		case r.Duration > 2.0:
			r.Message = "слишком длинно — скажите только слово, без пауз и фраз"
		case s < kws.SampleRate/20 || end > len(pcm)-kws.SampleRate/20:
			r.Message = "слово обрезано — начинайте после сигнала и уложитесь в 2 секунды"
		default:
			r.OK = true
		}
	}
	d.mu.Lock()
	if d.enroll != e || e.saving {
		d.mu.Unlock()
		return TakeResult{}, errors.New("сессия записи уже завершена")
	}
	e.Last = pcm
	if r.OK {
		e.Takes = append(e.Takes, pcm)
		e.TakeDurations = append(e.TakeDurations, r.Duration)
	}
	r.Takes = len(e.Takes)
	d.mu.Unlock()
	return r, nil
}

func (d *Daemon) recordSpeech(ctx context.Context, secs float64) (float64, error) {
	e, err := d.currentEnroll()
	if err != nil {
		return 0, err
	}
	pcm, err := d.record(ctx, min(max(secs, 5), 60), 0)
	if err != nil {
		return 0, err
	}
	d.mu.Lock()
	if d.enroll != e || e.saving {
		d.mu.Unlock()
		return 0, errors.New("сессия записи уже завершена")
	}
	e.Speech = pcm
	d.mu.Unlock()
	return dbfs(pcm), nil
}

// recordNoise records a long background sample. Unlike speech.wav this is
// meant for the TV, street or appliance noise that causes false triggers; it
// is used as a hard negative and as an augmentation background.
func (d *Daemon) recordNoise(ctx context.Context, secs float64) (float64, error) {
	e, err := d.currentEnroll()
	if err != nil {
		return 0, err
	}
	pcm, err := d.record(ctx, min(max(secs, 30), 180), 0)
	if err != nil {
		return 0, err
	}
	d.mu.Lock()
	if d.enroll != e || e.saving {
		d.mu.Unlock()
		return 0, errors.New("сессия записи уже завершена")
	}
	e.Noise = pcm
	d.mu.Unlock()
	return dbfs(pcm), nil
}

func (d *Daemon) deleteTake(i int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.enroll == nil || d.enroll.saving || i < 0 || i >= len(d.enroll.Takes) {
		return errors.New("нет такой записи")
	}
	d.enroll.Takes = append(d.enroll.Takes[:i], d.enroll.Takes[i+1:]...)
	d.enroll.TakeDurations = append(d.enroll.TakeDurations[:i], d.enroll.TakeDurations[i+1:]...)
	return nil
}

// recordingsDir reads new snapshots and falls back to existing loose WAV files.
func (d *Daemon) recordingsDir(id string) (string, error) {
	wordDir := d.wordDir(id)
	data, err := os.ReadFile(filepath.Join(wordDir, "current-recordings"))
	if errors.Is(err, os.ErrNotExist) {
		return wordDir, nil
	}
	if err != nil {
		return "", err
	}
	name := strings.TrimSpace(string(data))
	if filepath.Base(name) != name || !strings.HasPrefix(name, "recordings-") {
		return "", errors.New("повреждён указатель на записи слова")
	}
	return filepath.Join(wordDir, name), nil
}

// saveEnrollment commits a complete set by replacing a pointer within wordDir.
func (d *Daemon) saveEnrollment(e *enrollment) error {
	wordDir := d.wordDir(e.ID)
	if err := os.MkdirAll(wordDir, 0o755); err != nil {
		return err
	}
	previous, err := d.recordingsDir(e.ID)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp(wordDir, "recordings-")
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(dir)
		}
	}()
	for i, t := range e.Takes {
		if err := wav.WriteFile(filepath.Join(dir, fmt.Sprintf("take-%02d.wav", i+1)), t, kws.SampleRate); err != nil {
			return err
		}
	}
	if err := wav.WriteFile(filepath.Join(dir, "ambient.wav"), e.Ambient, kws.SampleRate); err != nil {
		return err
	}
	if len(e.Speech) > 0 {
		if err := wav.WriteFile(filepath.Join(dir, "speech.wav"), e.Speech, kws.SampleRate); err != nil {
			return err
		}
	}
	if len(e.Noise) > 0 {
		if err := wav.WriteFile(filepath.Join(dir, "noise.wav"), e.Noise, kws.SampleRate); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "name.txt"), []byte(e.Name), 0o644); err != nil {
		return err
	}
	pointer, err := os.CreateTemp(wordDir, ".current-recordings-")
	if err != nil {
		return err
	}
	defer os.Remove(pointer.Name())
	_, writeErr := pointer.WriteString(filepath.Base(dir) + "\n")
	closeErr := pointer.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	if err := os.Rename(pointer.Name(), filepath.Join(wordDir, "current-recordings")); err != nil {
		return err
	}
	committed = true
	if previous != wordDir {
		_ = os.RemoveAll(previous)
	}
	return nil
}

// finishEnroll saves the recordings and releases the microphone.
func (d *Daemon) finishEnroll() (string, error) {
	d.recordingsMu.Lock()
	defer d.recordingsMu.Unlock()
	d.mu.Lock()
	active := d.enroll
	if active == nil || d.train.Active || d.capture != nil {
		d.mu.Unlock()
		return "", errors.New("нет готовой сессии записи или уже выполняется другая операция")
	}
	active.saving = true
	snapshot := *active
	snapshot.Takes = append([][]int16(nil), active.Takes...)
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		active.saving = false
		d.mu.Unlock()
	}()
	switch {
	case len(snapshot.Takes) < minTakes:
		return "", fmt.Errorf("нужно минимум %d удачных записей слова, сейчас %d", minTakes, len(snapshot.Takes))
	case len(snapshot.Ambient) == 0:
		return "", errors.New("сначала запишите тишину в комнате")
	}
	if err := d.saveEnrollment(&snapshot); err != nil {
		return "", err
	}
	d.mu.Lock()
	if d.enroll == active {
		d.enroll = nil
		d.paused--
	}
	d.mu.Unlock()
	return snapshot.ID, nil
}

// savedTrainingAudio is read-only. The browser does all feature extraction and fitting.
func (d *Daemon) savedTrainingAudio(id string) (string, kws.Enrollment, error) {
	d.recordingsMu.Lock()
	defer d.recordingsMu.Unlock()
	if wordID(id) != id {
		return "", kws.Enrollment{}, errors.New("bad id")
	}
	dir, err := d.recordingsDir(id)
	if err != nil {
		return "", kws.Enrollment{}, err
	}
	name, err := os.ReadFile(filepath.Join(dir, "name.txt"))
	if err != nil {
		return "", kws.Enrollment{}, fmt.Errorf("слово %s не найдено", id)
	}
	var en kws.Enrollment
	takes, _ := filepath.Glob(filepath.Join(dir, "take-*.wav"))
	sort.Strings(takes)
	if en.Takes, err = readWAVs(takes); err != nil {
		return "", kws.Enrollment{}, err
	}
	if en.Ambient, err = wav.ReadFile(filepath.Join(dir, "ambient.wav"), kws.SampleRate); err != nil {
		return "", kws.Enrollment{}, err
	}
	en.Speech, _ = wav.ReadFile(filepath.Join(dir, "speech.wav"), kws.SampleRate)
	en.Noise, _ = wav.ReadFile(filepath.Join(dir, "noise.wav"), kws.SampleRate)
	falses, _ := filepath.Glob(filepath.Join(d.wordDir(id), "false-*.wav"))
	if en.False, err = readWAVs(falses); err != nil {
		return "", kws.Enrollment{}, err
	}

	return strings.TrimSpace(string(name)), en, nil
}
