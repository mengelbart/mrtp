package moq

import (
	"context"
	"errors"
	"sync"

	"github.com/mengelbart/moqtransport"
	"github.com/quic-go/quic-go"
)

// conn adapts a QUIC connection to moqtransport.Connection. It opens unidirectional
// streams blocking on the peer's stream limit, and hands the QUIC stream behind
// each subgroup to the caller of openSubgroup, so it can set deadlines and
// reset the stream.
type conn struct {
	qc          *quic.Conn
	perspective moqtransport.Perspective

	// openMu serializes openSubgroup, so last is the stream it opened.
	openMu sync.Mutex
	last   *quic.SendStream
}

func newConn(qc *quic.Conn, p moqtransport.Perspective) *conn {
	return &conn{qc: qc, perspective: p}
}

// openSubgroup opens a subgroup on pub, a subscription of this connection's
// session, and returns it with its QUIC stream.
func (c *conn) openSubgroup(pub moqtransport.Publisher, groupID uint64) (*moqtransport.Subgroup, *quic.SendStream, error) {
	c.openMu.Lock()
	defer c.openMu.Unlock()
	c.last = nil
	sg, err := pub.OpenSubgroup(groupID, 0, 0)
	if err != nil {
		return nil, nil, err
	}
	if c.last == nil {
		return nil, nil, errors.New("moq: subgroup opened no stream")
	}
	return sg, c.last, nil
}

func (c *conn) AcceptStream(ctx context.Context) (moqtransport.Stream, error) {
	s, err := c.qc.AcceptStream(ctx)
	if err != nil {
		return nil, err
	}
	return stream{s}, nil
}

func (c *conn) AcceptUniStream(ctx context.Context) (moqtransport.ReceiveStream, error) {
	s, err := c.qc.AcceptUniStream(ctx)
	if err != nil {
		return nil, err
	}
	return receiveStream{s}, nil
}

func (c *conn) OpenStream() (moqtransport.Stream, error) {
	s, err := c.qc.OpenStream()
	if err != nil {
		return nil, err
	}
	return stream{s}, nil
}

func (c *conn) OpenStreamSync(ctx context.Context) (moqtransport.Stream, error) {
	s, err := c.qc.OpenStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	return stream{s}, nil
}

// OpenUniStream waits for the peer's stream limit, until the connection ends.
func (c *conn) OpenUniStream() (moqtransport.SendStream, error) {
	return c.OpenUniStreamSync(c.qc.Context())
}

func (c *conn) OpenUniStreamSync(ctx context.Context) (moqtransport.SendStream, error) {
	s, err := c.qc.OpenUniStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	c.last = s
	return sendStream{s}, nil
}

func (c *conn) SendDatagram(b []byte) error { return c.qc.SendDatagram(b) }

// ReceiveDatagram blocks until ctx ends on a connection without datagram
// support, as moqtransport ends the session on any error.
func (c *conn) ReceiveDatagram(ctx context.Context) ([]byte, error) {
	if !c.qc.ConnectionState().SupportsDatagrams.Local {
		<-ctx.Done()
		return nil, context.Cause(ctx)
	}
	return c.qc.ReceiveDatagram(ctx)
}

func (c *conn) CloseWithError(code uint64, msg string) error {
	return c.qc.CloseWithError(quic.ApplicationErrorCode(code), msg)
}

func (c *conn) Context() context.Context              { return c.qc.Context() }
func (c *conn) Protocol() moqtransport.Protocol       { return moqtransport.ProtocolQUIC }
func (c *conn) Perspective() moqtransport.Perspective { return c.perspective }

type stream struct{ s *quic.Stream }

func (s stream) Read(p []byte) (int, error)  { return s.s.Read(p) }
func (s stream) Write(p []byte) (int, error) { return s.s.Write(p) }
func (s stream) Close() error                { return s.s.Close() }
func (s stream) Reset(code uint32)           { s.s.CancelWrite(quic.StreamErrorCode(code)) }
func (s stream) Stop(code uint32)            { s.s.CancelRead(quic.StreamErrorCode(code)) }
func (s stream) StreamID() uint64            { return uint64(s.s.StreamID()) }

type sendStream struct{ s *quic.SendStream }

func (s sendStream) Write(p []byte) (int, error) { return s.s.Write(p) }
func (s sendStream) Close() error                { return s.s.Close() }
func (s sendStream) Reset(code uint32)           { s.s.CancelWrite(quic.StreamErrorCode(code)) }
func (s sendStream) StreamID() uint64            { return uint64(s.s.StreamID()) }

type receiveStream struct{ s *quic.ReceiveStream }

func (s receiveStream) Read(p []byte) (int, error) { return s.s.Read(p) }
func (s receiveStream) Stop(code uint32)           { s.s.CancelRead(quic.StreamErrorCode(code)) }
func (s receiveStream) StreamID() uint64           { return uint64(s.s.StreamID()) }
