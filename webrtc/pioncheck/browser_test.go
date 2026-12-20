package pioncheck_test

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

// browserOrigin is the origin the remote control endpoints are told to accept.
const browserOrigin = "http://127.0.0.1"

// browserPage is one page in its own headless browser process.
type browserPage struct {
	ws   *websocket.Conn
	next int
	// evaluate returns the method and parameters that evaluate an expression in the page.
	evaluate func(expr string) (string, any)
	// result returns the string value of an evaluation.
	result func(json.RawMessage) (string, error)
	// session is the CDP session of the page, empty for BiDi.
	session string
}

var endpointRE = regexp.MustCompile(`ws://\S+`)

// startBrowser runs a browser until the test ends and returns its remote control endpoint.
func startBrowser(t *testing.T, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	endpoint := make(chan string, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			if strings.Contains(sc.Text(), "listening on ws://") {
				endpoint <- endpointRE.FindString(sc.Text())
				break
			}
		}
		_, _ = io.Copy(io.Discard, stderr)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-done
		_ = cmd.Wait()
	})
	select {
	case e := <-endpoint:
		return e
	case <-done:
		t.Fatalf("%s exited before it was ready", name)
	case <-time.After(30 * time.Second):
		t.Fatalf("%s did not open its remote control endpoint", name)
	}
	return ""
}

// profileDir returns a browser profile directory that is removed at the end of the test, as far as
// the exiting browser allows.
func profileDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "mrtp-browser-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func dialBrowser(t *testing.T, endpoint string) *browserPage {
	t.Helper()
	ws, err := websocket.Dial(endpoint, "", browserOrigin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	return &browserPage{ws: ws}
}

// openChrome opens url in a new headless Chrome with a fake camera.
func openChrome(t *testing.T, url string) *browserPage {
	t.Helper()
	p := dialBrowser(t, startBrowser(t, "google-chrome",
		"--headless=new", "--no-sandbox", "--no-first-run", "--disable-gpu",
		"--user-data-dir="+profileDir(t),
		"--remote-debugging-port=0", "--remote-allow-origins="+browserOrigin,
		"--use-fake-device-for-media-stream", "--use-fake-ui-for-media-stream",
		"--allow-loopback-in-peer-connection",
		"about:blank"))
	var target struct{ TargetID string }
	p.mustCall(t, "Target.createTarget", map[string]any{"url": url}, &target)
	var attached struct{ SessionID string }
	p.mustCall(t, "Target.attachToTarget", map[string]any{"targetId": target.TargetID, "flatten": true}, &attached)
	p.session = attached.SessionID
	p.evaluate = func(expr string) (string, any) {
		return "Runtime.evaluate", map[string]any{"expression": expr, "awaitPromise": true, "returnByValue": true}
	}
	p.result = func(raw json.RawMessage) (string, error) {
		var r struct {
			Result           struct{ Value json.RawMessage }
			ExceptionDetails json.RawMessage
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return "", err
		}
		if r.ExceptionDetails != nil {
			return "", fmt.Errorf("exception: %s", r.ExceptionDetails)
		}
		var s string
		err := json.Unmarshal(r.Result.Value, &s)
		return s, err
	}
	p.waitLoaded(t)
	return p
}

// firefoxPrefs enable a fake camera and plain host candidates.
const firefoxPrefs = `
user_pref("media.navigator.streams.fake", true);
user_pref("media.navigator.permission.disabled", true);
user_pref("media.peerconnection.ice.obfuscate_host_addresses", false);
user_pref("media.autoplay.default", 0);
user_pref("browser.shell.checkDefaultBrowser", false);
user_pref("datareporting.policy.dataSubmissionEnabled", false);
`

// openFirefox opens url in a new headless Firefox with a fake camera.
func openFirefox(t *testing.T, url string) *browserPage {
	t.Helper()
	profile := profileDir(t)
	if err := os.WriteFile(filepath.Join(profile, "user.js"), []byte(firefoxPrefs), 0o600); err != nil {
		t.Fatal(err)
	}
	endpoint := startBrowser(t, "firefox", "--headless", "--no-remote", "--profile", profile,
		"--remote-debugging-port=0", "--remote-allow-origins="+browserOrigin)
	p := dialBrowser(t, endpoint+"/session")
	p.mustCall(t, "session.new", map[string]any{"capabilities": map[string]any{}}, nil)
	var tree struct{ Contexts []struct{ Context string } }
	p.mustCall(t, "browsingContext.getTree", map[string]any{}, &tree)
	if len(tree.Contexts) == 0 {
		t.Fatal("firefox has no browsing context")
	}
	context := tree.Contexts[0].Context
	p.mustCall(t, "browsingContext.navigate", map[string]any{"context": context, "url": url, "wait": "complete"}, nil)
	p.evaluate = func(expr string) (string, any) {
		return "script.evaluate", map[string]any{"expression": expr, "awaitPromise": true, "target": map[string]any{"context": context}}
	}
	p.result = func(raw json.RawMessage) (string, error) {
		var r struct {
			Type             string
			Result           struct{ Value json.RawMessage }
			ExceptionDetails struct{ Text string }
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return "", err
		}
		if r.Type != "success" {
			return "", fmt.Errorf("exception: %s", r.ExceptionDetails.Text)
		}
		var s string
		err := json.Unmarshal(r.Result.Value, &s)
		return s, err
	}
	return p
}

// waitLoaded waits until the page has loaded.
func (p *browserPage) waitLoaded(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		var loaded bool
		if p.eval(t, "return location.href !== 'about:blank' && document.readyState === 'complete'", &loaded); loaded {
			return
		}
	}
	t.Fatal("page did not load")
}

// call sends one command and waits for its response, skipping events.
func (p *browserPage) call(method string, params any) (json.RawMessage, error) {
	p.next++
	req := map[string]any{"id": p.next, "method": method, "params": params}
	if p.session != "" {
		req["sessionId"] = p.session
	}
	if err := p.ws.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return nil, err
	}
	if err := websocket.JSON.Send(p.ws, req); err != nil {
		return nil, err
	}
	for {
		var resp struct {
			ID      int
			Result  json.RawMessage
			Error   json.RawMessage
			Message string
		}
		if err := websocket.JSON.Receive(p.ws, &resp); err != nil {
			return nil, err
		}
		if resp.ID != p.next {
			continue
		}
		if resp.Error != nil {
			return nil, errors.New(method + ": " + string(resp.Error) + " " + resp.Message)
		}
		return resp.Result, nil
	}
}

func (p *browserPage) mustCall(t *testing.T, method string, params, out any) {
	t.Helper()
	raw, err := p.call(method, params)
	if err == nil && out != nil {
		err = json.Unmarshal(raw, out)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// eval evaluates the async function body js in the page and decodes its return value into out.
func (p *browserPage) eval(t *testing.T, js string, out any) {
	t.Helper()
	method, params := p.evaluate("(async () => { " + js + " })().then((v) => JSON.stringify(v === undefined ? null : v))")
	raw, err := p.call(method, params)
	if err != nil {
		t.Fatal(err)
	}
	s, err := p.result(raw)
	if err != nil {
		t.Fatal(err)
	}
	if out != nil {
		if err := json.Unmarshal([]byte(s), out); err != nil {
			t.Fatalf("decode %q: %v", s, err)
		}
	}
}
