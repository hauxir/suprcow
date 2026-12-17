package server

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hauxir/suprcow/internal/auth"
	"github.com/hauxir/suprcow/internal/config"
	"github.com/hauxir/suprcow/internal/engine"
	"github.com/hauxir/suprcow/internal/env"
	"github.com/hauxir/suprcow/internal/manager"
	"github.com/hauxir/suprcow/internal/store"
)

const (
	sessionKey  = "test-session-key"
	controlHost = "suprcow.preview.test"
	buildOutput = "secret build output"
)

// brokenRepo fails every operation, so retries stay in the error state.
type brokenRepo struct{}

func (brokenRepo) Checkout(context.Context, int, string) (string, error) {
	return "", errors.New(buildOutput)
}
func (brokenRepo) ChangedFiles(context.Context, int, string, string) ([]string, error) {
	return nil, errors.New(buildOutput)
}
func (brokenRepo) ChangedAgainst(context.Context, int, string, string) ([]string, error) {
	return nil, errors.New(buildOutput)
}
func (brokenRepo) Remove(context.Context, int) error { return errors.New(buildOutput) }

// brokenBackend can't tear a stack down, so its containers keep running.
type brokenBackend struct{ engine.Backend }

func (brokenBackend) Down(context.Context, string) error { return errors.New("down failed") }

type shareEnv struct {
	t   *testing.T
	h   http.Handler
	st  store.Store
	mgr *manager.Manager
}

// newShareEnv builds a gated server with PRs 1 and 2 in the given status.
func newShareEnv(t *testing.T, enabled bool, status env.Status) *shareEnv {
	t.Helper()
	cfg, err := config.Parse([]byte(fmt.Sprintf(`
repo: github.com/me/app
expose:
  - { service: web, subdomain: "pr-{n}", port: 80 }
  - { service: api, subdomain: "api-pr-{n}", port: 81 }
auth:
  share_links: %v
`, enabled)))
	if err != nil {
		t.Fatal(err)
	}
	st := store.NewMemory()
	mgr := manager.New(manager.Options{Project: "app", Config: cfg, BaseDomain: "preview.test", Store: st, Repo: brokenRepo{}, Backend: brokenBackend{}})
	for pr := 1; pr <= 2; pr++ {
		if err := st.Put(&env.Environment{Project: "app", PR: pr, Status: status, Message: buildOutput}); err != nil {
			t.Fatal(err)
		}
	}
	gate, err := auth.NewGitHub(auth.Options{
		Repo: "me/app", CookieDomain: ".preview.test", AuthBaseURL: "https://" + controlHost,
		BaseDomain: "preview.test", ClientID: "id", ClientSecret: "s", SessionKey: []byte(sessionKey),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(Options{Config: cfg, Manager: mgr, BaseDomain: "preview.test", WebhookSecret: secret, Auth: gate})
	if err != nil {
		t.Fatal(err)
	}
	return &shareEnv{t: t, h: srv.Handler(), st: st, mgr: mgr}
}

func signed(purpose, payload string) string {
	mac := hmac.New(sha256.New, []byte(sessionKey))
	mac.Write([]byte(purpose + "\x00" + payload))
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(payload)) + "." + enc(mac.Sum(nil))
}

func memberCookie() *http.Cookie {
	return &http.Cookie{Name: "suprcow_session",
		Value: signed("session", fmt.Sprintf(`{"l":"octocat","e":%d}`, time.Now().Add(time.Hour).Unix()))}
}

// controlCookie is the member's session on the control host.
func controlCookie() *http.Cookie {
	c := memberCookie()
	c.Name = "__Host-suprcow_member"
	return c
}

func (e *shareEnv) do(r *http.Request, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	for _, c := range cookies {
		r.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, r)
	return rec
}

func (e *shareEnv) get(rawURL string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	return e.do(httptest.NewRequest(http.MethodGet, rawURL, nil), cookies...)
}

func (e *shareEnv) post(host, origin, form string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "https://"+host+auth.SharePath, strings.NewReader(form))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	return e.do(r, cookies...)
}

var linkRE = regexp.MustCompile(`value="(https://[^"]+/open\?t=[^"]+)"`)

func (e *shareEnv) createLink(pr int) string {
	e.t.Helper()
	rec := e.post(controlHost, "https://"+controlHost, fmt.Sprintf("pr=%d&days=7&action=create", pr), controlCookie())
	m := linkRE.FindStringSubmatch(rec.Body.String())
	if rec.Code != http.StatusOK || m == nil {
		e.t.Fatalf("create link: status %d body %s", rec.Code, rec.Body)
	}
	return m[1]
}

func (e *shareEnv) open(link string) *http.Cookie {
	e.t.Helper()
	rec := e.get(link)
	cookies := rec.Result().Cookies()
	if rec.Code != http.StatusFound || len(cookies) != 1 {
		e.t.Fatalf("open link: status %d, %d cookies", rec.Code, len(cookies))
	}
	return cookies[0]
}

