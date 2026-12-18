// Package browser runs a login in a Chrome-family browser and captures the
// OAuth redirect over the Chrome DevTools Protocol, so the user doesn't have
// to copy an address out of the browser.
//
// Mobilithek's login client only redirects to mobilithek.info, never to
// localhost, so a local callback server can't receive the code. Instead we
// start the browser with remote debugging on a loopback port, intercept the
// request to the redirect address before it leaves the machine, and answer it
// ourselves with a short "you can close this window" page.
package browser

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// extraArgs lets tests run the browser headless.
var extraArgs []string

// ErrNoBrowser means no Chrome-family browser was found.
var ErrNoBrowser = errors.New("no Chrome, Chromium, Edge or Brave found (set MOBILITHEK_BROWSER, or use: mobilithek login -paste)")

// Find returns the path of a Chrome-family browser.
func Find() (string, error) {
	if p := os.Getenv("MOBILITHEK_BROWSER"); p != "" {
		return p, nil
	}
	var candidates []string
	switch runtime.GOOS {
	case "darwin":
		candidates = []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"/Applications/Brave Browser.app/Contents/MacOS/Brave Browser",
		}
	case "windows":
		for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)", "LocalAppData"} {
			base := os.Getenv(env)
			if base == "" {
				continue
			}
			candidates = append(candidates,
				filepath.Join(base, `Google\Chrome\Application\chrome.exe`),
				filepath.Join(base, `Microsoft\Edge\Application\msedge.exe`),
				filepath.Join(base, `BraveSoftware\Brave-Browser\Application\brave.exe`))
		}
	default:
		for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "microsoft-edge", "brave-browser"} {
			if p, err := exec.LookPath(name); err == nil {
				return p, nil
			}
		}
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", ErrNoBrowser
}

// CaptureRedirect opens startURL in a browser window that uses profileDir,
// waits until the page requests an address starting with redirectPrefix, and
// returns that address. The window is closed afterwards.
func CaptureRedirect(ctx context.Context, browserPath, profileDir, startURL, redirectPrefix string) (string, error) {
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		return "", err
	}
	portFile := filepath.Join(profileDir, "DevToolsActivePort")
	_ = os.Remove(portFile)

	args := append([]string{
		"--remote-debugging-port=0",
		"--remote-debugging-address=127.0.0.1",
		"--user-data-dir=" + profileDir,
		"--no-first-run",
		"--no-default-browser-check",
		"--new-window",
	}, extraArgs...)
	cmd := exec.Command(browserPath, append(args, "about:blank")...)
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("starting browser: %w", err)
	}
	var exited atomic.Bool
	done := make(chan struct{})
	go func() { cmd.Wait(); exited.Store(true); close(done) }()
	stop := func() {
		if exited.Load() {
			return
		}
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			_ = cmd.Process.Kill()
		}
	}
	defer stop()

	port, err := waitForPort(ctx, portFile, done)
	if err != nil {
		return "", err
	}
	wsURL, err := pageWebSocket(ctx, port)
	if err != nil {
		return "", err
	}
	ws, err := dialWebSocket(wsURL, 10*time.Second)
	if err != nil {
		return "", fmt.Errorf("connecting to browser: %w", err)
	}
	defer ws.Close()

	s := &session{ws: ws}
	if err := s.send("Fetch.enable", map[string]any{"patterns": []map[string]any{{"urlPattern": redirectPrefix + "*", "requestStage": "Request"}}}); err != nil {
		return "", err
	}
	if err := s.send("Page.navigate", map[string]any{"url": startURL}); err != nil {
		return "", err
	}

	type result struct {
		url string
		err error
	}
	res := make(chan result, 1)
	go func() {
		for {
			b, err := ws.ReadMessage()
			if err != nil {
				res <- result{err: errors.New("browser window closed before login finished")}
				return
			}
			var m struct {
				Method string `json:"method"`
				Params struct {
					RequestID string `json:"requestId"`
					Request   struct {
						URL string `json:"url"`
					} `json:"request"`
				} `json:"params"`
			}
			if json.Unmarshal(b, &m) != nil || m.Method != "Fetch.requestPaused" {
				continue
			}
			u := m.Params.Request.URL
			if !strings.HasPrefix(u, redirectPrefix) {
				_ = s.send("Fetch.continueRequest", map[string]any{"requestId": m.Params.RequestID})
				continue
			}
			_ = s.send("Fetch.fulfillRequest", map[string]any{
				"requestId":       m.Params.RequestID,
				"responseCode":    200,
				"responseHeaders": []map[string]string{{"name": "Content-Type", "value": "text/html; charset=utf-8"}},
				"body":            base64.StdEncoding.EncodeToString([]byte(donePage)),
			})
			res <- result{url: u}
			return
		}
	}()

	select {
	case r := <-res:
		if r.err == nil {
			time.Sleep(1500 * time.Millisecond) // let the user see the confirmation
		}
		return r.url, r.err
	case <-done:
		return "", errors.New("browser closed before login finished")
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

const donePage = `<!doctype html><meta charset="utf-8"><title>mobilithek-cli</title>
<body style="font-family:system-ui,sans-serif;margin:4em;text-align:center">
<h2>Logged in</h2><p>You can close this window and return to the terminal.</p></body>`

type session struct {
	ws *wsConn
	id atomic.Int64
}

func (s *session) send(method string, params any) error {
	b, err := json.Marshal(map[string]any{"id": s.id.Add(1), "method": method, "params": params})
	if err != nil {
		return err
	}
	return s.ws.WriteText(b)
}

// waitForPort reads the DevTools port Chrome writes into the profile once
// it listens.
func waitForPort(ctx context.Context, portFile string, exited <-chan struct{}) (int, error) {
	deadline := time.After(30 * time.Second)
	for {
		if b, err := os.ReadFile(portFile); err == nil {
			line, _, _ := strings.Cut(string(b), "\n")
			if p, err := strconv.Atoi(strings.TrimSpace(line)); err == nil && p > 0 {
				return p, nil
			}
		}
		select {
		case <-exited:
			return 0, errors.New("browser exited at start (is another window already using the mobilithek-cli profile?)")
		case <-deadline:
			return 0, errors.New("browser did not open its debugging port")
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// pageWebSocket returns the DevTools address of the window's page.
func pageWebSocket(ctx context.Context, port int) (string, error) {
	hc := &http.Client{Timeout: 5 * time.Second}
	for i := 0; i < 50; i++ {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/json/list", port), nil)
		resp, err := hc.Do(req)
		if err == nil {
			var targets []struct {
				Type string `json:"type"`
				WS   string `json:"webSocketDebuggerUrl"`
			}
			err = json.NewDecoder(resp.Body).Decode(&targets)
			resp.Body.Close()
			if err == nil {
				for _, t := range targets {
					if t.Type == "page" && t.WS != "" {
						if err := hostOnly(t.WS); err != nil {
							return "", err
						}
						return t.WS, nil
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return "", errors.New("no browser page to drive")
}
