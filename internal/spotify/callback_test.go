package spotify

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miwidot/darkbot/internal/i18n"
)

// callbackWait bounds every wait here, so a regression fails instead of
// hanging.
const callbackWait = 5 * time.Second

// anyPort lets the system pick, so tests never depend on 43117 being free.
var anyPort = []string{net.JoinHostPort(loopbackHost, "0")}

type finishRecorder struct {
	mu    sync.Mutex
	codes []string
	err   error // returned by the next call
}

func (f *finishRecorder) finish(code string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.codes = append(f.codes, code)
	err := f.err
	f.err = nil
	return err
}

func (f *finishRecorder) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.codes...)
}

func serveTest(t *testing.T, cfg CallbackConfig) *Callback {
	t.Helper()
	cb, err := ListenCallback(anyPort)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Log == nil {
		cfg.Log = nopLog{}
	}
	if cfg.Lang == nil {
		cfg.Lang = func() string { return "de" }
	}
	cb.Serve(cfg)
	t.Cleanup(func() {
		cb.Close()
		<-cb.Done()
	})
	return cb
}

// get requests path+query on the listener with the given Host header.
func get(t *testing.T, cb *Callback, method, host, pathQuery string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, "http://"+cb.host+pathQuery, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	client := &http.Client{Timeout: callbackWait}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func waitClosed(t *testing.T, cb *Callback) {
	t.Helper()
	select {
	case <-cb.Done():
	case <-time.After(callbackWait):
		t.Fatal("listener did not stop")
	}
	if cb.Active() {
		t.Fatal("Active after stop")
	}
	if c, err := net.DialTimeout("tcp", cb.host, time.Second); err == nil {
		c.Close()
		t.Fatal("port still open after stop")
	}
}

func TestCallbackFinishesAndCloses(t *testing.T) {
	var f finishRecorder
	closed := make(chan struct{})
	cb := serveTest(t, CallbackConfig{State: "S1", Finish: f.finish, OnClose: func() { close(closed) }})
	if !strings.HasPrefix(cb.RedirectURI(), "http://127.0.0.1:") || !strings.HasSuffix(cb.RedirectURI(), "/callback") {
		t.Fatalf("redirect %q", cb.RedirectURI())
	}
	status, body := get(t, cb, http.MethodGet, cb.host, "/callback?code=C1&state=S1")
	if status != http.StatusOK || !strings.Contains(body, i18n.T("de", "songs.cbOkTitle")) {
		t.Fatalf("status %d body %s", status, body)
	}
	if got := f.calls(); len(got) != 1 || got[0] != "C1" {
		t.Fatalf("finish calls %v", got)
	}
	waitClosed(t, cb)
	select {
	case <-closed:
	case <-time.After(callbackWait):
		t.Fatal("OnClose not called")
	}
}

// Requests that aren't this login's redirect never reach Finish.
func TestCallbackRefuses(t *testing.T) {
	var f finishRecorder
	cb := serveTest(t, CallbackConfig{State: "S1", Finish: f.finish})
	port := cb.host[strings.LastIndex(cb.host, ":")+1:]
	cases := []struct {
		name, method, host, path string
		status                   int
	}{
		{"other path", http.MethodGet, cb.host, "/?code=C&state=S1", http.StatusNotFound},
		{"favicon", http.MethodGet, cb.host, "/favicon.ico", http.StatusNotFound},
		{"rebinding host", http.MethodGet, "evil.example:" + port, "/callback?code=C&state=S1", http.StatusNotFound},
		{"localhost host", http.MethodGet, "localhost:" + port, "/callback?code=C&state=S1", http.StatusNotFound},
		{"post", http.MethodPost, cb.host, "/callback?code=C&state=S1", http.StatusMethodNotAllowed},
		{"head", http.MethodHead, cb.host, "/callback?code=C&state=S1", http.StatusMethodNotAllowed},
		{"wrong state", http.MethodGet, cb.host, "/callback?code=C&state=OLD", http.StatusBadRequest},
		{"no state", http.MethodGet, cb.host, "/callback?code=C", http.StatusBadRequest},
		{"no code", http.MethodGet, cb.host, "/callback?state=S1", http.StatusBadRequest},
		{"denied", http.MethodGet, cb.host, "/callback?error=access_denied&state=S1", http.StatusBadRequest},
	}
	for _, c := range cases {
		if status, _ := get(t, cb, c.method, c.host, c.path); status != c.status {
			t.Errorf("%s: status %d, want %d", c.name, status, c.status)
		}
	}
	if got := f.calls(); len(got) != 0 {
		t.Fatalf("finish called with %v", got)
	}
	if !cb.Active() {
		t.Fatal("refused requests must not stop the listener")
	}
}

// A failed exchange is shown in the browser; the listener keeps waiting so
// a second try from the browser still finishes.
func TestCallbackFinishErrorKeepsWaiting(t *testing.T) {
	f := finishRecorder{err: errors.New("network down")}
	cb := serveTest(t, CallbackConfig{State: "S1", Finish: f.finish})
	status, body := get(t, cb, http.MethodGet, cb.host, "/callback?code=C1&state=S1")
	if status != http.StatusBadGateway || !strings.Contains(body, "network down") || !strings.Contains(body, i18n.T("de", "songs.cbFailTitle")) {
		t.Fatalf("status %d body %s", status, body)
	}
	if !cb.Active() {
		t.Fatal("a failed exchange must not stop the listener")
	}
	if status, _ := get(t, cb, http.MethodGet, cb.host, "/callback?code=C2&state=S1"); status != http.StatusOK {
		t.Fatalf("second try status %d", status)
	}
	waitClosed(t, cb)
}

// Values from the address are shown as text, never as HTML.
func TestCallbackPageEscapes(t *testing.T) {
	var f finishRecorder
	cb := serveTest(t, CallbackConfig{State: "S1", Finish: f.finish})
	q := url.Values{"error": {"<script>alert(1)</script>"}, "state": {"S1"}}
	_, body := get(t, cb, http.MethodGet, cb.host, "/callback?"+q.Encode())
	if strings.Contains(body, "<script>") || !strings.Contains(body, "&lt;script&gt;") {
		t.Fatalf("not escaped: %s", body)
	}
}

func TestCallbackHeaders(t *testing.T) {
	var f finishRecorder
	cb := serveTest(t, CallbackConfig{State: "S1", Finish: f.finish})
	req := httptest.NewRequest(http.MethodGet, "http://"+cb.host+"/callback?state=S1", nil)
	rec := httptest.NewRecorder()
	cb.ServeHTTP(rec, req)
	h := rec.Header()
	if !strings.Contains(h.Get("Content-Security-Policy"), "default-src 'none'") || h.Get("Cache-Control") != "no-store" || h.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("headers %v", h)
	}
}

