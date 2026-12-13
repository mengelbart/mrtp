package relay

import (
	"context"
	"errors"
	"slices"
	"time"
)

// Session is one protocol connection from one peer. It can publish and
// subscribe at once. It ends on peer failure, idle timeout, or explicit close,
// and every resource it holds hangs off it: its tracks are unpublished and its
// cleanups run.
type Session struct {
	relay    *Relay
	id       uint64
	protocol string
	ctx      context.Context
	cancel   context.CancelCauseFunc
	// done is closed once the cleanups have run.
	done chan struct{}

	// guarded by relay.mu
	idle     *time.Timer
	tracks   map[TrackName]*Track
	cleanups []func() error
	closed   bool
}

func newSession(r *Relay, id uint64, protocol string) *Session {
	ctx, cancel := context.WithCancelCause(context.Background())
	return &Session{
		relay:    r,
		id:       id,
		protocol: protocol,
		ctx:      ctx,
		cancel:   cancel,
		done:     make(chan struct{}),
		tracks:   map[TrackName]*Track{},
	}
}

// ID is unique among the relay's sessions.
func (s *Session) ID() uint64 { return s.id }

// Protocol names the protocol the session speaks.
func (s *Session) Protocol() string { return s.protocol }

// Context is cancelled when the session ends, with the cause of its end.
func (s *Session) Context() context.Context { return s.ctx }

// Done is closed once the session has ended and its cleanups have run.
func (s *Session) Done() <-chan struct{} { return s.done }

// Err returns the cause of the session's end, or nil while it is open.
func (s *Session) Err() error { return context.Cause(s.ctx) }

// Touch restarts the idle timeout. Protocols call it on peer activity.
func (s *Session) Touch() {
	s.relay.mu.Lock()
	defer s.relay.mu.Unlock()
	if !s.closed && s.idle != nil {
		s.idle.Reset(s.relay.cfg.IdleTimeout)
	}
}

// OnClose registers f to run when the session ends. Cleanups run in reverse
// order of registration, after the session's tracks are unpublished. On a
// closed session, OnClose returns ErrSessionClosed and does not run f.
func (s *Session) OnClose(f func() error) error {
	s.relay.mu.Lock()
	defer s.relay.mu.Unlock()
	if s.closed {
		return ErrSessionClosed
	}
	s.cleanups = append(s.cleanups, f)
	return nil
}

// Publish registers a track published by this session. The track is
// unpublished when the session ends.
func (s *Session) Publish(info TrackInfo) (*Track, error) {
	r := s.relay
	r.mu.Lock()
	defer r.mu.Unlock()
	if s.closed {
		return nil, ErrSessionClosed
	}
	if r.tracks[info.Name] != nil {
		return nil, ErrTrackExists
	}
	t := &Track{
		info:      info,
		publisher: s,
		done:      make(chan struct{}),
	}
	t.info.Layers = slices.Clone(info.Layers)
	t.caches.init(len(info.Layers))
	t.ctl.init(len(t.caches.layers))
	r.tracks[info.Name] = t
	s.tracks[info.Name] = t
	r.notifyLocked(t, true)
	return t, nil
}

// Close ends the session with cause, or context.Canceled if cause is nil. It
// unpublishes the session's tracks, runs its cleanups and returns their
// errors. Later calls return nil at once, so a cleanup may call Close.
func (s *Session) Close(cause error) error {
	if cause == nil {
		cause = context.Canceled
	}
	r := s.relay
	r.mu.Lock()
	if s.closed {
		r.mu.Unlock()
		return nil
	}
	s.closed = true
	if s.idle != nil {
		s.idle.Stop()
	}
	s.cancel(cause)
	delete(r.sessions, s.id)
	var unpublished []*Track
	for _, t := range s.tracks {
		if t.unpublishLocked() {
			unpublished = append(unpublished, t)
		}
	}
	cleanups := s.cleanups
	s.cleanups = nil
	r.mu.Unlock()

	for _, t := range unpublished {
		t.closeCaches()
	}
	var errs []error
	for _, f := range slices.Backward(cleanups) {
		errs = append(errs, f())
	}
	close(s.done)
	return errors.Join(errs...)
}
