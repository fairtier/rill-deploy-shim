# rill-deploy-shim

A tiny reverse proxy that sits in front of [Rill](https://github.com/rilldata/rill)
Developer (`rill start`) so you can **catch the Rill "Deploy" button click** and route it to
your own publish flow instead of Rill Cloud.

It is meant to run behind an authenticating proxy (e.g. oauth2-proxy), which is its only
client. Everything except the two `/__ft/*` routes below is proxied verbatim to Rill, unless
another origin's page started it ([Cross-origin requests](#cross-origin-requests)).

## Why

Rill Developer's built-in **Deploy** button is upstream's *Rill Cloud* CTA. In local
`rill start` mode it navigates to `${loginUrl}?redirect=…?deploy=true`, where `loginUrl`
is hardcoded to `http://localhost:9009/auth` (Rill hardcodes `localhost`; there is no
flag/env to change it). For a self-hosted Rill that `localhost` points at the visitor's own
machine and is a dead end — and its intent is to deploy to Rill Cloud, which self-hosted
setups do not use.

This shim replaces that dead-end navigation with a call to a snapshot/publish service of
your choosing, so the Deploy button triggers your own publish flow.

## What it does

1. Injects `<script src="/__ft/deploy-shim.js">` into Rill's HTML. The script intercepts the
   Deploy click (capture phase) and calls the endpoint below instead of letting the
   `localhost:9009` navigation fire.
2. Serves `POST /__ft/deploy`, which calls a configurable snapshot/publish service — a Connect
   unary RPC `snapshot.v1.SnapshotService/TriggerSnapshot` over HTTP/1.1 — with a bearer token.
3. Refuses requests that a page on another origin made the browser send, on every route.
   With `DEPLOY=off` it does only this ([guard-only mode](#guard-only-mode-deployoff)).

## Routes

| Route                      | Purpose                                                    |
|----------------------------|------------------------------------------------------------|
| `POST /__ft/deploy`        | Triggers the configured downstream publish service.        |
| `GET /__ft/deploy-shim.js` | The injected client script that hijacks the Deploy button. |
| `GET /healthz`             | Liveness check.                                            |

All other requests are proxied to Rill unchanged, once they pass the cross-origin check.

## Cross-origin requests

The auth proxy's session cookie gates everything behind it, and a cookie rides along on a
request another page makes the browser send. Where several hosts share one registrable
domain (one per workspace, say), they are the same *site*, so `SameSite` does not keep the
cookie off a sibling host's requests. The shim therefore refuses, with 403 and
`{"error": "cross-origin request refused"}`, every request another origin's page started,
on all routes, the ones proxied to Rill included:

| Request | `Sec-Fetch-Site` | Answer |
|---|---|---|
| any | `same-origin` | passed |
| any | `none` (typed, bookmarked, a link opened from mail or chat) | passed to a UI page; 403 to an API route (below) |
| any method but GET, HEAD, OPTIONS | `same-site`, `cross-site`, anything else | 403 |
| GET/HEAD top-level navigation (`Sec-Fetch-Mode: navigate`, `Sec-Fetch-Dest: document`) to a UI page | `same-site`, `cross-site` | passed |
| GET/HEAD navigation to an API route (below) | `same-site`, `cross-site` | 403 |
| any other GET/HEAD/OPTIONS: image, script, frame, `fetch`, `EventSource`, WebSocket handshake, preflight | `same-site`, `cross-site` | 403 |
| any method but GET, HEAD, OPTIONS, no `Sec-Fetch-Site` (older browser) | — | 403 if `Origin` is present and its host is not `Host` |
| no `Sec-Fetch-Site`, no `Origin` (probe, curl) | — | passed |

Rill's own UI and the injected script call this origin from this origin, so they pass;
links into the editor from another host, and the redirect back from sign-in, are
navigations to UI pages and pass too. The unsafe-method rule is Go's
`http.CrossOriginProtection`, whose `Origin` fallback relies on the auth proxy passing the
browser's `Host` through (oauth2-proxy does by default, `--pass-host-header=true`).

The API routes are Rill Developer's routes that are not UI pages (`cli/pkg/local/server.go`
`RegisterHandlers` and `runtime/server/server.go` `HTTPHandler` upstream, checked on Rill
v0.92) and the shim's own: `/v1/`, `/rill.*` (Connect services), `/mcp`, `/local/`,
`/auth`, `/traces`, `/metrics`, `/__ft/`, plus `/deploy`, the UI pages for Rill Cloud's deploy,
which call Rill Cloud's DeployProject on load with the org from the query string; matched on the cleaned, lower-cased path. Some of
them change state on a GET: `GET /v1/instances/{id}/ai/complete/stream?prompt=` runs Rill's
AI agent, which can edit the project, and `/auth` and `/auth/logout` start and end a Rill
Cloud login. **On a Rill upgrade, re-read those two functions and Rill's UI routes**
(`web-local/src/routes`): a new route outside these prefixes, or a UI page that does
something on load, is reachable by a navigation from another origin.

What this does not cover: a browser without `Sec-Fetch-Site` (Safari before 16.4) is
protected for unsafe methods only, and the shim cannot tell a request from another tab of
the same origin apart from the UI's own.

## What the Deploy button reports

`POST /__ft/deploy` answers `{"status": …}` with the service's status, and the script shows
a message for each. Only `created` reads as a success.

| Status           | Message in the editor |
|------------------|-----------------------|
| `created`        | Published; link to the dashboards. |
| `unchanged`      | Already up to date. |
| `busy`           | A publish is already running; try again shortly. |
| `conflict`       | Published, but someone else changed the same files first: their version is live and the user's was kept on the branch in `conflictBranch` (e.g. `conflict/main/0123456789ab`; snapshot-sidecar fills it in from the version that added the field, older ones say "a separate branch"). |
| `remote_changed` | Not published yet; click Deploy again in a few seconds. With `conflictBranch` (a conflict was resolved but the push did not go through), it also names the branch that kept the user's version. |
| anything else    | Shown as an unexpected result, never as success. A 200 reply without a status counts as `created` only if it carries `key` or `hash` (older services); otherwise the status is `unknown`. |

`conflictBranch` is passed on only with `conflict` or `remote_changed`, and only when it has
the shape `conflict/<name>/<12 hex digits>`.

## Configuration (env)

| Var              | Default                     | Purpose                                                                                         |
|------------------|-----------------------------|-------------------------------------------------------------------------------------------------|
| `LISTEN_ADDR`    | `:9009`                     | Listen address (point your auth proxy's upstream here).                                         |
| `RILL_UPSTREAM`  | `http://rill:9009`          | The Rill editor's base URL.                                                                     |
| `SNAPSHOT_URL`   | `http://rill-snapshot:8484` | The snapshot/publish service base URL.                                                          |
| `SNAPSHOT_TOKEN` | —                           | Bearer token for the downstream service. Empty ⇒ `/__ft/deploy` returns 503; Rill still serves. |
| `DEPLOY`         | `on`                        | `off`: guard-only mode, below. Anything but `on` or `off` stops the shim at start.              |

### Guard-only mode (`DEPLOY=off`)

For a Rill with no Deploy button to take over, such as a read-only `rill start --preview`
viewer: no script is injected, `/__ft/*` answers 404 (never proxied), and `SNAPSHOT_*` is
ignored. The [cross-origin check](#cross-origin-requests) and the proxy work as in the full
mode. A `--preview` Rill needs it as much as the editor: `--preview` only changes what the
UI shows (it reaches the server as metadata, nothing more), so the server mounts the same
routes, `GET /v1/instances/{id}/ai/complete/stream?prompt=` among them. That one runs the
AI agent: Rill Developer always sets an AI service (Rill Cloud's, through the `admin`
connector), and it answers once the pod holds Rill Cloud credentials or the project sets
`ai_connector:` in its `rill.yaml`. Checked on Rill v0.92.2: `cli/cmd/start/start.go` and
`cli/pkg/local/app.go` (the flag only reaches the UI's metadata), `cli/pkg/local/server.go`
and `runtime/server/server.go` (the routes take no preview argument), `runtime/connections.go`
(the AI service).

## Build & release

Built to `ghcr.io/fairtier/rill-deploy-shim` by GitHub Actions on a `v<semver>` tag. Actions
authenticates to GHCR natively with `GITHUB_TOKEN` — no stored PAT.

```
git tag v0.1.0
git push origin v0.1.0
```

That builds and pushes `ghcr.io/fairtier/rill-deploy-shim:0.1.0` for amd64 and arm64 (immutable, no `:latest`).

**First release only:** GHCR creates the package private under the org — make it **public**
in Packages → `rill-deploy-shim` → Package settings → Change visibility → Public, or pulls
fail with 401.

Zero external Go dependencies (stdlib only) — keep it that way. `package.json` is not a
dependency of the shim: it only pins the TypeScript that CI type-checks `deployshim.js`
with (`npx`, nothing installed), so Dependabot can bump it.

## License

[Apache License 2.0](./LICENSE).
