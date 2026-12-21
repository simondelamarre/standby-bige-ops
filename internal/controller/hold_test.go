package controller

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// hold makes r held by a deploy until `until`, with an app that serves or not.
func hold(t *testing.T, r *rig, until time.Time, serving *atomic.Bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hold-until")
	if err := os.WriteFile(path, []byte(strconv.FormatInt(until.Unix(), 10)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.ctrl.opt.HoldFile = path
	r.ctrl.opt.AppServing = func(context.Context) bool { return serving.Load() }
	return path
}

func TestADeployHoldTakesVisitorsOnlyWhileTheAppIsDown(t *testing.T) {
	r := newRig(t, nil, nil)
	r.ctrl.RequestWake("visit")
	r.waitPhase(t, Awake)
	var serving atomic.Bool
	serving.Store(true)
	hold(t, r, r.clock.Now().Add(time.Hour), &serving)

	if r.ctrl.Healthy() {
		t.Fatal("held, app serving: the guardian must stay out of the rotation")
	}
	if st := r.ctrl.Status(); st.Phase != Awake || !st.Held || st.CanWake || st.SleepInSeconds != nil {
		t.Fatalf("held, app serving: %+v", st)
	}
	serving.Store(false) // the deploy replaces the app container
	r.clock.Add(appCheckEvery)
	if !r.ctrl.Healthy() {
		t.Fatal("held, app down: the guardian must take the visitors")
	}
	if st := r.ctrl.Status(); st.Phase != Updating || st.Reason != "updating" {
		t.Fatalf("held, app down: %+v", st)
	}
	serving.Store(true)
	r.clock.Add(appCheckEvery)
	if r.ctrl.Healthy() {
		t.Fatal("the new version serves: the guardian must leave the rotation")
	}
}

func TestADeployHoldNeitherSleepsNorWakes(t *testing.T) {
	r := newRig(t, nil, nil)
	r.ctrl.RequestWake("visit")
	r.waitPhase(t, Awake)
	var serving atomic.Bool
	path := hold(t, r, r.clock.Now().Add(3*time.Hour), &serving)

	r.clock.Add(2 * time.Hour) // far past idle_after, no traffic
	r.tick()
	r.ctrl.Wait()
	if r.ctrl.Status().Phase == Asleep {
		t.Fatal("a held stack was put to sleep during its deploy")
	}
	if r.ctrl.RequestWake("visit") {
		t.Fatal("a held stack accepted a wake")
	}

	// The deploy ends: the idle clock starts again, no sleep at once.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	r.tick()
	r.ctrl.Wait()
	if r.ctrl.Status().Phase != Awake {
		t.Fatal("slept right after the deploy released the hold")
	}
	r.clock.Add(61 * time.Minute)
	r.tick()
	r.waitPhase(t, Asleep)
}

func TestAnExpiredOrUnreadableHoldIsNoHold(t *testing.T) {
	r := newRig(t, nil, nil)
	var serving atomic.Bool
	path := hold(t, r, r.clock.Now().Add(-time.Minute), &serving)
	if r.ctrl.held(r.clock.Now()) {
		t.Fatal("an expired hold still holds: a dead deploy would keep the stack up forever")
	}
	if err := os.WriteFile(path, []byte("soon"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r.ctrl.held(r.clock.Now()) {
		t.Fatal("an unreadable hold holds")
	}
	r.ctrl.opt.HoldFile = filepath.Join(t.TempDir(), "missing")
	if r.ctrl.held(r.clock.Now()) {
		t.Fatal("no file, yet held")
	}
}
