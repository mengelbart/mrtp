// Package relay holds the relay's registry of sessions and published tracks,
// and the lifetime of each session.
package relay

import (
	"cmp"
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/mengelbart/mrtp/v2/pipeline"
)

var (
	// ErrClosed is the cause of every session ended by Relay.Close, and is
	// returned by NewSession after it.
	ErrClosed = errors.New("relay: closed")
	// ErrSessionClosed is returned when a closed session is asked to hold
	// a new resource.
	ErrSessionClosed = errors.New("relay: session is closed")
	// ErrIdleTimeout is the cause of a session that was not touched within
	// Config.IdleTimeout.
	ErrIdleTimeout = errors.New("relay: session idle timeout")
	// ErrTrackExists is returned by Publish for a name that is already
	// published.
	ErrTrackExists = errors.New("relay: track is already published")
)

// Config configures a Relay.
type Config struct {
	// IdleTimeout ends a session that is not touched for this long. Zero
	// disables it.
	IdleTimeout time.Duration
	// KeyframeInterval is how long a keyframe request of a layer stays
	// pending without a keyframe arriving, before another one is forwarded.
	// Default 500ms.
	KeyframeInterval time.Duration
}

// Relay is the registry of sessions and the tracks they publish.
type Relay struct {
	cfg Config

	// mu guards the registry and the state of every session and track.
	mu       sync.Mutex
	nextID   uint64
	sessions map[uint64]*Session
	tracks   map[TrackName]*Track
	closed   bool
	hooks    []func(*Track, bool)

	// runner runs the subscriber graphs and derived caches of all tracks,
	// started by the first subscription.
	runner    *pipeline.Runner
	runCtx    context.Context
	stop      context.CancelFunc
	startOnce sync.Once

	convMu     sync.Mutex
	converters map[reflect.Type][]converter
}

// New returns an empty Relay.
func New(cfg Config) *Relay {
	ctx, stop := context.WithCancel(context.Background())
	return &Relay{
		cfg:        cfg,
		sessions:   map[uint64]*Session{},
		tracks:     map[TrackName]*Track{},
		runner:     pipeline.NewRunner(),
		runCtx:     ctx,
		stop:       stop,
		converters: map[reflect.Type][]converter{},
	}
}

// startRunner runs the runner on first use.
func (r *Relay) startRunner() {
	r.startOnce.Do(func() {
		go func() { _ = r.runner.Run(r.runCtx) }()
	})
}

// NewSession registers a session of the named protocol.
func (r *Relay) NewSession(protocol string) (*Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, ErrClosed
	}
	r.nextID++
	s := newSession(r, r.nextID, protocol)
	r.sessions[s.id] = s
	if r.cfg.IdleTimeout > 0 {
		s.idle = time.AfterFunc(r.cfg.IdleTimeout, func() { _ = s.Close(ErrIdleTimeout) })
	}
	return s, nil
}

// OnTrack registers f to be called for each track that is published (true) or
// unpublished (false) afterwards. f runs with the relay locked, in the order of
// the events, so it must neither block nor call into the relay.
func (r *Relay) OnTrack(f func(t *Track, published bool)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hooks = append(r.hooks, f)
}

// notifyLocked calls the track hooks.
func (r *Relay) notifyLocked(t *Track, published bool) {
	for _, f := range r.hooks {
		f(t, published)
	}
}

// Session returns the open session with the given id, or nil.
func (r *Relay) Session(id uint64) *Session {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessions[id]
}

// Track returns the published track with the given name, or nil.
func (r *Relay) Track(name TrackName) *Track {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tracks[name]
}

// Tracks returns the published tracks, in no particular order.
func (r *Relay) Tracks() []*Track {
	r.mu.Lock()
	defer r.mu.Unlock()
	tracks := make([]*Track, 0, len(r.tracks))
	for _, t := range r.tracks {
		tracks = append(tracks, t)
	}
	return tracks
}

// Close ends every session with cause ErrClosed and waits for their cleanups.
// Sessions cannot be added afterwards.
func (r *Relay) Close() error {
	r.mu.Lock()
	r.closed = true
	sessions := make([]*Session, 0, len(r.sessions))
	for _, s := range r.sessions {
		sessions = append(sessions, s)
	}
	r.mu.Unlock()

	slices.SortFunc(sessions, func(a, b *Session) int { return cmp.Compare(a.id, b.id) })
	var errs []error
	for _, s := range sessions {
		errs = append(errs, s.Close(ErrClosed))
		<-s.done
	}
	r.stop()
	errs = append(errs, r.runner.Close())
	return errors.Join(errs...)
}
