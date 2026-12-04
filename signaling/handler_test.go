package signaling

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

type fakeSession struct{ closed atomic.Int32 }

func (s *fakeSession) Close() error {
	s.closed.Add(1)
	return nil
}

// blockingAcceptor hands out session once release is closed.
type blockingAcceptor struct {
	session  *fakeSession
	accepted chan struct{}
	release  chan struct{}
}

func (a *blockingAcceptor) Accept(context.Context, string, Request) (Session, Response, error) {
	close(a.accepted)
	<-a.release
	return a.session, Response{}, nil
}

func openSession(h *Handler) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	h.Register(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/sessions", strings.NewReader(`{"protocol":"x"}`)))
	return w
}

func TestHandlerClosesSessionOpenedDuringClose(t *testing.T) {
	a := &blockingAcceptor{
		session:  &fakeSession{},
		accepted: make(chan struct{}),
		release:  make(chan struct{}),
	}
	h := NewHandler(a)

	done := make(chan *httptest.ResponseRecorder)
	go func() { done <- openSession(h) }()
	<-a.accepted
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	close(a.release)

	w := <-done
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %v, want %v", w.Code, http.StatusServiceUnavailable)
	}
	if n := a.session.closed.Load(); n != 1 {
		t.Fatalf("session was closed %v times, want 1", n)
	}
}

func TestHandlerRejectsOpenAfterClose(t *testing.T) {
	a := &blockingAcceptor{accepted: make(chan struct{})}
	h := NewHandler(a)
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if w := openSession(h); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %v, want %v", w.Code, http.StatusServiceUnavailable)
	}
	select {
	case <-a.accepted:
		t.Fatal("acceptor was called after close")
	default:
	}
}
