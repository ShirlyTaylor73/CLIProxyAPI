package codextls

import (
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"
)

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, errParse := url.Parse(raw)
	if errParse != nil {
		t.Fatal(errParse)
	}
	return parsed
}

func cookieNames(header http.Header) string {
	var names []string
	for _, pair := range strings.Split(header.Get("Cookie"), "; ") {
		if name, _, ok := strings.Cut(pair, "="); ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

func TestCookieStoreKeepsOnlyInfrastructureCookies(t *testing.T) {
	store := NewCookieStore()
	response := http.Header{"Set-Cookie": {
		"__cf_bm=a; Path=/; Domain=.chatgpt.com; Secure; HttpOnly",
		"__oailb=b; Path=/; Secure",
		"cf_chl_rc_i=c; Path=/",
		"__Secure-next-auth.session-token=secret; Path=/; Secure",
		"oai-did=device; Path=/",
		"_cfuvid=gone; Path=/; Max-Age=0",
	}}
	store.Collect(mustURL(t, "wss://chatgpt.com/backend-api/codex/responses"), response)
	if len(response.Values("Set-Cookie")) != 0 {
		t.Errorf("Set-Cookie stays visible to request logs: %v", response)
	}

	request := http.Header{}
	store.Attach(mustURL(t, "https://chatgpt.com/backend-api/codex/responses"), request)
	if got := cookieNames(request); got != "__cf_bm,__oailb,cf_chl_rc_i" {
		t.Errorf("cookies = %q", got)
	}
}

func TestCookieStoreScope(t *testing.T) {
	store := NewCookieStore()
	set := func() http.Header { return http.Header{"Set-Cookie": {"__cf_bm=a; Path=/"}} }

	for _, target := range []string{
		"http://chatgpt.com/", "ws://chatgpt.com/", "https://auth.openai.com/", "https://api.openai.com/",
		"https://chatgpt.com.example.com/", "https://sub.chatgpt.com/",
	} {
		response := set()
		store.Collect(mustURL(t, target), response)
		if len(response.Values("Set-Cookie")) != 1 {
			t.Errorf("%s: response was changed", target)
		}
	}
	request := http.Header{}
	store.Attach(mustURL(t, "https://chatgpt.com/"), request)
	if len(request) != 0 {
		t.Fatalf("a cookie from another origin was stored: %v", request)
	}

	store.Collect(mustURL(t, "https://chatgpt.com/"), set())
	for _, target := range []string{"http://chatgpt.com/", "https://api.openai.com/", "https://sub.chatgpt.com/"} {
		request = http.Header{}
		store.Attach(mustURL(t, target), request)
		if len(request) != 0 {
			t.Errorf("%s received %v", target, request)
		}
	}
	request = http.Header{"Cookie": {"explicit=1"}}
	store.Attach(mustURL(t, "https://chatgpt.com/"), request)
	if got := request.Values("Cookie"); len(got) != 1 || got[0] != "explicit=1" {
		t.Errorf("explicit cookie was changed: %v", got)
	}
}

func TestNilCookieStoreDoesNothing(t *testing.T) {
	var store *CookieStore
	header := http.Header{"Set-Cookie": {"__cf_bm=a"}}
	target := mustURL(t, "https://chatgpt.com/")
	store.Collect(target, header)
	store.Attach(target, header)
	if len(header) != 1 || len(header.Values("Set-Cookie")) != 1 {
		t.Fatalf("header = %v", header)
	}
	base := &http.Transport{}
	if got := store.RoundTripper(base); got != http.RoundTripper(base) {
		t.Fatal("a nil store wrapped the transport")
	}
}
