package pioncheck_test

import (
	"net/netip"
	"testing"
	"time"

	"github.com/mengelbart/netsim"
	"github.com/mengelbart/netsim/delay"
	"github.com/mengelbart/netsim/ratelimit"
	"github.com/pion/ice/v4"
	pion "github.com/pion/webrtc/v4"
)

// simNet is a simulated network between Pion clients and a relay. The
// signaling WebSocket stays on loopback.
type simNet struct {
	net  *netsim.Net
	next byte
}

// newSimNet returns a network with the given one-way delay per direction. The
// clients share a downlink of the given bitrate, 0 for unlimited.
func newSimNet(t *testing.T, oneWay time.Duration, downlink float64) *simNet {
	t.Helper()
	up := []netsim.Node{netsim.NewQueueNode(delay.NewQueue(oneWay))}
	var down []netsim.Node
	if downlink > 0 {
		down = append(down, netsim.NewQueueNode(ratelimit.NewQueue(downlink, 1500, 30_000, false)))
	}
	down = append(down, netsim.NewQueueNode(delay.NewQueue(oneWay)))
	n := netsim.NewNet(up, down)
	t.Cleanup(func() { _ = n.Close() })
	return &simNet{net: n, next: 2}
}

// relay starts a relay at 10.0.0.1:4443.
func (s *simNet) relay(t *testing.T, gcc bool) *testRelay {
	t.Helper()
	pc, err := s.net.NIC(netsim.RightLocation, netip.MustParseAddr("10.0.0.1")).ListenPacket("udp", "10.0.0.1:4443")
	if err != nil {
		t.Fatal(err)
	}
	return newTestRelayOn(t, pc, gcc)
}

// client joins a room with a client that has its own address.
func (s *simNet) client(t *testing.T, r *testRelay, room, name string) *testClient {
	t.Helper()
	addr := netip.AddrFrom4([4]byte{10, 0, 0, s.next})
	s.next++
	pc, err := s.net.NIC(netsim.LeftLocation, addr).ListenPacket("udp", netip.AddrPortFrom(addr, 5000).String())
	if err != nil {
		t.Fatal(err)
	}
	mux := ice.NewUDPMuxDefault(ice.UDPMuxParams{UDPConn: pc})
	t.Cleanup(func() { _ = mux.Close() })
	var se pion.SettingEngine
	se.SetICEUDPMux(mux)
	return newTestClientWith(t, r, room, name, se)
}

// TestNetsimConnect checks that Pion clients publish and subscribe over a
// simulated network and see its round-trip time.
func TestNetsimConnect(t *testing.T) {
	const oneWay = 25 * time.Millisecond
	n := newSimNet(t, oneWay, 0)
	r := n.relay(t, true)
	alice := n.client(t, r, "room", "alice")
	bob := n.client(t, r, "room", "bob")
	done := make(chan struct{})
	defer close(done)
	alice.publishVP8("cam", nil, done)
	var rcv received
	go rcv.read(awaitTrack(t, bob))
	waitFor(t, "media at bob", 10*time.Second, func() bool { return rcv.count.Load() >= 30 })

	bob.mu.Lock()
	sub := bob.sub
	bob.mu.Unlock()
	pair, err := sub.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
	if err != nil || pair == nil {
		t.Fatalf("selected candidate pair %v, %v", pair, err)
	}
	if l, r := pair.Local.Address, pair.Remote.Address; l != "10.0.0.3" || r != "10.0.0.1" {
		t.Errorf("bob connected from %s to %s, want 10.0.0.3 to 10.0.0.1", l, r)
	}
	var rtt time.Duration
	for _, s := range sub.GetStats() {
		if p, ok := s.(pion.ICECandidatePairStats); ok && p.Nominated {
			rtt = time.Duration(p.CurrentRoundTripTime * float64(time.Second))
		}
	}
	if rtt < 2*oneWay || rtt > 4*oneWay {
		t.Errorf("RTT %v, want about %v", rtt, 2*oneWay)
	}
}

// TestNetsimSimulcastSwitchUp checks that a subscriber paced by GCC reaches
// the highest layer at different round-trip times.
func TestNetsimSimulcastSwitchUp(t *testing.T) {
	for _, rtt := range []time.Duration{50 * time.Millisecond, 200 * time.Millisecond} {
		t.Run(rtt.String(), func(t *testing.T) {
			t.Parallel()
			n := newSimNet(t, rtt/2, 0)
			r := n.relay(t, true)
			rcv := startSimulcast(t, r, n.client(t, r, "room", "alice"), n.client(t, r, "room", "bob"))
			waitFor(t, "switch to the highest layer", 20*time.Second, func() bool { return rcv.layer.Load() == 2 })
		})
	}
}

// TestNetsimSimulcastBottleneck checks that a subscriber paced by GCC settles
// on the middle layer if its downlink is too slow for the highest one.
func TestNetsimSimulcastBottleneck(t *testing.T) {
	const (
		downlink = 1_200_000
		hold     = 15 * time.Second
	)
	for _, rtt := range []time.Duration{50 * time.Millisecond, 200 * time.Millisecond} {
		t.Run(rtt.String(), func(t *testing.T) {
			t.Parallel()
			n := newSimNet(t, rtt/2, downlink)
			r := n.relay(t, true)
			rcv := startSimulcast(t, r, n.client(t, r, "room", "alice"), n.client(t, r, "room", "bob"))
			waitFor(t, "switch to the middle layer", 20*time.Second, func() bool { return rcv.layer.Load() == 1 })
			before := rcv.count.Load()
			for end := time.Now().Add(hold); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
				if l := rcv.layer.Load(); l != 1 {
					t.Fatalf("switched to layer %d, want to stay on 1", l)
				}
			}
			// The middle layer has 3 packets in each of about 30 frames per second.
			if got, want := rcv.count.Load()-before, int64(hold.Seconds()*90*0.9); got < want {
				t.Errorf("got %d packets on the middle layer in %v, want at least %d", got, hold, want)
			}
		})
	}
}
