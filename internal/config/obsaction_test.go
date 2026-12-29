package config

import (
	"errors"
	"strings"
	"testing"

	"github.com/miwidot/darkbot/internal/i18n"
)

func TestNormalizeOBSActions(t *testing.T) {
	got, err := NormalizeOBSActions([]OBSAction{
		{Kind: " media ", Scene: "ignored", Source: " Clip ", Action: "restart"},
		{Kind: OBSVisibility, Scene: " Gameplay ", Source: "Frame", Action: ToggleSource},
		{Kind: OBSMedia, Source: "  ", Action: MediaPlay}, // empty editor row
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []OBSAction{
		{Kind: OBSMedia, Source: "Clip", Action: MediaRestart},
		{Kind: OBSVisibility, Scene: "Gameplay", Source: "Frame", Action: ToggleSource},
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %+v", got)
	}

	bad := []struct {
		name string
		in   OBSAction
		key  string
	}{
		{"visibility without scene", OBSAction{Kind: OBSVisibility, Source: "Frame", Action: ShowSource}, "err.obsActionScene"},
		{"unknown kind", OBSAction{Kind: "filter", Source: "x", Action: ShowSource}, "err.obsActionKind"},
		{"media with visibility action", OBSAction{Kind: OBSMedia, Source: "x", Action: ShowSource}, "err.obsActionAction"},
		{"visibility with media action", OBSAction{Kind: OBSVisibility, Scene: "s", Source: "x", Action: MediaRestart}, "err.obsActionAction"},
		{"name too long", OBSAction{Kind: OBSMedia, Source: strings.Repeat("x", maxOBSName+1), Action: MediaPlay}, "err.obsActionName"},
	}
	for _, c := range bad {
		_, err := NormalizeOBSActions([]OBSAction{c.in})
		var ie *i18n.Error
		if !errors.As(err, &ie) || ie.Key != c.key {
			t.Errorf("%s: %v, want %s", c.name, err, c.key)
		}
	}

	many := make([]OBSAction, MaxOBSActions+1)
	for i := range many {
		many[i] = OBSAction{Kind: OBSMedia, Source: "x", Action: MediaPlay}
	}
	if _, err := NormalizeOBSActions(many); err == nil {
		t.Error("more than MaxOBSActions must fail")
	}
}

// Clone copies the OBS lists, so changing a copy never changes the
// settings in use.
func TestCloneCopiesOBSActions(t *testing.T) {
	c := Config{
		Sounds: []Sound{{OBS: []OBSAction{{Source: "a"}}}},
		Events: map[string]EventAction{"follow": {OBS: []OBSAction{{Source: "a"}}}},
	}
	c.Chat.Commands = []ChatCommand{{OBS: []OBSAction{{Source: "a"}}}}
	d := c.Clone()
	d.Sounds[0].OBS[0].Source = "b"
	d.Events["follow"].OBS[0].Source = "b"
	d.Chat.Commands[0].OBS[0].Source = "b"
	if c.Sounds[0].OBS[0].Source != "a" || c.Events["follow"].OBS[0].Source != "a" || c.Chat.Commands[0].OBS[0].Source != "a" {
		t.Fatal("clone shares OBS lists")
	}
}
