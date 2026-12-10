package relay

import (
	"slices"

	"github.com/mengelbart/mrtp/v2"
)

// TrackName identifies a track, with MoQ naming. WebRTC tracks map to
// namespace room/participant and the track id as the name.
type TrackName struct {
	Namespace string
	Name      string
}

func (n TrackName) String() string { return n.Namespace + "/" + n.Name }

// TrackInfo describes a track at publication.
type TrackInfo struct {
	Name   TrackName
	Format mrtp.Format
	// Layers names the available layers, such as simulcast RIDs. It is
	// empty for a single-layer track.
	Layers []string
}

// Track is one published media stream.
type Track struct {
	info      TrackInfo
	publisher *Session
	// done is closed when the track is unpublished.
	done chan struct{}

	// guarded by publisher.relay.mu
	unpublished bool
}

func (t *Track) Name() TrackName     { return t.info.Name }
func (t *Track) Format() mrtp.Format { return t.info.Format }
func (t *Track) Layers() []string    { return slices.Clone(t.info.Layers) }

// Publisher is the session that published the track. Its protocol owns the
// track.
func (t *Track) Publisher() *Session { return t.publisher }

// Done is closed when the track is unpublished.
func (t *Track) Done() <-chan struct{} { return t.done }

// Unpublish removes the track from the relay. It is safe to call more than
// once.
func (t *Track) Unpublish() {
	r := t.publisher.relay
	r.mu.Lock()
	defer r.mu.Unlock()
	t.unpublishLocked()
}

func (t *Track) unpublishLocked() {
	if t.unpublished {
		return
	}
	t.unpublished = true
	r := t.publisher.relay
	delete(r.tracks, t.info.Name)
	delete(t.publisher.tracks, t.info.Name)
	close(t.done)
}
