package auth

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

const (
	// SharePath is the members-only page for creating and revoking share links.
	SharePath = "/_suprcow/share"
	// shareOpenPath redeems a share link for a guest cookie.
	shareOpenPath = SharePath + "/open"

	// guestCookiePrefix is followed by the PR number, so a guest can hold access
	// to several PRs at once.
	guestCookiePrefix = "suprcow_guest_"

	defaultShareDays = 7
	maxShareDays     = 30

	// guestCookieGrace keeps the cookie around after the link expires, so the
	// guest is told so instead of being sent to a GitHub login. The signed expiry
	// inside it is what ends access.
	guestCookieGrace = 30 * 24 * time.Hour

	linkEnded = "This link has expired or been revoked. Ask whoever sent it for a new one."
)

// ShareStore holds the per-PR ID that makes share links revocable: a link is
// valid only while the ID inside it is still the PR's current one.
type ShareStore interface {
	ShareID(pr int) (string, bool)
	EnsureShareID(pr int) (string, error)
	RevokeShares(pr int) error
	// OnSharesRevoked registers fn to run after a PR's shares are revoked for
	// any reason, including the PR closing.
	OnSharesRevoked(fn func(pr int))
}

// ShareOptions wires share links to the rest of the daemon.
type ShareOptions struct {
	Store ShareStore
	// PRForHost resolves a request host to the PR it serves.
	PRForHost func(host string) (int, bool)
	// PreviewURL is where a guest lands after opening a link.
	PreviewURL func(pr int) string
}

// shareData is the signed content of a share link and of the guest cookie.
type shareData struct {
	PR  int    `json:"p"`
	ID  string `json:"i"`
	Exp int64  `json:"e"`
}

type shares struct {
	ShareOptions

	// active tracks in-flight guest requests per PR, so revoking also cuts
	// long-lived connections such as WebSockets.
	mu     sync.Mutex
	next   int
	active map[int]map[int]context.CancelFunc
}

// EnableShares turns on share links. Call it before serving.
func (g *GitHub) EnableShares(o ShareOptions) {
	g.shares = &shares{ShareOptions: o, active: map[int]map[int]context.CancelFunc{}}
	o.Store.OnSharesRevoked(g.shares.disconnect)
}

// SharesEnabled reports whether share links are on.
func (g *GitHub) SharesEnabled() bool { return g.shares != nil }

// ShareHandlers serves the share endpoints. They exist only on the control
// host: on a preview host, PR-authored scripts would be same-origin with them.
func (g *GitHub) ShareHandlers() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(SharePath, g.handleShare)
	mux.HandleFunc(shareOpenPath, g.handleShareOpen)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !g.onControlHost(r) {
			http.NotFound(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

type guestKey struct{}

// IsGuest reports whether a request was let in by a share link.
func IsGuest(ctx context.Context) bool { return ctx.Value(guestKey{}) != nil }

// guestContext authorizes a request by its guest cookie. The returned context
// ends when the link expires or is revoked; the caller must call done.
func (g *GitHub) guestContext(r *http.Request) (ctx context.Context, done func(), ok bool) {
	if g.shares == nil {
		return nil, nil, false
	}
	pr, ok := g.shares.PRForHost(r.Host)
	if !ok {
		return nil, nil, false
	}
	c, err := r.Cookie(guestCookiePrefix + strconv.Itoa(pr))
	if err != nil {
		return nil, nil, false
	}
	// Register before checking: a revoke racing with us then either fails the
	// check or cancels the context.
	ctx, done = g.shares.track(r.Context(), pr)
	s, ok := g.readShare(c.Value)
	if !ok || s.PR != pr {
		done()
		return nil, nil, false
	}
	ctx, cancel := context.WithDeadline(context.WithValue(ctx, guestKey{}, true), time.Unix(s.Exp, 0))
	untrack := done
	return ctx, func() { cancel(); untrack() }, true
}

// hasGuestCookie reports whether the browser holds a guest cookie for the PR it
// is asking for, valid or not.
func (g *GitHub) hasGuestCookie(r *http.Request) bool {
	if g.shares == nil {
		return false
	}
	pr, ok := g.shares.PRForHost(r.Host)
	if !ok {
		return false
	}
	_, err := r.Cookie(guestCookiePrefix + strconv.Itoa(pr))
	return err == nil
}

func (s *shares) track(parent context.Context, pr int) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	id := s.next
	if s.active[pr] == nil {
		s.active[pr] = map[int]context.CancelFunc{}
	}
	s.active[pr][id] = cancel
	return ctx, func() {
		cancel()
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.active[pr], id)
		if len(s.active[pr]) == 0 {
			delete(s.active, pr)
		}
	}
}

