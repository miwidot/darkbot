// Package bot connects redemptions to sounds: it finds the configured sound,
// enforces cooldowns and plays sounds one after another through an Output.
package bot

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/miwidot/darkbot/internal/config"
	"github.com/miwidot/darkbot/internal/i18n"
	"github.com/miwidot/darkbot/internal/twitch"
)

// MaxQueue is how many sounds may wait; further redemptions are dropped so a
// raid spamming rewards can't queue up minutes of audio.
const MaxQueue = 20

// Output plays one sound and returns when it finished (or failed).
type Output interface {
	Play(ctx context.Context, s config.Sound, masterVolume float64) error
}

// Alert is a visual alert shown with an event (picture or video and/or a
// text, already filled in).
type Alert struct {
	File string
	Text string
	// Seconds the alert stays; 0 = the video's length, or DefaultAlertSeconds.
	Seconds int
}

// DefaultAlertSeconds: how long a picture or text alert stays when no
// duration is set and there's no video length to go by.
const DefaultAlertSeconds = 5

// Overlay shows alerts (in OBS). Show returns how to hide the alert and,
// for a video, its length (0 = unknown).
type Overlay interface {
	ShowAlert(ctx context.Context, a Alert) (hide func(), length time.Duration, err error)
}

// OBSRunner does OBS actions (config.OBSAction) in OBS. RunAction returns
// how long a started video plays (0 = unknown or nothing started).
type OBSRunner interface {
	RunAction(ctx context.Context, a config.OBSAction) (time.Duration, error)
}

// MaxOBSWait caps how long the queue waits for a video an OBS action
// started, so a looping or endless media source can't block every sound
// after it.
const MaxOBSWait = 3 * time.Minute

// Logger is what the bot needs for logging.
type Logger interface {
	Infof(format string, args ...any)
	Warnf(format string, args ...any)
	Errorf(format string, args ...any)
}

// Activity kinds reported to the UI.
const (
	ActQueued    = "queued"     // accepted, waiting in the queue
	ActPlaying   = "playing"    // playback started
	ActDone      = "done"       // playback finished
	ActCooldown  = "cooldown"   // ignored: sound still on cooldown
	ActDisabled  = "disabled"   // ignored: sound switched off
	ActQueueFull = "queue_full" // ignored: too many sounds waiting
	ActError     = "error"      // playback failed
)

// Activity is one event for the UI's live feed and pad lights.
type Activity struct {
	Kind        string `json:"kind"`
	SoundID     string `json:"soundId"`
	RewardTitle string `json:"rewardTitle"`
	User        string `json:"user"`
	Test        bool   `json:"test"`
	// Event: the sound is the action of a channel event (follow, sub, ...),
	// not a redemption; stats and pads ignore it.
	Event bool      `json:"event"`
	At    time.Time `json:"at"`
	// CooldownUntil is when the sound is free again (zero = no cooldown).
	CooldownUntil time.Time `json:"cooldownUntil"`
	// CooldownSeconds is the configured global cooldown, for the pad ring.
	CooldownSeconds int    `json:"cooldownSeconds"`
	Message         string `json:"message,omitempty"`
}

// Bot handles redemptions.
type Bot struct {
	cfg        *config.Store
	log        Logger
	output     func() Output // resolved per sound so mode changes apply instantly
	queue      chan job
	cd         *Cooldowns
	onActivity func(Activity)
	// resolve fulfills (true) or rejects (false) a redemption of a reward
	// darkbot manages. Twitch only allows this for rewards darkbot created.
	resolve func(r twitch.Redemption, fulfill bool)
	// localize renders a playback error for the activity feed in the UI
	// language; nil shows the plain (English) error.
	localize func(error) string
	// overlay returns where alerts are shown, nil while unavailable (OBS
	// not connected).
	overlay func() Overlay
	// obs returns where OBS actions run, nil while OBS is not connected.
	obs func() OBSRunner

	running   chan struct{}  // closed when Run returns
	resolving sync.WaitGroup // fulfill/reject calls in flight
}

type job struct {
	sound config.Sound
	user  string
	test  bool
	event bool               // action of a channel event
	alert *Alert             // nil: sound only
	red   *twitch.Redemption // nil for test plays and events
}

// SetResolver installs the fulfill/reject callback for managed rewards.
// Call before Run.
func (b *Bot) SetResolver(fn func(r twitch.Redemption, fulfill bool)) { b.resolve = fn }

