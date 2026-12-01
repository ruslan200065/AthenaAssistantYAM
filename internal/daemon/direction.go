package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ruslan200065/AthenaAssistantYAM/internal/spatial"
)

type directionSample struct {
	at time.Time
	spatial.Measurement
}

type directionTracker struct {
	mu          sync.Mutex
	path        string
	calibration spatial.Calibration
	scanner     *spatial.Scanner
	levels      spatial.Spectrum
	tvResponse  float32
	aligned     bool
	focusedAt   time.Time
	alternates  []directionSample
	samples     []directionSample
	raw         spatial.Measurement
	rawReliable bool
	lastRaw     time.Time
	frames      uint64
	calibrating bool
}

type directionView struct {
	Available    bool                  `json:"available"`
	Frames       uint64                `json:"frames"`
	Positions    [4]bool               `json:"positions"`
	Calibrated   bool                  `json:"calibrated"`
	AzimuthReady bool                  `json:"azimuth_ready"`
	Calibrating  bool                  `json:"calibrating"`
	Bearing      *spatial.Bearing      `json:"bearing,omitempty"`
	Axis         *spatial.AxisEstimate `json:"axis_estimate,omitempty"`
	Separations  [2]*float64           `json:"separations"`
	TV           *float64              `json:"tv_angle,omitempty"`
	TVReady      bool                  `json:"tv_ready"`
	Aligned      bool                  `json:"aligned_audio"`
	Focused      bool                  `json:"speaker_focus"`
	Raw          *rawDirectionView     `json:"raw,omitempty"`
}

func (t *directionTracker) markAlignment(aligned bool) {
	t.mu.Lock()
	t.aligned = aligned
	t.mu.Unlock()
}

func (t *directionTracker) markFocus(when time.Time) {
	t.mu.Lock()
	t.focusedAt = when
	t.mu.Unlock()
}

type rawDirectionView struct {
	LevelDBFS *float64          `json:"level_dbfs,omitempty"`
	Delays    *spatial.Delays   `json:"delays,omitempty"`
	Estimate  *spatial.Bearing  `json:"estimate,omitempty"`
	Precise   bool              `json:"precise"`
	Reliable  bool              `json:"reliable"`
	Levels    *spatial.Spectrum `json:"levels,omitempty"`
}

func (t *directionTracker) load(path string) {
	t.path = path
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		data, err = os.ReadFile(filepath.Join(filepath.Dir(path), "direction.json"))
	}
	if err != nil {
		return
	}
	var saved spatial.Calibration
	if json.Unmarshal(data, &saved) != nil {
		return
	}
	t.calibration = saved
	t.updateScanner()
}

func (t *directionTracker) updateScanner() {
	t.scanner = nil
	if model, ok := t.calibration.AzimuthModel(); ok {
		scanner := model.Scanner()
		t.scanner = &scanner
	}
	t.levels = spatial.Spectrum{}
	t.tvResponse = 0
	t.alternates = t.alternates[:0]
}

func (t *directionTracker) receiver() func([4][]int16) {
	var buffers [4][]int16
	var estimator spatial.GCCPHAT
	return func(channels [4][]int16) {
		for i := range channels {
			buffers[i] = append(buffers[i], channels[i]...)
		}
		if len(buffers[0]) < spatial.Window {
			return
		}
		var block [4][]int16
		for i := range buffers {
			tail := len(buffers[i]) - spatial.Window
			block[i] = buffers[i][tail:]
		}
		when := time.Now()
		sample, ok := estimator.Measure(block)
		for i := range buffers {
			buffers[i] = buffers[i][:0]
		}

		t.mu.Lock()
		defer t.mu.Unlock()
		t.lastRaw = when
		t.raw, t.rawReliable = sample, ok
		if t.scanner != nil {
			t.levels = t.scanner.Scan(&sample)
			if tv := t.calibration.TVReference; tv != nil && sample.Strength >= .00015 && !t.calibrating {
				t.tvResponse = sample.Response(tv.Delays)
				if delays, found := t.scanner.OutsidePeak(t.levels, *tv, t.tvResponse); found {
					const retainedPeaks = 12
					if len(t.alternates) == retainedPeaks {
						copy(t.alternates, t.alternates[1:])
						t.alternates = t.alternates[:retainedPeaks-1]
					}
					t.alternates = append(t.alternates, directionSample{
						at: when, Measurement: spatial.Measurement{Delays: delays, Strength: sample.Strength},
					})
				}
			}
		}
		t.frames++
		if !ok {
			return
		}
		const retained = 60
		if len(t.samples) == retained {
			copy(t.samples, t.samples[1:])
			t.samples = t.samples[:retained-1]
		}
		t.samples = append(t.samples, directionSample{at: when, Measurement: sample})
	}
}

