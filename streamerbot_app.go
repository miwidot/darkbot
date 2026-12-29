package main

import (
	"context"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/miwidot/darkbot/internal/audio"
	"github.com/miwidot/darkbot/internal/chatbot"
	"github.com/miwidot/darkbot/internal/config"
	"github.com/miwidot/darkbot/internal/i18n"
	"github.com/miwidot/darkbot/internal/sbimport"
)

// Import from a Streamer.bot import code (internal/sbimport): chat
// commands, timers, channel point reward actions and event actions. The
// streamer pastes the code, sees what darkbot takes over and what not
// (with the reason), then imports. By default everything imported is
// switched on, so pasting the code is all it takes; the streamer can
// import it switched off instead while Streamer.bot still runs, so
// nothing happens twice.

// Import row kinds.
const (
	importCommand = "command"
	importTimer   = "timer"
	importReward  = "reward"
	importEvent   = "event"
)

// ImportRow is one Streamer.bot command, timer, reward or event in the
// preview.
type ImportRow struct {
	Kind string `json:"kind"`
	// Name in Streamer.bot.
	Name    string              `json:"name"`
	Command *config.ChatCommand `json:"command,omitempty"`
	Timer   *config.ChatTimer   `json:"timer,omitempty"`
	Sound   *config.Sound       `json:"sound,omitempty"`
	Event   *config.EventAction `json:"event,omitempty"`
	// EventKind is the darkbot event of an event row.
	EventKind string `json:"eventKind,omitempty"`
	// Skip: why it is not imported ("" = it is).
	Skip  string   `json:"skip,omitempty"`
	Notes []string `json:"notes,omitempty"`
}

// ImportResult lists every row and how many of each kind are (or would
// be) imported.
type ImportResult struct {
	Rows     []ImportRow `json:"rows"`
	Commands int         `json:"commands"`
	Timers   int         `json:"timers"`
	Rewards  int         `json:"rewards"`
	Events   int         `json:"events"`
}

func (r ImportResult) total() int { return r.Commands + r.Timers + r.Rewards + r.Events }

// importEnv is what planImport checks the rows against besides the
// settings.
type importEnv struct {
	reserved []string // command names darkbot uses itself
	lang     string
	enable   bool
	// rewards: the channel's custom rewards by ID; rewardsErr why they
	// could not be read (then no reward is imported).
	rewards    map[string]string
	rewardsErr error
}

// PreviewStreamerbot shows what an import code would add; nothing is saved.
func (a *App) PreviewStreamerbot(code string) (ImportResult, error) {
	exp, err := sbimport.Decode(code)
	if err != nil {
		return ImportResult{}, a.uiErr(err)
	}
	plan := sbimport.Convert(exp)
	env := a.importEnv(plan, true)
	cfg := a.cfg.Get().Clone()
	return planImport(&cfg, plan, env), nil
}

// ImportStreamerbot adds everything importable of a code, switched on
// (enable) or off. The code is read again, so the result matches the
// settings at this moment even if they changed since the preview.
func (a *App) ImportStreamerbot(code string, enable bool) (ImportResult, error) {
	exp, err := sbimport.Decode(code)
	if err != nil {
		return ImportResult{}, a.uiErr(err)
	}
	plan := sbimport.Convert(exp)
	// Read before Update: both read the settings, which are locked while
	// it runs.
	env := a.importEnv(plan, enable)
	var res ImportResult
	var refused error
	err = a.cfg.Update(func(c *config.Config) {
		next := c.Clone()
		res = planImport(&next, plan, env)
		if res.total() == 0 {
			refused = i18n.E("err.sbNothing")
			return
		}
		*c = next
	})
	if refused != nil {
		return ImportResult{}, a.uiErr(refused)
	}
	if err != nil {
		return ImportResult{}, a.uiErr(err)
	}
	a.emitState()
	state := "switched on"
	if !enable {
		state = "switched off"
	}
	a.log.Infof("Imported from Streamer.bot (%s): %d commands, %d timers, %d rewards, %d events",
		state, res.Commands, res.Timers, res.Rewards, res.Events)
	return res, nil
}

// importEnv gathers the checks' inputs. The channel's rewards are only
// read when the code has reward actions.
func (a *App) importEnv(plan sbimport.Plan, enable bool) importEnv {
	env := importEnv{reserved: a.reservedCommands(), lang: a.lang(), enable: enable}
	if len(plan.Rewards) == 0 {
		return env
	}
	t := a.tok.Current()
	if t == nil {
		env.rewardsErr = i18n.E("err.sbRewardsLogin")
		return env
	}
	ctx, cancel := context.WithTimeout(a.ctx, rewardsTimeout)
	defer cancel()
	list, err := a.hx.GetCustomRewards(ctx, t.UserID)
	if err != nil {
		a.log.Warnf("Streamer.bot import: could not read the channel's rewards: %v", err)
		env.rewardsErr = i18n.Wrap(err, "err.sbRewardsRead")
		return env
	}
	env.rewards = map[string]string{}
	for _, r := range list {
		env.rewards[r.ID] = r.Title
	}
	return env
}

