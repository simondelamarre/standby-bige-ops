package tap

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDescribeKeepsOnlyWhatTellsAPersonFromARobot(t *testing.T) {
	tp := &Tap{ActivityCookies: []string{"tc-auth-token"}}
	req := httptest.NewRequest("GET", "http://outscale.example.com/?q=secret", nil)
	req.RemoteAddr = "10.0.0.4:51234" // the load balancer
	// The client forged the first entry; the balancer appended the real address.
	req.Header.Add("X-Forwarded-For", "1.2.3.4, 203.0.113.77")
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; Googlebot/2.1)")
	req.Header.Set("Referer", "https://news.example.org/post/42?token=abc")
	req.AddCookie(&http.Cookie{Name: "tc-auth-token", Value: "jwt-value"})

	v := tp.Describe(req)
	if v.Host != "outscale.example.com" || v.Client != "203.0.113.0/24" || v.Referer != "https://news.example.org" {
		t.Fatalf("visitor = %+v", v)
	}
	if v.Cookie != "session" || !strings.Contains(v.UserAgent, "Googlebot") {
		t.Fatalf("visitor = %+v", v)
	}
	attrs := v.LogAttrs()
	joined := ""
	for _, a := range attrs {
		if s, ok := a.(string); ok {
			joined += s + " "
		}
	}
	for _, leaked := range []string{"jwt-value", "203.0.113.77", "token=abc", "/post/42", "1.2.3.4"} {
		if strings.Contains(joined, leaked) {
			t.Fatalf("log attributes leak %q: %v", leaked, attrs)
		}
	}
}

func TestDescribeCookieKindsAndPeerAddress(t *testing.T) {
	tp := &Tap{ActivityCookies: []string{"tc-auth-token"}}
	none := httptest.NewRequest("GET", "/", nil)
	none.RemoteAddr = "[2001:db8:abcd:12::1]:443"
	if v := tp.Describe(none); v.Cookie != "none" || v.Client != "2001:db8:abcd::/48" {
		t.Fatalf("visitor = %+v", v)
	}
	other := httptest.NewRequest("GET", "/", nil)
	other.AddCookie(&http.Cookie{Name: "_ga", Value: "1"})
	if v := tp.Describe(other); v.Cookie != "present" {
		t.Fatalf("visitor = %+v", v)
	}
	// Without a required cookie, any cookie is only "present".
	if v := (&Tap{}).Describe(other); v.Cookie != "present" {
		t.Fatalf("visitor = %+v", v)
	}
}

func TestDescribeClipsControlCharactersAndLongValues(t *testing.T) {
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("User-Agent", "evil\x1b[31m"+strings.Repeat("é", 300))
	req.Header.Set("Referer", "javascript:alert(1)")
	v := (&Tap{}).Describe(req)
	if strings.ContainsRune(v.UserAgent, 0x1b) || len(v.UserAgent) > maxField || !strings.HasPrefix(v.UserAgent, "evil[31m") {
		t.Fatalf("user agent = %q", v.UserAgent)
	}
	if v.Referer != "" {
		t.Fatalf("referer = %q", v.Referer)
	}
	for _, a := range v.LogAttrs() {
		if a == "referer" {
			t.Fatalf("empty referer logged: %v", v.LogAttrs())
		}
	}
}

func TestMaskClientRejectsWhatIsNotAnAddress(t *testing.T) {
	if got := MaskClient("unknown"); got != "" {
		t.Fatalf("MaskClient = %q", got)
	}
	if got := MaskClient("192.0.2.200"); got != "192.0.2.0/24" {
		t.Fatalf("MaskClient = %q", got)
	}
}
