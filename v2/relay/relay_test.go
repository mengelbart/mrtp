package relay

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mengelbart/mrtp/v2"
)

var video = TrackInfo{
	Name:   TrackName{Namespace: "room/alice", Name: "video"},
	Format: mrtp.EncodedVideo{Codec: mrtp.Fake},
	Layers: []string{"q", "h", "f"},
}

func openSession(t *testing.T, r *Relay) *Session {
	t.Helper()
	s, err := r.NewSession("moq")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestPublishAndLookup(t *testing.T) {
	r := New(Config{})
	s := openSession(t, r)
	track, err := s.Publish(video)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Track(video.Name); got != track {
		t.Fatalf("Track = %v, want the published track", got)
	}
	if track.Publisher() != s || !slices.Equal(track.Layers(), video.Layers) {
		t.Fatalf("publisher %v and layers %v, want the session and %v", track.Publisher(), track.Layers(), video.Layers)
	}
	if _, err := openSession(t, r).Publish(video); !errors.Is(err, ErrTrackExists) {
		t.Fatalf("second Publish = %v, want %v", err, ErrTrackExists)
	}

	track.Unpublish()
	track.Unpublish()
	<-track.Done()
	if r.Track(video.Name) != nil || len(r.Tracks()) != 0 {
		t.Fatal("unpublished track is still registered")
	}
	if _, err := s.Publish(video); err != nil {
		t.Fatalf("Publish after Unpublish = %v", err)
	}
}

func TestSessionCloseReleasesResources(t *testing.T) {
	r := New(Config{})
	s := openSession(t, r)
	track, err := s.Publish(video)
	if err != nil {
		t.Fatal(err)
	}
	var order []int
	fail := errors.New("cleanup failed")
	for i := range 3 {
		if err := s.OnClose(func() error {
			order = append(order, i)
			if r.Track(video.Name) != nil {
				t.Error("cleanup ran before the track was unpublished")
			}
			if i == 1 {
				return fail
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	// A cleanup may close its own session.
	if err := s.OnClose(func() error { return s.Close(nil) }); err != nil {
		t.Fatal(err)
	}

	peer := errors.New("peer failed")
	if err := s.Close(peer); !errors.Is(err, fail) {
		t.Fatalf("Close = %v, want %v", err, fail)
	}
	if !slices.Equal(order, []int{2, 1, 0}) {
		t.Fatalf("cleanups ran in order %v, want [2 1 0]", order)
	}
	if !errors.Is(s.Err(), peer) || !errors.Is(context.Cause(s.Context()), peer) {
		t.Fatalf("Err = %v, want %v", s.Err(), peer)
	}
	select {
	case <-track.Done():
	default:
		t.Fatal("track is not unpublished")
	}
	<-s.Done()
	if r.Session(s.ID()) != nil {
		t.Fatal("closed session is still registered")
	}
	if err := s.Close(nil); err != nil {
		t.Fatalf("second Close = %v", err)
	}
	if _, err := s.Publish(video); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("Publish on a closed session = %v, want %v", err, ErrSessionClosed)
	}
	if err := s.OnClose(func() error { return nil }); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("OnClose on a closed session = %v, want %v", err, ErrSessionClosed)
	}
}

func TestIdleTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(Config{IdleTimeout: time.Second})
		s := openSession(t, r)
		for range 3 {
			time.Sleep(time.Second / 2)
			s.Touch()
		}
		if s.Err() != nil {
			t.Fatalf("touched session ended with %v", s.Err())
		}
		start := time.Now()
		<-s.Done()
		if elapsed := time.Since(start); elapsed != time.Second {
			t.Fatalf("session expired after %v, want 1s", elapsed)
		}
		if !errors.Is(s.Err(), ErrIdleTimeout) {
			t.Fatalf("Err = %v, want %v", s.Err(), ErrIdleTimeout)
		}
	})
}

func TestRelayClose(t *testing.T) {
	r := New(Config{})
	a, b := openSession(t, r), openSession(t, r)
	if a.ID() == b.ID() {
		t.Fatal("sessions share an id")
	}
	if _, err := a.Publish(video); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Session{a, b} {
		if !errors.Is(s.Err(), ErrClosed) {
			t.Fatalf("session %v ended with %v, want %v", s.ID(), s.Err(), ErrClosed)
		}
	}
	if r.Track(video.Name) != nil {
		t.Fatal("track survived the relay")
	}
	if _, err := r.NewSession("moq"); !errors.Is(err, ErrClosed) {
		t.Fatalf("NewSession after Close = %v, want %v", err, ErrClosed)
	}
}
