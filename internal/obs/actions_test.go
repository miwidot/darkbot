package obs

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/miwidot/darkbot/internal/config"
	"github.com/miwidot/darkbot/internal/i18n"
)

// The fake OBS reports every media source as 3 s long (obstest).
const fakeMediaLength = 3 * time.Second

func TestRunMediaAction(t *testing.T) {
	o, f := connected(t)
	f.State.AddSource("[Clips]", "[Cheeki_Breeki]", mediaSourceKind, true)
	d, err := o.RunAction(context.Background(), config.OBSAction{Kind: config.OBSMedia, Source: "[Cheeki_Breeki]", Action: config.MediaRestart})
	if err != nil || d != fakeMediaLength {
		t.Fatalf("restart: %v %v", d, err)
	}
	if d, err := o.RunAction(context.Background(), config.OBSAction{Kind: config.OBSMedia, Source: "[Cheeki_Breeki]", Action: config.MediaStop}); err != nil || d != 0 {
		t.Fatalf("stop: %v %v (a stop starts nothing to wait for)", d, err)
	}
	want := []string{"[Cheeki_Breeki] OBS_WEBSOCKET_MEDIA_INPUT_ACTION_RESTART", "[Cheeki_Breeki] OBS_WEBSOCKET_MEDIA_INPUT_ACTION_STOP"}
	if got := f.State.MediaCalls(); !slices.Equal(got, want) {
		t.Fatalf("media calls %v", got)
	}
	_, err = o.RunAction(context.Background(), config.OBSAction{Kind: config.OBSMedia, Source: "missing", Action: config.MediaRestart})
	var ie *i18n.Error
	if !errors.As(err, &ie) || ie.Key != "err.obsMediaFailed" {
		t.Fatalf("missing source: %v", err)
	}
}

func TestRunVisibilityAction(t *testing.T) {
	o, f := connected(t)
	f.State.AddSource("Gameplay", "Webcam Frame", "image_source", false)
	enabled := func() bool {
		for _, it := range f.State.Snapshot("Gameplay") {
			if it.Source == "Webcam Frame" {
				return it.Enabled
			}
		}
		t.Fatal("item gone")
		return false
	}
	run := func(action string) {
		t.Helper()
		if _, err := o.RunAction(context.Background(), config.OBSAction{Kind: config.OBSVisibility, Scene: "Gameplay", Source: "Webcam Frame", Action: action}); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
	}
	run(config.ShowSource)
	if !enabled() {
		t.Fatal("show")
	}
	run(config.ToggleSource)
	if enabled() {
		t.Fatal("toggle from shown")
	}
	run(config.ToggleSource)
	if !enabled() {
		t.Fatal("toggle from hidden")
	}
	run(config.HideSource)
	if enabled() {
		t.Fatal("hide")
	}
	_, err := o.RunAction(context.Background(), config.OBSAction{Kind: config.OBSVisibility, Scene: "Other", Source: "Webcam Frame", Action: config.ShowSource})
	var ie *i18n.Error
	if !errors.As(err, &ie) || ie.Key != "err.obsSourceMissing" {
		t.Fatalf("wrong scene: %v", err)
	}
}

func TestRunActionOffline(t *testing.T) {
	o := New(nil)
	if _, err := o.RunAction(context.Background(), config.OBSAction{Kind: config.OBSMedia, Source: "x", Action: config.MediaPlay}); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("offline: %v", err)
	}
}

func TestListSources(t *testing.T) {
	o, f := connected(t)
	f.State.AddSource("[Clips]", "[Cheeki_Breeki]", mediaSourceKind, true)
	f.State.AddSource("[Clips]", "Playlist", "vlc_source", true)
	src, err := o.ListSources()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(src.Media, []string{"Playlist", "[Cheeki_Breeki]"}) {
		t.Errorf("media %v", src.Media)
	}
	if !slices.Contains(src.Scenes, "[Clips]") || !slices.Contains(src.Scenes, "Gameplay") {
		t.Errorf("scenes %v", src.Scenes)
	}
	// Sources and scenes (a nested scene can be shown and hidden).
	for _, n := range []string{"Camera", "[Cheeki_Breeki]", "Gameplay"} {
		if !slices.Contains(src.All, n) {
			t.Errorf("all %v lacks %q", src.All, n)
		}
	}
}