// admitted reports whether a request got past the gate to the proxy handler,
// which answers 503 while a PR is starting.
func (e *shareEnv) admitted(host string, c *http.Cookie) bool {
	return e.get("https://"+host+"/", c).Code == http.StatusServiceUnavailable
}

func TestShareLinkOpensOnlyItsPR(t *testing.T) {
	e := newShareEnv(t, true, env.StatusStarting)
	link := e.createLink(1)

	rec := e.get(link)
	if loc := rec.Header().Get("Location"); loc != "https://pr-1.preview.test/" {
		t.Fatalf("landed on %q", loc)
	}
	c := e.open(link)
	if !c.HttpOnly || !c.Secure || c.Domain != "preview.test" {
		t.Errorf("cookie attributes: %+v", c)
	}
	if !e.admitted("pr-1.preview.test", c) || !e.admitted("api-pr-1.preview.test", c) {
		t.Error("guest should reach every subdomain of PR 1")
	}
	if e.admitted("pr-2.preview.test", c) {
		t.Error("guest for PR 1 reached PR 2")
	}
	renamed := *c
	renamed.Name = "suprcow_guest_2"
	if e.admitted("pr-2.preview.test", &renamed) {
		t.Error("PR 1 token accepted under PR 2's cookie name")
	}
	asSession := *c
	asSession.Name = "suprcow_session"
	if e.admitted("pr-2.preview.test", &asSession) {
		t.Error("share token accepted as a member session")
	}
	if rec := e.get("https://"+controlHost+auth.SharePath+"?pr=1", c); rec.Code != http.StatusFound {
		t.Errorf("guest reached the share page: status %d", rec.Code)
	}
}

func TestShareRevoke(t *testing.T) {
	e := newShareEnv(t, true, env.StatusStarting)
	link, other := e.createLink(1), e.createLink(2)
	c, otherC := e.open(link), e.open(other)

	if rec := e.post(controlHost, "https://"+controlHost, "pr=1&action=revoke", controlCookie()); rec.Code != http.StatusOK {
		t.Fatalf("revoke: status %d", rec.Code)
	}
	if e.admitted("pr-1.preview.test", c) {
		t.Error("guest cookie survived revoke")
	}
	if rec := e.get(link); rec.Code != http.StatusForbidden {
		t.Errorf("revoked link: status %d, want 403", rec.Code)
	}
	if !e.admitted("pr-2.preview.test", otherC) {
		t.Error("revoking PR 1 cut off PR 2")
	}
	// A fresh link must not revive the old one.
	e.createLink(1)
	if e.admitted("pr-1.preview.test", c) {
		t.Error("old guest cookie revived by a new link")
	}
}

func TestShareExpires(t *testing.T) {
	e := newShareEnv(t, true, env.StatusStarting)
	id, err := e.mgr.EnsureShareID(1)
	if err != nil {
		t.Fatal(err)
	}
	mk := func(exp time.Time) *http.Cookie {
		return &http.Cookie{Name: "suprcow_guest_1",
			Value: signed("share", fmt.Sprintf(`{"p":1,"i":%q,"e":%d}`, id, exp.Unix()))}
	}
	if !e.admitted("pr-1.preview.test", mk(time.Now().Add(time.Minute))) {
		t.Fatal("unexpired token rejected")
	}
	expired := mk(time.Now().Add(-time.Minute))
	if e.admitted("pr-1.preview.test", expired) {
		t.Error("expired token accepted")
	}

	// The guest is told why, rather than sent to GitHub; strangers still are.
	rec := e.get("https://pr-1.preview.test/", expired)
	if body := rec.Body.String(); rec.Code != http.StatusForbidden ||
		!strings.Contains(body, "expired or been revoked") || !strings.Contains(body, "/_suprcow/auth/login?return=") {
		t.Errorf("expired guest: status %d body %s", rec.Code, body)
	}
	if !e.admitted("pr-1.preview.test", memberCookie()) {
		t.Error("member rejected")
	}
	if rec := e.get("https://pr-2.preview.test/", expired); rec.Code != http.StatusFound {
		t.Errorf("stranger to PR 2: status %d, want login redirect", rec.Code)
	}
	c := e.open(e.createLink(1))
	if left := time.Until(c.Expires); left <= 7*24*time.Hour {
		t.Errorf("guest cookie disappears after %s, before it can explain itself", left)
	}
}

