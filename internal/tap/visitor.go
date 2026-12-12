package tap

import (
	"net"
	"net/http"
	"net/url"
	"strings"
)

// Visitor is what an operator needs to tell a person from a robot when a
// request moves the idle clock, without logging personal data in full: the
// client address is cut to its network (/24 in IPv4, /48 in IPv6), the referer
// to its origin, and cookie values are never read.
type Visitor struct {
	Host      string
	UserAgent string
	Client    string
	Referer   string
	// Cookie is "session" when the request carries one of ActivityCookies,
	// "present" when it carries other cookies, "none" without any cookie.
	Cookie string
}

const maxField = 200

// Describe returns the Visitor of a proxied request.
func (t *Tap) Describe(req *http.Request) Visitor {
	v := DescribeRequest(req)
	v.Cookie = t.cookieKind(req)
	return v
}

// DescribeRequest is the Visitor of any request that came through the load
// balancer, without the cookie kind: the guardian uses it for wake requests.
func DescribeRequest(req *http.Request) Visitor {
	return Visitor{
		Host:      clip(req.Host),
		UserAgent: clip(req.UserAgent()),
		Client:    MaskClient(clientAddress(req)),
		Referer:   refererOrigin(req.Referer()),
	}
}

// LogAttrs is the Visitor as slog key/value pairs, empty fields left out.
func (v Visitor) LogAttrs() []any {
	out := []any{}
	for _, kv := range [][2]string{
		{"host", v.Host}, {"user_agent", v.UserAgent}, {"client", v.Client},
		{"referer", v.Referer}, {"cookie", v.Cookie},
	} {
		if kv[1] != "" {
			out = append(out, kv[0], kv[1])
		}
	}
	return out
}

func (t *Tap) cookieKind(req *http.Request) string {
	if len(req.Cookies()) == 0 {
		return "none"
	}
	if len(t.ActivityCookies) > 0 && t.hasActivityCookie(req) {
		return "session"
	}
	return "present"
}

// clientAddress is the address the load balancer saw: the last entry of
// X-Forwarded-For, which the balancer appends itself, else the TCP peer.
// Earlier entries come from the client and can be forged.
func clientAddress(req *http.Request) string {
	if fwd := req.Header.Values("X-Forwarded-For"); len(fwd) > 0 {
		parts := strings.Split(fwd[len(fwd)-1], ",")
		if last := strings.TrimSpace(parts[len(parts)-1]); last != "" {
			return last
		}
	}
	host, _, err := net.SplitHostPort(req.RemoteAddr)
	if err != nil {
		return req.RemoteAddr
	}
	return host
}

// MaskClient keeps the network of an address: 203.0.113.0/24, 2001:db8:1::/48.
func MaskClient(addr string) string {
	ip := net.ParseIP(strings.Trim(addr, "[]"))
	if ip == nil {
		return ""
	}
	if v4 := ip.To4(); v4 != nil {
		return (&net.IPNet{IP: v4.Mask(net.CIDRMask(24, 32)), Mask: net.CIDRMask(24, 32)}).String()
	}
	return (&net.IPNet{IP: ip.Mask(net.CIDRMask(48, 128)), Mask: net.CIDRMask(48, 128)}).String()
}

// refererOrigin keeps scheme and host: a referer path or query may carry
// tokens or personal data.
func refererOrigin(ref string) string {
	u, err := url.Parse(ref)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return clip(u.Scheme + "://" + u.Host)
}

func clip(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	if len(s) > maxField {
		return strings.ToValidUTF8(s[:maxField], "")
	}
	return s
}