func (s *shares) disconnect(pr int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, cancel := range s.active[pr] {
		cancel()
	}
}

// readShare verifies a share token: signature, expiry, and not revoked.
func (g *GitHub) readShare(token string) (shareData, bool) {
	var s shareData
	payload, ok := g.verify(purposeShare, token)
	if !ok {
		return s, false
	}
	if err := json.Unmarshal(payload, &s); err != nil || time.Now().Unix() >= s.Exp {
		return s, false
	}
	id, ok := g.shares.Store.ShareID(s.PR)
	if !ok || subtle.ConstantTimeCompare([]byte(id), []byte(s.ID)) != 1 {
		return s, false
	}
	return s, true
}

// handleShareOpen swaps a link for a guest cookie and redirects to the preview,
// which also drops the token from the address bar.
func (g *GitHub) handleShareOpen(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	token := r.URL.Query().Get("t")
	s, ok := g.readShare(token)
	if !ok {
		renderShare(w, http.StatusForbidden, sharePage{Error: linkEnded})
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: guestCookiePrefix + strconv.Itoa(s.PR), Value: token, Path: "/", Domain: g.cookieDomain,
		Expires: time.Unix(s.Exp, 0).Add(guestCookieGrace), HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, g.shares.PreviewURL(s.PR), http.StatusFound)
}