func TestShareEndsWhenPRCloses(t *testing.T) {
	e := newShareEnv(t, true, env.StatusStarting)
	c := e.open(e.createLink(1))
	if err := e.st.Delete("app", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := e.mgr.EnsureShareID(1); err == nil {
		t.Error("link created for an unknown PR")
	}
	if rec := e.get("https://pr-1.preview.test/", c); rec.Code != http.StatusForbidden {
		t.Errorf("guest on closed PR: status %d, want 403", rec.Code)
	}
}

func TestShareManagementIsProtected(t *testing.T) {
	e := newShareEnv(t, true, env.StatusStarting)
	const form = "pr=1&days=7&action=create"
	cases := []struct {
		name, host, origin, form string
		member                   bool
		want                     int
	}{
		{"parent-domain session", controlHost, "https://" + controlHost, form, false, http.StatusUnauthorized},
		{"no session", controlHost, "https://" + controlHost, form, false, http.StatusUnauthorized},
		{"preview origin", controlHost, "https://pr-1.preview.test", form, true, http.StatusForbidden},
		{"no origin", controlHost, "", form, true, http.StatusForbidden},
		{"preview host", "pr-1.preview.test", "https://pr-1.preview.test", form, true, http.StatusNotFound},
		{"too long", controlHost, "https://" + controlHost, "pr=1&days=31&action=create", true, http.StatusBadRequest},
		{"unknown pr", controlHost, "https://" + controlHost, "pr=99&days=7&action=create", true, http.StatusBadRequest},
	}
	for _, c := range cases {
		var cookies []*http.Cookie
		if c.member {
			cookies = append(cookies, controlCookie())
		}
		if c.name == "parent-domain session" { // preview code can set this one
			cookies = append(cookies, memberCookie())
		}
		rec := e.post(c.host, c.origin, c.form, cookies...)
		if rec.Code != c.want {
			t.Errorf("%s: status %d, want %d", c.name, rec.Code, c.want)
		}
		if linkRE.MatchString(rec.Body.String()) {
			t.Errorf("%s: got a link", c.name)
		}
	}
	if _, ok := e.mgr.ShareID(1); ok {
		t.Error("a rejected request created a share ID")
	}
}

func TestShareDisabledByDefault(t *testing.T) {
	e := newShareEnv(t, false, env.StatusStarting)
	if rec := e.post(controlHost, "https://"+controlHost, "pr=1&days=7&action=create", memberCookie(), controlCookie()); rec.Code != http.StatusNotFound {
		t.Errorf("share page while disabled: status %d, want 404", rec.Code)
	}
	id, err := e.mgr.EnsureShareID(1)
	if err != nil {
		t.Fatal(err)
	}
	c := &http.Cookie{Name: "suprcow_guest_1",
		Value: signed("share", fmt.Sprintf(`{"p":1,"i":%q,"e":%d}`, id, time.Now().Add(time.Hour).Unix()))}
	if e.admitted("pr-1.preview.test", c) {
		t.Error("guest cookie accepted while share links are disabled")
	}
}

// An open WebSocket must drop as soon as access ends, and the guest cookie must
// not reach the preview container.
func TestEndingAccessCutsWebSocket(t *testing.T) {
	t.Run("revoke", func(t *testing.T) {
		testWebSocketCut(t, func(e *shareEnv) {
			e.post(controlHost, "https://"+controlHost, "pr=1&action=revoke", controlCookie())
		})
	})
	t.Run("close with failing teardown", func(t *testing.T) {
		testWebSocketCut(t, func(e *shareEnv) {
			if err := e.mgr.Notify(context.Background(), 1, "b", "s", "closed"); err == nil {
				t.Error("teardown should have failed")
			}
		})
	})
}

func testWebSocketCut(t *testing.T, endAccess func(*shareEnv)) {
	t.Helper()
	e := newShareEnv(t, true, env.StatusRunning)
	gotCookie := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCookie <- r.Header.Get("Cookie")
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		_ = buf.Flush()
		_, _ = io.Copy(conn, buf) // echo until closed
	}))
	defer upstream.Close()
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	http.DefaultTransport = &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
	}}
	front := httptest.NewServer(e.h)
	defer front.Close()

	c := e.open(e.createLink(1))
	u, _ := url.Parse(front.URL)
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: pr-1.preview.test\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nCookie: %s=%s; app=1\r\n\r\n", c.Name, c.Value)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: resp=%v err=%v", resp, err)
	}
	if got := <-gotCookie; got != "app=1" {
		t.Errorf("container saw Cookie %q", got)
	}
	fmt.Fprint(conn, "ping")
	b := make([]byte, 4)
	if _, err := io.ReadFull(br, b); err != nil || string(b) != "ping" {
		t.Fatalf("echo = %q, %v", b, err)
	}

	endAccess(e)
	if _, err := br.ReadByte(); err == nil {
		t.Fatal("connection still delivering data after access ended")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("connection stayed open after access ended")
	}
}

func TestGuestDoesNotSeeBuildOutput(t *testing.T) {
	for _, guest := range []bool{true, false} {
		e := newShareEnv(t, true, env.StatusError)
		cookie := memberCookie()
		if guest {
			cookie = e.open(e.createLink(1))
		}
		body := e.get("https://pr-1.preview.test/", cookie).Body.String()
		if !strings.Contains(body, "previous start failed") {
			t.Fatalf("guest=%v: unexpected page: %s", guest, body)
		}
		if shown := strings.Contains(body, buildOutput); shown == guest {
			t.Errorf("guest=%v: build output shown=%v", guest, shown)
		}
	}
}
