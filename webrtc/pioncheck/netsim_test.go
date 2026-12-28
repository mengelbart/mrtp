package pioncheck_test

import (
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mengelbart/cca"
	"github.com/mengelbart/cca/registry"
	mwebrtc "github.com/mengelbart/mrtp/webrtc"
	"github.com/mengelbart/netsim"
	"github.com/mengelbart/netsim/codel"
	"github.com/mengelbart/netsim/delay"
	"github.com/mengelbart/netsim/ratelimit"
	"github.com/mengelbart/rtc/transport"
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
	if downlink == 0 {
		return newSimNetQueue(t, oneWay, nil)
	}
	return newSimNetQueue(t, oneWay, ratelimit.NewQueue(downlink, 1500, 30_000, false))
}

// newSimNetQueue is newSimNet with the queue of the downlink, nil for
// unlimited.
func newSimNetQueue(t *testing.T, oneWay time.Duration, downlink netsim.Queue) *simNet {
	t.Helper()
	up := []netsim.Node{netsim.NewQueueNode(delay.NewQueue(oneWay))}
	var down []netsim.Node
	if downlink != nil {
		down = append(down, netsim.NewQueueNode(downlink))
	}
	down = append(down, netsim.NewQueueNode(delay.NewQueue(oneWay)))
	n := netsim.NewNet(up, down)
	t.Cleanup(func() { _ = n.Close() })
	return &simNet{net: n, next: 2}
}

// relay starts a relay at 10.0.0.1:4443.
func (s *simNet) relay(t *testing.T, gcc bool, mods ...func(*mwebrtc.Config)) *testRelay {
	t.Helper()
	pc, err := s.net.NIC(netsim.RightLocation, netip.MustParseAddr("10.0.0.1")).ListenPacket("udp", "10.0.0.1:4443")
	if err != nil {
		t.Fatal(err)
	}
	return newTestRelayOn(t, pc, gcc, mods...)
}

// client joins a room with a client that has its own address.
func (s *simNet) client(t *testing.T, r *testRelay, room, name string, cfgs ...pionConfig) *testClient {
	t.Helper()
	return s.clientOn(t, r, room, name, s.listen(t), cfgs...)
}

// listen returns the connection of a new client address.
func (s *simNet) listen(t *testing.T) *netsim.PacketConn {
	t.Helper()
	addr := netip.AddrFrom4([4]byte{10, 0, 0, s.next})
	s.next++
	pc, err := s.net.NIC(netsim.LeftLocation, addr).ListenPacket("udp", netip.AddrPortFrom(addr, 5000).String())
	if err != nil {
		t.Fatal(err)
	}
	return pc
}

// clientOn is client with the media transport on pc.
func (s *simNet) clientOn(t *testing.T, r *testRelay, room, name string, pc net.PacketConn, cfgs ...pionConfig) *testClient {
	t.Helper()
	mux := ice.NewUDPMuxDefault(ice.UDPMuxParams{UDPConn: pc})
	t.Cleanup(func() { _ = mux.Close() })
	var se pion.SettingEngine
	se.SetICEUDPMux(mux)
	return newTestClientWith(t, r, room, name, se, cfgs...)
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

// ceCounter counts the CE events a controller gets.
type ceCounter struct {
	cca.Controller
	events *atomic.Int64
}

func (c ceCounter) OnECNCE(largestAcked uint64) {
	c.events.Add(1)
	c.Controller.OnECNCE(largestAcked)
}

// TestNetsimECN checks that CE marks of a CoDel bottleneck reach the
// controller of a subscriber that sends CCFB, and that the relay reports the
// ECN codepoints of a publisher's packets.
func TestNetsimECN(t *testing.T) {
	for _, tc := range []struct {
		name string
		ecn  transport.ECN
	}{{"ect0", transport.ECNECT0}, {"not-ect", transport.ECNNotECT}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			queue := codel.NewQueue(1_200_000, 1500, 30_000, codel.WithECN())
			n := newSimNetQueue(t, 25*time.Millisecond, queue)
			var events atomic.Int64
			r := n.relay(t, true, func(cfg *mwebrtc.Config) {
				cfg.ECN = tc.ecn
				cfg.Controller = func(cfg cca.Config) cca.Controller {
					c, _ := registry.New("gcc", cfg)
					return ceCounter{c, &events}
				}
			})
			alicePC := n.listen(t)
			alicePC.SetECN(netsim.ECN(tc.ecn))
			alice := n.clientOn(t, r, "room", "alice", alicePC, pion.ConfigureCongestionControlFeedback)
			bobPC := newCCFBConn(t, n.listen(t))
			bob := n.clientOn(t, r, "room", "bob", bobPC, bobPC.configure)
			rcv := startSimulcast(t, r, alice, bob)
			waitFor(t, "switch to the middle layer", 20*time.Second, func() bool { return rcv.layer.Load() == 1 })
			before := rcv.count.Load()
			time.Sleep(15 * time.Second)

			ect := tc.ecn != transport.ECNNotECT
			t.Logf("%d packets, %d marks, %d drops, %d CE events", rcv.count.Load()-before, queue.Marks(), queue.Drops(), events.Load())
			if got := queue.Marks() > 0; got != ect {
				t.Errorf("queue marked %d packets, want some: %v", queue.Marks(), ect)
			}
			if got := events.Load() > 0; got != ect {
				t.Errorf("controller got %d CE events, want some: %v", events.Load(), ect)
			}
			if alice.ccfbs.Load() == 0 {
				t.Error("publisher got no CCFB")
			}
			if got := alice.ects.Load() > 0; got != ect {
				t.Errorf("publisher got %d reports of ECT(0), want some: %v", alice.ects.Load(), ect)
			}
		})
	}
}
