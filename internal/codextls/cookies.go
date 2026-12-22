package codextls

import (
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
)

// CookieStore keeps the edge cookies that chatgpt.com set for one account on one
// network exit. HTTPS and WebSocket requests share it. Like the official client, it
// accepts only infrastructure cookies, never account or session cookies. It lives in
// memory only. A nil store does nothing.
type CookieStore struct {
	jar *cookiejar.Jar
}

// NewCookieStore returns an empty store.
func NewCookieStore() *CookieStore {
	// cookiejar.New only fails on options that are not used here.
	jar, _ := cookiejar.New(nil)
	return &CookieStore{jar: jar}
}

// Attach adds the stored cookies for target to header. An explicit Cookie header wins.
func (s *CookieStore) Attach(target *url.URL, header http.Header) {
	scope := cookieScope(target)
	if s == nil || scope == nil || header == nil || len(header.Values("Cookie")) > 0 {
		return
	}
	var pairs []string
	for _, cookie := range s.jar.Cookies(scope) {
		pairs = append(pairs, cookie.Name+"="+cookie.Value)
	}
	if len(pairs) > 0 {
		header.Set("Cookie", strings.Join(pairs, "; "))
	}
}

// Collect moves the infrastructure cookies of a response from target into the store.
// All Set-Cookie headers are removed, so request logs never contain them.
func (s *CookieStore) Collect(target *url.URL, header http.Header) {
	scope := cookieScope(target)
	if s == nil || scope == nil || len(header.Values("Set-Cookie")) == 0 {
		return
	}
	var accepted []*http.Cookie
	for _, cookie := range (&http.Response{Header: header}).Cookies() {
		if isInfrastructureCookie(cookie.Name) {
			accepted = append(accepted, cookie)
		}
	}
	s.jar.SetCookies(scope, accepted)
	header.Del("Set-Cookie")
}

// RoundTripper returns base with the store applied to every request.
func (s *CookieStore) RoundTripper(base http.RoundTripper) http.RoundTripper {
	if s == nil {
		return base
	}
	return &cookieTransport{store: s, base: base}
}

type cookieTransport struct {
	store *CookieStore
	base  http.RoundTripper
}

// RoundTrip implements http.RoundTripper.
func (t *cookieTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if cookieScope(req.URL) == nil {
		return t.base.RoundTrip(req)
	}
	// A RoundTripper must not change the caller's request.
	outgoing := req.Clone(req.Context())
	if outgoing.Header == nil {
		outgoing.Header = make(http.Header)
	}
	t.store.Attach(req.URL, outgoing.Header)
	resp, errRoundTrip := t.base.RoundTrip(outgoing)
	if resp != nil {
		t.store.Collect(req.URL, resp.Header)
	}
	return resp, errRoundTrip
}

// cookieScope returns the HTTPS form of target, or nil when it may not use the store.
func cookieScope(target *url.URL) *url.URL {
	if target == nil || !strings.EqualFold(strings.TrimSuffix(target.Hostname(), "."), "chatgpt.com") {
		return nil
	}
	switch strings.ToLower(target.Scheme) {
	case "https":
		return target
	case "wss":
		scope := *target
		scope.Scheme = "https"
		return &scope
	default:
		return nil
	}
}

// isInfrastructureCookie is the official client's allowlist: Cloudflare's service
// cookies and the __oailb routing cookie.
func isInfrastructureCookie(name string) bool {
	switch name {
	case "__cf_bm", "__cflb", "__cfruid", "__cfseq", "__cfwaitingroom", "__oailb",
		"_cfuvid", "cf_clearance", "cf_ob_info", "cf_use_ob":
		return true
	}
	return strings.HasPrefix(name, "cf_chl_")
}
