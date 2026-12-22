package pioncheck_test

import (
	"strings"
	"testing"
	"time"

	mwebrtc "github.com/mengelbart/mrtp/webrtc"
	"golang.org/x/net/websocket"
)

// TestInvalidAnswersLimitOffers checks that a client whose answers are all
// invalid gets a limited number of offers, and one more per track change.
func TestInvalidAnswersLimitOffers(t *testing.T) {
	r := newTestRelay(t, false)
	done := make(chan struct{})
	defer close(done)
	newTestClient(t, r, "room", "alice").publishVP8("v1", nil, done)

	ws, err := websocket.Dial(r.url, "", r.origin)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.Close() }()
	if err := ws.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
		t.Fatal(err)
	}
	send := func(m mwebrtc.Message) {
		t.Helper()
		if err := websocket.JSON.Send(ws, m); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(typ, errPart string) {
		t.Helper()
		var m mwebrtc.Message
		if err := websocket.JSON.Receive(ws, &m); err != nil {
			t.Fatal(err)
		}
		if m.Type != typ || !strings.Contains(m.Error, errPart) {
			t.Fatalf("got %s %q, want %s %q", m.Type, m.Error, typ, errPart)
		}
	}
	reject := func(errPart string) {
		t.Helper()
		expect(mwebrtc.TypeSubscribeOffer, "")
		send(mwebrtc.Message{Type: mwebrtc.TypeSubscribeAnswer, SDP: "invalid"})
		expect(mwebrtc.TypeError, errPart)
	}
	// The relay offers after the error of a failed message, so an offer would
	// arrive before the second error.
	expectNoOffer := func() {
		t.Helper()
		for range 2 {
			send(mwebrtc.Message{Type: "unknown"})
			expect(mwebrtc.TypeError, "unexpected message type")
		}
	}

	send(mwebrtc.Message{Type: mwebrtc.TypeJoin, Room: "room", Participant: "invalid"})
	expect(mwebrtc.TypeJoined, "")
	reject("parse subscribe answer")
	reject("parse subscribe answer")
	reject("3 subscribe answers failed")
	expectNoOffer()

	newTestClient(t, r, "room", "bob").publishVP8("v2", nil, done)
	reject("4 subscribe answers failed")
	expectNoOffer()
}

// TestRecoverFromInvalidAnswer checks that a subscriber gets all tracks after
// one invalid answer.
func TestRecoverFromInvalidAnswer(t *testing.T) {
	for _, tc := range []struct {
		name string
		bad  int64
	}{
		{"join", 1},
		{"renegotiation", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newTestRelay(t, false)
			done := make(chan struct{})
			defer close(done)
			sub := newTestClient(t, r, "room", "sub")
			sub.badAnswer.Store(tc.bad)
			for _, name := range []string{"alice", "bob"} {
				newTestClient(t, r, "room", name).publishVP8(name+"-video", nil, done)
				select {
				case tr := <-sub.tracks:
					if tr.ID() != name+"-video" {
						t.Fatalf("got track %q, want %q", tr.ID(), name+"-video")
					}
				case <-time.After(10 * time.Second):
					t.Fatalf("no track from %s", name)
				}
			}
			if got := sub.offers.Load(); got != 3 {
				t.Errorf("%d offers, want 3", got)
			}
		})
	}
}
