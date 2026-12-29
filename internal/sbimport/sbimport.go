// Package sbimport reads a Streamer.bot import code and turns its chat
// commands, timers, channel point reward actions and event actions
// (follow, sub, cheer, raid ...) into darkbot ones.
//
// The format is not specified by Streamer.bot (its docs call the code
// "UUEncoded"); it was read from published exports: base64 of the four
// bytes "SBAE" followed by gzip-compressed JSON:
//
//	{"version": 23, "data": {"actions": [...], "commands": [...], "timers": [...]}}
//
// A Streamer.bot command, timer, reward or event has no content of its
// own: an action's trigger links to it (trigger type 401 "Command
// Triggered" with commandId, 701 "Timed Action" with timerId, 112 "Reward
// Redemption" with rewardId, 101–107 Twitch events), and the action's
// sub-actions do the work. darkbot takes over chat messages (sub-action
// 10), sounds (1), OBS media actions (49, "Set Media State") and OBS
// source visibility (30, "Set Source Visibility State"); pauses and
// comments are passed over. Everything else (C# code, variables, ...) is
// reported as skipped with the reason. Exports before version 23 keep the
// sub-actions under "actions" instead of "subActions".
//
// Type numbers: from published exports, checked against the names
// Streamer.bot.exe itself carries
// (https://github.com/PedroZamecki/streamerz, crates/streamerz-schema/src/types.rs)
// and, for the option order, Streamer.bot's sub-action docs.
//
// Docs: https://docs.streamer.bot/guide/core/import-export,
// https://docs.streamer.bot/guide/commands, https://docs.streamer.bot/guide/core/timers,
// https://docs.streamer.bot/api/sub-actions/obs-studio/sources/set-media-state,
// https://docs.streamer.bot/api/sub-actions/obs-studio/sources/set-source-visibility-state
package sbimport

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/miwidot/darkbot/internal/chatbot"
	"github.com/miwidot/darkbot/internal/config"
	"github.com/miwidot/darkbot/internal/i18n"
	"github.com/miwidot/darkbot/internal/twitch"
)

// header starts every decoded import code.
const header = "SBAE"

// Size limits: an export of a whole Streamer.bot setup is a few hundred
// kilobytes; the JSON limit also stops a gzip bomb.
const (
	MaxCodeBytes = 20 << 20
	maxJSONBytes = 64 << 20
)

// Streamer.bot type numbers (see the package doc).
const (
	triggerCommand   = 401
	triggerTimer     = 701
	triggerReward    = 112  // Twitch "Reward Redemption": rewardId
	subPlaySound     = 1    // "Play Sound": soundFile, volume 0..1
	subSendMessage   = 10   // Twitch "Send Message to Channel"
	subOBSVisibility = 30   // OBS "Set Source Visibility State": sceneName, sourceName, state
	subOBSMedia      = 49   // OBS "Set Media State": sceneName, sourceName, state
	subDelay         = 1002 // a pause; darkbot answers right away
	subComment       = 1009 // a note in the action, does nothing
	modeRegex        = 1
	locationAnywhere = 2
	grantDeny        = 1
	// firstDataVersion: exports from before it have another layout.
	firstDataVersion = 3
)

const secondsPerMinute = 60

// eventTriggers maps Streamer.bot's Twitch event triggers to darkbot event
// kinds. A single gift sub and a gift bomb are one event in darkbot (a
// gift with an amount).
var eventTriggers = map[int]string{
	101: twitch.EvFollow,
	102: twitch.EvCheer,
	103: twitch.EvSub,
	104: twitch.EvResub,
	105: twitch.EvGift, // Gift Sub
	106: twitch.EvGift, // Gift Bomb
	107: twitch.EvRaid,
}

// The "state" option of the OBS sub-actions, in the order Streamer.bot
// lists them (its docs): Set Media State: Play, Pause, Restart, Stop,
// Next, Previous; Set Source Visibility State: Visible, Hidden, Toggle.
var (
	mediaStates      = []string{config.MediaPlay, config.MediaPause, config.MediaRestart, config.MediaStop, config.MediaNext, config.MediaPrevious}
	visibilityStates = []string{config.ShowSource, config.HideSource, config.ToggleSource}
)

