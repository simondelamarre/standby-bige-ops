// Package tap runs next to the app and tells the guardian when meaningful
// traffic last reached it. The legacy TCP mode stays outside the request path;
// proxy mode forwards HTTP traffic, can ignore explicit technical routes and can
// require a session cookie before a request counts as activity.
//
// It counts established inbound TCP connections on the app port from
// /proc/net/tcp and /proc/net/tcp6, ignoring loopback peers. It also answers
// the load balancer health check on its own port by asking the app over
// loopback, so health checks never count as traffic.
package tap

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// DefaultFiles are the kernel socket tables read on Linux.
var DefaultFiles = []string{"/proc/net/tcp", "/proc/net/tcp6"}

// ErrCutOff ends a tap whose app port keeps refusing connections over loopback.
var ErrCutOff = errors.New("the app port keeps refusing loopback connections: leaving so that Docker restarts the tap on the app's network")

type Tap struct {
	Port      int
	Files     []string
	AppHealth string // e.g. http://127.0.0.1:3000/health
	Now       func() time.Time
	Dial      func(context.Context) error // connects to the app port over loopback
	// IgnoreConnectionsAfter stops treating one continuously-open connection as
	// fresh activity after this delay. It is disabled by default. This is useful
	// for WebSockets and other long-lived connections behind a load balancer:
	// a new connection still records activity, but an abandoned browser tab
	// cannot keep a stack awake forever.
	IgnoreConnectionsAfter time.Duration
	// OnIgnore receives requests that the proxy forwards without counting them
	// as activity. It is intended for structured operational logs.
	OnIgnore func(IgnoreRule, *http.Request)
	// OnActivity receives requests that the proxy counts as activity. It is
	// intended for structured operational logs and must not mutate the request.
	OnActivity func(*http.Request)
	// ActivityCookies, when set, makes a proxied request count as activity only
	// if it carries one of these cookies with a non-empty value. Requests without
	// it (internet scanners, bots, anonymous visitors) are still forwarded to the
	// app unchanged. This is an activity heuristic, not an access control: the
	// cookie value is never checked.
	ActivityCookies []string
	// OnAnonymous receives requests that the proxy forwards without counting
	// them because they carry none of ActivityCookies. Scanners can send many of
	// them: callers should aggregate rather than log each one.
	OnAnonymous func(*http.Request)

	client            *http.Client
	mu                sync.Mutex
	last              time.Time
	conns             int
	ignored           int
	ignoredRequests   int
	anonymousRequests int
	seen              map[string]time.Time
}

// IgnoreRule excludes matching proxy requests from the activity clock. Path is
// a shell-style path pattern: * matches one path segment and ** is deliberately
// unsupported so a broad rule cannot hide an entire application by accident.
type IgnoreRule struct {
	Method string
	Path   string
}

// ParseIgnoreRule parses METHOD:/path/*; METHOD may be *.
func ParseIgnoreRule(value string) (IgnoreRule, error) {
	method, pattern, ok := strings.Cut(strings.TrimSpace(value), ":")
	method = strings.ToUpper(strings.TrimSpace(method))
	pattern = strings.TrimSpace(pattern)
	if !ok || method == "" || (method != "*" && strings.ContainsAny(method, " /\t\r\n")) {
		return IgnoreRule{}, fmt.Errorf("invalid ignore request %q: expected METHOD:/path/pattern", value)
	}
	if !strings.HasPrefix(pattern, "/") || strings.Contains(pattern, "**") {
		return IgnoreRule{}, fmt.Errorf("invalid ignore request %q: path must start with / and use single-segment * wildcards", value)
	}
	if _, err := path.Match(pattern, pattern); err != nil {
		return IgnoreRule{}, fmt.Errorf("invalid ignore request %q: %w", value, err)
	}
	return IgnoreRule{Method: method, Path: pattern}, nil
}

func (r IgnoreRule) String() string { return r.Method + ":" + r.Path }

// ValidCookieName reports whether name is an RFC 6265 cookie-name token of at
// most 64 characters.
func ValidCookieName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, c := range name {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.ContainsRune("!#$%&'*+-.^_`|~", c):
		default:
			return false
		}
	}
	return true
}

func (r IgnoreRule) matches(req *http.Request) bool {
	if r.Method != "*" && r.Method != req.Method {
		return false
	}
	matched, _ := path.Match(r.Path, req.URL.Path)
	return matched
}

