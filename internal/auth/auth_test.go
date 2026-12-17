package auth

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testGate(t *testing.T) *GitHub {
	t.Helper()
	g, err := NewGitHub(Options{
		Repo:         "github.com/acme/web",
		CookieDomain: ".preview.example.com",
		AuthBaseURL:  "https://suprcow.preview.example.com",
		BaseDomain:   "preview.example.com",
		ClientID:     "cid",
		ClientSecret: "secret",
		SessionKey:   []byte("test-key-please-change"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if g == nil {
		t.Fatal("expected gate")
	}
	return g
}

func TestDisabledWithoutClientID(t *testing.T) {
	g, err := NewGitHub(Options{Repo: "a/b", SessionKey: []byte("k")})
	if err != nil || g != nil {
		t.Fatalf("want (nil,nil) when no client id, got (%v,%v)", g, err)
	}
}

func TestSplitRepo(t *testing.T) {
	cases := map[string][2]string{
		"github.com/owner/name":         {"owner", "name"},
		"https://github.com/owner/name": {"owner", "name"},
		"owner/name":                    {"owner", "name"},
		"github.com/owner/name.git":     {"owner", "name"},
	}
	for in, want := range cases {
		o, n, err := splitRepo(in)
		if err != nil || o != want[0] || n != want[1] {
			t.Errorf("splitRepo(%q) = (%q,%q,%v)", in, o, n, err)
		}
	}
	if _, _, err := splitRepo("nope"); err == nil {
		t.Error("expected error for unparseable repo")
	}
}

func TestSessionRoundTrip(t *testing.T) {
	g := testGate(t)
	rec := httptest.NewRecorder()
	g.setSession(rec, "octocat")

	req := httptest.NewRequest(http.MethodGet, "https://pr-1.preview.example.com/", nil)
	for _, c := range rec.Result().Cookies() {
		req.AddCookie(c)
	}
	login, ok := g.readSession(req)
	if !ok || login != "octocat" {
		t.Fatalf("session round-trip = (%q,%v)", login, ok)
	}
}

func TestSessionTamperRejected(t *testing.T) {
	g := testGate(t)
	req := httptest.NewRequest(http.MethodGet, "https://pr-1.preview.example.com/", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "forged.payload"})
	if _, ok := g.readSession(req); ok {
		t.Fatal("forged cookie accepted")
	}
}

// The login endpoint is ungated and hands out a signed state, so a state must
// never be usable as a session.
func TestOAuthStateIsNotASession(t *testing.T) {
	g := testGate(t)
	rec := httptest.NewRecorder()
	g.Handlers().ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"https://suprcow.preview.example.com"+AuthPathPrefix+"login", nil))
	loc, err := rec.Result().Location()
	if err != nil {
		t.Fatal(err)
	}
	state := loc.Query().Get("state")
	if _, ok := g.verify(purposeState, state); !ok {
		t.Fatal("login did not issue a valid state")
	}

	req := httptest.NewRequest(http.MethodGet, "https://pr-1.preview.example.com/", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: state})
	if _, ok := g.readSession(req); ok {
		t.Fatal("OAuth state accepted as a session")
	}
}

// A callback must complete only in the browser that started the login, or
// someone could log a victim in under their own account.
func TestCallbackBoundToBrowser(t *testing.T) {
	g := testGate(t)
	exchanged := 0
	g.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		exchanged++
		body := "{}"
		switch r.URL.Path {
		case "/login/oauth/access_token":
			body = `{"access_token":"t"}`
		case "/user":
			body = `{"login":"octocat"}`
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	const base = "https://suprcow.preview.example.com" + AuthPathPrefix
	login := func() (string, *http.Cookie) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, base+"login?return=https%3A%2F%2Fpr-1.preview.example.com%2F", nil)
		rec := httptest.NewRecorder()
		g.Handlers().ServeHTTP(rec, req)
		loc, err := rec.Result().Location()
		if err != nil || len(rec.Result().Cookies()) != 1 {
			t.Fatalf("login: err=%v cookies=%v", err, rec.Result().Cookies())
		}
		return loc.Query().Get("state"), rec.Result().Cookies()[0]
	}
	callback := func(state string, cookies ...*http.Cookie) int {
		req := httptest.NewRequest(http.MethodGet, base+"callback?code=c&state="+state, nil)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		g.Handlers().ServeHTTP(rec, req)
		return rec.Code
	}

	state, cookie := login()
	if !strings.HasPrefix(cookie.Name, loginCookiePrefix) || cookie.Domain != "" || cookie.Path != "/" || !cookie.Secure {
		t.Fatalf("cookie breaks __Host- rules: %+v", cookie)
	}
	_, otherBrowser := login()
	if code := callback(state); code != http.StatusBadRequest {
		t.Errorf("no cookie: status %d, want 400", code)
	}
	if code := callback(state, otherBrowser); code != http.StatusBadRequest {
		t.Errorf("another browser: status %d, want 400", code)
	}
	forged := *otherBrowser
	forged.Name = cookie.Name
	if code := callback(state, &forged); code != http.StatusBadRequest {
		t.Errorf("right name, wrong nonce: status %d, want 400", code)
	}
	if exchanged != 0 {
		t.Errorf("rejected callbacks reached GitHub %d times", exchanged)
	}
	// Two tabs that both started without a cookie must both finish.
	secondTab, secondCookie := login()
	for _, s := range []string{state, secondTab} {
		if code := callback(s, cookie, secondCookie); code != http.StatusFound {
			t.Errorf("same browser: status %d, want 302", code)
		}
	}
}

