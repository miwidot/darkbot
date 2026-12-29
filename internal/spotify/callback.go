package spotify

// The login callback listener: the one place darkbot opens a port.
//
// After "Connect Spotify" Spotify sends the browser back to a loopback
// address with the code. Listening there for the duration of one login lets
// darkbot finish it by itself instead of asking the user to copy the address
// (RFC 8252 §7.3, the recommended redirect for native apps). It is kept as
// small as possible:
//
//   - bound to 127.0.0.1 only, so no other device can reach it;
//   - opened by "Connect Spotify" and closed after the login, on cancel, on
//     exit, or after CallbackLifetime, whichever comes first;
//   - answers only GET /callback with this login's state and a Host header
//     naming the loopback address (a web page that points a domain at
//     127.0.0.1, DNS rebinding, gets a 404);
//   - the code alone is useless: the exchange needs the PKCE verifier that
//     never leaves darkbot.
//
// The paste field stays as the fallback for when the port can't be opened.

import (
	"context"
	"errors"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/miwidot/darkbot/internal/i18n"
)

const (
	// CallbackLifetime is how long the listener waits for the browser after
	// "Connect Spotify": time to log in to Spotify, two-factor code included,
	// without leaving a port open for a login that was abandoned. After it,
	// pasting the address still works.
	CallbackLifetime = 10 * time.Minute
	// callbackHeaderTimeout bounds reading a request's headers, so a client
	// that connects and sends nothing can't hold the listener.
	callbackHeaderTimeout = 10 * time.Second
	// callbackMaxHeader: a redirect with code and state needs well under 1 KiB.
	callbackMaxHeader = 8 << 10
	// callbackShutdownWait bounds closing while a request is still answered.
	// A code exchange in progress (up to the app's login timeout) is cut off
	// after it; the browser then shows a broken page, the login stays
	// pending.
	callbackShutdownWait = 5 * time.Second
)

// callbackAddrs are tried in order: the registered port, then any free port
// (Spotify accepts any loopback port for PKCE, see RedirectURI).
var callbackAddrs = []string{net.JoinHostPort(loopbackHost, registeredPort), net.JoinHostPort(loopbackHost, "0")}

// CallbackConfig is what a listener needs to answer the browser.
type CallbackConfig struct {
	// State of the login; a redirect with another state is refused.
	State string
	// Finish exchanges the code. Its error is shown in the browser (in
	// Lang's language); nil means connected and the listener closes.
	Finish func(code string) error
	// Lang returns the language for the page shown in the browser.
	Lang func() string
	Log  Logger
	// Lifetime: the listener closes by itself after it (0: CallbackLifetime).
	Lifetime time.Duration
	// OnClose, if set, is called once after the listener stopped.
	OnClose func()
}

// Callback is a listener for one login's redirect.
type Callback struct {
	ln       net.Listener
	host     string // "127.0.0.1:port", the only Host header accepted
	cfg      CallbackConfig
	closing  atomic.Bool
	once     sync.Once
	done     chan struct{} // closed when the listener has stopped
	mu       sync.Mutex    // guards srv and timer: the timer may fire before Serve returns
	srv      *http.Server
	timer    *time.Timer
	finishMu sync.Mutex // one exchange at a time
	finished bool       // guarded by finishMu
}

// ListenCallback opens the listener on the first address of addrs that is
// free (nil: the registered port, then any free port). It does not answer
// requests before Serve.
func ListenCallback(addrs []string) (*Callback, error) {
	if addrs == nil {
		addrs = callbackAddrs
	}
	var errs []error
	for _, addr := range addrs {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		return &Callback{ln: ln, host: ln.Addr().String(), done: make(chan struct{})}, nil
	}
	if len(errs) == 0 {
		return nil, errors.New("no address to listen on")
	}
	return nil, errors.Join(errs...)
}

// CallbackAddrOf is the listen address a redirect URI points at, to open the
// listener again for a login that is still pending ("" if none).
func CallbackAddrOf(redirectURI string) string {
	u, err := url.Parse(redirectURI)
	if err != nil || u.Hostname() != loopbackHost || u.Port() == "" {
		return ""
	}
	return u.Host
}

// RedirectURI is the address to send to Spotify for this listener.
func (c *Callback) RedirectURI() string {
	return "http://" + c.host + callbackPath
}

