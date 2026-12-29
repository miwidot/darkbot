package main

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/miwidot/darkbot/internal/applog"
	"github.com/miwidot/darkbot/internal/config"
	"github.com/miwidot/darkbot/internal/i18n"
	"github.com/miwidot/darkbot/internal/spotify"
)

// spotifyWait bounds every wait here, so a regression fails instead of
// hanging.
const spotifyWait = 5 * time.Second

// Cancelling a login closes its listener, and a code that arrives after
// that (browser or paste) is refused before any exchange is tried.
func TestSpotifyCancelClosesListener(t *testing.T) {
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: cfg, log: applog.New()}
	cb, err := spotify.ListenCallback([]string{"127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := spotify.NewLogin("cid", cb.RedirectURI())
	if err != nil {
		t.Fatal(err)
	}
	a.spLogin = p
	a.serveSpotifyCallback(cb, p)
	if !a.spCallback.Active() {
		t.Fatal("listener not active")
	}

	a.SpotifyCancelLogin()
	select {
	case <-cb.Done():
	case <-time.After(spotifyWait):
		t.Fatal("cancel left the listener open")
	}
	if c, err := net.DialTimeout("tcp", spotify.CallbackAddrOf(cb.RedirectURI()), time.Second); err == nil {
		c.Close()
		t.Fatal("port still open after cancel")
	}
	// a.sp is nil: reaching the exchange would panic, so this also proves
	// the guard comes first.
	var ie *i18n.Error
	if err := a.finishSpotifyLogin(p, "C"); !errors.As(err, &ie) || ie.Key != "err.spotifyNoLogin" {
		t.Fatalf("finish after cancel: %v", err)
	}
	if err := a.SpotifyFinishLogin("http://127.0.0.1:43117/callback?code=C&state=" + p.State); err == nil {
		t.Fatal("paste after cancel must fail")
	}
}
