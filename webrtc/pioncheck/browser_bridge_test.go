package pioncheck_test

import (
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

var browsers = flag.String("browsers", "", "comma-separated browsers for TestBrowserBridge: chrome, firefox")

// pageTrack is a received track in the test page's mrtpStats.
type pageTrack struct {
	Kind, Codec         string
	Width, Height, Lost int
	FramesDecoded       int
}

// hostIP returns an IPv4 address of the host that browsers gather candidates on.
func hostIP() string {
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && n.IP.IsGlobalUnicast() {
			return n.IP.String()
		}
	}
	return "127.0.0.1"
}

// freePort returns a port that was free for UDP and TCP on loopback.
func freePort(t *testing.T) string {
	t.Helper()
	for range 10 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := l.Addr().(*net.TCPAddr).Port
		_ = l.Close()
		if u, err := net.ListenUDP("udp", &net.UDPAddr{Port: port}); err == nil {
			_ = u.Close()
			return strconv.Itoa(port)
		}
	}
	t.Fatal("no free port")
	return ""
}

// runTool runs a command to its end and returns its output.
func runTool(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v\n%s", name, err, stderr.String())
	}
	return strings.TrimSpace(string(out))
}

// startMRTP runs an mrtp command until the returned function or the end of the
// test stops it. Its log is printed if the test fails.
func startMRTP(t *testing.T, bin string, args ...string) (stop func()) {
	t.Helper()
	var log strings.Builder
	cmd := exec.Command(bin, args...)
	cmd.Stdout, cmd.Stderr = &log, &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		_ = cmd.Process.Signal(os.Interrupt)
		kill := time.AfterFunc(5*time.Second, func() { _ = cmd.Process.Kill() })
		_ = cmd.Wait()
		kill.Stop()
		if t.Failed() {
			t.Logf("mrtp %s:\n%s", args[0], log.String())
		}
	}
	t.Cleanup(stop)
	return stop
}

// TestBrowserBridge checks in real browsers that a video track published over
// MoQ plays in the browser, and that a MoQ subscriber receives decodable video
// from a browser that publishes simulcast.
func TestBrowserBridge(t *testing.T) {
	if *browsers == "" {
		t.Skip("needs -browsers")
	}
	dir := t.TempDir()
	bin, video := filepath.Join(dir, "mrtp"), filepath.Join(dir, "source.ivf")
	runTool(t, filepath.Join("..", ".."), "go", "build", "-o", bin, "./cmd/mrtp")
	runTool(t, dir, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=30", "-t", "60",
		"-c:v", "libvpx", "-b:v", "800k", "-g", "60", "-deadline", "realtime", "-cpu-used", "8", video)
	for _, name := range strings.Split(*browsers, ",") {
		open := map[string]func(*testing.T, string) *browserPage{"chrome": openChrome, "firefox": openFirefox}[name]
		if open == nil {
			t.Fatalf("unknown browser %q", name)
		}
		t.Run(name, func(t *testing.T) { testBrowserBridge(t, open, bin, video) })
	}
}

func testBrowserBridge(t *testing.T, open func(*testing.T, string) *browserPage, bin, video string) {
	moqAddr, signaling := "127.0.0.1:"+freePort(t), "127.0.0.1:"+freePort(t)
	page := "localhost:" + freePort(t)
	startMRTP(t, bin, "relay", "-addr", moqAddr, "-webrtc-http", signaling, "-webrtc-udp", net.JoinHostPort(hostIP(), "0"),
		"-webrtc-loopback", "-webrtc-origins", "http://"+page)
	startMRTP(t, bin, "webpage", "-addr", page, "-relay", "ws://"+signaling+"/ws")
	for _, u := range []string{"http://" + page + "/config.json", "http://" + signaling + "/ws"} {
		waitFor(t, u, 10*time.Second, func() bool {
			resp, err := http.Get(u)
			if err == nil {
				_ = resp.Body.Close()
			}
			return err == nil
		})
	}
	startMRTP(t, bin, "moq-pub", "-relay", moqAddr, "-insecure", "-namespace", "room/bob", "-source", "ivf", "-file", video)

	q := url.Values{"room": {"room"}, "name": {"alice"}, "codec": {"VP8"}, "publish": {""}}
	alice := open(t, "http://"+page+"/?"+q.Encode())

	fromBob := func() (tr pageTrack) {
		var tracks []pageTrack
		alice.eval(t, "return window.mrtpStats.in.bob || []", &tracks)
		for _, x := range tracks {
			if x.Kind == "video" {
				tr = x
			}
		}
		return tr
	}
	waitFor(t, "video from MoQ in the browser", 20*time.Second, func() bool { return fromBob().FramesDecoded > 0 })

	// Firefox does not write the id of the MediaStreamTrack to its offer.
	var id string
	alice.eval(t, `return pubPC.localDescription.sdp.split("m=video")[1].match(/a=msid:\S+ (\S+)/)[1]`, &id)
	received := filepath.Join(t.TempDir(), "received.ivf")
	stop := startMRTP(t, bin, "moq-sub", "-relay", moqAddr, "-insecure", "-namespace", "room/alice",
		"-track", strings.Trim(id, "{}"), "-ivf", received)

	time.Sleep(5 * time.Second)
	before := fromBob()
	time.Sleep(10 * time.Second)
	after := fromBob()
	stop()

	frames := after.FramesDecoded - before.FramesDecoded
	t.Logf("MoQ to browser: %s %dx%d, %d frames decoded in 10 s, %d packets lost", after.Codec, after.Width, after.Height, frames, after.Lost)
	if after.Width != 640 || after.Height != 360 || frames < 200 {
		t.Errorf("MoQ to browser: %d frames of %dx%d decoded in 10 s, want at least 200 of 640x360", frames, after.Width, after.Height)
	}

	probe := runTool(t, "", "ffprobe", "-v", "error", "-count_frames", "-select_streams", "v:0",
		"-show_entries", "stream=codec_name,width,height,nb_read_frames", "-of", "csv=p=0", received)
	var width, height, decoded int
	if _, err := fmt.Sscanf(probe, "vp8,%d,%d,%d", &width, &height, &decoded); err != nil {
		t.Fatalf("browser to MoQ: ffprobe printed %q: %v", probe, err)
	}
	t.Logf("browser to MoQ: %dx%d, %d frames decoded in 15 s", width, height, decoded)
	if decoded < 200 {
		t.Errorf("browser to MoQ: %d frames decoded in 15 s, want at least 200", decoded)
	}
}
