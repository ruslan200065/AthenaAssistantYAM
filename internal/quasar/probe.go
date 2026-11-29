package quasar

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"net"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

// ProbeChannels subscribes to every audio channel maind publishes and returns
// the RMS level (0..1, full scale 1.0) of each channel name it saw. It ignores
// the sample-rate/format metadata on purpose: the goal is to see which of
// raw_mic_*, vqe_0 or vqe_bnr actually carries a live microphone, so a channel
// that arrives in a different format must still be reported.
func ProbeChannels(ctx context.Context, port int, d time.Duration) (map[string]float64, error) {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()

	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	req := protowire.AppendTag(nil, 2, protowire.BytesType)
	req = protowire.AppendBytes(req, nil)
	if err := writeFrame(conn, memberAudioRequest, req); err != nil {
		return nil, err
	}

	sums := map[string]float64{}
	counts := map[string]int{}
	var buf []byte
	for {
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		member, body, err := readFrame(conn, &buf)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			return levels(sums, counts), err
		}
		if member != memberAudioData {
			continue
		}
		for b := body; len(b) > 0; {
			num, typ, l := protowire.ConsumeTag(b)
			if l < 0 {
				return levels(sums, counts), protowire.ParseError(l)
			}
			b = b[l:]
			if num != 1 || typ != protowire.BytesType {
				if l = protowire.ConsumeFieldValue(num, typ, b); l < 0 {
					return levels(sums, counts), protowire.ParseError(l)
				}
				b = b[l:]
				continue
			}
			ch, l := protowire.ConsumeBytes(b)
			if l < 0 {
				return levels(sums, counts), protowire.ParseError(l)
			}
			b = b[l:]
			name, data := rawChannel(ch)
			if name == "" || len(data) < 2 {
				continue
			}
			var e float64
			n := 0
			for i := 0; i+1 < len(data); i += 2 {
				v := float64(int16(binary.LittleEndian.Uint16(data[i:]))) / 32768
				e += v * v
				n++
			}
			sums[name] += e
			counts[name] += n
		}
	}
	return levels(sums, counts), nil
}

// rawChannel extracts the channel name (2) and PCM payload (3) without looking
// at the rate/format fields.
func rawChannel(b []byte) (name string, data []byte) {
	for len(b) > 0 {
		num, typ, l := protowire.ConsumeTag(b)
		if l < 0 {
			return name, data
		}
		b = b[l:]
		switch {
		case num == 2 && typ == protowire.BytesType:
			v, l := protowire.ConsumeBytes(b)
			if l < 0 {
				return name, data
			}
			name, b = string(v), b[l:]
		case num == 3 && typ == protowire.BytesType:
			v, l := protowire.ConsumeBytes(b)
			if l < 0 {
				return name, data
			}
			data, b = v, b[l:]
		default:
			l := protowire.ConsumeFieldValue(num, typ, b)
			if l < 0 {
				return name, data
			}
			b = b[l:]
		}
	}
	return name, data
}

func levels(sums map[string]float64, counts map[string]int) map[string]float64 {
	out := make(map[string]float64, len(sums))
	for name, e := range sums {
		if counts[name] > 0 {
			out[name] = math.Sqrt(e / float64(counts[name]))
		}
	}
	return out
}
