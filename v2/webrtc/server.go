// Package webrtc is the relay's WebRTC adapter, built on the public packages
// of github.com/mengelbart/webrtc-go.
//
// Clients connect to a signaling WebSocket and join a room. Each client has
// two ICE-lite connections: a publisher connection the client offers, and a
// subscriber connection the server offers. Every track a client publishes is
// forwarded to the other clients of its room, and published in the relay as
// namespace room/participant with the msid track id as name.
//
// Simulcast layers are expected in a=simulcast in order of increasing
// quality. Each subscriber connection is paced by its own cca controller, and
// its rate selects the layer of each video track. A client that publishes
// again replaces its earlier publication and needs a new publisher
// connection.
package webrtc

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mengelbart/cca/rtpcc"
	"github.com/mengelbart/mrtp/v2/pipeline"
	"github.com/mengelbart/mrtp/v2/relay"
	"github.com/mengelbart/webrtc-go/transport"
	"golang.org/x/net/websocket"
)

// Protocol is the relay.Session protocol name of WebRTC clients.
const Protocol = "webrtc"

// Config configures a Server.
type Config struct {
	Relay *relay.Relay
	// Transport configures the connections of all clients. Mux is required.
	// A nil Certificate is replaced by one generated for the server.
	Transport transport.Config
	// Controller creates the congestion controller of each subscriber
	// connection. Nil sends unpaced.
	Controller rtpcc.NewControllerFunc
	// Cache bounds the RTP cache of each layer of a published track.
	Cache pipeline.CacheConfig
	// JoinMaxAge is how long ago a layer's newest group may have started
	// for a new subscriber to start at it. Older, the subscriber waits for
	// the next group and asks for a keyframe. Default 500ms, negative always
	// starts at the newest group.
	JoinMaxAge time.Duration
	// Origins are the web origins allowed to open the signaling WebSocket,
	// "*" allows any. Requests without Origin and from the server's own host
	// are always allowed.
	Origins []string
	// Logger defaults to slog.Default.
	Logger *slog.Logger
}

// Server serves WebRTC clients over the signaling WebSocket.
type Server struct {
	cfg Config
	log *slog.Logger

	// mu guards the rooms, their clients and each client's publisher.
	mu    sync.Mutex
	rooms map[string]*room
}

type room struct {
	name    string
	clients map[string]*client
}

// NewServer returns a Server over cfg.Relay.
func NewServer(cfg Config) (*Server, error) {
	if cfg.Relay == nil {
		return nil, errors.New("webrtc: Config.Relay is required")
	}
	if cfg.Transport.Mux == nil {
		return nil, errors.New("webrtc: Config.Transport.Mux is required")
	}
	if cfg.JoinMaxAge == 0 {
		cfg.JoinMaxAge = defaultJoinMaxAge
	}
	if cfg.Transport.Certificate == nil {
		cert, err := transport.GenerateCertificate()
		if err != nil {
			return nil, err
		}
		cfg.Transport.Certificate = cert
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Server{cfg: cfg, log: log, rooms: map[string]*room{}}, nil
}

// ServeHTTP serves the signaling WebSocket.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	websocket.Server{Handshake: s.checkOrigin, Handler: s.serveWS}.ServeHTTP(w, r)
}

func (s *Server) checkOrigin(_ *websocket.Config, r *http.Request) error {
	origin := r.Header.Get("Origin")
	if origin == "" || slices.Contains(s.cfg.Origins, "*") || slices.Contains(s.cfg.Origins, origin) {
		return nil
	}
	if u, err := url.Parse(origin); err == nil && u.Host == r.Host {
		return nil
	}
	return fmt.Errorf("origin %q not allowed", origin)
}

func (s *Server) serveWS(conn *websocket.Conn) {
	p := &peer{conn: conn}
	defer p.close()
	var c *client
	for {
		var m Message
		if err := websocket.JSON.Receive(conn, &m); err != nil {
			if c != nil {
				_ = c.rs.Close(fmt.Errorf("webrtc: signaling closed: %w", err))
			}
			return
		}
		var err error
		switch {
		case c != nil:
			c.rs.Touch()
			err = c.handle(m)
		case m.Type == TypeJoin:
			c, err = s.join(p, m)
		default:
			err = errors.New("join first")
		}
		if err != nil {
			s.log.Warn("signaling", "type", m.Type, "err", err)
			if err := p.send(Message{Type: TypeError, Error: err.Error()}); err != nil {
				return
			}
			if c != nil {
				// Offer again what a failed answer left unnegotiated.
				c.sub.negotiate()
			}
		}
	}
}