// SetOverlay installs where alerts are shown. Call before Run.
func (b *Bot) SetOverlay(fn func() Overlay) { b.overlay = fn }

// SetOBS installs where OBS actions run. Call before Run.
func (b *Bot) SetOBS(fn func() OBSRunner) { b.obs = fn }

// SetLocalizer sets how errors are worded in activity events. Call before Run.
func (b *Bot) SetLocalizer(fn func(error) string) { b.localize = fn }

func (b *Bot) errText(err error) string {
	if b.localize == nil {
		return err.Error()
	}
	return b.localize(err)
}

// finish fulfills or rejects the redemption when the reward is managed.
func (b *Bot) finish(s config.Sound, r *twitch.Redemption, fulfill bool) {
	if r == nil || !s.Managed || b.resolve == nil {
		return
	}
	b.resolving.Add(1)
	go func() {
		defer b.resolving.Done()
		b.resolve(*r, fulfill)
	}()
}

// New creates a bot. outputFor returns the Output for the current mode;
// onActivity (may be nil) receives every event for the UI.
func New(cfg *config.Store, log Logger, outputFor func() Output, onActivity func(Activity)) *Bot {
	if onActivity == nil {
		onActivity = func(Activity) {}
	}
	return &Bot{
		cfg:        cfg,
		log:        log,
		output:     outputFor,
		queue:      make(chan job, MaxQueue),
		cd:         NewCooldowns(),
		onActivity: onActivity,
		running:    make(chan struct{}),
	}
}

func (b *Bot) emit(kind string, s config.Sound, user string, test bool, msg string) {
	b.emitJob(kind, job{sound: s, user: user, test: test}, msg)
}

func (b *Bot) emitJob(kind string, j job, msg string) {
	s := j.sound
	a := Activity{
		Kind: kind, SoundID: s.ID, RewardTitle: s.RewardTitle, User: j.user, Test: j.test, Event: j.event,
		At: time.Now(), CooldownSeconds: s.CooldownSeconds, Message: msg,
	}
	a.CooldownUntil = b.cd.GlobalReadyAt(s.ID)
	b.onActivity(a)
}

// Run plays queued sounds until ctx is cancelled.
func (b *Bot) Run(ctx context.Context) {
	defer close(b.running)
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-b.queue:
			if ctx.Err() != nil {
				// select picks at random: shutting down, don't start a sound.
				b.finish(j.sound, j.red, false)
				return
			}
			b.play(ctx, j)
		}
	}
}

// Stop is called on shutdown after Run's ctx was cancelled. It waits up to
// timeout for Run to end, rejects (refunds) the redemptions still waiting
// in the queue, and waits for those Twitch calls, so viewers get their
// points back instead of redemptions hanging unfulfilled.
func (b *Bot) Stop(timeout time.Duration) {
	deadline := time.After(timeout)
	select {
	case <-b.running:
	case <-deadline:
		b.log.Warnf("Sound queue did not stop in %s", timeout)
		return
	}
	refunded := 0
	for {
		select {
		case j := <-b.queue:
			if j.red != nil && j.sound.Managed {
				refunded++
			}
			b.finish(j.sound, j.red, false)
			continue
		default:
		}
		break
	}
	if refunded > 0 {
		b.log.Infof("Refunding %d redemptions that were still waiting", refunded)
	}
	done := make(chan struct{})
	go func() { b.resolving.Wait(); close(done) }()
	select {
	case <-done:
	case <-deadline:
		b.log.Warnf("Not all redemptions could be refunded in %s", timeout)
	}
}

func (b *Bot) play(ctx context.Context, j job) {
	if j.alert != nil {
		if hide, until := b.showAlert(ctx, j); hide != nil {
			// Hide after both the sound and the alert's time are over.
			defer func() {
				select {
				case <-ctx.Done():
				case <-time.After(time.Until(until)):
				}
				hide()
			}()
		}
	}
	if len(j.sound.OBS) > 0 {
		until, err := b.runOBS(ctx, j)
		if j.sound.File == "" && j.alert == nil { // only OBS actions
			b.finishOBSOnly(ctx, j, until, err)
			return
		}
		// The next sound waits until the video is over, as for alerts.
		defer waitUntil(ctx, until)
	}
	if j.sound.File == "" {
		return // alert only
	}
	out := b.output()
	if out == nil {
		b.log.Errorf("No audio output available for %q", j.sound.RewardTitle)
		b.emitJob(ActError, j, b.errText(i18n.E("err.noOutput")))
		b.finish(j.sound, j.red, false)
		return
	}
	master := b.cfg.Get().MasterVolume
	b.emitJob(ActPlaying, j, "")
	if err := out.Play(ctx, j.sound, master); err != nil {
		b.log.Errorf("Play %q failed: %v", j.sound.RewardTitle, err)
		b.emitJob(ActError, j, b.errText(err))
		b.finish(j.sound, j.red, false)
		return
	}
	b.emitJob(ActDone, j, "")
	b.finish(j.sound, j.red, true)
}