func TestCallbackLifetime(t *testing.T) {
	var f finishRecorder
	closed := make(chan struct{})
	cb := serveTest(t, CallbackConfig{State: "S1", Finish: f.finish, Lifetime: 50 * time.Millisecond, OnClose: func() { close(closed) }})
	waitClosed(t, cb)
	<-closed
}

func TestCallbackCloseBeforeServe(t *testing.T) {
	cb, err := ListenCallback(anyPort)
	if err != nil {
		t.Fatal(err)
	}
	cb.Close()
	cb.Close() // second call is a no-op
	waitClosed(t, cb)
	var none *Callback
	none.Close() // nil is safe
	if none.Active() {
		t.Fatal("nil Active")
	}
}

// A taken port falls through to the next address; with none left it fails.
func TestListenCallbackFallback(t *testing.T) {
	busy, err := net.Listen("tcp", anyPort[0])
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	cb, err := ListenCallback([]string{busy.Addr().String(), anyPort[0]})
	if err != nil {
		t.Fatal(err)
	}
	defer cb.Close()
	if cb.host == busy.Addr().String() {
		t.Fatal("listened on the taken port")
	}
	if _, err := ListenCallback([]string{busy.Addr().String()}); err == nil {
		t.Fatal("want an error when every address is taken")
	}
	if callbackAddrs[0] != "127.0.0.1:43117" || CallbackAddrOf(RedirectURI) != callbackAddrs[0] {
		t.Fatal("the registered port must be tried first")
	}
}

func TestCallbackAddrOf(t *testing.T) {
	cases := map[string]string{
		"http://127.0.0.1:43117/callback": "127.0.0.1:43117",
		"http://127.0.0.1:5555/callback":  "127.0.0.1:5555",
		"http://127.0.0.1/callback":       "",
		"http://localhost:43117/callback": "",
		"http://evil.example:1/callback":  "",
		"::not a url":                     "",
	}
	for in, want := range cases {
		if got := CallbackAddrOf(in); got != want {
			t.Errorf("CallbackAddrOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// The code exchange repeats the redirect the login was started with, as
// Spotify requires; a fallback port would otherwise be refused.
func TestExchangeUsesLoginRedirect(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		got = r.Form.Get("redirect_uri")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"A1","refresh_token":"R1","expires_in":3600}`)
	}))
	defer srv.Close()
	old := tokenURL
	tokenURL = srv.URL
	defer func() { tokenURL = old }()

	const fallback = "http://127.0.0.1:5555/callback"
	p, err := NewLogin("cid", fallback)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(p.URL)
	if u.Query().Get("redirect_uri") != fallback {
		t.Fatalf("authorize redirect %q", u.Query().Get("redirect_uri"))
	}
	if _, err := p.Exchange(context.Background(), "C"); err != nil {
		t.Fatal(err)
	}
	if got != fallback {
		t.Fatalf("exchange redirect %q, want %q", got, fallback)
	}
	if (&PendingLogin{}).redirect() != RedirectURI {
		t.Fatal("a login without redirect uses the registered one")
	}
}