// Serve starts answering requests with cfg. Call it once, before Close.
func (c *Callback) Serve(cfg CallbackConfig) {
	if cfg.Lifetime <= 0 {
		cfg.Lifetime = CallbackLifetime
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cfg = cfg
	c.srv = &http.Server{
		Handler:           c,
		ReadHeaderTimeout: callbackHeaderTimeout,
		MaxHeaderBytes:    callbackMaxHeader,
	}
	c.timer = time.AfterFunc(cfg.Lifetime, func() {
		if !c.closing.Load() {
			c.cfg.Log.Infof("Spotify login: stopped waiting for the browser after %s; pasting the address still works", cfg.Lifetime)
		}
		c.Close()
	})
	srv := c.srv
	go func() {
		if err := srv.Serve(c.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			c.cfg.Log.Errorf("Spotify login listener stopped: %v", err)
			c.Close()
		}
	}()
}

// Active reports whether the listener still waits for the browser.
func (c *Callback) Active() bool { return c != nil && !c.closing.Load() }

// Done is closed when the listener has stopped and the port is free.
func (c *Callback) Done() <-chan struct{} { return c.done }

// Close stops the listener. It returns at once (it is safe to call from
// Finish); Done reports when the port is free. Calling it again is a no-op.
func (c *Callback) Close() {
	if c == nil {
		return
	}
	c.once.Do(func() {
		c.closing.Store(true)
		go func() {
			defer close(c.done)
			c.mu.Lock()
			srv, timer := c.srv, c.timer
			c.mu.Unlock()
			if timer != nil {
				timer.Stop()
			}
			if srv == nil { // never served
				c.ln.Close()
			} else {
				ctx, cancel := context.WithTimeout(context.Background(), callbackShutdownWait)
				if srv.Shutdown(ctx) != nil {
					srv.Close()
				}
				cancel()
			}
			if c.cfg.OnClose != nil {
				c.cfg.OnClose()
			}
		}()
	})
}

func (c *Callback) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Host != c.host || r.URL.Path != callbackPath {
		http.NotFound(w, r)
		return
	}
	// Only GET: the exchange uses up the code, which a HEAD or preflight
	// must not do.
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	p := PendingLogin{State: c.cfg.State}
	code, err := p.codeFromQuery(q)
	if err != nil {
		c.cfg.Log.Warnf("Spotify login: the browser came back without a usable code: %v", i18n.Localize(err, "en"))
		c.page(w, http.StatusBadRequest, err)
		return
	}
	c.finishMu.Lock()
	if c.finished { // reloaded after success: the code is used up, the login done
		c.finishMu.Unlock()
		c.page(w, http.StatusOK, nil)
		return
	}
	err = c.cfg.Finish(code)
	c.finished = err == nil
	c.finishMu.Unlock()
	if err != nil {
		c.page(w, http.StatusBadGateway, err)
		return
	}
	c.page(w, http.StatusOK, nil)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	c.Close()
}

// callbackPage is the page shown in the browser after the redirect, in the
// app's colors (frontend/dist/style.css: --metal-0, --ink, --ink-2, --live,
// --fault). It loads nothing and runs nothing (see the CSP set in page).
var callbackPage = template.Must(template.New("page").Parse(`<!DOCTYPE html>
<html lang="{{.Lang}}"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
<style>
body{font:16px/1.5 system-ui,-apple-system,"Segoe UI",sans-serif;background:#14171e;color:#e8ebf0;display:grid;place-items:center;min-height:100vh;margin:0}
main{max-width:34em;padding:2em}h1{font-size:1.4em;margin:0 0 .5em}h1.ok{color:#46d19a}h1.fail{color:#ff5c5c}p{margin:.4em 0;color:#b4bccb}
</style></head>
<body><main><h1 class="{{if .OK}}ok{{else}}fail{{end}}">{{.Title}}</h1>{{range .Lines}}<p>{{.}}</p>{{end}}</main></body></html>
`))

func (c *Callback) page(w http.ResponseWriter, status int, err error) {
	lang := i18n.Default
	if c.cfg.Lang != nil {
		lang = c.cfg.Lang()
	}
	data := struct {
		Lang, Title string
		OK          bool
		Lines       []string
	}{Lang: lang, OK: err == nil}
	if err == nil {
		data.Title = i18n.T(lang, "songs.cbOkTitle")
		data.Lines = []string{i18n.T(lang, "songs.cbOk")}
	} else {
		data.Title = i18n.T(lang, "songs.cbFailTitle")
		data.Lines = []string{i18n.Localize(err, lang), i18n.T(lang, "songs.cbFail")}
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := callbackPage.Execute(w, data); err != nil {
		c.cfg.Log.Warnf("Spotify login: could not write the page for the browser: %v", err)
	}
}
