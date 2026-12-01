package daemon

import (
	"reflect"
	"testing"
)

func TestListeningHighlightFollowsAzimuth(t *testing.T) {
	for _, tc := range []struct {
		angle float64
		side  func(ledPoint) int
	}{
		{0, func(p ledPoint) int { return 6 - p.y }},
		{90, func(p ledPoint) int { return p.x - 7 }},
		{180, func(p ledPoint) int { return p.y - 6 }},
		{270, func(p ledPoint) int { return 7 - p.x }},
	} {
		frame := animationFrame(ledListen, .8, .4, &tc.angle)
		var bright, opposite int
		for i, pixel := range ledPanelPoints {
			rgb, err := ledParseColor(frame[i])
			if err != nil {
				t.Fatal(err)
			}
			light := int(rgb[0]) + int(rgb[1]) + int(rgb[2])
			if position := tc.side(pixel); position > 2 {
				bright += light
			} else if position < -2 {
				opposite += light
			}
		}
		if bright < 2*opposite {
			t.Errorf("%.0f degrees: speaker side=%d, opposite=%d", tc.angle, bright, opposite)
		}
	}
	angle := 90.0
	if !reflect.DeepEqual(animationFrame(ledThink, .8, .4, &angle), animationFrame(ledThink, .8, .4, nil)) {
		t.Fatal("speaker direction must only affect listening")
	}
}
