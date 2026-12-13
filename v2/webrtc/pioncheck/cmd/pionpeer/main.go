// Command pionpeer is a pion/webrtc subscriber of the relay's signaling
// protocol for scripted runs. It joins a room, receives every track, writes
// video to files and answers commands on stdin, one per line:
//
//	stats  print the stats as one JSON line, shaped like the test page's mrtpStats
//	leave  close the signaling and peer connections
//
// Video frames count as decoded when ffprobe decodes them from the written
// files. Logs go to stderr.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	mwebrtc "github.com/mengelbart/mrtp/v2/webrtc"
	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	pion "github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media/h264writer"
	"github.com/pion/webrtc/v4/pkg/media/ivfwriter"
	"golang.org/x/net/websocket"
)

func main() {
	relayURL := flag.String("relay", "ws://127.0.0.1:8080/ws", "signaling WebSocket URL")
	origin := flag.String("origin", "http://localhost:8081", "Origin header of the WebSocket")
	room := flag.String("room", "test", "room to join")
	name := flag.String("name", "pion", "participant name")
	out := flag.String("out", ".", "directory for the received video")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	p, err := newPeer(*relayURL, *origin, *room, *name, *out, log)
	if err != nil {
		log.Error("join", "err", err)
		os.Exit(1)
	}
	enc := json.NewEncoder(os.Stdout)
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		switch cmd := strings.TrimSpace(sc.Text()); cmd {
		case "stats":
			_ = enc.Encode(p.stats())
		case "leave":
			p.close()
			_ = enc.Encode(map[string]bool{"ok": true})
		default:
			_ = enc.Encode(map[string]string{"error": "unknown command " + cmd})
		}
	}
	p.close()
}

// peer is one participant that only subscribes.
type peer struct {
	ws   *websocket.Conn
	api  *pion.API
	name string
	out  string
	log  *slog.Logger

	mu     sync.Mutex
	pc     *pion.PeerConnection
	tracks []*track
	// active holds the mids the latest subscribe offer sends on.
	active map[string]bool
	joined bool
}

func newPeer(relayURL, origin, room, name, out string, log *slog.Logger) (*peer, error) {
	ws, err := websocket.Dial(relayURL, "", origin)
	if err != nil {
		return nil, err
	}
	var se pion.SettingEngine
	se.SetIncludeLoopbackCandidate(true)
	se.SetInterfaceFilter(func(name string) bool {
		ifc, err := net.InterfaceByName(name)
		return err == nil && ifc.Flags&net.FlagLoopback != 0
	})
	se.SetNetworkTypes([]pion.NetworkType{pion.NetworkTypeUDP4})
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	m := &pion.MediaEngine{}
	if err := m.RegisterDefaultCodecs(); err != nil {
		return nil, err
	}
	ir := &interceptor.Registry{}
	if err := pion.RegisterDefaultInterceptors(m, ir); err != nil {
		return nil, err
	}
	p := &peer{
		ws:     ws,
		api:    pion.NewAPI(pion.WithSettingEngine(se), pion.WithMediaEngine(m), pion.WithInterceptorRegistry(ir)),
		name:   name,
		out:    out,
		log:    log,
		active: map[string]bool{},
	}
	if err := websocket.JSON.Send(ws, mwebrtc.Message{Type: mwebrtc.TypeJoin, Room: room, Participant: name}); err != nil {
		return nil, err
	}
	var joined mwebrtc.Message
	if err := websocket.JSON.Receive(ws, &joined); err != nil {
		return nil, err
	}
	if joined.Type != mwebrtc.TypeJoined {
		return nil, fmt.Errorf("join answered with %s %s", joined.Type, joined.Error)
	}
	p.joined = true
	log.Info("joined", "room", room, "participant", joined.Participant)
	go p.read()
	return p, nil
}

