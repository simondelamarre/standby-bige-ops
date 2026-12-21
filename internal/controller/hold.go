package controller

import (
	"context"
	"os"
	"strconv"
	"strings"
	"time"
)

// A deploy holds the guardian: it writes to HoldFile the Unix time the hold
// ends, and removes the file when it is done. The end time bounds a deploy
// that died without removing it.
//
// While held, the guardian neither puts the stack to sleep nor wakes it, and
// it takes the visitors whenever the app does not answer its health check: a
// container being replaced shows an "update in progress" page instead of a
// load balancer error. Stopping the guardian during a deploy, as before,
// left the load balancer with no healthy backend at all.

// appCheckEvery spaces the health checks of the app: the load balancer and
// every open page ask the guardian, the app is asked at most this often.
const appCheckEvery = 2 * time.Second

// held reports whether a deploy hold is in force at now.
func (c *Controller) held(now time.Time) bool {
	if c.opt.HoldFile == "" {
		return false
	}
	b, err := os.ReadFile(c.opt.HoldFile)
	if err != nil {
		return false
	}
	until, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return false
	}
	return now.Before(time.Unix(until, 0))
}

// appDown reports whether the app fails its health checks, asked at most
// every appCheckEvery.
func (c *Controller) appDown(now time.Time) bool {
	if c.opt.AppServing == nil {
		return false
	}
	c.appMu.Lock()
	defer c.appMu.Unlock()
	if !c.appCheckedAt.IsZero() && now.Sub(c.appCheckedAt) < appCheckEvery && !now.Before(c.appCheckedAt) {
		return c.appDownSeen
	}
	ctx, cancel := context.WithTimeout(c.ctx, 2*time.Second)
	defer cancel()
	c.appDownSeen = !c.opt.AppServing(ctx)
	c.appCheckedAt = now
	return c.appDownSeen
}
