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

	caches trackCaches
	ctl    trackControl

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

// Layer returns the index of the layer called name, -1 if there is none. A
// single-layer track has layer 0 named "".
func (t *Track) Layer(name string) int {
	if len(t.info.Layers) == 0 && name == "" {
		return 0
	}
	return slices.Index(t.info.Layers, name)
}

// Unpublish removes the track from the relay and ends the streams of its
// caches. It is safe to call more than once.
func (t *Track) Unpublish() {
	r := t.publisher.relay
	r.mu.Lock()
	ok := t.unpublishLocked()
	r.mu.Unlock()
	if ok {
		t.closeCaches()
	}
}

// unpublishLocked reports whether it unpublished the track. The caller closes
// its caches after unlocking.
func (t *Track) unpublishLocked() bool {
	if t.unpublished {
		return false
	}
	t.unpublished = true
	r := t.publisher.relay
	delete(r.tracks, t.info.Name)
	delete(t.publisher.tracks, t.info.Name)
	close(t.done)
	r.notifyLocked(t, false)
	return true
}
