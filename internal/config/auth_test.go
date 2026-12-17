package config

import "testing"

func TestAuthEnabledByDefault(t *testing.T) {
	// No auth block at all → gate is on with GitHub/collaborators defaults.
	c, err := Parse([]byte(`
repo: github.com/me/app
expose:
  - { service: web, subdomain: "pr-{n}", port: 80 }
`))
	if err != nil {
		t.Fatal(err)
	}
	if !c.AuthEnabled() {
		t.Fatal("auth should be enabled by default")
	}
	if c.Auth.Provider != "github" || c.Auth.Allow != "collaborators" {
		t.Fatalf("defaults = provider %q allow %q", c.Auth.Provider, c.Auth.Allow)
	}
}

func TestCommentEnabledDefault(t *testing.T) {
	on, _ := Parse([]byte("repo: a/b\nexpose:\n  - { service: web, subdomain: \"pr-{n}\", port: 80 }\n"))
	if !on.CommentEnabled() {
		t.Error("comment_on_pr should default to enabled")
	}
	off, _ := Parse([]byte("repo: a/b\nexpose:\n  - { service: web, subdomain: \"pr-{n}\", port: 80 }\ncomment_on_pr: false\n"))
	if off.CommentEnabled() {
		t.Error("comment_on_pr: false should disable")
	}
}

func TestAuthOptOut(t *testing.T) {
	c, err := Parse([]byte(`
repo: github.com/me/app
expose:
  - { service: web, subdomain: "pr-{n}", port: 80 }
auth:
  disabled: true
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.AuthEnabled() {
		t.Fatal("auth should be disabled when opted out")
	}
}

func TestShareLinksOptIn(t *testing.T) {
	const base = "repo: a/b\nexpose:\n  - { service: web, subdomain: \"pr-{n}\", port: 80 }\n"
	off, err := Parse([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	if off.Auth.ShareLinks {
		t.Error("share_links should default to off")
	}
	on, err := Parse([]byte(base + "auth:\n  share_links: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !on.Auth.ShareLinks || !on.AuthEnabled() {
		t.Error("share_links: true should enable links and keep the gate on")
	}
}

func TestAuthInvalidAllow(t *testing.T) {
	_, err := Parse([]byte(`
repo: github.com/me/app
expose:
  - { service: web, subdomain: "pr-{n}", port: 80 }
auth:
  allow: everyone
`))
	if err == nil {
		t.Fatal("expected error for invalid auth.allow")
	}
}
