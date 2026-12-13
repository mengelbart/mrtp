package webrtc

import (
	"sync"

	"golang.org/x/net/websocket"
)

// Message types of the signaling protocol. A client sends join first, then a
// publish-offer for each publication, unpublish to end it, and a
// subscribe-answer for each subscribe-offer of the server.
const (
	TypeJoin            = "join"
	TypeJoined          = "joined"
	TypePublishOffer    = "publish-offer"
	TypePublishAnswer   = "publish-answer"
	TypeUnpublish       = "unpublish"
	TypeSubscribeOffer  = "subscribe-offer"
	TypeSubscribeAnswer = "subscribe-answer"
	TypeCandidate       = "candidate"
	TypeError           = "error"
)

// Targets of a candidate message.
const (
	TargetPublish   = "publish"
	TargetSubscribe = "subscribe"
)

// Message is one JSON signaling message.
type Message struct {
	Type string `json:"type"`
	// Room and Participant are set in join. joined carries the participant
	// name the server assigned, if the client left it empty.
	Room        string        `json:"room,omitempty"`
	Participant string        `json:"participant,omitempty"`
	SDP         string        `json:"sdp,omitempty"`
	Target      string        `json:"target,omitempty"`
	Candidate   *ICECandidate `json:"candidate,omitempty"`
	Error       string        `json:"error,omitempty"`
}

// ICECandidate mirrors RTCIceCandidateInit. An empty Candidate marks the end
// of candidates.
type ICECandidate struct {
	Candidate        string  `json:"candidate"`
	SDPMid           *string `json:"sdpMid,omitempty"`
	SDPMLineIndex    *uint16 `json:"sdpMLineIndex,omitempty"`
	UsernameFragment *string `json:"usernameFragment,omitempty"`
}

// peer is the signaling connection of one client.
type peer struct {
	conn *websocket.Conn
	mu   sync.Mutex
}

func (p *peer) send(m Message) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return websocket.JSON.Send(p.conn, m)
}

func (p *peer) close() error { return p.conn.Close() }
