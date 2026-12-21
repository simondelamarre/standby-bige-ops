// Package web serves the waiting page on the app's domain and the health
// endpoint the load balancer probes.
package web

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/simondelamarre/standby-bige-ops/internal/config"
	"github.com/simondelamarre/standby-bige-ops/internal/controller"
	"github.com/simondelamarre/standby-bige-ops/internal/store"
	"github.com/simondelamarre/standby-bige-ops/internal/tap"
)

//go:embed assets/page.html assets/app.js
var assets embed.FS

const (
	maxLogo     = 64 << 10
	maxTemplate = 256 << 10
	tokenTTL    = 15 * time.Minute
	pageCSP     = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"
	sandboxCSP  = "default-src 'none'; style-src 'unsafe-inline'; sandbox"
	// A page template written by the operator may hold its own <style> and
	// <script>. Every value it prints is escaped by html/template and none comes
	// from the visitor; nothing outside the guardian's origin may load.
	templateCSP = "default-src 'none'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"
)

// Controller is what the web layer needs from the controller.
type Controller interface {
	Status() controller.Status
	RequestWake(reason string) bool
	// RequestWakeFrom also keeps who asked, so an unexpected wake can be traced.
	RequestWakeFrom(reason string, who store.Wake) bool
	Healthy() bool
}

type Server struct {
	ctrl   Controller
	page   config.Page
	setup  []string
	wake   config.Wake
	text   texts
	tmpl   *template.Template
	js     []byte
	css    []byte
	logo   []byte
	logoCT string
	key    []byte
	Now    func() time.Time
	// custom replaces the built-in page when page.template is set.
	custom     *template.Template
	customPath string
	// Reload reads the template again at every visit: for `standby preview`.
	Reload bool
	// Log receives one line per wake request, with who sent it; nil logs nothing.
	Log *slog.Logger
}

// New prepares the page. logoDir resolves a relative page.logo path.
func New(ctrl Controller, cfg *config.Config, logoDir string) (*Server, error) {
	tmpl, err := template.ParseFS(assets, "assets/page.html")
	if err != nil {
		return nil, err
	}
	js, err := assets.ReadFile("assets/app.js")
	if err != nil {
		return nil, err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	s := &Server{
		ctrl: ctrl, page: cfg.Page, wake: cfg.Wake, text: textsFor(cfg.Page.Lang),
		tmpl: tmpl, js: js, css: stylesheet(cfg.Page), key: key, Now: time.Now,
	}
	if cfg.Page.ShowSetup {
		s.setup = setupLines(cfg, s.text)
	}
	if cfg.Page.Logo != "" {
		path := cfg.Page.Logo
		if !strings.HasPrefix(path, "/") {
			path = logoDir + "/" + path
		}
		if s.logo, s.logoCT, err = loadLogo(path); err != nil {
			return nil, err
		}
	}
	if cfg.Page.Template != "" {
		s.customPath = cfg.Page.Template
		if !strings.HasPrefix(s.customPath, "/") {
			s.customPath = logoDir + "/" + s.customPath
		}
		if s.custom, err = LoadTemplate(s.customPath); err != nil {
			return nil, err
		}
		// A template that cannot render must be caught before the guardian runs.
		if err := s.custom.Execute(io.Discard, s.data(controller.Status{Phase: controller.Asleep, Steps: 3, CanWake: true})); err != nil {
			return nil, fmt.Errorf("page.template %s: %w", cfg.Page.Template, err)
		}
	}
	return s, nil
}

// LoadTemplate parses an operator page template of at most 256 KiB.
func LoadTemplate(path string) (*template.Template, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxTemplate+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxTemplate {
		return nil, fmt.Errorf("page template %s is larger than 256 KiB", path)
	}
	t, err := template.New("page").Parse(string(b))
	if err != nil {
		return nil, fmt.Errorf("page template: %w", err)
	}
	if !strings.Contains(string(b), ".Runtime") {
		return nil, fmt.Errorf("page template %s must print {{.Runtime}}: without it the page neither wakes the stack nor follows the progress", path)
	}
	return t, nil
}

func loadLogo(path string) ([]byte, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxLogo+1))
	if err != nil {
		return nil, "", err
	}
	if len(b) > maxLogo {
		return nil, "", fmt.Errorf("logo %s is larger than 64 KiB", path)
	}
	if bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")) {
		return b, "image/png", nil
	}
	head := bytes.TrimSpace(b)
	if (bytes.HasPrefix(head, []byte("<svg")) || bytes.HasPrefix(head, []byte("<?xml"))) && bytes.Contains(b, []byte("<svg")) {
		return b, "image/svg+xml", nil
	}
	return nil, "", errors.New("logo must be a PNG or an SVG file")
}