func (p *peer) close() {
	_ = p.ws.Close()
	p.mu.Lock()
	pc := p.pc
	p.joined = false
	p.active = map[string]bool{}
	p.mu.Unlock()
	if pc != nil {
		_ = pc.Close()
	}
}

func (p *peer) read() {
	for {
		var m mwebrtc.Message
		if err := websocket.JSON.Receive(p.ws, &m); err != nil {
			return
		}
		switch m.Type {
		case mwebrtc.TypeSubscribeOffer:
			if err := p.answer(m.SDP); err != nil {
				p.log.Error("subscribe offer", "err", err)
			}
		case mwebrtc.TypeError:
			p.log.Error("relay error", "err", m.Error)
		}
	}
}

func (p *peer) answer(offer string) error {
	p.mu.Lock()
	pc := p.pc
	p.mu.Unlock()
	if pc == nil {
		var err error
		if pc, err = p.api.NewPeerConnection(pion.Configuration{}); err != nil {
			return err
		}
		pc.OnTrack(p.onTrack)
		pc.OnICEConnectionStateChange(func(s pion.ICEConnectionState) { p.log.Info("subscribe ice", "state", s) })
		p.mu.Lock()
		p.pc = pc
		p.mu.Unlock()
	}
	var d sdp.SessionDescription
	if err := d.UnmarshalString(offer); err != nil {
		return err
	}
	active := map[string]bool{}
	for _, md := range d.MediaDescriptions {
		mid, _ := md.Attribute("mid")
		_, sendonly := md.Attribute("sendonly")
		_, sendrecv := md.Attribute("sendrecv")
		active[mid] = md.MediaName.Port.Value != 0 && (sendonly || sendrecv)
	}
	p.mu.Lock()
	p.active = active
	p.mu.Unlock()
	if err := pc.SetRemoteDescription(pion.SessionDescription{Type: pion.SDPTypeOffer, SDP: offer}); err != nil {
		return err
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return err
	}
	gathered := pion.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		return err
	}
	<-gathered
	return websocket.JSON.Send(p.ws, mwebrtc.Message{Type: mwebrtc.TypeSubscribeAnswer, SDP: pc.LocalDescription().SDP})
}

func (p *peer) onTrack(tr *pion.TrackRemote, recv *pion.RTPReceiver) {
	var mid string
	p.mu.Lock()
	if p.pc != nil {
		for _, t := range p.pc.GetTransceivers() {
			if t.Receiver() == recv {
				mid = t.Mid()
			}
		}
	}
	p.mu.Unlock()
	mime := tr.Codec().MimeType
	t := &track{
		from:  tr.StreamID(),
		mid:   mid,
		kind:  tr.Kind().String(),
		codec: mime[strings.Index(mime, "/")+1:],
	}
	p.log.Info("track", "from", t.from, "id", tr.ID(), "mid", mid, "codec", mime)
	if t.kind == "video" {
		w, file, err := p.writer(t, tr.ID())
		if err != nil {
			p.log.Error("video writer", "err", err)
		}
		t.w, t.file = w, file
	}
	p.mu.Lock()
	p.tracks = append(p.tracks, t)
	p.mu.Unlock()
	go t.read(tr)
	go t.measure()
}

// rtpWriter is a pion media writer.
type rtpWriter interface {
	WriteRTP(*rtp.Packet) error
	Close() error
}

func (p *peer) writer(t *track, id string) (rtpWriter, string, error) {
	base := filepath.Join(p.out, fmt.Sprintf("%s-%s-%s-%s", p.name, t.from, id, t.mid))
	if strings.EqualFold(t.codec, "h264") {
		w, err := h264writer.New(base + ".h264")
		return w, base + ".h264", err
	}
	w, err := ivfwriter.New(base+".ivf", ivfwriter.WithCodec("video/"+t.codec))
	return w, base + ".ivf", err
}

