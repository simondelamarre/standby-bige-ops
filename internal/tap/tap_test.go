package tap

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Port 0BB8 = 3000, 2382 = 9090. 0200A8C0 = 192.168.0.2, 0100007F = 127.0.0.1.
const tcp4 = `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000:0BB8 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1 1 0 100 0 0 10 0
   1: 0200A8C0:0BB8 0300A8C0:D431 01 00000000:00000000 00:00000000 00000000     0        0 2 1 0 20 4 30 10 -1
   2: 0100007F:0BB8 0100007F:A1B2 01 00000000:00000000 00:00000000 00000000     0        0 3 1 0 20 4 30 10 -1
   3: 0200A8C0:2382 0300A8C0:D432 01 00000000:00000000 00:00000000 00000000     0        0 4 1 0 20 4 30 10 -1
   4: 0200A8C0:0BB8 0300A8C0:D433 06 00000000:00000000 00:00000000 00000000     0        0 5 1 0 20 4 30 10 -1
`

// ::1 and ::ffff:192.168.0.3 on port 3000.
const tcp6 = `  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000000000000000000001000000:0BB8 00000000000000000000000001000000:C001 01 00000000:00000000 00:00000000 00000000     0        0 6 1 0 20 4 30 10 -1
   1: 0000000000000000FFFF00000200A8C0:0BB8 0000000000000000FFFF00000300A8C0:C002 01 00000000:00000000 00:00000000 00000000     0        0 7 1 0 20 4 30 10 -1
`

func TestCountInboundIgnoresLoopbackListenersAndOtherPorts(t *testing.T) {
	if n, err := CountInbound(strings.NewReader(tcp4), 3000); err != nil || n != 1 {
		t.Fatalf("tcp4: %d, %v; want 1", n, err)
	}
	if n, err := CountInbound(strings.NewReader(tcp6), 3000); err != nil || n != 1 {
		t.Fatalf("tcp6: %d, %v; want 1", n, err)
	}
}

