package main

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/miwidot/darkbot/internal/config"
	"github.com/miwidot/darkbot/internal/i18n"
	"github.com/miwidot/darkbot/internal/sbimport"
	"github.com/miwidot/darkbot/internal/twitch"
)

// sbCode builds a Streamer.bot import code (see internal/sbimport).
func sbCode(t *testing.T, data map[string]any) string {
	t.Helper()
	js, err := json.Marshal(map[string]any{"version": 23, "data": data})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	buf.WriteString("SBAE")
	zw := gzip.NewWriter(&buf)
	zw.Write(js)
	zw.Close()
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func sbCmd(id, name, text string, subs ...map[string]any) (cmd, act map[string]any) {
	if text != "" {
		subs = append(subs, map[string]any{"type": 10, "enabled": true, "text": text})
	}
	cmd = map[string]any{"id": id, "name": name, "command": name, "globalCooldown": 0, "userCooldown": 0, "permittedGroups": []string{}}
	act = map[string]any{"id": "a" + id, "name": name, "triggers": []map[string]any{{"type": 401, "enabled": true, "commandId": id}}, "subActions": subs}
	return cmd, act
}

func TestImportStreamerbot(t *testing.T) {
	a := newChatApp(t)
	if err := a.SaveCommand(config.ChatCommand{Name: "discord", Response: "mine", Permission: config.PermEveryone, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	sound := func(f string) map[string]any {
		return map[string]any{"type": 1, "enabled": true, "soundFile": f, "volume": 0.5}
	}
	c1, a1 := sbCmd("1", "!discord", "discord.gg/theirs")
	c2, a2 := sbCmd("2", "!socials", "twitter.com/x")
	c3, a3 := sbCmd("3", "!horn", "", sound(`C:\sounds\horn.mp3`))
	c4, a4 := sbCmd("4", "!hype", "HYPE", sound(`C:\sounds\hype.mp3`))
	tm := map[string]any{"id": "t", "name": "Socials", "repeat": true, "interval": 1200, "lines": 0}
	ta := map[string]any{"id": "at", "name": "t", "randomAction": true, "triggers": []map[string]any{{"type": 701, "enabled": true, "timerId": "t"}},
		"subActions": []map[string]any{{"type": 10, "enabled": true, "text": "A"}, {"type": 10, "enabled": true, "text": "B"}}}
	code := sbCode(t, map[string]any{
		"actions":  []map[string]any{a1, a2, a3, a4, ta},
		"commands": []map[string]any{c1, c2, c3, c4},
		"timers":   []map[string]any{tm},
	})

	before := a.cfg.Get().Chat
	res, err := a.PreviewStreamerbot(code)
	if err != nil {
		t.Fatal(err)
	}
	if res.Commands != 2 || res.Timers != 1 || len(res.Rows) != 5 {
		t.Fatalf("preview: %+v", res)
	}
	// discord: name taken by an own command; horn: its only sound is not here;
	// hype: imported without the missing sound, with a note.
	if res.Rows[0].Skip == "" || res.Rows[1].Skip != "" || res.Rows[2].Skip == "" || res.Rows[3].Skip != "" || len(res.Rows[3].Notes) != 1 || res.Rows[3].Command.Sound != "" {
		t.Fatalf("rows: %+v", res.Rows)
	}
	if after := a.cfg.Get().Chat; len(after.Commands) != len(before.Commands) || len(after.Timers) != len(before.Timers) {
		t.Fatal("the preview changed the settings")
	}

	res, err = a.ImportStreamerbot(code, false)
	if err != nil || res.Commands != 2 || res.Timers != 1 {
		t.Fatalf("import: %v %+v", err, res)
	}
	chat := a.cfg.Get().Chat
	if len(chat.Commands) != 3 || len(chat.Timers) != 1 {
		t.Fatalf("after import: %+v", chat)
	}
	for _, c := range chat.Commands[1:] {
		if c.ID == "" || c.Enabled {
			t.Fatalf("an imported command must have an ID and be off: %+v", c)
		}
	}
	if tm := chat.Timers[0]; tm.ID == "" || tm.Enabled || tm.IntervalMinutes != 20 || len(tm.Messages) != 2 {
		t.Fatalf("timer: %+v", tm)
	}

	// The same code again: everything is there already, nothing changes.
	if _, err := a.ImportStreamerbot(code, false); err == nil {
		t.Fatal("a second import must find nothing new")
	}
	if again := a.cfg.Get().Chat; len(again.Commands) != 3 || len(again.Timers) != 1 {
		t.Fatalf("second import changed the settings: %+v", again)
	}
	if _, err := a.PreviewStreamerbot("hello"); err == nil {
		t.Fatal("not a code")
	}
}

// Rewards and alerts: matched to the channel's rewards, never replacing
// what darkbot already has, and switched on when asked.
func TestPlanImportRewardsAndEvents(t *testing.T) {
	horn, err := filepath.Abs(testSound.File) // a real audio file (keepFile checks it)
	if err != nil {
		t.Fatal(err)
	}
	reward := func(name, id string, subs ...map[string]any) map[string]any {
		return map[string]any{"id": "a" + name, "name": name, "triggers": []map[string]any{{"type": 112, "enabled": true, "rewardId": id}}, "subActions": subs}
	}
	event := func(name string, typ int, subs ...map[string]any) map[string]any {
		return map[string]any{"id": "a" + name, "name": name, "triggers": []map[string]any{{"type": typ, "enabled": true}}, "subActions": subs}
	}
	snd := func(f string) map[string]any {
		return map[string]any{"type": 1, "enabled": true, "soundFile": f, "volume": 0.5}
	}
	video := map[string]any{"type": 49, "enabled": true, "sceneName": "[Clips]", "sourceName": "[Cheeki_Breeki]", "state": 2}
	code := sbCode(t, map[string]any{"actions": []map[string]any{
		reward("Cheeki_Breeki", "r-video", video),
		reward("Horn", "r-horn", snd(horn)),
		reward("Gone", "r-gone", snd(horn)),
		reward("Mine", "r-mine", snd(horn)),
		reward("Lost", "r-lost", snd(`C:\nowhere\x.mp3`)),
		event("Follow", 101, map[string]any{"type": 10, "enabled": true, "text": "Danke %user%!"}, snd(`C:\nowhere\x.mp3`)),
		event("Raid", 107, map[string]any{"type": 10, "enabled": true, "text": "Raid!"}),
	}})
	exp, err := sbimport.Decode(code)
	if err != nil {
		t.Fatal(err)
	}
	plan := sbimport.Convert(exp)
	cfg := config.Config{
		Sounds: []config.Sound{{ID: "s1", RewardID: "r-mine", RewardTitle: "Mine", File: horn}},
		Events: map[string]config.EventAction{twitch.EvRaid: {Enabled: true, Chat: "my raid text"}},
	}
	env := importEnv{lang: "en", enable: true, rewards: map[string]string{
		"r-video": "Cheeki Breeki", "r-horn": "Horn", "r-mine": "Mine", "r-lost": "Lost",
	}}
	res := planImport(&cfg, plan, env)
	if res.Rewards != 2 || res.Events != 1 {
		t.Fatalf("result %+v", res)
	}
	row := func(name string) ImportRow {
		for _, r := range res.Rows {
			if r.Name == name {
				return r
			}
		}
		t.Fatalf("no row %q", name)
		return ImportRow{}
	}
	if r := row("Cheeki_Breeki"); r.Skip != "" || r.Sound.RewardTitle != "Cheeki Breeki" || r.Sound.Managed || !r.Sound.Enabled || r.Sound.File != "" || len(r.Sound.OBS) != 1 {
		t.Errorf("video reward: %+v %+v", r, r.Sound)
	}
	if r := row("Horn"); r.Skip != "" || r.Sound.File != horn || r.Sound.ID == "" {
		t.Errorf("horn: %+v", r)
	}
	for name, want := range map[string]string{"Gone": "not on your channel", "Mine": "already plays a sound", "Lost": "not on this computer", "Raid": "already set up"} {
		if r := row(name); !strings.Contains(r.Skip, want) {
			t.Errorf("%s: skip %q, want %q", name, r.Skip, want)
		}
	}
	// The follow keeps its chat message; the missing sound is left out.
	f := cfg.Events[twitch.EvFollow]
	if !f.Enabled || f.Chat != "Danke {user}!" || f.Sound != "" || len(row("Follow").Notes) != 1 {
		t.Errorf("follow: %+v", f)
	}
	if cfg.Events[twitch.EvRaid].Chat != "my raid text" {
		t.Error("the streamer's raid alert was replaced")
	}
	if len(cfg.Sounds) != 3 {
		t.Errorf("sounds %+v", cfg.Sounds)
	}

	// Without a Twitch login no reward can be matched.
	cfg2 := config.Config{}
	res = planImport(&cfg2, plan, importEnv{lang: "en", rewardsErr: i18n.E("err.sbRewardsLogin")})
	if res.Rewards != 0 || res.Events != 2 || !strings.Contains(row("Horn").Skip, "connect Twitch") {
		t.Errorf("not logged in: %+v", res)
	}
	if cfg2.Events[twitch.EvFollow].Enabled {
		t.Error("enable=false must import switched off")
	}
}

// Shared codes must not make darkbot open network or device paths (on
// Windows that signs in to the host over SMB).
func TestImportRefusesNetworkPaths(t *testing.T) {
	for _, p := range []string{`\\host\share\x.mp3`, `//host/share/x.mp3`, `\\?\UNC\host\share\x.mp3`, `\\.\pipe\x`, `\\?\C:\x.mp3`} {
		if localPath(p) {
			t.Errorf("%q counted as local", p)
		}
		file := p
		var r ImportRow
		if err := keepFile(&file, true, &r, "en"); err != nil || file != "" || len(r.Notes) != 1 {
			t.Errorf("%q: kept (%v, %q, %v)", p, err, file, r.Notes)
		}
		file = p
		if err := keepFile(&file, false, &r, "en"); err == nil {
			t.Errorf("%q: an item with only this sound must be skipped", p)
		}
	}
	horn, err := filepath.Abs(testSound.File)
	if err != nil {
		t.Fatal(err)
	}
	if !localPath(horn) {
		t.Fatalf("local file refused: %s", horn)
	}
	file := horn
	if err := keepFile(&file, false, &ImportRow{}, "en"); err != nil || file != horn {
		t.Fatalf("local file dropped: %v %q", err, file)
	}
}