// track is one received track.
type track struct {
	from, mid, kind, codec string
	w                      rtpWriter
	file                   string

	mu        sync.Mutex
	bytes     int64
	frames    int64
	ended     bool
	fps, kbps float64
}

func (t *track) read(tr *pion.TrackRemote) {
	defer func() {
		t.mu.Lock()
		t.ended = true
		if t.w != nil {
			_ = t.w.Close()
		}
		t.mu.Unlock()
	}()
	for {
		pkt, _, err := tr.ReadRTP()
		if err != nil {
			return
		}
		t.mu.Lock()
		t.bytes += int64(len(pkt.Payload))
		if pkt.Marker || t.kind == "audio" {
			t.frames++
		}
		if t.w != nil {
			_ = t.w.WriteRTP(pkt)
		}
		t.mu.Unlock()
	}
}

// measure updates fps and kbps once a second until the track ends.
func (t *track) measure() {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var bytes, frames int64
	last := time.Now()
	for now := range tick.C {
		t.mu.Lock()
		d := now.Sub(last).Seconds()
		t.fps = float64(t.frames-frames) / d
		t.kbps = float64(t.bytes-bytes) * 8 / 1000 / d
		bytes, frames, last = t.bytes, t.frames, now
		ended := t.ended
		t.mu.Unlock()
		if ended {
			return
		}
	}
}

// trackStats mirrors the test page's per-track stats.
type trackStats struct {
	Kind          string `json:"kind"`
	Codec         string `json:"codec"`
	Kbps          int    `json:"kbps"`
	FPS           int    `json:"fps,omitempty"`
	FramesDecoded int    `json:"framesDecoded,omitempty"`
	FramesRecv    int64  `json:"framesReceived,omitempty"`
	Width         int    `json:"width,omitempty"`
	Height        int    `json:"height,omitempty"`
}

type stats struct {
	Participant string                  `json:"participant"`
	Joined      bool                    `json:"joined"`
	Out         []trackStats            `json:"out"`
	In          map[string][]trackStats `json:"in"`
}

func (p *peer) stats() stats {
	p.mu.Lock()
	st := stats{Participant: p.name, Joined: p.joined, Out: []trackStats{}, In: map[string][]trackStats{}}
	var tracks []*track
	for _, t := range p.tracks {
		if p.active[t.mid] {
			tracks = append(tracks, t)
		}
	}
	p.mu.Unlock()
	// Of several tracks on one mid, the newest is current.
	latest := map[string]*track{}
	for _, t := range tracks {
		latest[t.mid] = t
	}
	var wg sync.WaitGroup
	results := make([]trackStats, len(tracks))
	for i, t := range tracks {
		if latest[t.mid] != t {
			continue
		}
		wg.Go(func() {
			t.mu.Lock()
			s := trackStats{Kind: t.kind, Codec: t.codec, Kbps: int(t.kbps)}
			if t.kind == "video" {
				s.FPS, s.FramesRecv = int(t.fps+0.5), t.frames
			}
			file := t.file
			t.mu.Unlock()
			if file != "" {
				s.FramesDecoded, s.Width, s.Height = decoded(file)
			}
			results[i] = s
		})
	}
	wg.Wait()
	for i, t := range tracks {
		if latest[t.mid] == t {
			st.In[t.from] = append(st.In[t.from], results[i])
		}
	}
	return st
}

// decoded returns the number of frames ffprobe decodes from a video file and
// the size of the last one.
func decoded(file string) (frames, width, height int) {
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "frame=width,height", "-of", "json", file).Output()
	if err != nil {
		return 0, 0, 0
	}
	var r struct {
		Frames []struct {
			Width  int `json:"width"`
			Height int `json:"height"`
		} `json:"frames"`
	}
	if json.Unmarshal(out, &r) != nil || len(r.Frames) == 0 {
		return 0, 0, 0
	}
	last := r.Frames[len(r.Frames)-1]
	return len(r.Frames), last.Width, last.Height
}