func TestLoginMovesToControlHost(t *testing.T) {
	g := testGate(t)
	rec := httptest.NewRecorder()
	g.Handlers().ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"https://pr-1.preview.example.com"+AuthPathPrefix+"login?return=x", nil))
	want := "https://suprcow.preview.example.com" + AuthPathPrefix + "login?return=x"
	if got := rec.Header().Get("Location"); got != want {
		t.Fatalf("redirect = %q, want %q", got, want)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSessionWithoutLoginRejected(t *testing.T) {
	g := testGate(t)
	val := g.sign(purposeSession, mustJSON(sessionData{Exp: time.Now().Add(time.Hour).Unix()}))
	req := httptest.NewRequest(http.MethodGet, "https://pr-1.preview.example.com/", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: val})
	if _, ok := g.readSession(req); ok {
		t.Fatal("session with an empty login accepted")
	}
}

func TestStripCookies(t *testing.T) {
	cases := []struct {
		in   []string
		want string
	}{
		{[]string{"a=1; suprcow_session=x.y; b=\"q r\""}, "a=1; b=\"q r\""},
		{[]string{"suprcow_session=x.y"}, ""},
		{[]string{"a=1", "suprcow_session=x; b=2"}, "a=1; b=2"},
		{[]string{"not_suprcow_session=1"}, "not_suprcow_session=1"},
		{nil, ""},
	}
	for _, c := range cases {
		h := http.Header{"Cookie": c.in}
		StripCookies(h)
		if got := h.Get("Cookie"); got != c.want {
			t.Errorf("StripCookies(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestMiddlewareRedirectsUnauthenticated(t *testing.T) {
	g := testGate(t)
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Fatal("next must not run for unauthenticated request")
		_ = w
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "https://pr-7.preview.example.com/foo", nil)
	g.Middleware(next).ServeHTTP(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rec.Code)
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "https://suprcow.preview.example.com"+AuthPathPrefix+"login") {
		t.Fatalf("redirect = %q", loc)
	}
	if !strings.Contains(loc, "return=https%3A%2F%2Fpr-7.preview.example.com%2Ffoo") {
		t.Fatalf("return not preserved: %q", loc)
	}
}

func TestMiddlewarePassesAuthenticated(t *testing.T) {
	g := testGate(t)
	ran := false
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { ran = true })

	auth := httptest.NewRecorder()
	g.setSession(auth, "octocat")
	req := httptest.NewRequest(http.MethodGet, "https://pr-7.preview.example.com/", nil)
	for _, c := range auth.Result().Cookies() {
		req.AddCookie(c)
	}
	g.Middleware(next).ServeHTTP(httptest.NewRecorder(), req)
	if !ran {
		t.Fatal("authenticated request did not reach next")
	}
}

func TestSafeReturn(t *testing.T) {
	g := testGate(t)
	ok := []string{
		"https://pr-1.preview.example.com/",
		"https://preview.example.com/x",
		"https://api-pr-9.preview.example.com/gql-ws",
	}
	bad := []string{
		"https://evil.com/",
		"http://pr-1.preview.example.com/", // not https
		"https://preview.example.com.evil.com/",
		"not a url",
		"",
	}
	for _, u := range ok {
		if !g.safeReturn(u) {
			t.Errorf("safeReturn(%q) = false, want true", u)
		}
	}
	for _, u := range bad {
		if g.safeReturn(u) {
			t.Errorf("safeReturn(%q) = true, want false", u)
		}
	}
}
