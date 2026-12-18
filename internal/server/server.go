// Package server is the daemon's HTTP front: it receives git webhooks and
// reverse-proxies preview traffic, lazily spawning a PR's stack on the first
// request and showing a waiting page until it is ready.
package server

import (
	"context"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"

	"github.com/hauxir/suprcow/internal/auth"
	"github.com/hauxir/suprcow/internal/config"
	"github.com/hauxir/suprcow/internal/env"
	"github.com/hauxir/suprcow/internal/manager"
)

// HookPath is the endpoint GitHub webhooks POST to.
const HookPath = "/_suprcow/hooks/github"

// Options configures a Server.
type Options struct {
	Config        *config.Config
	Manager       *manager.Manager
	BaseDomain    string
	WebhookSecret string
	// Auth optionally gates preview traffic; nil leaves previews open.
	Auth *auth.GitHub
	// Comment, if set, posts/updates a comment on a PR (nil disables commenting).
	Comment func(ctx context.Context, pr int, body string) error
}

// Server routes webhooks and preview traffic.
type Server struct {
	cfg           *config.Config
	mgr           *manager.Manager
	matcher       *config.Matcher
	baseDomain    string
	webhookSecret []byte
	auth          *auth.GitHub
	comment       func(ctx context.Context, pr int, body string) error

	// spawning holds the PRs with an EnsureUp underway (see trigger).
	spawning sync.Map
}

// New builds a Server, compiling the host matcher from the config.
func New(o Options) (*Server, error) {
	matcher, err := o.Config.NewMatcher()
	if err != nil {
		return nil, err
	}
	s := &Server{
		cfg:           o.Config,
		mgr:           o.Manager,
		matcher:       matcher,
		baseDomain:    o.BaseDomain,
		webhookSecret: []byte(o.WebhookSecret),
		auth:          o.Auth,
		comment:       o.Comment,
	}
	if s.auth != nil && o.Config.Auth != nil && o.Config.Auth.ShareLinks {
		s.auth.EnableShares(auth.ShareOptions{
			Store: s.mgr,
			PRForHost: func(host string) (int, bool) {
				_, pr, ok := s.resolveHost(host)
				return pr, ok
			},
			PreviewURL: s.previewURL,
		})
	}
	return s, nil
}

// resolveHost maps a request host to its expose rule and PR number.
func (s *Server) resolveHost(host string) (config.ExposeRule, int, bool) {
	sub, ok := strings.CutSuffix(stripPort(host), "."+s.baseDomain)
	if !ok || sub == "" {
		return config.ExposeRule{}, 0, false
	}
	return s.matcher.Match(sub)
}

// previewURL is the primary preview URL for a PR (the first exposed service).
func (s *Server) previewURL(pr int) string {
	if len(s.cfg.Expose) == 0 {
		return ""
	}
	host, err := s.cfg.RenderContext(pr, "", "", s.baseDomain).Host(s.cfg.Expose[0].Service)
	if err != nil {
		return ""
	}
	return "https://" + host + "/"
}

// maybeComment posts/updates suprcow's PR comment for lifecycle events.
func (s *Server) maybeComment(ctx context.Context, pr int, action string) {
	if s.comment == nil {
		return
	}
	var body string
	switch action {
	case "opened", "reopened":
		body = "🐮 **Preview:** " + s.previewURL(pr) +
			"\n\nSpins up on first visit and idles back down when unused."
	case "closed", "merged":
		body = "🐮 Preview torn down (PR closed)."
	default:
		return
	}
	if err := s.comment(ctx, pr, body); err != nil {
		log.Printf("pr comment pr=%d action=%s: %v", pr, action, err)
	}
}

// Handler returns the daemon's HTTP handler. The webhook and OAuth endpoints
// are always ungated; preview traffic is wrapped by the auth gate when one is
// configured, so unauthenticated requests can't trigger a spawn.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(HookPath, s.handleGitHub)
	if s.auth != nil {
		mux.Handle(auth.AuthPathPrefix, s.auth.Handlers())
		if s.auth.SharesEnabled() {
			mux.Handle(auth.SharePath, s.auth.ShareHandlers())
			mux.Handle(auth.SharePath+"/", s.auth.ShareHandlers())
		}
		mux.Handle("/", s.auth.Middleware(http.HandlerFunc(s.handleProxy)))
	} else {
		mux.HandleFunc("/", s.handleProxy)
	}
	return mux
}

// handleProxy resolves the request host to a PR + service, ensures the stack is
// up (lazily, in the background), and proxies once ready.
func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	rule, pr, ok := s.resolveHost(r.Host)
	if !ok {
		http.NotFound(w, r)
		return
	}

	e, exists := s.mgr.Get(pr)
	if !exists {
		s.renderWaiting(w, pr, "unknown PR — no webhook received yet", http.StatusNotFound)
		return
	}

	switch e.Status {
	case env.StatusRunning:
		s.mgr.Touch(pr)
		service, port := rule.Resolve(r.Method, r.URL.Path)
		s.proxyTo(w, r, pr, service, port)
	case env.StatusStarting:
		s.renderWaiting(w, pr, "starting…", http.StatusServiceUnavailable)
	case env.StatusError:
		s.trigger(pr) // retry
		msg := "previous start failed; retrying"
		if !auth.IsGuest(r.Context()) { // raw command output is for members only
			msg += ": " + e.Message
		}
		s.renderWaiting(w, pr, msg, http.StatusServiceUnavailable)
	default: // pending, stopped
		s.trigger(pr)
		s.renderWaiting(w, pr, "spinning up your environment…", http.StatusServiceUnavailable)
	}
}

// proxyTo reverse-proxies to a service's container on the shared network. If the
// upstream is unreachable (e.g. the stack drifted/stopped), it triggers a
// respawn and shows the waiting page.
func (s *Server) proxyTo(w http.ResponseWriter, r *http.Request, pr int, service string, port int) {
	target := &url.URL{Scheme: "http", Host: s.mgr.ServiceTarget(pr, service, port)}
	rp := httputil.NewSingleHostReverseProxy(target)
	director := rp.Director
	rp.Director = func(out *http.Request) {
		director(out)
		auth.StripCookies(out.Header)
	}
	rp.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		log.Printf("proxy pr=%d service=%s: %v", pr, service, err)
		s.trigger(pr)
		s.renderWaiting(w, pr, "reconnecting…", http.StatusServiceUnavailable)
	}
	rp.ServeHTTP(w, r)
}

// trigger kicks off a background spawn/restart unless one is already underway.
func (s *Server) trigger(pr int) {
	if e, ok := s.mgr.Get(pr); ok && e.Status == env.StatusStarting {
		return
	}
	// The status alone can't tell: while a webhook build holds the PR's lock the
	// env is still pending, and each reload of the waiting page would queue
	// another EnsureUp behind it.
	if _, busy := s.spawning.LoadOrStore(pr, struct{}{}); busy {
		return
	}
	go func() {
		defer s.spawning.Delete(pr)
		if _, err := s.mgr.EnsureUp(context.Background(), pr); err != nil {
			log.Printf("ensure up pr=%d: %v", pr, err)
		}
	}()
}

func stripPort(host string) string {
	if i := strings.LastIndexByte(host, ':'); i != -1 {
		// Guard against IPv6 literals without a port.
		if !strings.Contains(host[i:], "]") {
			return host[:i]
		}
	}
	return host
}