// bearingLocked picks a dominant reading. For a wake, it considers a longer
// window so that the final phoneme need not be the loudest part of the word.
func (t *directionTracker) bearingLocked(now time.Time, age time.Duration) (spatial.Bearing, bool) {
	model, ok := t.calibration.Model()
	if !ok {
		return spatial.Bearing{}, false
	}
	found := false
	var best spatial.Bearing
	var weight float64
	for i := len(t.samples) - 1; i >= 0; i-- {
		s := t.samples[i]
		if now.Sub(s.at) > age {
			break
		}
		b, ok := model.Estimate(s.Delays)
		if strength := s.Strength * b.Confidence; ok && strength > weight {
			weight, best, found = strength, b, true
		}
	}
	return best, found
}

func (t *directionTracker) view() directionView {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	_, calibrated := t.calibration.Model()
	_, azimuthReady := t.calibration.AzimuthModel()
	v := directionView{
		Available: now.Sub(t.lastRaw) < time.Second, Frames: t.frames,
		Calibrated: calibrated, AzimuthReady: azimuthReady, Calibrating: t.calibrating, TV: t.calibration.TV,
		Separations: t.calibration.Separations(),
		Aligned:     t.aligned && now.Sub(t.lastRaw) < time.Second,
		Focused:     now.Sub(t.focusedAt) < 250*time.Millisecond,
	}
	if tv := t.calibration.TVReference; tv != nil {
		v.TVReady = true
		if bearing, precise, ok := t.calibration.Preview(tv.Delays); ok && precise {
			v.TV = &bearing.Angle
		}
	}
	for i, reference := range t.calibration.Positions {
		v.Positions[i] = reference != nil
	}
	if now.Sub(t.lastRaw) < 350*time.Millisecond {
		raw := rawDirectionView{Reliable: t.rawReliable}
		if t.scanner != nil {
			levels := t.levels
			raw.Levels = &levels
		}
		if t.raw.Strength > 0 {
			level := 20 * math.Log10(t.raw.Strength)
			raw.LevelDBFS = &level
		}
		if t.raw.HasDelays {
			delays := t.raw.Delays
			raw.Delays = &delays
			if estimate, precise, ok := t.calibration.Preview(delays); ok {
				raw.Estimate, raw.Precise = &estimate, precise
			}
		}
		v.Raw = &raw
	}
	if b, ok := t.bearingLocked(now, 250*time.Millisecond); ok {
		v.Bearing = &b
	} else if !calibrated && v.Available && !v.Calibrating {
		type vote struct {
			count  int
			weight float64
			axis   spatial.AxisEstimate
		}
		type side struct {
			axis     string
			position float64
		}
		votes := make(map[side]vote, 4)
		var total float64
		for i := len(t.samples) - 1; i >= 0; i-- {
			s := t.samples[i]
			if now.Sub(s.at) > 500*time.Millisecond {
				break
			}
			axis, ok := t.calibration.EstimateSide(s.Delays)
			if !ok {
				continue
			}
			key := side{axis.Axis, axis.Position}
			voted := votes[key]
			weight := s.Strength * axis.Confidence
			voted.count++
			voted.weight += weight
			if axis.Confidence > voted.axis.Confidence {
				voted.axis = axis
			}
			votes[key] = voted
			total += weight
		}
		for _, voted := range votes {
			if voted.count >= 2 && voted.weight >= .7*total {
				v.Axis = &voted.axis
				break
			}
		}
	}
	return v
}