// runOBS does the job's OBS actions in order and says until when a video
// they started plays. A failing action is logged and the others still
// run; the first error is returned only when none worked.
func (b *Bot) runOBS(ctx context.Context, j job) (until time.Time, err error) {
	var run OBSRunner
	if b.obs != nil {
		run = b.obs()
	}
	if run == nil {
		b.log.Warnf("OBS actions of %q skipped: OBS is not connected", j.sound.RewardTitle)
		return time.Time{}, i18n.E("err.obsOffline")
	}
	start := time.Now()
	var longest time.Duration
	worked := false
	for _, a := range j.sound.OBS {
		d, aerr := run.RunAction(ctx, a)
		if aerr != nil {
			b.log.Errorf("OBS action for %q (%s %s %q) failed: %v", j.sound.RewardTitle, a.Kind, a.Action, a.Source, aerr)
			if err == nil {
				err = aerr
			}
			continue
		}
		worked = true
		longest = max(longest, d)
	}
	if !worked {
		return time.Time{}, err
	}
	return start.Add(min(longest, MaxOBSWait)), nil
}

// finishOBSOnly ends a job that only has OBS actions: like a sound, it
// counts as played once the video is over, or as failed (refunded) when
// no action worked.
func (b *Bot) finishOBSOnly(ctx context.Context, j job, until time.Time, err error) {
	if err != nil {
		b.emitJob(ActError, j, b.errText(err))
		b.finish(j.sound, j.red, false)
		return
	}
	b.emitJob(ActPlaying, j, "")
	waitUntil(ctx, until)
	b.emitJob(ActDone, j, "")
	b.finish(j.sound, j.red, true)
}