// Export is the part of a Streamer.bot export darkbot reads.
type Export struct {
	Version int `json:"version"`
	Data    *struct {
		Actions  []action  `json:"actions"`
		Commands []command `json:"commands"`
		Timers   []timer   `json:"timers"`
	} `json:"data"`
}

type action struct {
	ID           string      `json:"id"`
	Name         string      `json:"name"`
	RandomAction bool        `json:"randomAction"`
	Triggers     []trigger   `json:"triggers"`
	SubActions   []subAction `json:"subActions"`
	// Old holds the sub-actions in exports before version 23.
	Old []subAction `json:"actions"`
}

type trigger struct {
	Type      int    `json:"type"`
	Enabled   *bool  `json:"enabled"`
	CommandID string `json:"commandId"`
	TimerID   string `json:"timerId"`
	RewardID  string `json:"rewardId"`
}

type subAction struct {
	Type       int     `json:"type"`
	Enabled    *bool   `json:"enabled"`
	Text       string  `json:"text"`
	SoundFile  string  `json:"soundFile"`
	Volume     float64 `json:"volume"`
	SceneName  string  `json:"sceneName"`
	SourceName string  `json:"sourceName"`
	State      int     `json:"state"`
}

type command struct {
	ID              string            `json:"id"`
	Name            string            `json:"name"`
	Command         string            `json:"command"`
	Mode            int               `json:"mode"`
	Location        int               `json:"location"`
	GlobalCooldown  int               `json:"globalCooldown"`
	UserCooldown    int               `json:"userCooldown"`
	GrantType       int               `json:"grantType"`
	PermittedGroups []string          `json:"permittedGroups"`
	PermittedUsers  []json.RawMessage `json:"permittedUsers"`
}

type timer struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Repeat         bool   `json:"repeat"`
	Interval       int    `json:"interval"`
	RandomInterval bool   `json:"randomInterval"`
	Lines          int    `json:"lines"`
}

// on: a missing "enabled" counts as on.
func on(b *bool) bool { return b == nil || *b }

// Decode reads an import code. Whitespace and line breaks (codes copied
// from a text file or chat) are ignored.
func Decode(code string) (Export, error) {
	var exp Export
	code = strings.Join(strings.Fields(code), "")
	if code == "" {
		return exp, i18n.E("err.sbEmpty")
	}
	if len(code) > MaxCodeBytes {
		return exp, i18n.E("err.sbTooBig")
	}
	raw, err := base64.StdEncoding.DecodeString(code)
	if err != nil {
		// Some sites drop the trailing "=".
		if raw, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(code, "=")); err != nil {
			return exp, i18n.Wrap(err, "err.sbNotACode")
		}
	}
	body, ok := bytes.CutPrefix(raw, []byte(header))
	if !ok {
		return exp, i18n.E("err.sbNotACode")
	}
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return exp, i18n.Wrap(err, "err.sbDamaged")
	}
	js, err := io.ReadAll(io.LimitReader(zr, maxJSONBytes+1))
	if err != nil {
		// Also a cut-off code: gzip checks the length and checksum at the end.
		return exp, i18n.Wrap(err, "err.sbDamaged")
	}
	if len(js) > maxJSONBytes {
		return exp, i18n.E("err.sbTooBig")
	}
	if err := json.Unmarshal(js, &exp); err != nil {
		return exp, i18n.Wrap(err, "err.sbDamaged")
	}
	if exp.Data == nil || exp.Version < firstDataVersion {
		return exp, i18n.E("err.sbOldVersion")
	}
	return exp, nil
}

// Item is one Streamer.bot command, timer, reward or event: what it
// becomes in darkbot (one of Command, Timer, Sound, Event; turned off),
// or why it can't be imported.
type Item struct {
	// Name is the command or timer's name in Streamer.bot, or the
	// action's name for rewards and events.
	Name    string
	Command *config.ChatCommand
	Timer   *config.ChatTimer
	// Sound is a reward's action; RewardID says which Twitch reward. The
	// reward's title is not in the export: the caller looks it up.
	Sound    *config.Sound
	RewardID string
	// Event is the action of EventKind (a twitch.Ev* kind).
	Event     *config.EventAction
	EventKind string
	// Skip is why it can't be imported (nil = it can).
	Skip error
	// Notes: what changed on the way (e.g. a cooldown cut to the maximum).
	Notes []error
}

