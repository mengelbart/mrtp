package pioncheck_test

import (
	"net"
	"sync"
	"testing"
	"time"

	"github.com/mengelbart/netsim"
	"github.com/mengelbart/rtc/media/feedback"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	pion "github.com/pion/webrtc/v4"
)

// ccfbConn is the network connection of a Pion client that reports the RTP
// packets it receives with CCFB including their ECN codepoints, which Pion's
// own reports lack.
type ccfbConn struct {
	net.PacketConn
	sim *netsim.PacketConn

	mu  sync.Mutex
	rec *feedback.Recorder
}

func newCCFBConn(t *testing.T, pc *netsim.PacketConn) *ccfbConn {
	t.Helper()
	rec, err := feedback.New(feedback.Config{Format: feedback.CCFB, SenderSSRC: 1})
	if err != nil {
		t.Fatal(err)
	}
	return &ccfbConn{PacketConn: pc, sim: pc, rec: rec}
}

// ReadFrom records RTP packets. SRTP leaves their header in the clear.
func (c *ccfbConn) ReadFrom(b []byte) (int, net.Addr, error) {
	n, addr, ecn, err := c.sim.ReadFromECN(b)
	// RTCP packet types overlap with the payload types 64 to 95 (RFC 5761).
	if err == nil && n >= 12 && b[0]>>6 == 2 && (b[1]&0x7f < 64 || b[1]&0x7f > 95) {
		c.mu.Lock()
		_ = c.rec.Record(b[:n], time.Now(), uint8(ecn))
		c.mu.Unlock()
	}
	return n, addr, err
}

func (c *ccfbConn) poll() []rtcp.Packet {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rec.Poll(time.Now())
}

// configure is a pionConfig that negotiates CCFB and sends the reports.
func (c *ccfbConn) configure(m *pion.MediaEngine, ir *interceptor.Registry) error {
	for _, kind := range []pion.RTPCodecType{pion.RTPCodecTypeVideo, pion.RTPCodecTypeAudio} {
		m.RegisterFeedback(pion.RTCPFeedback{Type: pion.TypeRTCPFBACK, Parameter: "ccfb"}, kind)
	}
	ir.Add(c)
	return nil
}

// NewInterceptor implements interceptor.Factory.
func (c *ccfbConn) NewInterceptor(string) (interceptor.Interceptor, error) {
	return &ccfbSender{conn: c, done: make(chan struct{})}, nil
}

// ccfbSender writes the reports of a ccfbConn.
type ccfbSender struct {
	interceptor.NoOp
	conn *ccfbConn
	once sync.Once
	done chan struct{}
}

func (s *ccfbSender) BindRTCPWriter(w interceptor.RTCPWriter) interceptor.RTCPWriter {
	go func() {
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-s.done:
				return
			case <-tick.C:
			}
			for _, p := range s.conn.poll() {
				_, _ = w.Write([]rtcp.Packet{p}, interceptor.Attributes{})
			}
		}
	}()
	return w
}

func (s *ccfbSender) Close() error {
	s.once.Do(func() { close(s.done) })
	return nil
}
