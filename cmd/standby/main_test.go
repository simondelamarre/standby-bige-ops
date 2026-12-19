package main

import (
	"bytes"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/simondelamarre/standby-bige-ops/internal/tap"
)

func TestTapActivityCookieFlagValidation(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--activity-cookie", "tc-auth-token"}, "--activity-cookie requires --proxy-listen"},
		{[]string{"--proxy-listen", ":0", "--listen", ":1", "--activity-cookie", "bad cookie"}, "invalid --activity-cookie"},
		{[]string{"--proxy-listen", ":0", "--listen", ":1", "--activity-cookie", ""}, "invalid --activity-cookie"},
	} {
		err := runTap(tc.args)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("runTap(%v) = %v; want %q", tc.args, err, tc.want)
		}
	}
}

func TestAnonymousLoggerSummarisesScannerBursts(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	now := time.Unix(1_800_000_000, 0)
	describe := (&tap.Tap{ActivityCookies: []string{"tc-auth-token"}}).Describe
	onAnonymous := anonymousLogger(log, func() time.Time { return now }, time.Minute, describe)
	for i := 0; i < 321; i++ {
		onAnonymous(httptest.NewRequest("GET", "/.env", nil))
	}
	if lines := strings.Count(buf.String(), "\n"); lines != 1 {
		t.Fatalf("burst logged %d lines, want 1:\n%s", lines, buf.String())
	}
	now = now.Add(time.Minute)
	req := httptest.NewRequest("GET", "/wp-config.php", nil)
	req.Header.Set("User-Agent", "zgrab/0.x")
	req.Header.Set("X-Forwarded-For", "198.51.100.77")
	onAnonymous(req)
	out := buf.String()
	if strings.Count(out, "\n") != 2 || !strings.Contains(out, `"not_logged_since_last":320`) || !strings.Contains(out, "/wp-config.php") {
		t.Fatalf("summary line missing:\n%s", out)
	}
	for _, want := range []string{`"user_agent":"zgrab/0.x"`, `"client":"198.51.100.0/24"`, `"cookie":"none"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("anonymous line lacks %s:\n%s", want, out)
		}
	}
	if strings.Contains(out, "198.51.100.77") {
		t.Fatalf("full client address logged:\n%s", out)
	}
}

// The relay carries server-sent events, WebSockets and uploads: a write or
// read deadline would cut them, as the 15 s write deadline cut chat streams.
func TestProxyServerKeepsLongStreamsOpen(t *testing.T) {
	srv := newProxyServer(":0", nil)
	if srv.ReadTimeout != 0 || srv.WriteTimeout != 0 {
		t.Fatalf("relay deadlines read=%v write=%v; want none", srv.ReadTimeout, srv.WriteTimeout)
	}
	if srv.ReadHeaderTimeout == 0 || srv.IdleTimeout == 0 {
		t.Fatalf("relay must still bound headers and idle connections: %+v", srv)
	}
	if health := newServer(":0", nil); health.WriteTimeout == 0 {
		t.Fatal("health and page servers keep their write deadline")
	}
}