// Plan is everything an export holds that darkbot looked at, each list in
// export order.
type Plan struct {
	Commands, Timers, Rewards, Events []Item
}

// Convert turns the export's commands, timers, reward actions and event
// actions into darkbot ones. They still have to pass darkbot's checks
// against what is already set up (chatbot.NormalizeCommand /
// NormalizeTimer, rewards on the channel, events already in use).
func Convert(exp Export) Plan {
	var p Plan
	if exp.Data == nil {
		return p
	}
	for _, c := range exp.Data.Commands {
		p.Commands = append(p.Commands, convertCommand(c, actionsFor(exp, triggerCommand, c.ID)))
	}
	for _, t := range exp.Data.Timers {
		p.Timers = append(p.Timers, convertTimer(t, actionsFor(exp, triggerTimer, t.ID)))
	}
	for _, g := range groupTriggers(exp, func(t trigger) (string, bool) { return t.RewardID, t.Type == triggerReward && t.RewardID != "" }) {
		p.Rewards = append(p.Rewards, convertReward(g.key, g.acts))
	}
	for _, g := range groupTriggers(exp, func(t trigger) (string, bool) { k, ok := eventTriggers[t.Type]; return k, ok }) {
		p.Events = append(p.Events, convertEvent(g.key, g.acts))
	}
	return p
}

// triggerGroup is every action an enabled trigger links to one key (a
// reward ID, an event kind).
type triggerGroup struct {
	key  string
	acts []action
}

// groupTriggers groups the actions by what their enabled triggers link
// to, in the order the keys first appear.
func groupTriggers(exp Export, keyOf func(trigger) (string, bool)) []triggerGroup {
	var out []triggerGroup
	for _, a := range exp.Data.Actions {
		seen := map[string]bool{} // an action counts once per key
		for _, t := range a.Triggers {
			key, ok := keyOf(t)
			if !ok || !on(t.Enabled) || seen[key] {
				continue
			}
			seen[key] = true
			i := slices.IndexFunc(out, func(g triggerGroup) bool { return g.key == key })
			if i < 0 {
				out = append(out, triggerGroup{key: key})
				i = len(out) - 1
			}
			out[i].acts = append(out[i].acts, a)
		}
	}
	return out
}

// actionsFor returns the actions an enabled trigger of type kind links to
// the command or timer id.
func actionsFor(exp Export, kind int, id string) []action {
	var out []action
	for _, a := range exp.Data.Actions {
		if slices.ContainsFunc(a.Triggers, func(t trigger) bool {
			linked := t.CommandID
			if kind == triggerTimer {
				linked = t.TimerID
			}
			return t.Type == kind && on(t.Enabled) && linked == id
		}) {
			out = append(out, a)
		}
	}
	return out
}

// content is what an action does that darkbot can do too.
type content struct {
	texts  []string
	random bool // Streamer.bot picks one sub-action at random
	sound  string
	volume float64
	obs    []config.OBSAction
}

// parts counts the things the action does (each a candidate when
// Streamer.bot picks one at random).
func (c content) parts() int {
	n := len(c.texts) + len(c.obs)
	if c.sound != "" {
		n++
	}
	return n
}

// contentOf returns what the only action does, or why darkbot can't do
// it: chat messages, at most one sound, OBS media and visibility
// actions, pauses and notes.
func contentOf(acts []action) (content, error) {
	var c content
	switch len(acts) {
	case 0:
		return c, i18n.E("err.sbNoAction")
	case 1:
	default:
		return c, i18n.E("err.sbManyActions", "n", len(acts))
	}
	a := acts[0]
	subs := a.SubActions
	if subs == nil {
		subs = a.Old
	}
	for _, s := range subs {
		switch {
		case !on(s.Enabled), s.Type == subComment, s.Type == subDelay:
		case s.Type == subSendMessage:
			if t := strings.TrimSpace(s.Text); t != "" {
				c.texts = append(c.texts, t)
			}
		case s.Type == subPlaySound && c.sound == "":
			c.sound, c.volume = strings.TrimSpace(s.SoundFile), s.Volume
		case s.Type == subPlaySound:
			return c, i18n.E("err.sbManySounds")
		case s.Type == subOBSMedia || s.Type == subOBSVisibility:
			a, err := obsAction(s)
			if err != nil {
				return c, err
			}
			c.obs = append(c.obs, a)
		default:
			return c, i18n.E("err.sbNotOnlyChat")
		}
	}
	if c.parts() == 0 {
		return c, i18n.E("err.sbNoMessage")
	}
	c.random = a.RandomAction
	return c, nil
}

