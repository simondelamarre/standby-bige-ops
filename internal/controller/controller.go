// Package controller decides when the stack sleeps and wakes.
//
// Rules: inside the schedule window the stack stays up: it is woken when the
// window opens, and again if it is found stopped (at most every scheduleRetry).
// Outside it, the stack sleeps once idle_after has passed without traffic, the
// idle clock starting when the stack came up, by a wake or by hand. A stack left
// half up (a machine stopped by hand, a wake that failed) is put back to sleep
// the same way: it would otherwise run, and cost, until the next visit. A wake starts
// once per visit or schedule and is refused once a cap is reached; caps count
// days and months in the schedule's time zone.
package controller

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/simondelamarre/standby-bige-ops/internal/config"
	"github.com/simondelamarre/standby-bige-ops/internal/driver"
	"github.com/simondelamarre/standby-bige-ops/internal/manifest"
	"github.com/simondelamarre/standby-bige-ops/internal/schedule"
	"github.com/simondelamarre/standby-bige-ops/internal/sequencer"
	"github.com/simondelamarre/standby-bige-ops/internal/store"
)

// scheduleRetry spaces the scheduled wakes that did not bring the stack up, so a
// failing wake does not spend the daily cap at every tick.
const scheduleRetry = 10 * time.Minute

type Phase string

const (
	Unknown  Phase = "unknown"
	Asleep   Phase = "asleep"
	Waking   Phase = "waking"
	Awake    Phase = "awake"
	Sleeping Phase = "sleeping"
	Partial  Phase = "partial"
	Failed   Phase = "failed"
	// Updating: a deploy holds the guardian and the app does not answer; the
	// guardian takes the visitors until the new version serves.
	Updating Phase = "updating"
)

// Status is public: it must never carry machine ids, addresses or error text.
type Status struct {
	Phase      Phase  `json:"phase"`
	Step       int    `json:"step"`
	Steps      int    `json:"steps"`
	ETASeconds int    `json:"eta_seconds,omitempty"`
	CanWake    bool   `json:"can_wake"`
	Reason     string `json:"reason,omitempty"`
	// Held: a deploy holds the guardian (see hold.go).
	Held bool `json:"held,omitempty"`
	// Only with page.show_setup.
	SleepInSeconds *int   `json:"sleep_in_seconds,omitempty"`
	Setup          *Setup `json:"setup,omitempty"`
}

// Setup is the part of the configuration a visitor may see.
type Setup struct {
	IdleAfterSeconds int      `json:"idle_after_seconds"`
	Timezone         string   `json:"timezone,omitempty"`
	Days             []string `json:"days,omitempty"`
	Awake            []string `json:"awake,omitempty"`
	WakeOnVisit      bool     `json:"wake_on_visit"`
	WakeButton       bool     `json:"wake_button"`
}

type Options struct {
	Config   *config.Config
	Manifest *manifest.Manifest
	Seq      *sequencer.Sequencer
	Window   *schedule.Window // nil: on demand only
	Store    *store.Store
	// Activity returns the last moment traffic reached the app; nil without a tap.
	Activity func(context.Context) (time.Time, error)
	// HoldFile holds the Unix time a deploy hold ends; empty: no hold.
	HoldFile string
	// AppServing asks the app's health checks; nil: the app is taken as serving.
	AppServing func(context.Context) bool
	Now        func() time.Time
	Log        *slog.Logger
}

type Controller struct {
	opt Options
	ctx context.Context
	wg  sync.WaitGroup

	mu           sync.Mutex
	phase        Phase
	progress     sequencer.Progress
	wakeStart    time.Time
	readyAt      time.Time
	lastActivity time.Time
	lastTick     time.Time
	activityLost bool // the probe failed while the stack was up
	inWindow     bool
	// Last wake started by the schedule.
	scheduleWakeAt time.Time
	holding        bool // the last tick saw a deploy hold

	appMu        sync.Mutex
	appCheckedAt time.Time
	appDownSeen  bool
}