func TestSampleAndActivityEndpoint(t *testing.T) {
	dir := t.TempDir()
	f4 := filepath.Join(dir, "tcp")
	if err := os.WriteFile(f4, []byte(tcp4), 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Unix(1_800_000_000, 0)
	tp := New(3000, "http://127.0.0.1:1/health")
	tp.Files = []string{f4, filepath.Join(dir, "missing")}
	tp.Now = func() time.Time { return at }
	if err := tp.Sample(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(tp.Handler())
	defer srv.Close()
	got, err := Client(srv.URL + "/activity")(context.Background())
	if err != nil || !got.Equal(at) {
		t.Fatalf("Client() = %v, %v; want %v", got, err, at)
	}
}

func TestAContinuouslyOpenConnectionCanExpireWithoutHidingANewOne(t *testing.T) {
	dir := t.TempDir()
	f4 := filepath.Join(dir, "tcp")
	if err := os.WriteFile(f4, []byte(tcp4), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	tp := New(3000, "http://127.0.0.1:1/health")
	tp.Files = []string{f4}
	tp.Now = func() time.Time { return now }
	tp.IgnoreConnectionsAfter = 2 * time.Minute

	if err := tp.Sample(); err != nil {
		t.Fatal(err)
	}
	first := tp.last
	now = now.Add(2 * time.Minute)
	if err := tp.Sample(); err != nil {
		t.Fatal(err)
	}
	if tp.conns != 0 || tp.ignored != 1 || !tp.last.Equal(first) {
		t.Fatalf("expired connection: conns=%d ignored=%d last=%v, want 0, 1, %v", tp.conns, tp.ignored, tp.last, first)
	}

	// A reconnect has a different inode and is fresh activity again.
	if err := os.WriteFile(f4, []byte(strings.Replace(tcp4, "        0 2 1 0 20", "        0 22 1 0 20", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if err := tp.Sample(); err != nil {
		t.Fatal(err)
	}
	if tp.conns != 1 || tp.ignored != 0 || !tp.last.Equal(now) {
		t.Fatalf("new connection: conns=%d ignored=%d last=%v, want 1, 0, %v", tp.conns, tp.ignored, tp.last, now)
	}
}

func TestHealthMirrorsTheApp(t *testing.T) {
	healthy := true
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !healthy {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer app.Close()
	srv := httptest.NewServer(New(3000, app.URL+"/health").Handler())
	defer srv.Close()
	for _, want := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		resp, err := http.Get(srv.URL + "/health")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("health = %d, want %d", resp.StatusCode, want)
		}
		healthy = false
	}
}

func TestActivityBeforeAnyTraffic(t *testing.T) {
	srv := httptest.NewServer(New(3000, "http://127.0.0.1:1/health").Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/activity")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var a activity
	if err := json.NewDecoder(resp.Body).Decode(&a); err != nil || a.LastActiveUnix != 0 {
		t.Fatalf("activity = %+v, %v", a, err)
	}
}

func TestProxyForwardsIgnoredRequestsWithoutMovingTheActivityClock(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-App-Path", r.URL.Path)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer app.Close()
	target, err := url.Parse(app.URL)
	if err != nil {
		t.Fatal(err)
	}
	rule, err := ParseIgnoreRule("GET:/api/admin/workspace/*/queue-status")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	tp := New(3000, app.URL+"/health")
	tp.Now = func() time.Time { return now }
	var ignored []string
	var counted []string
	tp.OnIgnore = func(rule IgnoreRule, req *http.Request) {
		ignored = append(ignored, rule.String()+" "+req.URL.Path)
	}
	tp.OnActivity = func(req *http.Request) {
		counted = append(counted, req.Method+" "+req.URL.Path)
	}
	proxy := httptest.NewServer(tp.Proxy(target, []IgnoreRule{rule}))
	defer proxy.Close()

	resp, err := http.Get(proxy.URL + "/api/admin/workspace/acme/queue-status?refresh=true")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted || resp.Header.Get("X-App-Path") == "" {
		t.Fatalf("ignored request was not forwarded: status=%d path=%q", resp.StatusCode, resp.Header.Get("X-App-Path"))
	}
	if !tp.last.IsZero() || tp.ignoredRequests != 1 || len(ignored) != 1 || len(counted) != 0 {
		t.Fatalf("ignored request changed activity: last=%v ignored=%d ignored_log=%v counted_log=%v", tp.last, tp.ignoredRequests, ignored, counted)
	}

	req, _ := http.NewRequest(http.MethodPost, proxy.URL+"/api/admin/workspace/acme/queue-status", nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !tp.last.Equal(now) {
		t.Fatalf("non-matching request did not count as activity: %v", tp.last)
	}
	if len(counted) != 1 || counted[0] != "POST /api/admin/workspace/acme/queue-status" {
		t.Fatalf("non-matching request activity log = %v", counted)
	}
}

func TestProxyCountsOnlyRequestsCarryingTheSessionCookie(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-App-Path", r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	defer app.Close()
	target, err := url.Parse(app.URL)
	if err != nil {
		t.Fatal(err)
	}
	rule, err := ParseIgnoreRule("GET:/api/admin/workspace/*/queue-status")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	tp := New(3000, app.URL+"/health")
	tp.Now = func() time.Time { return now }
	tp.ActivityCookies = []string{"tc-auth-token"}
	var anonymous, ignored, counted []string
	tp.OnAnonymous = func(req *http.Request) { anonymous = append(anonymous, req.URL.Path) }
	tp.OnIgnore = func(_ IgnoreRule, req *http.Request) { ignored = append(ignored, req.URL.Path) }
	tp.OnActivity = func(req *http.Request) { counted = append(counted, req.URL.Path) }
	proxy := httptest.NewServer(tp.Proxy(target, []IgnoreRule{rule}))
	defer proxy.Close()

	get := func(path string, cookies ...*http.Cookie) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, proxy.URL+path, nil)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("X-App-Path") != path {
			t.Fatalf("%s was not forwarded: status=%d path=%q", path, resp.StatusCode, resp.Header.Get("X-App-Path"))
		}
	}

	// A scanner: forwarded, never counted.
	get("/.env")
	get("/wp-config.php", &http.Cookie{Name: "other", Value: "x"})
	get("/config.yml", &http.Cookie{Name: "tc-auth-token", Value: ""})
	if !tp.last.IsZero() || tp.anonymousRequests != 3 || len(anonymous) != 3 || len(counted) != 0 {
		t.Fatalf("anonymous requests changed activity: last=%v anonymous=%d log=%v counted=%v", tp.last, tp.anonymousRequests, anonymous, counted)
	}

	// Ignore rules still win over the cookie: a logged-in poll stays technical.
	session := &http.Cookie{Name: "tc-auth-token", Value: "abc"}
	get("/api/admin/workspace/acme/queue-status", session)
	if !tp.last.IsZero() || tp.ignoredRequests != 1 || len(ignored) != 1 || tp.anonymousRequests != 3 {
		t.Fatalf("ignored request with cookie changed activity: last=%v ignored=%d anonymous=%d", tp.last, tp.ignoredRequests, tp.anonymousRequests)
	}

	// A logged-in user: counted.
	get("/dashboard", &http.Cookie{Name: "theme", Value: "dark"}, session)
	if !tp.last.Equal(now) || len(counted) != 1 || counted[0] != "/dashboard" {
		t.Fatalf("session request did not count as activity: last=%v counted=%v", tp.last, counted)
	}

	srv := httptest.NewServer(tp.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/activity")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body["anonymous_requests"] != float64(3) || body["ignored_requests"] != float64(1) {
		t.Fatalf("activity body = %v", body)
	}
}

func TestProxyWithoutActivityCookieCountsEveryRequest(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer app.Close()
	target, _ := url.Parse(app.URL)
	now := time.Unix(1_800_000_000, 0)
	tp := New(3000, app.URL+"/health")
	tp.Now = func() time.Time { return now }
	proxy := httptest.NewServer(tp.Proxy(target, nil))
	defer proxy.Close()
	resp, err := http.Get(proxy.URL + "/.env")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !tp.last.Equal(now) || tp.anonymousRequests != 0 {
		t.Fatalf("default proxy changed behaviour: last=%v anonymous=%d", tp.last, tp.anonymousRequests)
	}
	srv := httptest.NewServer(tp.Handler())
	defer srv.Close()
	resp, err = http.Get(srv.URL + "/activity")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["anonymous_requests"]; ok {
		t.Fatalf("anonymous_requests must be omitted when zero: %v", body)
	}
}

func TestValidCookieName(t *testing.T) {
	for _, good := range []string{"tc-auth-token", "__Host-session", "a", strings.Repeat("x", 64)} {
		if !ValidCookieName(good) {
			t.Fatalf("ValidCookieName(%q) = false", good)
		}
	}
	for _, bad := range []string{"", "a b", "a=b", "a;b", "é", strings.Repeat("x", 65)} {
		if ValidCookieName(bad) {
			t.Fatalf("ValidCookieName(%q) = true", bad)
		}
	}
}

func TestIgnoreRuleValidationAndMatching(t *testing.T) {
	for _, bad := range []string{"", "/health", "GET:health", "GET:/**"} {
		if _, err := ParseIgnoreRule(bad); err == nil {
			t.Fatalf("ParseIgnoreRule(%q) succeeded", bad)
		}
	}
	rule, err := ParseIgnoreRule("get:/wp-admin*")
	if err != nil || rule.String() != "GET:/wp-admin*" {
		t.Fatalf("rule = %+v, %v", rule, err)
	}
	if !rule.matches(httptest.NewRequest(http.MethodGet, "/wp-admin.php", nil)) {
		t.Fatal("expected WordPress scanner path to match")
	}
	if rule.matches(httptest.NewRequest(http.MethodPost, "/wp-admin.php", nil)) {
		t.Fatal("method-specific rule matched POST")
	}
}

func TestClientsKeepTheLatestTrafficAndFailOnAnyUnreachableTap(t *testing.T) {
	serve := func(unix int64) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(activity{LastActiveUnix: unix})
		}))
	}
	idle, busy := serve(0), serve(1_700_000_000)
	defer idle.Close()
	defer busy.Close()
	at, err := Clients([]string{idle.URL, busy.URL})(context.Background())
	if err != nil || at.Unix() != 1_700_000_000 {
		t.Fatalf("latest = %v, %v", at, err)
	}
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	if _, err := Clients([]string{busy.URL, down.URL})(context.Background()); err == nil || !strings.Contains(err.Error(), down.URL) {
		t.Fatalf("an unreachable tap must be an error naming it, got %v", err)
	}
}

// watched runs WatchLoopback on scripted dials, ten seconds apart; the last result repeats.
func watched(ctx context.Context, results ...error) (error, *int) {
	calls := 0
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	tp := New(3000, "http://127.0.0.1:3000/health")
	tp.Now = func() time.Time { now = now.Add(10 * time.Second); return now }
	tp.Dial = func(context.Context) error {
		calls++
		return results[min(calls, len(results))-1]
	}
	return tp.WatchLoopback(ctx, time.Millisecond, 30*time.Second), &calls
}

func TestLeavesOnceTheAppPortKeepsRefusing(t *testing.T) {
	err, calls := watched(context.Background(), syscall.ECONNREFUSED)
	if !errors.Is(err, ErrCutOff) || *calls != 4 {
		t.Fatalf("err = %v after %d dials", err, *calls)
	}
}

func TestAnAnsweringPortRestartsTheCount(t *testing.T) {
	refused := error(syscall.ECONNREFUSED)
	err, calls := watched(context.Background(), refused, refused, refused, nil, refused)
	if !errors.Is(err, ErrCutOff) || *calls != 8 {
		t.Fatalf("err = %v after %d dials", err, *calls)
	}
}

func TestOnlyARefusalCounts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err, _ := watched(ctx, context.DeadlineExceeded); err != nil {
		t.Fatalf("left on a timeout: %v", err)
	}
}

func TestWatchRecognisesARealRefusedPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	listening := New(port, "")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if err := listening.WatchLoopback(ctx, time.Millisecond, 20*time.Millisecond); err != nil {
		t.Fatalf("left while the app listens: %v", err)
	}
	ln.Close()
	if err := New(port, "").WatchLoopback(context.Background(), time.Millisecond, 20*time.Millisecond); !errors.Is(err, ErrCutOff) {
		t.Fatalf("err = %v", err)
	}
}

func TestServingAsksTheHealthNextToEachActivityProbe(t *testing.T) {
	var asked []string
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer down.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
	}))
	defer up.Close()

	if Serving(nil) != nil {
		t.Fatal("no tap: nothing to ask")
	}
	if Serving([]string{down.URL + "/activity"})(context.Background()) {
		t.Fatal("an app whose health fails is serving")
	}
	if !Serving([]string{down.URL + "/activity", up.URL + "/activity"})(context.Background()) {
		t.Fatal("one machine of the app serves: the app serves")
	}
	for _, p := range asked {
		if p != "/health" {
			t.Fatalf("asked %s, want /health", p)
		}
	}
}
