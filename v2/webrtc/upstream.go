package webrtc

import (
	"time"

	"github.com/mengelbart/mrtp/v2/relay"
	"github.com/mengelbart/webrtc-go/jsep"
	"github.com/mengelbart/webrtc-go/media/keyframe"
)

// trackInfo describes the media a downTrack forwards.
type trackInfo struct {
	name relay.TrackName
	// stream and id are the msid of the forwarded track.
	stream, id string
	kind       jsep.Kind
	// codec is the upstream codec, without feedback.
	codec jsep.Codec
	kf    keyframe.Codec
	// rids are the layers from the lowest quality up, one empty rid without
	// simulcast.
	rids []string
}

// upstream is what a downTrack forwards from. Packets arrive through
// downTrack.forward.
type upstream interface {
	info() trackInfo
	// bitrate is the received rate of layer i in bit/s, 0 if inactive.
	bitrate(i int, now time.Time) uint64
	// requestKeyframe asks for a keyframe of the layer with the given SSRC.
	requestKeyframe(ssrc uint32)
	subscribe(d *downTrack)
	unsubscribe(d *downTrack)
}

var _ upstream = (*track)(nil)