// New returns a controller; ctx bounds the wake and sleep sequences it starts.
func New(ctx context.Context, opt Options) *Controller {
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Log == nil {
		opt.Log = slog.Default()
	}
	return &Controller{opt: opt, ctx: ctx, phase: Unknown}
}

// Healthy tells the load balancer whether to send visitors to the guardian:
// yes whenever the app is not fully up, no while it serves.
func (c *Controller) Healthy() bool {
	if now := c.opt.Now(); c.held(now) {
		// A deploy replaces the app: take the visitors whenever it does not answer.
		return c.appDown(now)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.phase != Awake && c.phase != Unknown
}

func (c *Controller) Status() Status {
	now := c.opt.Now()
	held := c.held(now)
	down := held && c.appDown(now)
	c.mu.Lock()
	defer c.mu.Unlock()
	st := Status{Phase: c.phase, Step: c.progress.Step, Steps: c.progress.Steps}
	if c.phase == Waking {
		if median, ok := c.opt.Store.MedianResume(); ok {
			left := median - now.Sub(c.wakeStart).Seconds()
			if left < 5 {
				left = 5
			}
			st.ETASeconds = int(left)
		}
	}
	st.CanWake, st.Reason = c.canWakeLocked(now)
	if c.phase == Failed {
		st.Reason = "error"
	}
	if held {
		// No countdown to a sleep that will not come while the deploy runs.
		st.Held, st.CanWake, st.Reason, st.SleepInSeconds = true, false, "updating", nil
		if down {
			st.Phase, st.Step, st.Steps, st.ETASeconds = Updating, 0, 0, 0
		}
	}
	cfg := c.opt.Config
	if cfg.Page.ShowSetup {
		st.Setup = &Setup{
			IdleAfterSeconds: int(cfg.IdleAfter.Seconds()),
			WakeOnVisit:      cfg.Wake.OnVisit,
			WakeButton:       cfg.Wake.Button,
		}
		if s := cfg.Schedule; s != nil {
			st.Setup.Timezone, st.Setup.Days, st.Setup.Awake = s.Timezone, s.Days, s.Awake
		}
		if c.phase == Awake && !c.inWindow {
			since := c.lastActivity
			if c.readyAt.After(since) {
				since = c.readyAt
			}
			if !since.IsZero() {
				left := int((cfg.IdleAfter.Duration - now.Sub(since)).Seconds())
				st.SleepInSeconds = &left
				if left < 0 {
					*st.SleepInSeconds = 0
				}
			}
		}
	}
	return st
}

// local puts t in the schedule's time zone, where caps count days and months.
func (c *Controller) local(t time.Time) time.Time {
	if c.opt.Window != nil {
		return t.In(c.opt.Window.Location())
	}
	return t
}

func (c *Controller) canWakeLocked(now time.Time) (bool, string) {
	caps := c.opt.Config.Caps
	if c.opt.Store.WakesOn(c.local(now)) >= caps.WakesPerDay || c.opt.Store.AwakeHours(c.local(now)) >= float64(caps.AwakeHoursPerMonth) {
		return false, "cap_reached"
	}
	return true, ""
}

// RequestWake starts a wake unless one is running, the stack is up or a cap is
// reached. It reports whether this call started the wake.
func (c *Controller) RequestWake(reason string) bool {
	return c.RequestWakeFrom(reason, store.Wake{})
}

// RequestWakeFrom is RequestWake for a request whose sender is known: the wake
// history keeps who asked, so a wake nobody expected can be traced.
func (c *Controller) RequestWakeFrom(reason string, who store.Wake) bool {
	if c.held(c.opt.Now()) {
		return false // the stack is being deployed: its machines are up
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.phase {
	case Waking, Awake, Sleeping, Unknown:
		return false
	}
	if ok, _ := c.canWakeLocked(c.opt.Now()); !ok {
		return false
	}
	c.startWakeLocked(reason, who)
	return true
}

func (c *Controller) startWakeLocked(reason string, who store.Wake) {
	now := c.opt.Now()
	who.At, who.Reason = now.UTC(), reason
	c.opt.Store.AddWake(who)
	c.phase = Waking
	c.wakeStart = now
	c.progress = sequencer.Progress{Steps: len(c.opt.Manifest.Waves) + 1}
	c.opt.Store.CountWake(c.local(now))
	c.saveLocked()
	c.opt.Log.Info("wake started", "reason", reason)
	c.wg.Add(1)
	go c.runWake()
}

func (c *Controller) runWake() {
	defer c.wg.Done()
	err := c.opt.Seq.Wake(c.ctx, c.opt.Manifest, func(p sequencer.Progress) {
		c.mu.Lock()
		c.progress = p
		c.mu.Unlock()
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.opt.Now()
	if err != nil {
		c.phase = Failed
		// The machines it did start must not run forever: the idle clock starts now.
		c.readyAt = now
		c.opt.Log.Error("wake failed", "err", err)
		return
	}
	took := now.Sub(c.wakeStart)
	c.opt.Store.AddResume(took.Seconds())
	c.saveLocked()
	c.phase = Awake
	c.readyAt = now
	c.lastActivity = now
	c.markWindowAwakeLocked(now)
	c.opt.Log.Info("stack awake", "seconds", int(took.Seconds()))
}

// markWindowAwakeLocked notes that the stack was up inside an awake range.
func (c *Controller) markWindowAwakeLocked(now time.Time) {
	if c.opt.Window != nil && c.opt.Window.Contains(now) {
		c.opt.Store.WindowAwakeAt = now.UTC()
	}
}

func (c *Controller) startSleepLocked(reason string) {
	c.phase = Sleeping
	c.opt.Log.Info("sleep started", "reason", reason)
	c.wg.Add(1)
	go c.runSleep()
}

func (c *Controller) runSleep() {
	defer c.wg.Done()
	// The guardian is already healthy: give the load balancer time to route
	// visitors to it before the app goes away.
	select {
	case <-time.After(c.opt.Config.LBSettle.Duration):
	case <-c.ctx.Done():
		return
	}
	err := c.opt.Seq.Sleep(c.ctx, c.opt.Manifest)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.phase = Failed
		c.opt.Log.Error("sleep failed", "err", err)
		return
	}
	c.phase = Asleep
	c.opt.Log.Info("stack asleep")
}

// Tick reconciles the observed machines with the rules. Call it periodically.
func (c *Controller) Tick(ctx context.Context) {
	ids := c.opt.Manifest.IDs()
	states, err := c.opt.Seq.Driver.States(ctx, ids)
	var activity time.Time
	var activityErr error
	if c.opt.Activity != nil {
		activity, activityErr = c.opt.Activity(ctx)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.opt.Now()
	previous := c.lastTick
	c.lastTick = now
	if err != nil {
		c.opt.Log.Warn("cannot read machine states", "err", err)
		return
	}
	observed := summarize(states, ids)
	if observed != Asleep && !previous.IsZero() {
		c.opt.Store.AddAwake(c.local(now), now.Sub(previous))
	}
	if activityErr == nil && activity.After(c.lastActivity) {
		c.lastActivity = activity
		c.opt.Log.Info("activity observed", "at", activity.UTC().Format(time.RFC3339))
	}
	held := c.held(now)
	inWindow := c.opt.Window != nil && c.opt.Window.Contains(now)
	windowOpened := inWindow && !c.inWindow
	c.inWindow = inWindow
	defer c.saveLocked()

	switch c.phase {
	case Waking, Sleeping:
		return // the running sequence owns the phase
	case Failed:
		if observed == Partial {
			// Keep the failure visible until the machines settle, but do not
			// leave the machines it started running outside the window.
			if !held && !inWindow && c.idleLocked(now) {
				c.startSleepLocked("idle_after_failure")
			}
			return
		}
	}
	if c.phase != observed {
		c.opt.Log.Info("observed", "phase", observed)
		if observed == Awake || observed == Partial {
			// Up without a wake of ours (started by hand, guardian restarted),
			// or half up: the idle clock starts now, not at the last traffic seen.
			c.readyAt = now
		}
	}
	c.phase = observed

	if c.phase == Awake {
		c.markWindowAwakeLocked(now)
	}
	if held {
		// A deploy runs: no sleep and no wake until it releases the hold.
		if !c.holding {
			c.opt.Log.Info("held by a deploy: no sleep, no wake")
		}
		c.holding = true
		return
	}
	if c.holding {
		// The deploy may have taken longer than idle_after: count from now.
		c.holding = false
		c.readyAt = now
		c.opt.Log.Info("deploy hold released, idle clock restarted")
	}

	switch c.phase {
	case Asleep, Partial:
		// The schedule starts the stack when a range opens, and again only if
		// that wake did not bring it up. Once it has been up in this opening, a
		// stop is a pause someone wanted: it holds until the next opening or a visit.
		served := !c.opt.Store.WindowAwakeAt.IsZero() && c.opt.Window != nil &&
			c.opt.Window.OpenThroughout(c.opt.Store.WindowAwakeAt, now)
		retry := windowOpened || c.scheduleWakeAt.IsZero() || now.Sub(c.scheduleWakeAt) >= scheduleRetry
		if inWindow && !served && retry && c.opt.Config.Wake.Schedule {
			if ok, _ := c.canWakeLocked(now); ok {
				c.scheduleWakeAt = now
				c.startWakeLocked("schedule", store.Wake{})
				return
			}
		}
		// Half a stack serves nobody: visitors already get the waiting page, and
		// the activity probe is usually down with the app VM. Put the rest to sleep.
		if c.phase == Partial && !inWindow && c.idleLocked(now) {
			c.startSleepLocked("idle_partial")
		}
	case Awake:
		if c.opt.Activity != nil && activityErr != nil {
			c.activityLost = true
		} else if c.activityLost {
			// Nothing was seen during the outage: someone may have used the app.
			c.activityLost = false
			c.lastActivity = now
			c.opt.Log.Info("activity probe readable again, idle clock restarted")
		}
		if inWindow {
			return
		}
		if c.opt.Activity != nil && activityErr != nil {
			// Never cut a user we cannot see: stay up; the awake-hours cap bounds the cost.
			c.opt.Log.Warn("activity probe unreachable, staying awake", "err", activityErr)
			return
		}
		if c.idleLocked(now) {
			c.startSleepLocked("idle")
		} else if c.opt.Store.AwakeHours(c.local(now)) >= float64(c.opt.Config.Caps.AwakeHoursPerMonth) {
			c.startSleepLocked("cap_reached")
		}
	}
}

// idleLocked reports whether idle_after has passed since the last traffic, or
// since the idle clock started if that is later.
func (c *Controller) idleLocked(now time.Time) bool {
	since := c.lastActivity
	if c.readyAt.After(since) {
		since = c.readyAt
	}
	if since.IsZero() {
		// The guardian restarted while the stack was up: start the idle clock now.
		c.lastActivity = now
		return false
	}
	return now.Sub(since) >= c.opt.Config.IdleAfter.Duration
}

// Wait blocks until running sequences finish.
func (c *Controller) Wait() { c.wg.Wait() }

func (c *Controller) saveLocked() {
	if err := c.opt.Store.Save(); err != nil {
		c.opt.Log.Warn("cannot save state", "err", err)
	}
}

func summarize(states map[string]driver.State, ids []string) Phase {
	running, stopped := 0, 0
	for _, id := range ids {
		switch states[id] {
		case driver.Running:
			running++
		case driver.Stopped:
			stopped++
		case driver.Missing:
			return Failed
		}
	}
	switch {
	case running == len(ids):
		return Awake
	case stopped == len(ids):
		return Asleep
	default:
		return Partial
	}
}