// Traffic is the handler behind the load balancer when the app sleeps.
func (s *Server) Traffic() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_standby/status", s.status)
	mux.HandleFunc("GET /_standby/app.js", static(s.js, "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /_standby/style.css", static(s.css, "text/css; charset=utf-8"))
	mux.HandleFunc("GET /_standby/logo", s.serveLogo)
	mux.HandleFunc("POST /_standby/wake", s.wakeButton)
	mux.HandleFunc("POST /_standby/visit", s.wakeVisit)
	mux.HandleFunc("/_standby/", http.NotFound)
	// Technical URLs get no waiting page.
	mux.HandleFunc("GET /robots.txt", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "User-agent: *\nDisallow: /\n")
	})
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("/.well-known/", http.NotFound)
	mux.HandleFunc("/", s.visit)
	return secure(mux)
}

// Health answers the load balancer: 200 while the guardian should receive
// visitors (the app is not fully up), 503 while the app serves.
func Health(ctrl Controller) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if ctrl.Healthy() {
			_, _ = io.WriteString(w, "standby serving\n")
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "app serving\n")
	})
	return mux
}

func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", pageCSP)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func static(body []byte, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write(body)
	}
}

func (s *Server) serveLogo(w http.ResponseWriter, r *http.Request) {
	if s.logo == nil {
		http.NotFound(w, r)
		return
	}
	// An SVG opened directly must not run scripts on the app's origin.
	w.Header().Set("Content-Security-Policy", sandboxCSP)
	w.Header().Set("Content-Type", s.logoCT)
	_, _ = w.Write(s.logo)
}

func (s *Server) status(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.ctrl.Status())
}