type directionEvidence struct {
	delays       [2]spatial.Delays
	scanner      *spatial.Scanner
	levels       spatial.Spectrum
	tvResponse   float32
	alternate    spatial.Delays
	hasAlternate bool
}

func (t *directionTracker) recentDelays(now time.Time) (directionEvidence, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.calibrating || now.Sub(t.lastRaw) > 135*time.Millisecond {
		return directionEvidence{}, false
	}
	evidence := directionEvidence{scanner: t.scanner, levels: t.levels, tvResponse: t.tvResponse}
	if n := len(t.alternates); n >= 2 {
		last, previous := t.alternates[n-1], t.alternates[n-2]
		if last.at.Equal(t.lastRaw) && last.at.Sub(previous.at) <= 150*time.Millisecond &&
			last.Delays.Distance(previous.Delays) <= .18 {
			evidence.alternate, evidence.hasAlternate = last.Delays, true
		}
	}
	if !t.rawReliable || len(t.samples) < 2 {
		return evidence, false
	}
	last, previous := t.samples[len(t.samples)-1], t.samples[len(t.samples)-2]
	if last.at.Sub(previous.at) > 150*time.Millisecond {
		return evidence, false
	}
	evidence.delays = [2]spatial.Delays{last.Delays, previous.Delays}
	return evidence, true
}

func (t *directionTracker) wakeSteering(now time.Time) wakeSteering {
	t.mu.Lock()
	defer t.mu.Unlock()
	tv := t.calibration.TVReference
	if t.calibrating || now.Sub(t.lastRaw) > 135*time.Millisecond {
		return wakeSteering{}
	}
	if n := len(t.alternates); tv != nil && n >= 2 {
		last, previous := t.alternates[n-1], t.alternates[n-2]
		if last.at.Equal(t.lastRaw) && last.at.Sub(previous.at) <= 150*time.Millisecond &&
			last.Delays.Distance(previous.Delays) <= .18 {
			return wakeSteering{speaker: last.Delays, tv: tv, valid: true}
		}
	}
	if n := len(t.samples); t.rawReliable && n >= 2 {
		last, previous := t.samples[n-1], t.samples[n-2]
		if last.at.Sub(previous.at) <= 150*time.Millisecond && last.Delays.Distance(previous.Delays) <= .20 &&
			(tv == nil || min(last.Delays.Distance(tv.Delays), previous.Delays.Distance(tv.Delays)) >= max(.38, 2*tv.Radius)) {
			return wakeSteering{speaker: last.Delays, tv: tv, valid: true}
		}
	}
	return wakeSteering{tv: tv}
}

func (t *directionTracker) wakeSource() (*spatial.Delays, *spatial.DelayProfile) {
	t.mu.Lock()
	defer t.mu.Unlock()
	tv := t.calibration.TVReference
	if t.calibrating {
		return nil, nil
	}
	start := time.Now().Add(-900 * time.Millisecond)
	source, ok := dominantDelays(t.samples, start)
	if ok && (tv == nil || source.Distance(tv.Delays) >= max(.38, 2*tv.Radius)) {
		return &source, tv
	}
	if tv == nil {
		return nil, nil
	}
	// When the TV dominates pairwise lags, accept a second peak only if its
	// direction repeats in three windows without competing alternate peaks.
	var count, agreeing int
	for _, candidate := range t.alternates {
		if candidate.at.Before(start) {
			continue
		}
		count++
		var matches int
		for _, other := range t.alternates {
			if !other.at.Before(start) && candidate.Delays.Distance(other.Delays) <= .18 {
				matches++
			}
		}
		if matches > agreeing {
			agreeing, source = matches, candidate.Delays
		}
	}
	if agreeing >= 3 && agreeing*4 >= count*3 {
		return &source, tv
	}
	return nil, tv
}