// waitUntil returns at t or when ctx ends.
func waitUntil(ctx context.Context, t time.Time) {
	d := time.Until(t)
	if d <= 0 {
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// showAlert starts the job's alert and says until when it stays.
func (b *Bot) showAlert(ctx context.Context, j job) (hide func(), until time.Time) {
	var ov Overlay
	if b.overlay != nil {
		ov = b.overlay()
	}
	if ov == nil {
		b.log.Warnf("Alert for %q skipped: OBS is not connected", j.sound.RewardTitle)
		return nil, time.Time{}
	}
	hide, length, err := ov.ShowAlert(ctx, *j.alert)
	if err != nil {
		b.log.Errorf("Alert for %q failed: %v", j.sound.RewardTitle, err)
		return nil, time.Time{}
	}
	d := time.Duration(j.alert.Seconds) * time.Second
	switch {
	case d > 0:
	case length > 0:
		d = length
	default:
		d = DefaultAlertSeconds * time.Second
	}
	return hide, time.Now().Add(d)
}

// HandleRedemption is called for every channel point redemption.
func (b *Bot) HandleRedemption(r twitch.Redemption) {
	cfg := b.cfg.Get()
	s, ok := FindSound(cfg.Sounds, r.RewardID, r.RewardTitle)
	if !ok {
		return // not a sound reward
	}
	s.RewardTitle = r.RewardTitle // show the current Twitch title
	if !s.Enabled {
		b.log.Infof("%s redeemed %q, but the sound is disabled", r.UserName, r.RewardTitle)
		b.emit(ActDisabled, s, r.UserName, false, "")
		b.finish(s, &r, false)
		return
	}
	now := time.Now()
	if wait, blocked := b.cd.Try(s, r.UserID, now); blocked {
		b.log.Infof("%s redeemed %q, still on cooldown (%s left)", r.UserName, r.RewardTitle, wait.Round(time.Second))
		b.emit(ActCooldown, s, r.UserName, false, wait.Round(time.Second).String())
		b.finish(s, &r, false)
		return
	}
	select {
	case b.queue <- job{sound: s, user: r.UserName, red: &r}:
		b.log.Infof("%s redeemed %q", r.UserName, r.RewardTitle)
		b.emit(ActQueued, s, r.UserName, false, "")
	default:
		b.log.Warnf("%s redeemed %q, but %d sounds are already waiting, skipped", r.UserName, r.RewardTitle, MaxQueue)
		b.cd.Release(s, r.UserID, now) // nothing played: no cooldown
		b.emit(ActQueueFull, s, r.UserName, false, "")
		b.finish(s, &r, false)
	}
}

// PlayEvent queues the action of a channel event: its sound (s.File, may
// be empty) and/or alert (may be nil). It shares the queue with
// redemptions, so a sub alert never talks over a redemption.
func (b *Bot) PlayEvent(s config.Sound, alert *Alert, user string) {
	select {
	case b.queue <- job{sound: s, user: user, event: true, alert: alert}:
	default:
		b.log.Warnf("Event action %q skipped, %d sounds are already waiting", s.RewardTitle, MaxQueue)
	}
}

// Test plays a sound without cooldowns. It still waits in the queue: one
// sound at a time, so a test never mixes with a redemption or an event.
func (b *Bot) Test(soundID string) {
	for _, s := range b.cfg.Get().Sounds {
		if s.ID != soundID {
			continue
		}
		select {
		case b.queue <- job{sound: s, test: true}:
		default:
			b.log.Warnf("Test of %q skipped, %d sounds are already waiting", s.RewardTitle, MaxQueue)
		}
		return
	}
	b.log.Warnf("Test: sound %s not found", soundID)
}

// FindSound matches by reward ID first; falls back to a case-insensitive
// title match for sounds that were configured without a reward ID.
func FindSound(sounds []config.Sound, rewardID, title string) (config.Sound, bool) {
	for _, s := range sounds {
		if s.RewardID != "" && s.RewardID == rewardID {
			return s, true
		}
	}
	for _, s := range sounds {
		if s.RewardID == "" && s.RewardTitle != "" && strings.EqualFold(strings.TrimSpace(s.RewardTitle), strings.TrimSpace(title)) {
			return s, true
		}
	}
	return config.Sound{}, false
}

// Cooldowns tracks when a sound (globally and per user) may play again.
// Cooldowns start when a redemption is accepted (not when playback ends), so
// they behave like Twitch's own reward cooldown.
type Cooldowns struct {
	mu     sync.Mutex
	global map[string]time.Time // soundID -> ready at
	user   map[string]time.Time // soundID+"|"+userID -> ready at
}

// NewCooldowns creates an empty tracker.
func NewCooldowns() *Cooldowns {
	return &Cooldowns{global: map[string]time.Time{}, user: map[string]time.Time{}}
}

// Try checks and, if allowed, starts the cooldowns. It returns how long the
// caller still has to wait when blocked.
func (c *Cooldowns) Try(s config.Sound, userID string, now time.Time) (time.Duration, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	userKey := s.ID + "|" + userID
	if ready, ok := c.global[s.ID]; ok && now.Before(ready) {
		return ready.Sub(now), true
	}
	if ready, ok := c.user[userKey]; ok && now.Before(ready) {
		return ready.Sub(now), true
	}
	if s.CooldownSeconds > 0 {
		c.global[s.ID] = now.Add(time.Duration(s.CooldownSeconds) * time.Second)
	}
	if s.UserCooldownSeconds > 0 {
		c.user[userKey] = now.Add(time.Duration(s.UserCooldownSeconds) * time.Second)
	}
	c.pruneLocked(now)
	return 0, false
}

// Release undoes the cooldowns a successful Try at now started, e.g. when
// the sound could not be queued after all. Later Trys are left alone.
func (c *Cooldowns) Release(s config.Sound, userID string, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t, ok := c.global[s.ID]; ok && t.Equal(now.Add(time.Duration(s.CooldownSeconds)*time.Second)) {
		delete(c.global, s.ID)
	}
	userKey := s.ID + "|" + userID
	if t, ok := c.user[userKey]; ok && t.Equal(now.Add(time.Duration(s.UserCooldownSeconds)*time.Second)) {
		delete(c.user, userKey)
	}
}

// GlobalReadyAt returns when the sound's global cooldown ends (zero = free).
func (c *Cooldowns) GlobalReadyAt(soundID string) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.global[soundID]
	if !time.Now().Before(t) {
		return time.Time{}
	}
	return t
}

// pruneLocked drops expired entries so the maps don't grow forever.
func (c *Cooldowns) pruneLocked(now time.Time) {
	for k, t := range c.global {
		if !now.Before(t) {
			delete(c.global, k)
		}
	}
	for k, t := range c.user {
		if !now.Before(t) {
			delete(c.user, k)
		}
	}
}