// planImport adds the importable items to c, each checked like one the
// streamer saves (names and rewards taken by earlier rows count too).
func planImport(c *config.Config, plan sbimport.Plan, env importEnv) ImportResult {
	var res ImportResult
	add := func(kind string, it sbimport.Item, apply func(r *ImportRow) error) {
		r := ImportRow{Kind: kind, Name: it.Name, EventKind: it.EventKind}
		for _, n := range it.Notes {
			r.Notes = append(r.Notes, i18n.Localize(n, env.lang))
		}
		err := it.Skip
		if err == nil {
			err = apply(&r)
		}
		if err != nil {
			r.Skip = i18n.Localize(err, env.lang)
		}
		res.Rows = append(res.Rows, r)
	}

	for _, it := range plan.Commands {
		add(importCommand, it, func(r *ImportRow) error {
			cmd := *it.Command
			if err := keepFile(&cmd.Sound, cmd.Response != "" || len(cmd.OBS) > 0, r, env.lang); err != nil {
				return err
			}
			norm, err := chatbot.NormalizeCommand(cmd, c.Chat.Commands, env.reserved)
			if err != nil {
				return err
			}
			if len(c.Chat.Commands) >= config.MaxCommands {
				return i18n.E("err.tooManyCommands", "max", config.MaxCommands)
			}
			norm.ID, norm.Enabled = config.NewID(), env.enable
			c.Chat.Commands = append(c.Chat.Commands, norm)
			r.Command = &norm
			res.Commands++
			return nil
		})
	}
	for _, it := range plan.Timers {
		add(importTimer, it, func(r *ImportRow) error {
			norm, err := chatbot.NormalizeTimer(*it.Timer)
			if err != nil {
				return err
			}
			switch {
			case slices.ContainsFunc(c.Chat.Timers, func(o config.ChatTimer) bool { return slices.Equal(o.Lines(), norm.Messages) }):
				return i18n.E("err.sbTimerExists")
			case len(c.Chat.Timers) >= config.MaxTimers:
				return i18n.E("err.tooManyTimers", "max", config.MaxTimers)
			}
			norm.ID, norm.Enabled = config.NewID(), env.enable
			c.Chat.Timers = append(c.Chat.Timers, norm)
			r.Timer = &norm
			res.Timers++
			return nil
		})
	}
	for _, it := range plan.Rewards {
		add(importReward, it, func(r *ImportRow) error {
			if env.rewardsErr != nil {
				return env.rewardsErr
			}
			title, ok := env.rewards[it.RewardID]
			if !ok {
				return i18n.E("err.sbRewardMissing")
			}
			if slices.ContainsFunc(c.Sounds, func(s config.Sound) bool { return s.RewardID == it.RewardID }) {
				return i18n.E("err.sbRewardTaken", "reward", title)
			}
			s := *it.Sound
			obs, err := config.NormalizeOBSActions(s.OBS)
			if err != nil {
				return err
			}
			s.OBS = obs
			if err := keepFile(&s.File, len(s.OBS) > 0, r, env.lang); err != nil {
				return err
			}
			s.ID, s.RewardTitle, s.Managed, s.Enabled = config.NewID(), title, false, env.enable
			c.Sounds = append(c.Sounds, s)
			r.Sound = &s
			res.Rewards++
			return nil
		})
	}
	for _, it := range plan.Events {
		add(importEvent, it, func(r *ImportRow) error {
			if eventInUse(c.Events[it.EventKind]) {
				return i18n.E("err.sbEventTaken")
			}
			ev := *it.Event
			obs, err := config.NormalizeOBSActions(ev.OBS)
			if err != nil {
				return err
			}
			ev.OBS = obs
			if utf8.RuneCountInString(ev.Chat) > config.MaxChatTemplate {
				return i18n.E("err.chatTooLong", "max", config.MaxChatTemplate)
			}
			if err := keepFile(&ev.Sound, ev.Chat != "" || len(ev.OBS) > 0, r, env.lang); err != nil {
				return err
			}
			ev.Enabled = env.enable
			if c.Events == nil {
				c.Events = map[string]config.EventAction{}
			}
			c.Events[it.EventKind] = ev
			r.Event = &ev
			res.Events++
			return nil
		})
	}
	return res
}

// eventInUse: the streamer already set up this event in darkbot; an
// import must not replace it.
func eventInUse(a config.EventAction) bool {
	return a.Enabled || a.Sound != "" || a.Chat != "" || a.Visual != "" || a.OverlayText != "" || len(a.OBS) > 0
}

// keepFile checks an imported sound file like the editors do.
// Streamer.bot often ran on another computer (or another drive), so a
// missing file is left out with a note when the item still does
// something else (hasOther); an item that only played it is skipped.
func keepFile(file *string, hasOther bool, r *ImportRow, lang string) error {
	if *file == "" {
		return nil
	}
	// A network or device path is treated as missing without touching it:
	// codes get shared, and on Windows merely opening \\host\share\x.mp3
	// signs in to that host over SMB (sending the user's NTLM hash).
	if filepath.IsAbs(*file) && localPath(*file) {
		if _, err := audio.Check(*file); err == nil {
			return nil
		}
	}
	if !hasOther {
		return i18n.E("err.sbSoundMissing", "file", *file)
	}
	r.Notes = append(r.Notes, i18n.T(lang, "note.sbSoundMissing", "file", *file))
	*file = ""
	return nil
}

// localPath reports whether an imported path is on a local drive: not a
// UNC share (\\host\share, //host/share), not a Windows device or
// extended path (\\?\, \\.\), and on Windows only a plain drive letter
// ("C:") as its volume. Checked on the text alone, on every system, since
// the code may come from Windows.
func localPath(p string) bool {
	slashed := strings.ReplaceAll(p, "/", `\`)
	if strings.HasPrefix(slashed, `\\`) {
		return false
	}
	if runtime.GOOS == "windows" {
		v := filepath.VolumeName(p)
		return len(v) == len("C:") && v[1] == ':'
	}
	return true
}