// obsAction turns an OBS sub-action into a darkbot OBS action. Streamer.bot
// names the scene for both; darkbot only needs it to show or hide.
func obsAction(s subAction) (config.OBSAction, error) {
	a := config.OBSAction{Kind: config.OBSMedia, Scene: strings.TrimSpace(s.SceneName), Source: strings.TrimSpace(s.SourceName)}
	states := mediaStates
	if s.Type == subOBSVisibility {
		a.Kind, states = config.OBSVisibility, visibilityStates
	} else {
		a.Scene = ""
	}
	if s.State < 0 || s.State >= len(states) {
		return a, i18n.E("err.sbOBSState", "source", a.Source)
	}
	a.Action = states[s.State]
	if strings.Contains(a.Source, "%") || strings.Contains(a.Scene, "%") {
		return a, i18n.E("err.sbOBSVariable", "source", a.Source)
	}
	if a.Source == "" || (a.Kind == config.OBSVisibility && a.Scene == "") {
		return a, i18n.E("err.sbOBSNoSource")
	}
	return a, nil
}

// variable is a Streamer.bot variable in a message, e.g. %user%.
var variable = regexp.MustCompile(`%([A-Za-z0-9_.]+)%`)

// Streamer.bot variables (lowercase) and darkbot's placeholders for them.
// Commands: the chatter and the viewer named after the command. Events:
// the viewer who followed, subbed, cheered or raided.
var (
	commandPlaceholders = map[string]string{
		"user":           "{user}",
		"username":       "{user}",
		"targetuser":     "{target}",
		"targetusername": "{target}",
	}
	eventPlaceholders = map[string]string{
		"user":     "{user}",
		"username": "{user}",
	}
)

// Chat commands at the start of a message. Send Chat Message, which
// darkbot posts with, documents none of them; reported behaviour: "/me"
// with text works (an action message, https://discuss.dev.twitch.com/t/me-command-with-api/64892),
// any other command, also with ".", is dropped or cut, "/foo bar"
// arrives as "bar" (https://github.com/twitchdev/issues/issues/1019).
// The command editors warn with the same rule (chatCommandIn in app.js).
var (
	chatCommand = regexp.MustCompile(`^[/.][A-Za-z]\S*`)
	meMessage   = regexp.MustCompile(`(?i)^/me\s+\S`)
)

// translate swaps the Streamer.bot variables of text for darkbot
// placeholders (nil: none, e.g. for timers, which have no viewer).
func translate(text string, placeholders map[string]string) (string, error) {
	if cmd := chatCommand.FindString(text); cmd != "" && !meMessage.MatchString(text) {
		return "", i18n.E("err.sbSlash", "cmd", cmd)
	}
	var unknown string
	out := variable.ReplaceAllStringFunc(text, func(v string) string {
		name := strings.ToLower(strings.Trim(v, "%"))
		if p, ok := placeholders[name]; ok {
			return p
		}
		if unknown == "" {
			unknown = v
		}
		return v
	})
	if unknown != "" {
		return "", i18n.E("err.sbVariable", "name", unknown)
	}
	return out, nil
}

// Role groups as Streamer.bot users name them, lowest first: an "Allow"
// list with only these becomes the lowest one's darkbot permission.
type roleGroup struct {
	names []string
	perm  config.Permission
}

var roleGroups = []roleGroup{
	{[]string{"subscribers", "subscriber", "subs"}, config.PermSubscriber},
	{[]string{"vips", "vip"}, config.PermVIP},
	{[]string{"moderators", "moderator", "mods"}, config.PermModerator},
}

