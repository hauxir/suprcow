# suprcow
<img width="195" height="150" alt="Image" src="https://github.com/user-attachments/assets/5638e558-b4b2-4a34-82fb-2aaf35255220" />

**C**ompose · **O**n-demand · **W**orkspaces — a fresh, isolated Docker Compose environment for every PR, spun up on first request and idled back to zero.

Give every pull request its own isolated, fully-running copy of your app at its
own subdomain. Stacks spin up **lazily on the first request** to their URL and
idle back to zero when nobody's looking. One small daemon, one Docker host, your
existing `docker-compose.yml`. No Kubernetes.

> The name: `supr` reads "super" and spotlights **PR**; **COW** = **C**ompose
> **O**n-demand **W**orkspaces — a fresh, isolated stack per PR — with a wink at
> `apt`'s "Super Cow Powers."

---

## Why

Per-PR preview environments exist (Uffizzi, Coolify, Render review apps), but
they're either Kubernetes-shaped, a whole PaaS, or a paid SaaS. **suprcow** fills
a narrower gap:

- **single box, compose-native** — point it at a repo with a `docker-compose.yml`
- **lazy / scale-to-zero** — a stack only runs while its URL is being used
- **webhook-driven lifecycle** — open a PR → it's reachable; push → it auto-pulls;
  close → it's torn down (containers + volumes)
- **bounded** — a hard `max_running` cap with LRU eviction keeps the host sane no
  matter how many PRs are open

It's roughly *"[Sablier](https://github.com/acouvreur/sablier)'s scale-to-zero +
PR lifecycle + bring-your-own-compose."*

## How it works

```
        *.preview.example.com  (wildcard DNS → your host)
                   │
        ┌──────────▼──────────┐   wildcard TLS (Caddy + ACME DNS-01)
        │        Caddy         │   reverse_proxy everything → suprcow
        └──────────┬──────────┘
        ┌──────────▼──────────┐   • GitHub webhook receiver
        │       suprcow        │   • Host → (PR, service) routing
        │   (one Go binary)    │   • lazy `compose up` + health-gate + waiting page
        │                      │   • auto-pull, LRU evict, idle reap, teardown
        └──────────┬──────────┘
                   │ shared docker network (services by stable alias)
     ┌─────────────┼──────────────┐
     │ pr-123: web, api, db        │  each = `docker compose -p <project>-pr-<n>`
     │ pr-456: web, api, db        │  with its own isolated volumes
     └─────────────────────────────┘
```

1. A `pull_request` webhook tells suprcow a PR exists (it records it; nothing starts, and
   nothing is built unless `prebuild` is on).
2. The first request to `pr-123.preview.example.com` triggers a checkout of that
   PR's SHA, renders config, `docker compose -p myapp-pr-123 up -d`, and waits for
   your health gates — showing a branded waiting page meanwhile.
3. Once healthy, suprcow reverse-proxies (HTTP + WebSocket) to the container.
4. **Pushing to the PR hot-reloads in place** — suprcow updates the files in the
   running worktree and your dev server's watcher (Vite, etc.) picks them up over
   the same connection. It only rebuilds when a dependency manifest, Dockerfile,
   or the compose file changed. This is the fast loop: a push, then the change is
   live a second later — no rebuild, no waiting page.
5. No traffic for `idle_timeout` → the stack is `stop`ped (volumes kept, warm
   restart in seconds). Over `max_running` → the least-recently-used stack is
   evicted first.
6. Closing the PR tears everything down, including volumes.

## Quickstart

**1. Add `preview.yml` to your repo.** Simplest form — one service per subdomain,
with `inject` wiring the frontend to the API:

```yaml
repo: github.com/me/myapp
compose: docker-compose.yml

expose:
  - { service: web, subdomain: "pr-{n}",     port: 5173 }
  - { service: api, subdomain: "api-pr-{n}", port: 4000 }

inject:
  web:
    env:
      VITE_API_URL: "${PREVIEW_URL(api)}"   # https://api-pr-123.preview.example.com

health:
  api: { http: "/health", timeout: 180s }
  web: { tcp: 5173, timeout: 120s }

idle_timeout: 30m
max_running: 10
```

For a complete, runnable app wired **same-origin** (one host, `/api` folded onto
the frontend — no CORS), see [`examples/sample`](examples/sample).

**2. Validate it:**

```bash
suprcow validate preview.yml
```

**3. Run the daemon** (behind Caddy — see [`deploy/`](deploy/)):