func New(port int, appHealth string) *Tap {
	address := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	return &Tap{
		Port:      port,
		Files:     DefaultFiles,
		AppHealth: appHealth,
		Now:       time.Now,
		Dial: func(ctx context.Context) error {
			d := net.Dialer{Timeout: 3 * time.Second}
			conn, err := d.DialContext(ctx, "tcp", address)
			if err == nil {
				conn.Close()
			}
			return err
		},
		client: &http.Client{Timeout: 3 * time.Second},
		seen:   make(map[string]time.Time),
	}
}

// RecordActivity moves the activity clock to now.
func (t *Tap) RecordActivity() {
	t.mu.Lock()
	t.last = t.Now()
	t.mu.Unlock()
}

// hasActivityCookie reports whether req carries one of ActivityCookies; it is
// always true when no cookie is required.
func (t *Tap) hasActivityCookie(req *http.Request) bool {
	if len(t.ActivityCookies) == 0 {
		return true
	}
	for _, name := range t.ActivityCookies {
		if c, err := req.Cookie(name); err == nil && c.Value != "" {
			return true
		}
	}
	return false
}

// Proxy forwards every request to the local app. Matching rules and the
// optional session cookie affect only the idle clock: they never block or
// rewrite application traffic.
func (t *Tap) Proxy(target *url.URL, rules []IgnoreRule) http.Handler {
	proxy := httputil.NewSingleHostReverseProxy(target)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		for _, rule := range rules {
			if !rule.matches(req) {
				continue
			}
			t.mu.Lock()
			t.ignoredRequests++
			t.mu.Unlock()
			if t.OnIgnore != nil {
				t.OnIgnore(rule, req)
			}
			proxy.ServeHTTP(w, req)
			return
		}
		if !t.hasActivityCookie(req) {
			t.mu.Lock()
			t.anonymousRequests++
			t.mu.Unlock()
			if t.OnAnonymous != nil {
				t.OnAnonymous(req)
			}
			proxy.ServeHTTP(w, req)
			return
		}
		t.RecordActivity()
		if t.OnActivity != nil {
			t.OnActivity(req)
		}
		proxy.ServeHTTP(w, req)
	})
}

// Sample reads the socket tables once.
func (t *Tap) Sample() error {
	now := t.Now()
	total := 0
	ignored := 0
	live := make(map[string]bool)
	var errs []error
	for _, name := range t.Files {
		f, err := os.Open(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		ids, err := inboundConnections(f, t.Port)
		f.Close()
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}
		for _, id := range ids {
			key := name + "|" + id
			live[key] = true
			first, ok := t.seen[key]
			if !ok {
				first = now
				t.seen[key] = first
			}
			if t.IgnoreConnectionsAfter > 0 && now.Sub(first) >= t.IgnoreConnectionsAfter {
				ignored++
				continue
			}
			total++
		}
	}
	t.mu.Lock()
	for id := range t.seen {
		if !live[id] {
			delete(t.seen, id)
		}
	}
	t.conns = total
	t.ignored = ignored
	if total > 0 {
		t.last = now
	}
	t.mu.Unlock()
	return errors.Join(errs...)
}

// Run samples every interval until ctx ends.
func (t *Tap) Run(ctx context.Context, interval time.Duration, onErr func(error)) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		if err := t.Sample(); err != nil && onErr != nil {
			onErr(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// WatchLoopback returns ErrCutOff once every connection to the app port has been
// refused for after, and nil when ctx ends. The tap lives in the network namespace
// of the app container: when Docker restarts that container, the app gets a new
// namespace and the tap stays alone on the old one, where nothing listens. Only a
// restart of the tap brings it back. This is its own loop because a cut-off tap
// receives no health check at all. Any other outcome restarts the count: an app
// that is slow to start is never left behind for a timeout.
func (t *Tap) WatchLoopback(ctx context.Context, interval, after time.Duration) error {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	var since time.Time
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
		if !errors.Is(t.Dial(ctx), syscall.ECONNREFUSED) {
			since = time.Time{}
			continue
		}
		now := t.Now()
		if since.IsZero() {
			since = now
		}
		if now.Sub(since) >= after {
			return ErrCutOff
		}
	}
}

type activity struct {
	LastActiveUnix     int64 `json:"last_active_unix"`
	Connections        int   `json:"connections"`
	IgnoredConnections int   `json:"ignored_connections,omitempty"`
	IgnoredRequests    int   `json:"ignored_requests,omitempty"`
	AnonymousRequests  int   `json:"anonymous_requests,omitempty"`
}

// Handler serves GET /activity for the guardian and GET /health for the load balancer.
func (t *Tap) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /activity", func(w http.ResponseWriter, _ *http.Request) {
		t.mu.Lock()
		a := activity{Connections: t.conns, IgnoredConnections: t.ignored, IgnoredRequests: t.ignoredRequests, AnonymousRequests: t.anonymousRequests}
		if !t.last.IsZero() {
			a.LastActiveUnix = t.last.Unix()
		}
		t.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(a)
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, t.AppHealth, nil)
		if err == nil {
			var resp *http.Response
			if resp, err = t.client.Do(req); err == nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
				resp.Body.Close()
				if resp.StatusCode < 400 {
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, "app up\n")
					return
				}
			}
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "app down\n")
	})
	return mux
}