// permission maps Streamer.bot's allow/deny lists. Empty lists apply to
// everyone (Allow = everyone may, Deny = only the broadcaster, who is
// always exempt). Lists of single users or own groups have no darkbot
// counterpart.
func permission(c command) (config.Permission, error) {
	if len(c.PermittedUsers) > 0 {
		return "", i18n.E("err.sbPermUsers")
	}
	if len(c.PermittedGroups) == 0 {
		if c.GrantType == grantDeny {
			return config.PermBroadcaster, nil
		}
		return config.PermEveryone, nil
	}
	if c.GrantType == grantDeny {
		return "", i18n.E("err.sbPermDeny")
	}
	lowest := len(roleGroups)
	for _, g := range c.PermittedGroups {
		i := slices.IndexFunc(roleGroups, func(r roleGroup) bool {
			return slices.Contains(r.names, strings.ToLower(strings.TrimSpace(g)))
		})
		if i < 0 {
			return "", i18n.E("err.sbPermGroup", "name", g)
		}
		lowest = min(lowest, i)
	}
	return roleGroups[lowest].perm, nil
}

// cooldown clamps a Streamer.bot cooldown to darkbot's range.
func cooldown(sec int, notes *[]error) int {
	if sec > config.MaxCommandCooldown {
		*notes = append(*notes, i18n.E("note.sbCooldownCut", "max", config.MaxCommandCooldown))
		return config.MaxCommandCooldown
	}
	return max(sec, 0)
}

func convertCommand(c command, acts []action) Item {
	it := Item{Name: c.Name}
	if it.Name == "" {
		it.Name = strings.TrimSpace(c.Command)
	}
	fail := func(err error) Item { it.Skip = err; return it }
	switch {
	case c.Mode == modeRegex:
		return fail(i18n.E("err.sbRegex"))
	case c.Location == locationAnywhere:
		return fail(i18n.E("err.sbAnywhere"))
	}
	// One name per line; "!" names become a "!" command, the others a
	// word command. darkbot has one kind per command, so a mix keeps the
	// "!" names.
	var bang, words []string
	for _, line := range strings.Split(c.Command, "\n") {
		n := strings.ToLower(strings.TrimSpace(line))
		switch {
		case n == "":
		case strings.HasPrefix(n, chatbot.Prefix):
			if n = strings.TrimPrefix(n, chatbot.Prefix); !slices.Contains(bang, n) {
				bang = append(bang, n)
			}
		case !slices.Contains(words, n):
			words = append(words, n)
		}
	}
	names, trigger := bang, config.TriggerCommand
	if len(bang) == 0 {
		names, trigger = words, config.TriggerWord
	} else if len(words) > 0 {
		it.Notes = append(it.Notes, i18n.E("note.sbWordsDropped", "names", strings.Join(words, ", ")))
	}
	if len(names) == 0 {
		return fail(i18n.E("err.sbNoName"))
	}
	ct, err := contentOf(acts)
	if err != nil {
		return fail(err)
	}
	if len(ct.texts) > 1 {
		if ct.random {
			return fail(i18n.E("err.sbRandomAnswers"))
		}
		return fail(i18n.E("err.sbManyMessages"))
	}
	if ct.random && ct.parts() > 1 {
		// One of them at random, not all.
		return fail(i18n.E("err.sbRandomAnswers"))
	}
	var text string
	if len(ct.texts) == 1 {
		if text, err = translate(ct.texts[0], commandPlaceholders); err != nil {
			return fail(err)
		}
	}
	perm, err := permission(c)
	if err != nil {
		return fail(err)
	}
	it.Command = &config.ChatCommand{
		Name:                names[0],
		Aliases:             names[1:],
		Trigger:             trigger,
		Response:            text,
		Sound:               ct.sound,
		Volume:              ct.volume,
		OBS:                 ct.obs,
		Permission:          perm,
		CooldownSeconds:     cooldown(c.GlobalCooldown, &it.Notes),
		UserCooldownSeconds: cooldown(c.UserCooldown, &it.Notes),
	}
	return it
}