func dominantDelays(recent []directionSample, start time.Time) (spatial.Delays, bool) {
	for len(recent) > 0 && recent[0].at.Before(start) {
		recent = recent[1:]
	}
	var source spatial.Delays
	var total, best float64
	for _, candidate := range recent {
		total += candidate.Strength
		var count int
		var weight float64
		for _, other := range recent {
			if candidate.Delays.Distance(other.Delays) <= .20 {
				count++
				weight += other.Strength
			}
		}
		if count >= 2 && weight > best {
			best, source = weight, candidate.Delays
		}
	}
	return source, best > 0 && best >= .6*total
}

func (t *directionTracker) listenAzimuth(speaker *spatial.Delays, wake bool) *float64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.calibrating {
		return nil
	}
	if speaker == nil && wake && t.calibration.TVReference == nil {
		if source, ok := dominantDelays(t.samples, time.Now().Add(-650*time.Millisecond)); ok {
			speaker = &source
		}
	}
	if speaker == nil {
		return nil
	}
	if model, ok := t.calibration.AzimuthModel(); ok {
		if bearing, ok := model.Estimate(*speaker); ok {
			return &bearing.Angle
		}
	}
	if axis, ok := t.calibration.EstimateSide(*speaker); ok {
		angle := 0.0
		if axis.Axis == "left_right" {
			angle = 90
		}
		if axis.Position < 0 {
			angle += 180
		}
		return &angle
	}
	return nil
}

func (t *directionTracker) wakeLooksLikeTV() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	tv := t.calibration.TVReference
	if tv == nil || t.calibrating {
		return false
	}
	start := time.Now().Add(-550 * time.Millisecond)
	var total, matches int
	for i := len(t.samples) - 1; i >= 0 && !t.samples[i].at.Before(start); i-- {
		total++
		if t.samples[i].Delays.Distance(tv.Delays) <= tv.Radius {
			matches++
		}
	}
	return matches >= 3 && matches*4 >= total*3
}

func (t *directionTracker) calibrate(ctx context.Context, position string) error {
	index, cardinal := map[string]int{"front": 0, "right": 1, "back": 2, "left": 3}[position]
	if !cardinal && position != "tv" && position != "clear" && position != "clear_tv" {
		return errors.New("неизвестная позиция калибровки")
	}
	t.mu.Lock()
	if t.calibrating {
		t.mu.Unlock()
		return errors.New("запись направления уже идёт")
	}
	if position == "clear" {
		defer t.mu.Unlock()
		return t.saveLocked(spatial.Calibration{})
	}
	if position == "clear_tv" {
		defer t.mu.Unlock()
		next := t.calibration
		next.TV, next.TVReference = nil, nil
		return t.saveLocked(next)
	}
	if time.Since(t.lastRaw) >= time.Second {
		t.mu.Unlock()
		return errors.New("четыре синхронных микрофонных канала недоступны")
	}
	t.calibrating = true
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		t.calibrating = false
		t.mu.Unlock()
	}()

	start := time.Now()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var measurements []spatial.Measurement
	for _, s := range t.samples {
		if s.at.After(start) {
			measurements = append(measurements, s.Measurement)
		}
	}
	next := t.calibration
	if cardinal {
		ref, ok := spatial.Reference(measurements)
		if !ok {
			return errors.New("не удалось устойчиво услышать источник из одной точки")
		}
		next.Positions[index], next.TV = &ref, nil
	} else {
		profile, ok := spatial.TVProfile(measurements)
		if !ok {
			return errors.New("не удалось выделить устойчивое направление телевизора. Оставьте только звук телевизора и повторите")
		}
		next.TV, next.TVReference = nil, &profile
	}
	return t.saveLocked(next)
}

func (t *directionTracker) saveLocked(config spatial.Calibration) error {
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(t.path), ".direction-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), t.path); err != nil {
		return err
	}
	t.calibration = config
	t.updateScanner()
	return nil
}