// handleShare is the members' page: GET shows the form, POST creates or revokes.
func (g *GitHub) handleShare(w http.ResponseWriter, r *http.Request) {
	login, ok := g.readSessionFrom(r, memberCookie)
	if !ok {
		if r.Method != http.MethodGet {
			http.Error(w, "login required", http.StatusUnauthorized)
			return
		}
		g.redirectToLogin(w, r)
		return
	}

	switch r.Method {
	case http.MethodGet:
		page := sharePage{Form: true, Days: defaultShareDays, MaxDays: maxShareDays}
		if pr, err := strconv.Atoi(r.URL.Query().Get("pr")); err == nil && pr > 0 {
			page.PR = pr
		}
		renderShare(w, http.StatusOK, page)
		return
	case http.MethodPost:
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Previews are same-site with the control host, so SameSite cookies don't
	// stop their scripts from posting here. The Origin header does.
	if r.Header.Get("Origin") != g.authBaseURL {
		http.Error(w, "cross-origin request rejected", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	page := sharePage{Form: true, Days: defaultShareDays, MaxDays: maxShareDays}
	pr, err := strconv.Atoi(r.PostFormValue("pr"))
	if err != nil || pr < 1 {
		page.Error = "Enter a PR number."
		renderShare(w, http.StatusBadRequest, page)
		return
	}
	page.PR = pr

	switch r.PostFormValue("action") {
	case "create":
		days, err := strconv.Atoi(r.PostFormValue("days"))
		if err != nil || days < 1 || days > maxShareDays {
			page.Error = "Expiry must be between 1 and " + strconv.Itoa(maxShareDays) + " days."
			renderShare(w, http.StatusBadRequest, page)
			return
		}
		page.Days = days
		id, err := g.shares.Store.EnsureShareID(pr)
		if err != nil {
			log.Printf("share: create pr=%d by=%s: %v", pr, login, err)
			page.Error = "Couldn't create a link. Check that the PR is open and suprcow knows about it."
			renderShare(w, http.StatusBadRequest, page)
			return
		}
		exp := time.Now().Add(time.Duration(days) * 24 * time.Hour)
		token := g.sign(purposeShare, mustJSON(shareData{PR: pr, ID: id, Exp: exp.Unix()}))
		page.Link = g.authBaseURL + shareOpenPath + "?t=" + url.QueryEscape(token)
		page.Notice = "Anyone with this link can open PR #" + strconv.Itoa(pr) + " until " + exp.UTC().Format("2 Jan 2006 15:04 UTC") + "."
		log.Printf("share: link created pr=%d by=%s expires=%s", pr, login, exp.UTC().Format(time.RFC3339))
	case "revoke":
		if err := g.shares.Store.RevokeShares(pr); err != nil {
			log.Printf("share: revoke pr=%d by=%s: %v", pr, login, err)
			page.Error = "Couldn't revoke the links. They may still work."
			renderShare(w, http.StatusInternalServerError, page)
			return
		}
		page.Notice = "All share links for PR #" + strconv.Itoa(pr) + " are revoked."
		log.Printf("share: links revoked pr=%d by=%s", pr, login)
	default:
		page.Error = "Unknown action."
		renderShare(w, http.StatusBadRequest, page)
		return
	}
	renderShare(w, http.StatusOK, page)
}

type sharePage struct {
	Form          bool
	PR            int
	Days, MaxDays int
	Link          string
	Notice, Error string
	Login         string // member login URL, if worth offering
}

func renderShare(w http.ResponseWriter, status int, p sharePage) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	// Not no-referrer: that makes browsers send "Origin: null" on the form POST.
	h.Set("Referrer-Policy", "same-origin")
	w.WriteHeader(status)
	_ = shareTmpl.Execute(w, p)
}

var shareTmpl = template.Must(template.New("share").Parse(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>suprcow — share a preview</title>
  <style>
    body { font-family: ui-sans-serif, system-ui, sans-serif; background:#0c0d10; color:#e7e9ee;
           display:flex; min-height:100vh; margin:0; align-items:center; justify-content:center; }
    .card { max-width:28rem; width:100%; padding:2rem; box-sizing:border-box; }
    h1 { font-size:1.25rem; }
    p { color:#9aa0ad; }
    a { color:#7c93ff; }
    .error { color:#ff8a8a; }
    label { display:block; margin:1rem 0 .25rem; }
    input { width:100%; box-sizing:border-box; padding:.5rem; font:inherit; color:inherit;
            background:#16181d; border:1px solid #2a2d36; border-radius:.375rem; }
    button { margin:1rem .5rem 0 0; padding:.5rem 1rem; font:inherit; border:1px solid #2a2d36;
             border-radius:.375rem; background:#7c93ff; color:#0c0d10; cursor:pointer; }
    button.revoke { background:transparent; color:#ff8a8a; }
  </style>
</head>
<body>
  <main class="card">
    <h1>🐮 Share a preview</h1>
    {{if .Error}}<p class="error" role="alert">{{.Error}}</p>{{end}}
    {{if .Login}}<p>Have access to the repo? <a href="{{.Login}}">Log in with GitHub</a>.</p>{{end}}
    {{if .Notice}}<p role="status">{{.Notice}}</p>{{end}}
    {{if .Link}}<input aria-label="Share link" readonly value="{{.Link}}">{{end}}
    {{if .Form}}
    <form method="post" action="/_suprcow/share">
      <label for="pr">PR number</label>
      <input id="pr" name="pr" type="number" min="1" required {{if .PR}}value="{{.PR}}"{{end}}>
      <label for="days">Expires after (days)</label>
      <input id="days" name="days" type="number" min="1" max="{{.MaxDays}}" value="{{.Days}}" required>
      <button name="action" value="create">Create link</button>
      <button class="revoke" name="action" value="revoke">Revoke all links</button>
    </form>
    {{end}}
  </main>
</body>
</html>
`))
