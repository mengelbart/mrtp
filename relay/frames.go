package relay

import (
	"fmt"
	"time"

	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/mrtp/v2/pipeline"
)

// framePolicy is the cache policy of encoded frames of one layer. A keyframe
// starts a group.
type framePolicy struct {
	layer int
}

func (framePolicy) StartsGroup(f *mrtp.EncodedFrame) bool { return f.Keyframe }

func (framePolicy) Size(f *mrtp.EncodedFrame) int { return len(f.Data) }

func (p framePolicy) Stamp(f *mrtp.EncodedFrame, group, object uint64) {
	f.Group, f.Object = group, object
	f.Layer = p.layer
	if f.Ingress.IsZero() {
		f.Ingress = time.Now()
	}
}

// NewFrameCache returns a cache of the encoded frames of layer. It stamps the
// group, object and layer on each frame, and the ingress time if it is unset.
func NewFrameCache(cfg pipeline.CacheConfig, layer int) *pipeline.Cache[mrtp.EncodedFrame] {
	return pipeline.NewCache(cfg, framePolicy{layer: layer})
}

// PublishFrames publishes a track for a pipeline in the relay process. It sets
// one frame cache per layer of info as the track's native cache, negotiated
// with info.Format if that is set. The caller connects its sources to the
// caches, such as source -> caches[0], and runs the graph. The end of a cache's
// stream or Unpublish ends the subscriptions.
func PublishFrames(s *Session, info TrackInfo, cfg pipeline.CacheConfig) (*Track, []*pipeline.Cache[mrtp.EncodedFrame], error) {
	t, err := s.Publish(info)
	if err != nil {
		return nil, nil, err
	}
	caches := make([]*pipeline.Cache[mrtp.EncodedFrame], max(len(info.Layers), 1))
	for i := range caches {
		c := NewFrameCache(cfg, i)
		if info.Format != nil {
			if err := c.Negotiate(info.Format); err != nil {
				t.Unpublish()
				return nil, nil, fmt.Errorf("relay: layer %d: %w", i, err)
			}
		}
		if err := SetCache(t, i, c); err != nil {
			t.Unpublish()
			return nil, nil, err
		}
		caches[i] = c
	}
	return t, caches, nil
}
