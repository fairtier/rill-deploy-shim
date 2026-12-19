# rill-deploy-shim

A tiny reverse proxy that sits in front of [Rill](https://github.com/rilldata/rill)
Developer (`rill start`) so you can **catch the Rill "Deploy" button click** and route it to
your own publish flow instead of Rill Cloud.

It is meant to run behind an authenticating proxy (e.g. oauth2-proxy), which is its only
client. Everything except the two `/__ft/*` routes below is proxied verbatim to Rill.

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

## Routes

| Route                      | Purpose                                                    |
|----------------------------|------------------------------------------------------------|
| `POST /__ft/deploy`        | Triggers the configured downstream publish service.        |
| `GET /__ft/deploy-shim.js` | The injected client script that hijacks the Deploy button. |
| `GET /healthz`             | Liveness check.                                            |

All other requests are proxied to Rill unchanged.

`POST /__ft/deploy` refuses a cross-origin browser request with 403 (Go's
`http.CrossOriginProtection`): one whose `Sec-Fetch-Site` is present and not
`same-origin` (or `none`), or, without that header, whose `Origin` host differs from
`Host`. The auth proxy's session cookie would otherwise let any page the user visits
trigger a publish. The injected script's same-origin `fetch` passes; this relies on the
auth proxy passing the browser's `Host` through (oauth2-proxy does by default,
`--pass-host-header=true`).

### What the Deploy button reports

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

Zero external Go dependencies (stdlib only) — keep it that way.

## License

[Apache License 2.0](./LICENSE).