// CountInbound counts established connections whose local port is port and
// whose peer is not a loopback address.
func CountInbound(r io.Reader, port int) (int, error) {
	connections, err := inboundConnections(r, port)
	return len(connections), err
}

// inboundConnections returns stable socket identities for established inbound
// connections. Linux exposes the inode in the tenth column; the address pair is
// a safe fallback for fixtures or older kernels.
func inboundConnections(r io.Reader, port int) ([]string, error) {
	sc := bufio.NewScanner(r)
	var connections []string
	first := true
	for sc.Scan() {
		if first { // header line
			first = false
			continue
		}
		fields := strings.Fields(sc.Text())
		if len(fields) < 4 || fields[3] != "01" { // 01 = ESTABLISHED
			continue
		}
		_, lport, err := splitAddr(fields[1])
		if err != nil || lport != port {
			continue
		}
		rip, _, err := splitAddr(fields[2])
		if err != nil || rip.IsLoopback() {
			continue
		}
		id := fields[1] + ">" + fields[2]
		if len(fields) > 9 && fields[9] != "0" {
			id = fields[9]
		}
		connections = append(connections, id)
	}
	return connections, sc.Err()
}

// splitAddr decodes "0100007F:0BB8": a little-endian hex address and a hex port.
func splitAddr(s string) (net.IP, int, error) {
	hexIP, hexPort, ok := strings.Cut(s, ":")
	if !ok {
		return nil, 0, fmt.Errorf("bad address %q", s)
	}
	port, err := strconv.ParseUint(hexPort, 16, 16)
	if err != nil {
		return nil, 0, err
	}
	b, err := hex.DecodeString(hexIP)
	if err != nil || (len(b) != 4 && len(b) != 16) {
		return nil, 0, fmt.Errorf("bad address %q", s)
	}
	for i := 0; i < len(b); i += 4 {
		b[i], b[i+1], b[i+2], b[i+3] = b[i+3], b[i+2], b[i+1], b[i]
	}
	return net.IP(b), int(port), nil
}

// Clients reads every probe of an app served by several machines and returns
// the latest traffic among them. One unreachable probe is an error: the guardian
// never puts a user it cannot see to sleep.
func Clients(urls []string) func(context.Context) (time.Time, error) {
	reads := make([]func(context.Context) (time.Time, error), len(urls))
	for i, u := range urls {
		reads[i] = Client(u)
	}
	return func(ctx context.Context) (time.Time, error) {
		var latest time.Time
		for i, read := range reads {
			at, err := read(ctx)
			if err != nil {
				return time.Time{}, fmt.Errorf("%s: %w", urls[i], err)
			}
			if at.After(latest) {
				latest = at
			}
		}
		return latest, nil
	}
}

// Serving asks the health check of every tap (its /health, next to the
// /activity in urls): the app serves if one of them answers. The tap's health
// asks the app over loopback; nil without a tap.
func Serving(urls []string) func(context.Context) bool {
	if len(urls) == 0 {
		return nil
	}
	c := &http.Client{Timeout: 2 * time.Second}
	health := make([]string, 0, len(urls))
	for _, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		u.Path = path.Join(path.Dir(u.Path), "health")
		u.RawQuery = ""
		health = append(health, u.String())
	}
	return func(ctx context.Context) bool {
		for _, h := range health {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, h, nil)
			if err != nil {
				continue
			}
			resp, err := c.Do(req)
			if err != nil {
				continue
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return true
			}
		}
		return false
	}
}

// Client returns the guardian side: the last moment traffic reached the app.
func Client(url string) func(context.Context) (time.Time, error) {
	c := &http.Client{Timeout: 3 * time.Second}
	return func(ctx context.Context) (time.Time, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return time.Time{}, err
		}
		resp, err := c.Do(req)
		if err != nil {
			return time.Time{}, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return time.Time{}, fmt.Errorf("tap answered HTTP %d", resp.StatusCode)
		}
		var a activity
		if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&a); err != nil {
			return time.Time{}, err
		}
		if a.LastActiveUnix == 0 {
			return time.Time{}, nil
		}
		return time.Unix(a.LastActiveUnix, 0), nil
	}
}
