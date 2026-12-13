package forward

import (
	"testing"
	"time"
)

func TestRates(t *testing.T) {
	r := NewRates(2)
	now := time.Unix(1000, 0)
	for i := range 100 {
		r.Add(0, 1250, now.Add(time.Duration(i)*10*time.Millisecond))
	}
	end := now.Add(990 * time.Millisecond)
	if got := r.Bitrate(0, end); got < 950_000 || got > 1_050_000 {
		t.Errorf("Bitrate = %d, want about 1000000", got)
	}
	if got := r.Bitrate(1, end); got != 0 {
		t.Errorf("idle layer Bitrate = %d", got)
	}
	if got := r.Bitrate(0, end.Add(2*time.Second)); got != 0 {
		t.Errorf("Bitrate after silence = %d", got)
	}
}