// join adds a client to a room and subscribes it to the room's tracks.
func (s *Server) join(p *peer, m Message) (*client, error) {
	if m.Room == "" {
		return nil, errors.New("join without room")
	}
	name := m.Participant
	if name == "" {
		name = newID()
	}
	if !validName(name) {
		return nil, errors.New("participant name is not 1 to 64 SDP token characters without /")
	}
	rs, err := s.cfg.Relay.NewSession(Protocol)
	if err != nil {
		return nil, err
	}
	c := &client{
		srv:  s,
		peer: p,
		rs:   rs,
		room: m.Room,
		name: name,
		log:  s.log.With("session", rs.ID(), "room", m.Room, "participant", name),
	}
	conn, err := s.newConnection(c.log.With("transport", "subscribe"))
	if err != nil {
		_ = rs.Close(err)
		return nil, err
	}
	c.sub = newSubscriber(c, conn)
	if err := rs.OnClose(func() error {
		s.leave(c)
		if c.joined.Load() {
			return p.close()
		}
		return nil
	}); err != nil {
		conn.close()
		return nil, err
	}

	s.mu.Lock()
	r := s.rooms[m.Room]
	if r == nil {
		r = &room{name: m.Room, clients: map[string]*client{}}
		s.rooms[m.Room] = r
	}
	if r.clients[name] != nil {
		s.mu.Unlock()
		err := fmt.Errorf("participant %q is already in the room", name)
		_ = rs.Close(err)
		return nil, err
	}
	r.clients[name] = c
	for _, o := range r.clients {
		if o != c && o.pub != nil {
			c.sub.add(o.pub.upstreams())
		}
	}
	s.mu.Unlock()

	c.joined.Store(true)
	c.log.Info("joined")
	if err := p.send(Message{Type: TypeJoined, Room: m.Room, Participant: name}); err != nil {
		_ = rs.Close(err)
		return nil, err
	}
	c.sub.negotiate()
	return c, nil
}

// leave removes c from its room and closes its connections.
func (s *Server) leave(c *client) {
	s.mu.Lock()
	if r := s.rooms[c.room]; r != nil && r.clients[c.name] == c {
		delete(r.clients, c.name)
		if len(r.clients) == 0 {
			delete(s.rooms, c.room)
		}
	}
	pub := c.pub
	c.pub = nil
	subs := s.unsubscribeLocked(c.room, pub)
	s.mu.Unlock()

	for _, sub := range subs {
		sub.negotiate()
	}
	if pub != nil {
		pub.close()
	}
	c.sub.close()
	c.log.Info("left", "cause", c.rs.Err())
}

// unsubscribeLocked removes the tracks of pub from the subscribers of a room
// and returns them for renegotiation.
func (s *Server) unsubscribeLocked(roomName string, pub *publisher) []*subscriber {
	r := s.rooms[roomName]
	if pub == nil || r == nil {
		return nil
	}
	var subs []*subscriber
	for _, o := range r.clients {
		if o != pub.client {
			o.sub.remove(pub.upstreams())
			subs = append(subs, o.sub)
		}
	}
	return subs
}

func (s *Server) newConnection(log *slog.Logger) (*connection, error) {
	cfg := s.cfg.Transport
	cfg.Logger = log
	t, err := transport.New(cfg)
	if err != nil {
		return nil, err
	}
	c := &connection{t: t, ready: make(chan struct{}), closed: make(chan struct{})}
	t.OnStateChange(func(state transport.State) {
		log.Debug("transport state", "state", state)
		switch state {
		case transport.StateConnected:
			c.readyOnce.Do(func() { close(c.ready) })
		case transport.StateFailed, transport.StateClosed:
			c.closeOnce.Do(func() { close(c.closed) })
		}
	})
	return c, nil
}