func convertTimer(t timer, acts []action) Item {
	it := Item{Name: t.Name}
	fail := func(err error) Item { it.Skip = err; return it }
	if !t.Repeat {
		return fail(i18n.E("err.sbTimerOnce"))
	}
	ct, err := contentOf(acts)
	switch {
	case err != nil:
		return fail(err)
	case ct.sound != "" || len(ct.obs) > 0:
		return fail(i18n.E("err.sbTimerSound"))
	}
	texts := ct.texts
	if len(texts) > 1 && !ct.random {
		return fail(i18n.E("err.sbManyMessages"))
	}
	if len(texts) > config.MaxTimerMessages {
		return fail(i18n.E("err.timerTooMany", "max", config.MaxTimerMessages))
	}
	for i, text := range texts {
		if texts[i], err = translate(text, nil); err != nil {
			return fail(err)
		}
	}
	// Streamer.bot counts seconds, darkbot whole minutes: round up, so the
	// timer never posts more often than before.
	minutes := (max(t.Interval, 0) + secondsPerMinute - 1) / secondsPerMinute
	if t.RandomInterval {
		it.Notes = append(it.Notes, i18n.E("note.sbRandomInterval"))
	}
	switch {
	case minutes < config.MinTimerMinutes:
		it.Notes = append(it.Notes, i18n.E("note.sbIntervalRaised", "min", config.MinTimerMinutes))
		minutes = config.MinTimerMinutes
	case minutes > config.MaxTimerMinutes:
		it.Notes = append(it.Notes, i18n.E("note.sbIntervalCut", "max", config.MaxTimerMinutes))
		minutes = config.MaxTimerMinutes
	}
	lines := min(max(t.Lines, 0), config.MaxTimerLines)
	it.Timer = &config.ChatTimer{
		Messages:        texts,
		Order:           config.TimerRandom,
		IntervalMinutes: minutes,
		MinLines:        lines,
	}
	return it
}

// convertReward turns the action of a channel point reward into a darkbot
// reward sound (an existing reward, used read-only). darkbot rewards play
// a sound and run OBS actions; a chat message is left out with a note.
func convertReward(rewardID string, acts []action) Item {
	it := Item{RewardID: rewardID}
	if len(acts) > 0 {
		it.Name = acts[0].Name
	}
	ct, err := contentOf(acts)
	if err == nil && ct.random && ct.parts() > 1 {
		err = i18n.E("err.sbRandomAnswers")
	}
	if err == nil && ct.sound == "" && len(ct.obs) == 0 {
		err = i18n.E("err.sbRewardChat")
	}
	if err != nil {
		it.Skip = err
		return it
	}
	if len(ct.texts) > 0 {
		it.Notes = append(it.Notes, i18n.E("note.sbRewardChat"))
	}
	it.Sound = &config.Sound{RewardID: rewardID, File: ct.sound, Volume: volume(ct.volume), OBS: ct.obs}
	return it
}

// convertEvent turns the action of a Twitch event into a darkbot event
// action: its sound, chat message and OBS actions.
func convertEvent(kind string, acts []action) Item {
	it := Item{EventKind: kind}
	if len(acts) > 0 {
		it.Name = acts[0].Name
	}
	fail := func(err error) Item { it.Skip = err; return it }
	ct, err := contentOf(acts)
	switch {
	case err != nil:
		return fail(err)
	case ct.random && ct.parts() > 1:
		return fail(i18n.E("err.sbRandomAnswers"))
	case len(ct.texts) > 1:
		return fail(i18n.E("err.sbManyMessages"))
	}
	var chat string
	if len(ct.texts) == 1 {
		if chat, err = translate(ct.texts[0], eventPlaceholders); err != nil {
			return fail(err)
		}
	}
	it.Event = &config.EventAction{Sound: ct.sound, Volume: volume(ct.volume), Chat: chat, OBS: ct.obs}
	return it
}

// volume: Streamer.bot leaves it out (0) when untouched; darkbot then
// plays at full volume, as Streamer.bot does.
func volume(v float64) float64 {
	if v <= 0 {
		return 1
	}
	return min(v, 1)
}

// String is for logs and tests.
func (it Item) String() string {
	if it.Skip != nil {
		return fmt.Sprintf("%s: skipped (%v)", it.Name, it.Skip)
	}
	return it.Name + ": ok"
}
