package rtp

import (
	"errors"
	"testing"
	"time"

	"github.com/mengelbart/mrtp/v2"
)

type controlRecorder struct{ got []mrtp.ControlEvent }

func (c *controlRecorder) Control(e mrtp.ControlEvent) error {
	c.got = append(c.got, e)
	return nil
}

func TestElementsPassControlUpstream(t *testing.T) {
	d := NewDepacketizer(time.Second)
	p := NewPacketizer(PacketizerConfig{})
	for name, e := range map[string]interface {
		mrtp.Controllable
		mrtp.ControlLinker
	}{"depacketizer": d, "packetizer": p} {
		if err := e.Control(mrtp.KeyFrameRequest{}); !errors.Is(err, mrtp.ErrUnsupportedControl) {
			t.Fatalf("%s without upstream: %v", name, err)
		}
		rec := &controlRecorder{}
		e.LinkControl(rec)
		want := mrtp.KeyFrameRequest{Layer: 2}
		if err := e.Control(want); err != nil || len(rec.got) != 1 || rec.got[0] != want {
			t.Fatalf("%s: err %v, upstream got %v", name, err, rec.got)
		}
	}
}