// visit serves the waiting page and wakes nothing: robots, scanners and open
// tabs reach this handler as well as people. The page asks for the wake once a
// browser runs it, see wakeVisit.
func (s *Server) visit(w http.ResponseWriter, r *http.Request) {
	st := s.ctrl.Status()
	retry := 30
	if st.ETASeconds > 0 {
		retry = min(max(st.ETASeconds, 5), 300)
	}
	w.Header().Set("Retry-After", strconv.Itoa(retry))
	if !strings.Contains(r.Header.Get("Accept"), "text/html") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": st.Phase, "retry_after": retry})
		return
	}
	data := s.data(st)
	var buf bytes.Buffer
	if custom := s.template(); custom != nil {
		if err := custom.Execute(&buf, data); err == nil {
			w.Header().Set("Content-Security-Policy", templateCSP)
		} else {
			// Never leave visitors without a page: fall back to the built-in one.
			buf.Reset()
			custom = nil
		}
		if custom != nil {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write(buf.Bytes())
			return
		}
	}
	if err := s.tmpl.Execute(&buf, data); err != nil {
		http.Error(w, "standby page unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) wakeButton(w http.ResponseWriter, r *http.Request) {
	if !s.wake.Button {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil || !s.validToken(r.PostForm.Get("token")) {
		s.logWake(r, "button", false, "expired page")
		http.Error(w, "expired page, reload it", http.StatusForbidden)
		return
	}
	s.logWake(r, "button", s.ctrl.RequestWakeFrom("button", wakeFrom(r)), "")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// wakeVisit is called by the waiting page once a browser runs it.
func (s *Server) wakeVisit(w http.ResponseWriter, r *http.Request) {
	if !s.wake.OnVisit {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil || !s.validToken(r.PostForm.Get("token")) {
		s.logWake(r, "visit", false, "expired page")
		http.Error(w, "expired page, reload it", http.StatusForbidden)
		return
	}
	s.logWake(r, "visit", s.ctrl.RequestWakeFrom("visit", wakeFrom(r)), "")
	w.WriteHeader(http.StatusNoContent)
}

// wakeFrom is who sent a wake request, as the load balancer passed it on.
func wakeFrom(r *http.Request) store.Wake {
	v := tap.DescribeRequest(r)
	return store.Wake{Host: v.Host, UserAgent: v.UserAgent, Client: v.Client, Referer: v.Referer}
}

// logWake says who asked for a wake and whether it started one: an already
// awake stack or a reached cap starts nothing.
func (s *Server) logWake(r *http.Request, reason string, started bool, refused string) {
	if s.Log == nil {
		return
	}
	attrs := []any{"reason", reason, "started", started}
	if refused != "" {
		attrs = append(attrs, "refused", refused)
	}
	s.Log.Info("wake requested", append(attrs, tap.DescribeRequest(r).LogAttrs()...)...)
}

// token is a timestamp signed with a per-process key, valid tokenTTL.
func (s *Server) token() string {
	b := make([]byte, 8, 8+sha256.Size)
	binary.BigEndian.PutUint64(b, uint64(s.Now().Unix()))
	mac := hmac.New(sha256.New, s.key)
	mac.Write(b)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(b))
}

func (s *Server) validToken(tok string) bool {
	b, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil || len(b) != 8+sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, s.key)
	mac.Write(b[:8])
	if !hmac.Equal(mac.Sum(nil), b[8:]) {
		return false
	}
	issued := time.Unix(int64(binary.BigEndian.Uint64(b[:8])), 0)
	age := s.Now().Sub(issued)
	return age >= 0 && age <= tokenTTL
}

// template returns the operator template, read again when Reload is set.
func (s *Server) template() *template.Template {
	if s.custom == nil || !s.Reload {
		return s.custom
	}
	if t, err := LoadTemplate(s.customPath); err == nil {
		return t
	}
	return s.custom
}

// data is what both the built-in page and an operator template print.
func (s *Server) data(st controller.Status) pageData {
	data := pageData{
		Lang: s.page.Lang, Title: s.page.Title, Message: s.page.Message, Contact: s.page.Contact,
		AppName: s.page.AppName, HasLogo: s.logo != nil, ShowETA: s.page.ShowETA, Visit: s.wake.OnVisit,
		T: s.text, Setup: s.setup, Phase: string(st.Phase),
		Colors: colors{Primary: s.page.Primary, Background: s.page.Background, Text: s.page.Text},
	}
	if data.HasLogo {
		data.LogoURL = "/_standby/logo"
	}
	name := s.page.AppName
	if data.Title == "" {
		data.Title = s.text.DefaultTitle
		if name != "" {
			data.Title = fmt.Sprintf(s.text.NamedTitle, name)
		}
	}
	if data.Message == "" {
		data.Message = s.text.DefaultMessage
		if name != "" {
			data.Message = fmt.Sprintf(s.text.NamedMessage, name)
		}
	}
	if st.Phase == controller.Updating {
		// Not a wake: say the service is being updated, whatever the page says about sleeping.
		data.Title, data.Message = s.text.UpdatingTitle, s.text.UpdatingMessage
	}
	if s.page.ShowReason && st.Phase != controller.Updating {
		data.Reason = s.page.Reason
		if data.Reason == "" {
			data.Reason = s.text.DefaultReason
		}
	}
	data.Button = s.wake.Button
	if s.wake.Button || s.wake.OnVisit {
		data.Token = s.token()
	}
	data.Runtime = s.runtime(data)
	return data
}

// runtime links the stylesheet and the script that asks for the wake and
// follows the progress, with the strings it shows, as one JSON document.
// encoding/json escapes <, > and &: the document cannot close its <script>.
func (s *Server) runtime(d pageData) template.HTML {
	cfg := map[string]string{
		"visit": strconv.FormatBool(d.Visit), "showEta": strconv.FormatBool(d.ShowETA),
		"tStarting": d.T.Starting, "tMachines": d.T.Machines, "tApp": d.T.App, "tEta": d.T.ETA,
		"tSoon": d.T.Soon, "tReady": d.T.Ready, "tSlow": d.T.Slow, "tCap": d.T.Cap,
		"tError": d.T.Error, "tSleep": d.T.Sleep, "tAsleep": d.T.Asleep, "tUpdating": d.T.Updating,
	}
	if d.Visit {
		cfg["token"] = d.Token
	}
	b, _ := json.Marshal(cfg)
	return template.HTML(`<link rel="stylesheet" href="/_standby/style.css">` +
		`<script id="standby-config" type="application/json">` + string(b) + `</script>` +
		`<script src="/_standby/app.js" defer></script>`)
}

type colors struct{ Primary, Background, Text string }

// pageData is documented for template authors in docs/page-template.md.
type pageData struct {
	Lang, Title, Message, Contact string
	AppName, Reason               string
	HasLogo, ShowETA, Visit       bool
	LogoURL                       string
	Button                        bool
	Token                         string
	Setup                         []string
	Phase                         string
	Colors                        colors
	Runtime                       template.HTML
	T                             texts
}

// setupLines describes the schedule and idle rule in plain words.
func setupLines(cfg *config.Config, t texts) []string {
	lines := []string{fmt.Sprintf(t.IdleRule, humanDuration(cfg.IdleAfter.Duration))}
	if cfg.Wake.OnVisit {
		lines = append(lines, t.WakeVisit)
	}
	if cfg.Wake.Button {
		lines = append(lines, t.WakeButton)
	}
	if s := cfg.Schedule; s != nil {
		days := make([]string, len(s.Days))
		for i, d := range s.Days {
			days[i] = t.Day(d)
		}
		lines = append(lines, fmt.Sprintf(t.Ranges, strings.Join(s.Awake, ", "), strings.Join(days, " "), s.Timezone))
	} else {
		lines = append(lines, t.NoRanges)
	}
	return lines
}

func humanDuration(d time.Duration) string {
	if d < time.Hour {
		return fmt.Sprintf("%d min", int(d.Minutes()))
	}
	if d%time.Hour == 0 {
		return fmt.Sprintf("%d h", int(d.Hours()))
	}
	return fmt.Sprintf("%d h %02d", int(d.Hours()), int(d.Minutes())%60)
}

// stylesheet only interpolates colours already validated as #rrggbb.
func stylesheet(p config.Page) []byte {
	return []byte(fmt.Sprintf(`:root{--primary:%s;--bg:%s;--text:%s}
*{box-sizing:border-box}
html,body{height:100%%}
body{margin:0;display:flex;align-items:center;justify-content:center;padding:16px;background:var(--bg);color:var(--text);font:16px/1.5 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif}
main{width:100%%;max-width:480px;text-align:center}
.logo{max-width:96px;max-height:96px;margin:0 auto 16px;display:block}
h1{font-size:1.5rem;font-weight:600;margin:0 0 8px}
.message{margin:0 0 24px;opacity:.85}
progress{-webkit-appearance:none;appearance:none;width:100%%;height:8px;border:0;border-radius:4px;background:rgba(127,127,127,.25);overflow:hidden}
progress::-webkit-progress-bar{background:rgba(127,127,127,.25);border-radius:4px}
progress::-webkit-progress-value{background:var(--primary);border-radius:4px}
progress::-moz-progress-bar{background:var(--primary);border-radius:4px}
.status{margin:12px 0 0;font-weight:500}
.eta{margin:4px 0 0;opacity:.7;font-size:.9rem;min-height:1.4em}
button{margin-top:20px;background:var(--primary);color:#fff;border:0;border-radius:6px;padding:10px 20px;font:inherit;cursor:pointer}
button:focus-visible,a:focus-visible{outline:2px solid var(--primary);outline-offset:3px}
a{color:var(--primary)}
.contact{margin-top:24px;font-size:.9rem}
.reason{display:flex;gap:10px;align-items:flex-start;text-align:left;margin:0 0 24px;padding:12px 14px;border-radius:8px;background:rgba(127,127,127,.1);font-size:.92rem;line-height:1.5}
.reason svg{flex:none;width:18px;height:18px;margin-top:2px;color:var(--primary)}
button:disabled{opacity:.45;cursor:default}
.setup{margin:28px 0 0;padding:14px 16px;border:1px solid rgba(127,127,127,.35);border-radius:8px;text-align:left;font-size:.9rem}
.setup h2{font-size:.95rem;margin:0 0 6px}
.setup ul{margin:0;padding-left:18px}
`, p.Primary, p.Background, p.Text))
}
