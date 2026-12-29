package obs

// Actions on the streamer's own OBS sources (config.OBSAction): restart a
// media source (a video alert set up in OBS), or show/hide a source. This
// is what Streamer.bot's "Set Media State" and "Set Source Visibility
// State" do, so imported actions keep working.
//
// Protocol (obs-websocket v5): TriggerMediaInputAction, GetMediaInputStatus,
// GetSceneItemId, GetSceneItemEnabled, SetSceneItemEnabled.

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/andreykaipov/goobs/api/requests/inputs"
	"github.com/andreykaipov/goobs/api/requests/mediainputs"
	"github.com/andreykaipov/goobs/api/requests/sceneitems"
	"github.com/andreykaipov/goobs/api/requests/scenes"

	"github.com/miwidot/darkbot/internal/config"
	"github.com/miwidot/darkbot/internal/i18n"
)

// mediaActions maps darkbot's media actions to obs-websocket's
// ObsMediaInputAction identifiers.
var mediaActions = map[string]string{
	config.MediaPlay:     "OBS_WEBSOCKET_MEDIA_INPUT_ACTION_PLAY",
	config.MediaPause:    "OBS_WEBSOCKET_MEDIA_INPUT_ACTION_PAUSE",
	config.MediaRestart:  restartAction,
	config.MediaStop:     "OBS_WEBSOCKET_MEDIA_INPUT_ACTION_STOP",
	config.MediaNext:     "OBS_WEBSOCKET_MEDIA_INPUT_ACTION_NEXT",
	config.MediaPrevious: "OBS_WEBSOCKET_MEDIA_INPUT_ACTION_PREVIOUS",
}

// RunAction does a in OBS. For a media action that starts playback (play,
// restart) it returns how long the media plays, so the sound queue can
// wait for it (0 = unknown or nothing started).
func (o *Client) RunAction(ctx context.Context, a config.OBSAction) (time.Duration, error) {
	c, err := o.client()
	if err != nil {
		return 0, err
	}
	switch a.Kind {
	case config.OBSMedia:
		action, ok := mediaActions[a.Action]
		if !ok {
			return 0, i18n.E("err.obsActionAction", "action", a.Action)
		}
		if _, err := c.MediaInputs.TriggerMediaInputAction(mediainputs.NewTriggerMediaInputActionParams().
			WithInputName(a.Source).WithMediaAction(action)); err != nil {
			return 0, i18n.Wrap(err, "err.obsMediaFailed", "source", a.Source)
		}
		if a.Action == config.MediaPlay || a.Action == config.MediaRestart {
			return mediaLength(ctx, c, a.Source), nil
		}
		return 0, nil
	case config.OBSVisibility:
		id, err := c.SceneItems.GetSceneItemId(sceneitems.NewGetSceneItemIdParams().
			WithSceneName(a.Scene).WithSourceName(a.Source))
		if err != nil {
			return 0, i18n.Wrap(err, "err.obsSourceMissing", "source", a.Source, "scene", a.Scene)
		}
		on := a.Action == config.ShowSource
		if a.Action == config.ToggleSource {
			st, err := c.SceneItems.GetSceneItemEnabled(sceneitems.NewGetSceneItemEnabledParams().
				WithSceneName(a.Scene).WithSceneItemId(id.SceneItemId))
			if err != nil {
				return 0, i18n.Wrap(err, "err.obsVisibilityFailed", "source", a.Source)
			}
			on = !st.SceneItemEnabled
		}
		if _, err := c.SceneItems.SetSceneItemEnabled(sceneitems.NewSetSceneItemEnabledParams().
			WithSceneName(a.Scene).WithSceneItemId(id.SceneItemId).WithSceneItemEnabled(on)); err != nil {
			return 0, i18n.Wrap(err, "err.obsVisibilityFailed", "source", a.Source)
		}
		return 0, nil
	}
	return 0, i18n.E("err.obsActionKind", "kind", a.Kind)
}

// Sources lists what the editor offers for OBS actions: scenes and groups
// (for show/hide), media sources (for videos) and every source name.
type Sources struct {
	Scenes []string `json:"scenes"`
	Media  []string `json:"media"`
	All    []string `json:"all"`
}

// mediaKinds are OBS input kinds that play files: the built-in media
// source and the VLC playlist source.
var mediaKinds = []string{mediaSourceKind, "vlc_source"}

// ListSources reads the scenes, groups and sources from OBS, sorted.
func (o *Client) ListSources() (Sources, error) {
	var out Sources
	c, err := o.client()
	if err != nil {
		return out, err
	}
	sl, err := c.Scenes.GetSceneList(&scenes.GetSceneListParams{})
	if err != nil {
		return out, fmt.Errorf("list OBS scenes: %w", err)
	}
	for _, s := range sl.Scenes {
		out.Scenes = append(out.Scenes, s.SceneName)
	}
	if gl, err := c.Scenes.GetGroupList(&scenes.GetGroupListParams{}); err == nil {
		out.Scenes = append(out.Scenes, gl.Groups...)
	}
	il, err := c.Inputs.GetInputList(&inputs.GetInputListParams{})
	if err != nil {
		return out, fmt.Errorf("list OBS sources: %w", err)
	}
	for _, in := range il.Inputs {
		out.All = append(out.All, in.InputName)
		if slices.Contains(mediaKinds, in.UnversionedInputKind) || slices.Contains(mediaKinds, in.InputKind) {
			out.Media = append(out.Media, in.InputName)
		}
	}
	// A scene nested in another scene can be shown and hidden like a source.
	for _, sc := range out.Scenes {
		if !slices.Contains(out.All, sc) {
			out.All = append(out.All, sc)
		}
	}
	sort.Strings(out.Scenes)
	sort.Strings(out.Media)
	sort.Strings(out.All)
	return out, nil
}
