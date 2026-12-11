package main

import (
	"bytes"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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
	onAnonymous := anonymousLogger(log, func() time.Time { return now }, time.Minute)
	for i := 0; i < 321; i++ {
		onAnonymous(httptest.NewRequest("GET", "/.env", nil))
	}
	if lines := strings.Count(buf.String(), "\n"); lines != 1 {
		t.Fatalf("burst logged %d lines, want 1:\n%s", lines, buf.String())
	}
	now = now.Add(time.Minute)
	onAnonymous(httptest.NewRequest("GET", "/wp-config.php", nil))
	out := buf.String()
	if strings.Count(out, "\n") != 2 || !strings.Contains(out, `"not_logged_since_last":320`) || !strings.Contains(out, "/wp-config.php") {
		t.Fatalf("summary line missing:\n%s", out)
	}
}