```bash
docker network create suprcow
suprcow serve \
  --config preview.yml \
  --base-domain preview.example.com \
  --repo-url https://github.com/me/myapp.git \
  --data-dir /var/lib/suprcow
```

**4. Point a wildcard DNS record** `*.preview.example.com` at the host, and set
up the GitHub App (see [Access control](#access-control-on-by-default)) — it
delivers `pull_request` events and provides login + clone credentials.

Open a PR, visit its URL, watch it boot.

## `preview.yml` reference

| Field | Meaning |
|-------|---------|
| `repo` | git remote (used to clone/fetch PR branches) |
| `compose` | path to your compose file (default `docker-compose.yml`) — used as-is |
| `env_file` | optional dotenv injected into every stack |
| `expose[]` | services reachable externally: `service`, `subdomain` (must contain `{n}`), `port`, optional `routes` |
| `expose[].routes[]` | fold other services onto the same host by `method`/`path`/`path_prefix` → `service` + `port` (same-origin mode) |
| `inject{}` | per-service `env` and rendered `files` for cross-service wiring |
| `health{}` | readiness gate per service: `http` path or `tcp` port, plus `timeout` |
| `rebuild_on` | changed paths that force a rebuild instead of a hot reload (defaults to common lockfiles/Dockerfiles/the compose file) |
| `reset_volumes_on_rebuild` | named volumes (by compose key) to delete and re-seed from the image on a rebuild, e.g. `[web-node-modules]`. For volumes that bake image content (Docker only seeds an *empty* named volume, so a rebuilt image otherwise never reaches an existing PR's volume). Other volumes — DBs, caches — are preserved |
| `on_update` | commands run in a service after a push (e.g. `{ service: api, run: "npm run migrate" }`) |
| `reload_trigger` | HTTP endpoints suprcow GETs after a hot-reload to nudge a request-driven reloader (e.g. Phoenix `code_reloader`); `{ service, port, path }`. Needed when a backend only recompiles on request but is reached only over WebSocket |
| `comment_on_pr` | post/update a comment with the preview URL on the PR (default **true**; needs Pull requests: Write) |
| `profiles` | docker compose profiles to activate for every stack (passed as `COMPOSE_PROFILES`). Gate heavy services behind a profile, list it here, and omit it from `lite.profiles` to drop them in the lite variant. Empty = every service starts (default) |
| `lite` | reduced stack variant for PRs whose diff stays within a subset of the repo (e.g. frontend-only) — see [Lite variant](#lite-variant-frontend-only-prs) |
| `prebuild` | build a PR's images in the background as soon as a webhook reports it opened or pushed to, without starting anything, so the first visit only has to start containers (default **false**). One build runs at a time; a newer push cancels the build of the SHA it replaces |
| `idle_timeout` | inactivity before a stack is stopped (volumes kept) |
| `max_running` | hard cap on running stacks; LRU-evict beyond it |
| `auth` | access gate (**on by default**): `disabled`, `provider`, `repo`, `allow` (`collaborators`/`org-members`), `org`, `cookie_domain`, `share_links` (see [Sharing with outsiders](#sharing-with-outsiders)) |

### Template variables (in `inject` values/files)

| Variable | Resolves to |
|----------|-------------|
| `${PR_NUMBER}` | the PR number |
| `${BRANCH}` | the PR head branch |
| `${SHA}` | the commit being run |
| `${PREVIEW_HOST(svc)}` | bare external host of an exposed service |
| `${PREVIEW_URL(svc)}` | `https://` URL of an exposed service |

`inject` is the bit that makes "just hook your services in" work: it's how a
frontend learns its backend's *external* preview URL without hardcoding anything.

### Same-origin mode (`routes`)

Putting the frontend and its API on *separate* subdomains is simplest, but it
makes API calls cross-origin — which becomes painful once you front the previews
with SSO (the perimeter cookie has to be shared across subdomains, CORS must
allow credentials, and an expired session 302-redirects XHRs into failure).

To avoid all that, fold the API onto the **same host** as the frontend with
`routes`. The default `service` handles the host; `routes` divert specific
requests to other services:

```yaml
expose:
  - service: web
    subdomain: "pr-{n}"
    port: 5173                    # default: the frontend
    routes:
      - { path: "/gql-ws", service: api, port: 4000 }        # websocket
      - { method: POST, path: "/", service: api, port: 4000 } # GraphQL HTTP
```

Now everything is one origin: no CORS, no cross-subdomain cookies, and the
session cookie is sent on every request automatically. Point the frontend's API
config at its own host (`${PREVIEW_HOST(web)}`) and you're done — see
[`examples/sample`](examples/sample) for a real two-service app wired this way with
zero changes to the app's code.

### Lite variant (frontend-only PRs)

Most of a preview's cold-start cost is usually the heavy service: building,
compiling, and migrating a backend per PR. But many PRs touch only the frontend —
for those the per-PR backend is identical to the base branch, so running one buys
nothing. `lite` lets such PRs skip it and point at a shared, already-running
backend instead, so the preview is ready as soon as the frontend is.

suprcow takes the PR's merge-base diff against `lite.base_branch` (default
`master`). If **every** changed path is under `when_changed_only` and **none** is
under `unless_changed`, the stack spawns in lite mode; otherwise the full stack
runs. The decision fails safe: an unreadable diff, or any path outside the set,
runs everything. A push that flips the verdict triggers a rebuild (the service
set changes), not a hot reload.

Lite mode (1) activates `lite.profiles` instead of the top-level `profiles`, so
services gated behind a profile you drop here don't start, and (2) **replaces**
`inject`, `health`, `on_update`, and `reload_trigger` with their `lite.*`
counterparts (each lists exactly what the reduced stack needs — e.g. health-gate
only the frontend, run frontend codegen but not the backend migration).

Gate the backend + db behind a compose profile so lite can drop them:

```yaml
# docker-compose.yml
services:
  web:                       # no profile → always starts
    build: ./web
  api:
    build: ./api
    profiles: [fullstack]    # only when the "fullstack" profile is active
  db:
    image: postgres:18
    profiles: [fullstack]
```

```yaml
# preview.yml
profiles: [fullstack]        # full stack runs everything
expose:
  - service: web
    subdomain: "pr-{n}"
    port: 5173
    routes:
      - { path: "/gql-ws", service: api, port: 4000 }
      - { method: POST, path: "/", service: api, port: 4000 }
inject:
  web:
    files:
      - dest: web/.config.json
        content: '{ "apiHost": "${PREVIEW_HOST(web)}" }'   # same-origin per-PR api
health:
  web: { tcp: 5173, timeout: 600s }
  api: { tcp: 4000, timeout: 600s }
on_update:
  - { service: api, run: "mix ecto.migrate" }
  - { service: web, run: "npm run codegen" }

lite:
  when_changed_only: [web/]
  unless_changed: [web/src/__generated__/]   # generated schema ⇒ backend contract
  profiles: []                               # drop fullstack → no api, no db
  inject:
    web:
      files:
        - dest: web/.config.json
          content: '{ "apiHost": "api.staging.example.com" }'  # shared backend
  health:
    web: { tcp: 5173, timeout: 600s }        # don't gate on api (it's not running)
  on_update:
    - { service: web, run: "npm run codegen" }   # no backend migration in lite
```

A frontend-only PR now starts just `web`, gated only on its own port, talking to
the shared backend — no per-PR backend build, compile, or migration. Point the
shared backend at a **staging** environment, not production: a preview can mutate
whatever it talks to.

## Access control (on by default)

suprcow is GitHub-native, so it uses GitHub as the source of truth for who may
see a preview: **by default a user can open a PR's environment only if they can
access the repo on GitHub.** The gate runs in front of the proxy, so
unauthenticated requests are rejected *before* they can trigger a spawn. It's
**secure by default** — the daemon refuses to start serving unless you either
provide GitHub OAuth credentials or explicitly opt out.

suprcow is a single **GitHub App** — one least-privilege identity that handles
webhooks, user login, *and* private-repo cloning (via short-lived installation
tokens, so no deploy key or PAT).

### Setup

suprcow is **one GitHub App** that does everything — webhooks, user login, and
private-repo cloning. Create it once, collect six values, install it.

**1. Create the App.** Go to **Settings → Developer settings → GitHub Apps → New
GitHub App** — for an org-owned repo create it under the org at
`https://github.com/organizations/<org>/settings/apps/new`. Set:

- **Homepage URL:** `https://suprcow.preview.example.com` (any valid URL)
- **Callback URL:** `https://suprcow.preview.example.com/_suprcow/auth/callback`
- **Webhook → Active**; **URL:** `https://suprcow.preview.example.com/_suprcow/hooks/github`;
  **Secret:** `openssl rand -hex 32` (save it — that's `SUPRCOW_WEBHOOK_SECRET`)
- **Repository permissions:** Contents: Read-only · Metadata: Read-only · Pull requests: **Read & write**
  (write is only needed to post the preview-URL comment; if you set
  `comment_on_pr: false`, Pull requests: Read-only is enough)
- **Subscribe to events:** Pull request
- **Where can this be installed:** Only on this account

> **The URLs don't need to be live yet.** GitHub doesn't check that the callback
> or webhook URLs are reachable when you create the App — they only need to
> resolve once the daemon is running (for webhook delivery and login). So create
> the App and collect its credentials *before* the host and DNS exist; by the
> time those URLs are hit, your deploy has brought them up. (Any webhooks GitHub
> tries to send before then just fail and can be redelivered from the App's
> **Advanced** tab — and previews spawn lazily on first visit regardless.)

**2. Collect the six credentials** — where each one lives once the App exists:

| Credential | Where to get it | Env var |
|---|---|---|
| App ID | top of the App's settings page | `SUPRCOW_GITHUB_APP_ID` |
| Client ID | the App's settings page | `SUPRCOW_GITHUB_CLIENT_ID` |
| Client secret | **Generate a new client secret** (shown once) | `SUPRCOW_GITHUB_CLIENT_SECRET` |
| Private key | **Private keys → Generate a private key** (downloads a `.pem`) | `SUPRCOW_GITHUB_APP_PRIVATE_KEY[_FILE]` |
| Webhook secret | the value you set in step 1 | `SUPRCOW_WEBHOOK_SECRET` |
| Session key | *not from GitHub* — `openssl rand -hex 32` | `SUPRCOW_SESSION_KEY` |

The private key can be a file (`SUPRCOW_GITHUB_APP_PRIVATE_KEY_FILE=/path/key.pem`)
or inline as raw PEM **or base64** (`SUPRCOW_GITHUB_APP_PRIVATE_KEY`; base64 is
handy for secret stores / dotenv: `base64 -w0 key.pem`).

**3. Install the App** on the repo (or org) you want previews for — App page →
**Install App**. This installation is what lets suprcow clone and mint tokens.

**4. Run the daemon** with those env vars set. Visiting any preview now redirects
through GitHub login; the session cookie is scoped to the parent domain, so one
login covers every PR subdomain (and, in same-origin mode, every API/WS call).
Private repos clone with a short-lived installation token — no deploy key or PAT.

The Client ID/secret drive **user login**; the App ID + private key drive
**cloning** (installation tokens) — you need all of them. The OAuth flow runs on
a fixed control host (`suprcow.<base-domain>` by default, `--auth-host` to
override) because a GitHub App has a single callback URL.

### Authorization rule
```yaml
auth:
  allow: collaborators   # default — anyone who can access the repo
  # allow: org-members   # alternatively, anyone in the org
```

### Sharing with outsiders
```yaml
auth:
  share_links: true      # off by default
```

This lets anyone who can open your previews give a client, designer, or tester
access to **one PR**, without a GitHub account. Go to
`https://suprcow.preview.example.com/_suprcow/share?pr=123`, choose an expiry (7
days by default, 30 at most), and send the link it gives you. It covers all of
that PR's subdomains and no other PR.

Access ends when the link expires, the PR closes, or a member clicks **Revoke all
links** on the same page. Revoking also cuts open connections, and applies to
every link for that PR. suprcow logs who created and revoked links.

Two things to know before turning this on:

- **Links outlive their creator's access.** Someone removed from the repo can
  keep creating links until their session expires (up to 8 hours), and links they
  made keep working until they expire, are revoked, or the PR closes.
- **On a public repo, any GitHub user can create and revoke links**, because the
  default `allow: collaborators` only checks that the user can see the repo. Use
  `allow: org-members` to restrict it.

Anyone holding the link can use it, and guests can use everything the preview
exposes, including the shared backend in [lite mode](#lite-variant-frontend-only-prs).

### Opting out
```yaml
auth:
  disabled: true         # previews open to anyone — only for fully public demos
```

The webhook endpoint stays ungated (it's HMAC-verified). Non-browser API clients
(CI smoke tests) can't do interactive SSO — point them at an opted-out instance
or add a token check.

## Status

Early but functional. Implemented: config + validation, host routing, lazy
spawn, same-origin routing, health gates, **HMR-first auto-pull** (hot-reload in
place; rebuild only on dependency/compose changes) with post-update hooks, LRU
eviction, idle reaping, teardown, GitHub App auth (repo-access gate, on by
default) with installation-token cloning of private repos, preview-compose
sanitization (rejects host-escape config — privileged, host bind-mounts, etc. —
since the daemon holds the Docker socket), a preview-URL PR comment, webhooks,
waiting page, Bolt-backed state. On the roadmap: GitLab/Gitea support, build/dep cache
warming, a status dashboard, and a pluggable non-compose backend.

## License

MIT — see [LICENSE](LICENSE).
