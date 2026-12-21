package web

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/simondelamarre/standby-bige-ops/internal/config"
	"github.com/simondelamarre/standby-bige-ops/internal/controller"
	"github.com/simondelamarre/standby-bige-ops/internal/store"
)

type fakeCtrl struct {
	status  controller.Status
	wakes   []string
	who     []store.Wake
	healthy bool
}

func (f *fakeCtrl) Status() controller.Status { return f.status }
func (f *fakeCtrl) Healthy() bool             { return f.healthy }
func (f *fakeCtrl) RequestWake(reason string) bool {
	f.wakes = append(f.wakes, reason)
	return true
}
func (f *fakeCtrl) RequestWakeFrom(reason string, who store.Wake) bool {
	f.who = append(f.who, who)
	return f.RequestWake(reason)
}

func newServer(t *testing.T, mutate func(*config.Config)) (*Server, *fakeCtrl) {
	t.Helper()
	cfg := config.Default()
	cfg.Tap.URL = "http://app:9090/activity"
	if mutate != nil {
		mutate(&cfg)
	}
	ctrl := &fakeCtrl{status: controller.Status{Phase: controller.Asleep, Steps: 3, CanWake: true}}
	s, err := New(ctrl, &cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s, ctrl
}

func get(h http.Handler, path, accept string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func postToken(h http.Handler, path, token string) int {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(url.Values{"token": {token}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

func TestVisitServesAnHonestWaitingPageWithoutWaking(t *testing.T) {
	s, ctrl := newServer(t, nil)
	rec := get(s.Traffic(), "/dashboard?x=1", "text/html,application/xhtml+xml")
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("code %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	if len(ctrl.wakes) != 0 {
		t.Fatalf("a request alone woke the stack: %v", ctrl.wakes)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "script-src 'self'") {
		t.Fatalf("CSP = %q", csp)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `lang="fr"`) || !strings.Contains(body, "On rallume le service") {
		t.Fatalf("page body:\n%s", body)
	}
}

func TestWaitingPageNamesWhatIsStartingWithoutStepNumbers(t *testing.T) {
	s, _ := newServer(t, nil)
	body := get(s.Traffic(), "/", "text/html").Body.String()
	for _, want := range []string{`data-t-machines="Démarrage des machines…"`, `data-t-soon="Encore quelques instants…"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %s in:\n%s", want, body)
		}
	}
	if strings.Contains(body, "data-t-step") {
		t.Fatalf("step numbers are back:\n%s", body)
	}
}

func TestTechnicalURLsNeverWake(t *testing.T) {
	s, ctrl := newServer(t, nil)
	for _, path := range []string{"/robots.txt", "/favicon.ico", "/.well-known/security.txt", "/_standby/status", "/_standby/app.js", "/_standby/unknown"} {
		get(s.Traffic(), path, "text/html")
	}
	if len(ctrl.wakes) != 0 {
		t.Fatalf("technical URLs woke the stack: %v", ctrl.wakes)
	}
	if body := get(s.Traffic(), "/robots.txt", "").Body.String(); !strings.Contains(body, "Disallow: /") {
		t.Fatalf("robots.txt = %q", body)
	}
}

func TestVisitWithoutOnVisitDoesNotWake(t *testing.T) {
	s, ctrl := newServer(t, func(c *config.Config) { c.Wake.OnVisit = false; c.Wake.Button = true })
	rec := get(s.Traffic(), "/", "text/html")
	if len(ctrl.wakes) != 0 {
		t.Fatalf("woke with on_visit disabled: %v", ctrl.wakes)
	}
	if !strings.Contains(rec.Body.String(), `action="/_standby/wake"`) {
		t.Fatal("the optional start button is missing")
	}
	if !strings.Contains(rec.Body.String(), `data-token=""`) {
		t.Fatal("a page that must not wake carries a wake token")
	}
	if code := postToken(s.Traffic(), "/_standby/visit", s.token()); code != http.StatusNotFound || len(ctrl.wakes) != 0 {
		t.Fatalf("visit wake with on_visit disabled: %d, wakes %v", code, ctrl.wakes)
	}
}

func TestRequestsThatDoNotRunThePageNeverWake(t *testing.T) {
	s, ctrl := newServer(t, nil)
	for _, c := range []struct{ method, path, accept string }{
		{http.MethodGet, "/", "*/*"},
		{http.MethodGet, "/signin", "text/html"},
		{http.MethodGet, "/wp-login.php", "text/html,application/xhtml+xml"},
		{http.MethodGet, "/.env", ""},
		{http.MethodGet, "/socket.io/?EIO=4&transport=polling", "*/*"},
		{http.MethodPost, "/api/webhook", "application/json"},
		{http.MethodPost, "/", "text/html"},
	} {
		req := httptest.NewRequest(c.method, c.path, nil)
		req.Header.Set("Accept", c.accept)
		s.Traffic().ServeHTTP(httptest.NewRecorder(), req)
	}
	if len(ctrl.wakes) != 0 {
		t.Fatalf("woken without the page running: %v", ctrl.wakes)
	}
}

func TestThePageAsksForTheWakeWithItsToken(t *testing.T) {
	s, ctrl := newServer(t, nil)
	now := time.Now()
	s.Now = func() time.Time { return now }
	body := get(s.Traffic(), "/", "text/html").Body.String()
	_, rest, found := strings.Cut(body, `data-token="`)
	token, _, closed := strings.Cut(rest, `"`)
	if !found || !closed || token == "" {
		t.Fatalf("no wake token in the page:\n%s", body)
	}

	for _, bad := range []string{"", token + "x"} {
		if code := postToken(s.Traffic(), "/_standby/visit", bad); code != http.StatusForbidden || len(ctrl.wakes) != 0 {
			t.Fatalf("token %q: %d, wakes %v", bad, code, ctrl.wakes)
		}
	}
	if code := postToken(s.Traffic(), "/_standby/visit", token); code != http.StatusNoContent {
		t.Fatalf("valid token: %d", code)
	}
	if len(ctrl.wakes) != 1 || ctrl.wakes[0] != "visit" {
		t.Fatalf("wakes = %v", ctrl.wakes)
	}
	now = now.Add(tokenTTL + time.Second)
	if code := postToken(s.Traffic(), "/_standby/visit", token); code != http.StatusForbidden || len(ctrl.wakes) != 1 {
		t.Fatalf("expired token: %d, wakes %v", code, ctrl.wakes)
	}
}

func TestStatusIsMinimalJSON(t *testing.T) {
	s, _ := newServer(t, nil)
	rec := get(s.Traffic(), "/_standby/status", "")
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("content type %q", rec.Header().Get("Content-Type"))
	}
	var fields map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{"phase": true, "step": true, "steps": true, "eta_seconds": true, "can_wake": true, "reason": true}
	for k := range fields {
		if !allowed[k] {
			t.Errorf("status exposes %q", k)
		}
	}
}

func TestAPIClientsGetJSON(t *testing.T) {
	s, ctrl := newServer(t, nil)
	rec := get(s.Traffic(), "/api/items", "application/json")
	if rec.Code != http.StatusServiceUnavailable || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("code %d, type %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if len(ctrl.wakes) != 0 {
		t.Fatalf("an API call woke the stack: %v", ctrl.wakes)
	}
}

func TestButtonTokenIsSignedAndExpires(t *testing.T) {
	s, ctrl := newServer(t, func(c *config.Config) { c.Wake.Button = true })
	now := time.Now()
	s.Now = func() time.Time { return now }
	tok := s.token()

	post := func(token string) int { return postToken(s.Traffic(), "/_standby/wake", token) }
	if code := post(tok + "x"); code != http.StatusForbidden {
		t.Fatalf("tampered token: %d", code)
	}
	if code := post(tok); code != http.StatusSeeOther || len(ctrl.wakes) != 1 {
		t.Fatalf("valid token: %d, wakes %v", code, ctrl.wakes)
	}
	now = now.Add(tokenTTL + time.Second)
	if code := post(tok); code != http.StatusForbidden {
		t.Fatalf("expired token: %d", code)
	}
}

func TestHealthFollowsTheController(t *testing.T) {
	ctrl := &fakeCtrl{healthy: true}
	if code := get(Health(ctrl), "/health", "").Code; code != http.StatusOK {
		t.Fatalf("asleep: %d", code)
	}
	ctrl.healthy = false
	if code := get(Health(ctrl), "/health", "").Code; code != http.StatusServiceUnavailable {
		t.Fatalf("awake: %d", code)
	}
}

func TestLogoIsSandboxed(t *testing.T) {
	dir := t.TempDir()
	svg := `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`
	if err := os.WriteFile(filepath.Join(dir, "logo.svg"), []byte(svg), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Tap.URL = "http://app:9090/activity"
	cfg.Page.Logo = "logo.svg"
	s, err := New(&fakeCtrl{}, &cfg, dir)
	if err != nil {
		t.Fatal(err)
	}
	rec := get(s.Traffic(), "/_standby/logo", "")
	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "sandbox") || rec.Header().Get("Content-Type") != "image/svg+xml" {
		t.Fatalf("logo headers: %v", rec.Header())
	}
	if err := os.WriteFile(filepath.Join(dir, "logo.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.Page.Logo = "logo.txt"
	if _, err := New(&fakeCtrl{}, &cfg, dir); err == nil {
		t.Fatal("accepted a logo that is neither PNG nor SVG")
	}
}

func TestShowSetupDescribesTheRules(t *testing.T) {
	s, ctrl := newServer(t, func(c *config.Config) {
		c.Wake.OnVisit, c.Wake.Button, c.Page.ShowSetup = false, true, true
		c.Schedule = &config.Schedule{Timezone: "Europe/Paris", Days: []string{"mon", "fri"}, Awake: []string{"08:00-12:00", "14:00-18:00"}}
	})
	body := get(s.Traffic(), "/", "text/html").Body.String()
	for _, want := range []string{"Mise en pause après 1 h sans trafic", "Réveil avec le bouton Démarrer", "08:00-12:00, 14:00-18:00 (lun ven, Europe/Paris)", "Clique sur Démarrer"} {
		if !strings.Contains(body, want) {
			t.Errorf("page does not say %q", want)
		}
	}
	if len(ctrl.wakes) != 0 {
		t.Fatalf("a visit woke the stack in button mode: %v", ctrl.wakes)
	}
}

func TestPageIsPersonalised(t *testing.T) {
	dir := t.TempDir()
	png := []byte("\x89PNG\r\n\x1a\nrest")
	if err := os.WriteFile(filepath.Join(dir, "logo.png"), png, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Tap.URL = "http://app:9090/activity"
	cfg.Page.AppName = "TenderCrunch"
	cfg.Page.Logo = "logo.png"
	cfg.Page.Primary = "#3d9e8f"
	s, err := New(&fakeCtrl{status: controller.Status{Phase: controller.Asleep, CanWake: true}}, &cfg, dir)
	if err != nil {
		t.Fatal(err)
	}
	body := get(s.Traffic(), "/", "text/html").Body.String()
	for _, want := range []string{"On rallume TenderCrunch", "TenderCrunch s&#39;était mis en veille", "ne pas dépenser d&#39;énergie", `rel="icon" href="/_standby/logo"`, `class="logo"`} {
		if !strings.Contains(body, want) {
			t.Errorf("page does not contain %q", want)
		}
	}
	if css := get(s.Traffic(), "/_standby/style.css", "").Body.String(); !strings.Contains(css, "--primary:#3d9e8f") {
		t.Errorf("colour missing from the stylesheet")
	}
}

func TestReasonCanBeReplacedOrHidden(t *testing.T) {
	s, _ := newServer(t, func(c *config.Config) { c.Page.Reason = "Pour la planète <b>et</b> ta facture." })
	body := get(s.Traffic(), "/", "text/html").Body.String()
	if !strings.Contains(body, "Pour la planète &lt;b&gt;et&lt;/b&gt; ta facture.") {
		t.Fatal("custom reason missing or not escaped")
	}
	s, _ = newServer(t, func(c *config.Config) { c.Page.ShowReason = false })
	if body := get(s.Traffic(), "/", "text/html").Body.String(); strings.Contains(body, `class="reason"`) {
		t.Fatal("reason shown although show_reason is false")
	}
}

func writeTemplate(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "page.html"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func templateServer(t *testing.T, body string) (*Server, error) {
	t.Helper()
	dir := t.TempDir()
	writeTemplate(t, dir, body)
	cfg := config.Default()
	cfg.Tap.URL = "http://app:9090/activity"
	cfg.Page.AppName = "Acme"
	cfg.Page.Template = "page.html"
	return New(&fakeCtrl{status: controller.Status{Phase: controller.Asleep, Steps: 3, CanWake: true}}, &cfg, dir)
}

func TestAPageTemplateReplacesThePageAndKeepsTheRuntime(t *testing.T) {
	s, err := templateServer(t, `<html><head>{{.Runtime}}<style>h1{color:{{.Colors.Primary}}}</style></head>`+
		`<body><h1>{{.Title}}</h1><div data-standby="progress"></div><script>document.title="x"</script></body></html>`)
	if err != nil {
		t.Fatal(err)
	}
	rec := get(s.Traffic(), "/", "text/html")
	body := rec.Body.String()
	for _, want := range []string{"<h1>On rallume Acme</h1>", "h1{color:#2563eb}", `id="standby-config"`, `"token":"`, "/_standby/app.js", `<script>document.title="x"</script>`} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in:\n%s", want, body)
		}
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d", rec.Code)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self' 'unsafe-inline'") || !strings.Contains(csp, "connect-src 'self'") || strings.Contains(csp, "https:") {
		t.Fatalf("template CSP = %q", csp)
	}
	// The other endpoints keep the strict policy.
	if csp := get(s.Traffic(), "/_standby/status", "").Header().Get("Content-Security-Policy"); csp != pageCSP {
		t.Fatalf("status CSP = %q", csp)
	}
}

// Values printed by a template are escaped: an app name cannot inject markup.
func TestAPageTemplateEscapesItsValues(t *testing.T) {
	dir := t.TempDir()
	writeTemplate(t, dir, `<html><head>{{.Runtime}}</head><body><h1>{{.AppName}}</h1><script>var n = {{.AppName}};</script></body></html>`)
	cfg := config.Default()
	cfg.Tap.URL = "http://app:9090/activity"
	cfg.Page.AppName = `</script><img src=x onerror=alert(1)>`
	cfg.Page.Template = "page.html"
	s, err := New(&fakeCtrl{status: controller.Status{Phase: controller.Asleep}}, &cfg, dir)
	if err != nil {
		t.Fatal(err)
	}
	body := get(s.Traffic(), "/", "text/html").Body.String()
	if strings.Contains(body, "<img src=x") || strings.Contains(body, "</script><img") {
		t.Fatalf("unescaped value:\n%s", body)
	}
}

func TestABrokenPageTemplateIsRefusedBeforeTheGuardianRuns(t *testing.T) {
	cases := map[string]string{
		"syntax":     `<html>{{.Runtime}}{{if}}</html>`,
		"no runtime": `<html><body>{{.Title}}</body></html>`,
		"bad field":  `<html>{{.Runtime}}{{.Nope}}</html>`,
	}
	for name, body := range cases {
		if _, err := templateServer(t, body); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestTheExampleTemplateRenders(t *testing.T) {
	body, err := os.ReadFile("../../examples/template/page.html")
	if err != nil {
		t.Fatal(err)
	}
	s, err := templateServer(t, string(body))
	if err != nil {
		t.Fatal(err)
	}
	if out := get(s.Traffic(), "/", "text/html").Body.String(); !strings.Contains(out, `data-standby="progress"`) {
		t.Fatalf("example lost its progress hook:\n%s", out)
	}
}

// A wake nobody expected must be traceable: the guardian keeps and logs who
// sent the request, cut to what tells a person from a robot or an open tab.
func TestAWakeRequestKeepsAndLogsWhoSentIt(t *testing.T) {
	s, ctrl := newServer(t, nil)
	var out bytes.Buffer
	s.Log = slog.New(slog.NewJSONHandler(&out, nil))
	req := httptest.NewRequest(http.MethodPost, "/_standby/visit", strings.NewReader(url.Values{"token": {s.token()}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) HeadlessChrome/131.0")
	req.Header.Set("Referer", "https://outscale.example.com/app/projects?id=secret")
	req.Header.Set("X-Forwarded-For", "203.0.113.77")
	req.Host = "outscale.example.com"
	rec := httptest.NewRecorder()
	s.Traffic().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("code %d", rec.Code)
	}
	want := store.Wake{
		Host: "outscale.example.com", UserAgent: "Mozilla/5.0 (X11; Linux x86_64) HeadlessChrome/131.0",
		Client: "203.0.113.0/24", Referer: "https://outscale.example.com",
	}
	if len(ctrl.who) != 1 || ctrl.who[0] != want {
		t.Fatalf("who = %+v, want %+v", ctrl.who, want)
	}
	line := out.String()
	for _, part := range []string{`"msg":"wake requested"`, `"reason":"visit"`, `"started":true`, `"client":"203.0.113.0/24"`, `HeadlessChrome`} {
		if !strings.Contains(line, part) {
			t.Fatalf("log %q lacks %s", line, part)
		}
	}
	if strings.Contains(line, "secret") || strings.Contains(line, "203.0.113.77") {
		t.Fatalf("log keeps more than the network and the origin: %q", line)
	}
}

// A request with an expired page starts nothing but is still logged.
func TestARefusedWakeRequestIsLoggedToo(t *testing.T) {
	s, ctrl := newServer(t, nil)
	var out bytes.Buffer
	s.Log = slog.New(slog.NewJSONHandler(&out, nil))
	if code := postToken(s.Traffic(), "/_standby/visit", "forged"); code != http.StatusForbidden || len(ctrl.wakes) != 0 {
		t.Fatalf("code %d, wakes %v", code, ctrl.wakes)
	}
	if !strings.Contains(out.String(), `"refused":"expired page"`) || !strings.Contains(out.String(), `"started":false`) {
		t.Fatalf("log %q", out.String())
	}
}

func TestADeployShowsAnUpdatePageNotAWake(t *testing.T) {
	s, ctrl := newServer(t, func(c *config.Config) { c.Page.AppName = "TenderCrunch" })
	ctrl.status = controller.Status{Phase: controller.Updating, Held: true, Reason: "updating"}
	body := get(s.Traffic(), "/", "text/html").Body.String()
	for _, want := range []string{"<h1>Mise à jour en cours</h1>", "nouvelle version", `data-t-updating="Mise à jour en cours`} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %s in:\n%s", want, body)
		}
	}
	if strings.Contains(body, "rallume") {
		t.Fatalf("an update is announced as a wake:\n%s", body)
	}
}
