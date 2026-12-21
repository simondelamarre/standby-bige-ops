// Command standby puts a stack to sleep when idle and wakes it on the next visit.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/simondelamarre/standby-bige-ops/internal/config"
	"github.com/simondelamarre/standby-bige-ops/internal/controller"
	"github.com/simondelamarre/standby-bige-ops/internal/driver"
	"github.com/simondelamarre/standby-bige-ops/internal/driver/docker"
	"github.com/simondelamarre/standby-bige-ops/internal/driver/outscale"
	"github.com/simondelamarre/standby-bige-ops/internal/driver/ovh"
	"github.com/simondelamarre/standby-bige-ops/internal/manifest"
	"github.com/simondelamarre/standby-bige-ops/internal/preview"
	"github.com/simondelamarre/standby-bige-ops/internal/probe"
	"github.com/simondelamarre/standby-bige-ops/internal/schedule"
	"github.com/simondelamarre/standby-bige-ops/internal/sequencer"
	"github.com/simondelamarre/standby-bige-ops/internal/store"
	"github.com/simondelamarre/standby-bige-ops/internal/tap"
	"github.com/simondelamarre/standby-bige-ops/internal/web"
)

var version = "dev"

type stringListFlag []string

func (values *stringListFlag) String() string { return fmt.Sprint([]string(*values)) }
func (values *stringListFlag) Set(value string) error {
	*values = append(*values, value)
	return nil
}

