package config

import (
	"slices"
	"strings"

	"github.com/miwidot/darkbot/internal/i18n"
)

// OBSAction is something darkbot does to a source the streamer set up in
// OBS when a reward, command or event fires: play a video (a media source)
// or show/hide a source. The files stay in OBS, as with Streamer.bot's
// "Set Media State" and "Set Source Visibility State".
type OBSAction struct {
	// Kind is OBSMedia or OBSVisibility.
	Kind string `json:"kind"`
	// Scene the source is in (or a group). Needed for OBSVisibility, where
	// the same source can be shown in one scene and hidden in another;
	// media actions act on the source wherever it is.
	Scene string `json:"scene,omitempty"`
	// Source is the name of the source (input) in OBS.
	Source string `json:"source"`
	// Action: one of MediaActions for OBSMedia, VisibilityActions for
	// OBSVisibility.
	Action string `json:"action"`
}

// OBS action kinds.
const (
	OBSMedia      = "media"
	OBSVisibility = "visibility"
)

// Media actions (obs-websocket ObsMediaInputAction: PLAY, PAUSE, STOP,
// RESTART, NEXT, PREVIOUS). Restart plays a video from the start, which is
// what an alert wants.
const (
	MediaPlay     = "play"
	MediaPause    = "pause"
	MediaRestart  = "restart"
	MediaStop     = "stop"
	MediaNext     = "next"
	MediaPrevious = "previous"
)

// Visibility actions (Streamer.bot: Visible, Hidden, Toggle).
const (
	ShowSource   = "show"
	HideSource   = "hide"
	ToggleSource = "toggle"
)

// MediaActions and VisibilityActions in the order the editor lists them.
var (
	MediaActions      = []string{MediaRestart, MediaPlay, MediaPause, MediaStop, MediaNext, MediaPrevious}
	VisibilityActions = []string{ShowSource, HideSource, ToggleSource}
)

// MaxOBSActions per reward, command or event: enough for "show the frame,
// play the video", few enough to keep the editor readable.
const MaxOBSActions = 5

// maxOBSName: OBS names have no documented limit; this only stops pasted
// garbage.
const maxOBSName = 256

// NormalizeOBSActions trims and checks a list of OBS actions. A row
// without a source is dropped (an empty row in the editor).
func NormalizeOBSActions(in []OBSAction) ([]OBSAction, error) {
	var out []OBSAction
	for _, a := range in {
		a.Kind, a.Action = strings.TrimSpace(a.Kind), strings.TrimSpace(a.Action)
		a.Scene, a.Source = strings.TrimSpace(a.Scene), strings.TrimSpace(a.Source)
		if a.Source == "" {
			continue
		}
		if len(a.Source) > maxOBSName || len(a.Scene) > maxOBSName {
			return nil, i18n.E("err.obsActionName")
		}
		var valid []string
		switch a.Kind {
		case OBSMedia:
			valid = MediaActions
			a.Scene = "" // a media action acts on the source itself
		case OBSVisibility:
			valid = VisibilityActions
			if a.Scene == "" {
				return nil, i18n.E("err.obsActionScene", "source", a.Source)
			}
		default:
			return nil, i18n.E("err.obsActionKind", "kind", a.Kind)
		}
		if !slices.Contains(valid, a.Action) {
			return nil, i18n.E("err.obsActionAction", "action", a.Action)
		}
		out = append(out, a)
	}
	if len(out) > MaxOBSActions {
		return nil, i18n.E("err.obsActionsMax", "max", MaxOBSActions)
	}
	return out, nil
}