// client is one signaling peer with its relay session.
type client struct {
	srv  *Server
	peer *peer
	rs   *relay.Session
	room string
	name string
	log  *slog.Logger
	sub  *subscriber
	// joined is set once the client is in its room. The end of its relay
	// session then closes the signaling connection.
	joined atomic.Bool

	// pub is guarded by srv.mu.
	pub *publisher
}

func (c *client) handle(m Message) error {
	switch m.Type {
	case TypePublishOffer:
		return c.publish(m.SDP)
	case TypeUnpublish:
		c.srv.mu.Lock()
		pub := c.pub
		c.srv.mu.Unlock()
		c.unpublish(pub, "unpublish message")
		return nil
	case TypeSubscribeAnswer:
		return c.sub.handleAnswer(m.SDP)
	case TypeCandidate:
		if m.Candidate == nil {
			return nil
		}
		if m.Target == TargetSubscribe {
			return c.sub.addCandidate(m.Candidate.Candidate)
		}
		c.srv.mu.Lock()
		pub := c.pub
		c.srv.mu.Unlock()
		if pub == nil {
			return nil
		}
		return pub.conn.t.AddRemoteCandidate(m.Candidate.Candidate)
	default:
		return fmt.Errorf("unexpected message type %q", m.Type)
	}
}

// publish answers a publish offer, replacing the client's earlier
// publication, and subscribes the room to the new tracks.
func (c *client) publish(raw string) error {
	o, err := parsePublishOffer(raw)
	if err != nil {
		return err
	}
	s := c.srv
	s.mu.Lock()
	old := c.pub
	s.mu.Unlock()
	c.unpublish(old, "replaced")

	pub, err := newPublisher(c, o)
	if err != nil {
		return err
	}
	answer, err := publishAnswer(o, pub.conn.t.LocalParameters())
	if err == nil {
		err = pub.start(o.remote)
	}
	if err == nil {
		err = c.peer.send(Message{Type: TypePublishAnswer, SDP: answer})
	}
	if err != nil {
		pub.close()
		return err
	}

	s.mu.Lock()
	r := s.rooms[c.room]
	if r == nil || r.clients[c.name] != c {
		s.mu.Unlock()
		pub.close()
		return relay.ErrSessionClosed
	}
	if pub.conn.isClosed() {
		s.mu.Unlock()
		pub.close()
		return errors.New("publisher connection closed")
	}
	c.pub = pub
	var subs []*subscriber
	for _, other := range r.clients {
		if other != c {
			other.sub.add(pub.upstreams())
			subs = append(subs, other.sub)
		}
	}
	s.mu.Unlock()
	for _, sub := range subs {
		sub.negotiate()
	}
	return nil
}

// unpublish ends pub if it is the client's current publication, and removes
// its tracks from the other clients of the room.
func (c *client) unpublish(pub *publisher, cause string) {
	if pub == nil {
		return
	}
	s := c.srv
	s.mu.Lock()
	if c.pub != pub {
		s.mu.Unlock()
		return
	}
	c.pub = nil
	subs := s.unsubscribeLocked(c.room, pub)
	s.mu.Unlock()

	pub.close()
	for _, sub := range subs {
		sub.negotiate()
	}
	c.log.Info("unpublished", "cause", cause)
}

// connection is one transport and its connection state.
type connection struct {
	t *transport.Conn
	// ready is closed once the transport first connects.
	ready     chan struct{}
	readyOnce sync.Once
	// closed is closed once the transport failed or closed.
	closed    chan struct{}
	closeOnce sync.Once
}

func (c *connection) isReady() bool {
	select {
	case <-c.ready:
		return true
	default:
		return false
	}
}

func (c *connection) isClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

func (c *connection) close() {
	_ = c.t.Close()
	c.closeOnce.Do(func() { close(c.closed) })
}

// validName reports whether name can be an msid stream id (RFC 8830), whose
// RFC 4566 token characters exclude /.
func validName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	for _, c := range []byte(name) {
		token := c == 0x21 || c >= 0x23 && c <= 0x27 || c == 0x2a || c == 0x2b ||
			c == 0x2d || c == 0x2e || c >= 0x30 && c <= 0x39 || c >= 0x41 && c <= 0x5a || c >= 0x5e && c <= 0x7e
		if !token {
			return false
		}
	}
	return true
}

func newID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