const usage = `usage: standby <command> [flags]

commands:
  run       run the guardian (--config config.json)
  tap       run the activity probe next to the app
  validate  check a configuration and its manifest
  preview   serve the waiting page with a simulated wake-up (--config config.json)
  version   print the version
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "run":
		err = run(os.Args[2:])
	case "tap":
		err = runTap(os.Args[2:])
	case "validate":
		err = validate(os.Args[2:])
	case "preview":
		err = runPreview(os.Args[2:])
	case "version":
		fmt.Println(version)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "standby:", err)
		os.Exit(1)
	}
}

type loaded struct {
	cfg    *config.Config
	m      *manifest.Manifest
	window *schedule.Window
	dir    string
}

func load(path string) (*loaded, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	m, err := manifest.Load(resolve(dir, cfg.Manifest))
	if err != nil {
		return nil, err
	}
	if m.Provider != cfg.Driver.Name {
		return nil, fmt.Errorf("manifest provider %q does not match driver %q", m.Provider, cfg.Driver.Name)
	}
	l := &loaded{cfg: cfg, m: m, dir: dir}
	if s := cfg.Schedule; s != nil {
		if l.window, err = schedule.Parse(s.Timezone, s.Days, s.Awake); err != nil {
			return nil, err
		}
	}
	return l, nil
}

func resolve(dir, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(dir, p)
}

func newDriver(l *loaded) (driver.Driver, error) {
	d := l.cfg.Driver
	switch d.Name {
	case "outscale":
		creds, err := outscale.LoadCredentials(resolve(l.dir, d.CredentialsFile))
		if err != nil {
			return nil, err
		}
		return outscale.New(d.Region, creds)
	case "ovh":
		creds, err := ovh.LoadCredentials(resolve(l.dir, d.CredentialsFile))
		if err != nil {
			return nil, err
		}
		return ovh.New(d.Endpoint, d.ServiceName, creds)
	default:
		return docker.NewUnix(d.DockerSocket), nil
	}
}

func validate(args []string) error {
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	path := fs.String("config", "config.json", "configuration file")
	live := fs.Bool("live", false, "also read the machine states from the provider (read-only)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	l, err := load(*path)
	if err != nil {
		return err
	}
	// The page (logo, template) is checked here too: the deploy validates a
	// configuration before it replaces the one the guardian runs.
	if _, err := web.New(preview.New(3, time.Second), l.cfg, l.dir); err != nil {
		return err
	}
	fmt.Printf("ok: stack %s, %d machines in %d waves\n", l.m.Stack, len(l.m.IDs()), len(l.m.Waves))
	if !*live {
		return nil
	}
	// Read-only check of the credentials and the machines: one state read.
	inner, err := newDriver(l)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	states, err := driver.NewGuard(inner, l.m.IDs()).States(ctx, l.m.IDs())
	if err != nil {
		return err
	}
	for _, id := range l.m.IDs() {
		fmt.Printf("  %s: %s\n", id, states[id])
	}
	return nil
}

func run(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	path := fs.String("config", "config.json", "configuration file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	l, err := load(*path)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	statePath := resolve(l.dir, l.cfg.State)
	st, err := store.Open(statePath)
	if err != nil {
		return err
	}
	inner, err := newDriver(l)
	if err != nil {
		return err
	}
	drv := driver.NewGuard(inner, l.m.IDs())
	seq := &sequencer.Sequencer{
		Driver: drv, Probe: probe.Check,
		Poll: 2 * time.Second, StateTimeout: 5 * time.Minute, ProbeTimeout: 5 * time.Minute,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctrl := controller.New(ctx, controller.Options{
		Config: l.cfg, Manifest: l.m, Seq: seq, Window: l.window, Store: st,
		Activity: tap.Clients(l.cfg.Tap.All()), Log: log,
		// A deploy holds the guardian by writing this file next to its state.
		HoldFile: filepath.Join(filepath.Dir(statePath), "hold-until"), AppServing: tap.Serving(l.cfg.Tap.All()),
	})
	page, err := web.New(ctrl, l.cfg, l.dir)
	if err != nil {
		return err
	}
	page.Log = log
	servers := []*http.Server{
		newServer(l.cfg.Listen, page.Traffic()),
		newServer(l.cfg.HealthListen, web.Health(ctrl)),
	}
	errc := make(chan error, len(servers))
	for _, srv := range servers {
		go func(srv *http.Server) {
			if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}(srv)
	}
	log.Info("guardian started", "version", version, "stack", l.m.Stack, "machines", len(l.m.IDs()))

	tick := func() {
		tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		ctrl.Tick(tctx)
	}
	tick()
	ticker := time.NewTicker(l.cfg.Tick.Duration)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			shutdown(servers)
			ctrl.Wait()
			return nil
		case err := <-errc:
			shutdown(servers)
			return err
		case <-ticker.C:
			tick()
		}
	}
}

func runTap(args []string) error {
	fs := flag.NewFlagSet("tap", flag.ContinueOnError)
	port := fs.Int("app-port", 3000, "port the app listens on")
	health := fs.String("app-health", "/health", "health path of the app, asked over loopback")
	listen := fs.String("listen", ":9090", "address for /activity and /health")
	proxyListen := fs.String("proxy-listen", "", "optional HTTP proxy address used for request-aware activity")
	interval := fs.Duration("interval", 5*time.Second, "sampling interval")
	ignoreConnectionsAfter := fs.Duration("ignore-connections-after", 0, "ignore one continuously-open app connection after this delay (0: never; useful for WebSockets)")
	var ignoreRequests stringListFlag
	fs.Var(&ignoreRequests, "ignore-request", "proxy request that does not count as activity, METHOD:/path/* (repeatable)")
	var activityCookies stringListFlag
	fs.Var(&activityCookies, "activity-cookie", "proxy requests count as activity only when they carry this session cookie (repeatable: any of them)")
	refused := fs.Duration("exit-when-refused", 3*time.Minute, "leave when the app port refuses loopback connections for this long, so Docker restarts the tap on the app's current network (0: never)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *port < 1 || *port > 65535 {
		return fmt.Errorf("invalid --app-port %d", *port)
	}
	if *ignoreConnectionsAfter > 0 && *ignoreConnectionsAfter < time.Minute {
		return fmt.Errorf("--ignore-connections-after must be 0 or at least 1m")
	}
	if len(ignoreRequests) > 0 && *proxyListen == "" {
		return errors.New("--ignore-request requires --proxy-listen")
	}
	if len(activityCookies) > 0 && *proxyListen == "" {
		return errors.New("--activity-cookie requires --proxy-listen")
	}
	for _, name := range activityCookies {
		if !tap.ValidCookieName(name) {
			return fmt.Errorf("invalid --activity-cookie %q: expected a cookie name of at most 64 token characters", name)
		}
	}
	if *proxyListen != "" && *proxyListen == *listen {
		return errors.New("--proxy-listen and --listen must be different")
	}
	rules := make([]tap.IgnoreRule, 0, len(ignoreRequests))
	for _, raw := range ignoreRequests {
		rule, err := tap.ParseIgnoreRule(raw)
		if err != nil {
			return err
		}
		rules = append(rules, rule)
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	t := tap.New(*port, fmt.Sprintf("http://127.0.0.1:%d%s", *port, *health))
	t.IgnoreConnectionsAfter = *ignoreConnectionsAfter
	// Each line says who sent the request (host, user agent, client network,
	// referer origin, cookie kind) so an operator can tell a person from a robot.
	t.OnIgnore = func(rule tap.IgnoreRule, req *http.Request) {
		log.Info("request ignored for activity",
			append([]any{"rule", rule.String(), "method", req.Method, "path", req.URL.Path}, t.Describe(req).LogAttrs()...)...)
	}
	t.OnActivity = func(req *http.Request) {
		log.Info("request counted as activity",
			append([]any{"method", req.Method, "path", req.URL.Path}, t.Describe(req).LogAttrs()...)...)
	}
	t.ActivityCookies = activityCookies
	t.OnAnonymous = anonymousLogger(log, time.Now, time.Minute, t.Describe)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *proxyListen == "" {
		go t.Run(ctx, *interval, func(err error) { log.Warn("sample failed", "err", err) })
	}
	srv := newServer(*listen, t.Handler())
	servers := []*http.Server{srv}
	if *proxyListen != "" {
		target, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", *port))
		servers = append(servers, newProxyServer(*proxyListen, t.Proxy(target, rules)))
	}
	errc := make(chan error, len(servers))
	for _, server := range servers {
		server := server
		go func() {
			if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}()
	}
	if *refused > 0 {
		go func() {
			if err := t.WatchLoopback(ctx, *interval, *refused); err != nil {
				errc <- err
			}
		}()
	}
	log.Info("tap started", "version", version, "app_port", *port, "proxy_listen", *proxyListen, "ignore_requests", len(rules), "activity_cookies", len(activityCookies), "ignore_connections_after", ignoreConnectionsAfter.String())
	select {
	case <-ctx.Done():
		shutdown(servers)
		return nil
	case err := <-errc:
		shutdown(servers)
		return err
	}
}

// anonymousLogger summarises requests that carry no activity cookie: internet
// scanners can send hundreds per minute, so it logs the first one, then at most
// one line per period with how many were seen since the previous line.
func anonymousLogger(log *slog.Logger, now func() time.Time, period time.Duration, describe func(*http.Request) tap.Visitor) func(*http.Request) {
	var mu sync.Mutex
	var since time.Time
	skipped := 0
	return func(req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		at := now()
		if !since.IsZero() && at.Sub(since) < period {
			skipped++
			return
		}
		attrs := []any{"method", req.Method, "path", req.URL.Path, "not_logged_since_last", skipped}
		if describe != nil {
			attrs = append(attrs, describe(req).LogAttrs()...)
		}
		log.Info("request without session cookie not counted as activity", attrs...)
		since = at
		skipped = 0
	}
}

// runPreview needs only the configuration: no manifest, no machine, no key.
func runPreview(args []string) error {
	fs := flag.NewFlagSet("preview", flag.ContinueOnError)
	path := fs.String("config", "config.json", "configuration file")
	listen := fs.String("listen", "127.0.0.1:8099", "address to serve the preview on")
	wake := fs.Duration("wake", 8*time.Second, "length of the simulated wake-up")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*path)
	if err != nil {
		return err
	}
	ctrl := preview.New(3, *wake)
	page, err := web.New(ctrl, cfg, filepath.Dir(*path))
	if err != nil {
		return err
	}
	// Edit the template and reload the browser: no restart needed.
	page.Reload = true
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv := newServer(*listen, preview.Handler(ctrl, page.Traffic()))
	errc := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	fmt.Printf("preview of the waiting page on http://%s (Ctrl+C to stop)\n", *listen)
	select {
	case <-ctx.Done():
		shutdown([]*http.Server{srv})
		return nil
	case err := <-errc:
		return err
	}
}

func newServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
}

// newProxyServer relays the application: its streams (server-sent events,
// WebSockets) and uploads last as long as the application needs, so the
// relay only bounds the request headers and idle keep-alive connections.
func newProxyServer(addr string, h http.Handler) *http.Server {
	srv := newServer(addr, h)
	srv.ReadTimeout = 0
	srv.WriteTimeout = 0
	return srv
}

func shutdown(servers []*http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, srv := range servers {
		_ = srv.Shutdown(ctx)
	}
}
