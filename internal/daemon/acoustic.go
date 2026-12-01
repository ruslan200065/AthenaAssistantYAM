package daemon

import (
	"context"
	"encoding/binary"
)

func (d *Daemon) acousticConfig() (string, string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.settings.AthenaURL, d.settings.AthenaToken
}

func (d *Daemon) captureAcoustic(ctx context.Context, seconds int, ready func() error) ([]byte, error) {
	samples, err := d.recordPCM(ctx, float64(seconds), 0, true, ready)
	if err != nil {
		return nil, err
	}
	pcm := make([]byte, len(samples)*2)
	for i, sample := range samples {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(sample))
	}
	return pcm, nil
}
