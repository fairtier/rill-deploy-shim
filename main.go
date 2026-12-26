// Command rill-deploy-shim is a tiny reverse proxy that sits in front of Rill
// Developer, behind an authenticating proxy. It does three things and nothing
// else:
//
//  1. Injects <script src="/__ft/deploy-shim.js"> into Rill's HTML so the
//     built-in "Deploy" button (upstream's dead-end Rill Cloud CTA) is
//     intercepted client-side.
//  2. Serves POST /__ft/deploy, which triggers the configured snapshot/publish
//     service's TriggerSnapshot RPC. This is the actual "deploy".
//  3. Refuses, on every route, a request that a page on another origin made
//     the browser send (crossSiteGuard).
//
// Everything else is proxied verbatim to Rill. The proxy is meant to run
// behind an authenticating proxy (its only client), so /__ft/deploy inherits
// that existing session gate and calls the downstream service directly with a
// bearer token.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed deployshim.js
var deployShimJS []byte

// TriggerSnapshot is a Connect unary RPC; over HTTP/1.1 with an
// application/json body it works against the downstream service's h2c server
// (Connect serves both HTTP/1.1 and HTTP/2 cleartext). The request message is
// empty.
const snapshotRPCPath = "/snapshot.v1.SnapshotService/TriggerSnapshot"

type config struct {
	listenAddr    string
	rillUpstream  string
	snapshotURL   string
	snapshotToken string
	// deployOff (DEPLOY=off) is the guard-only mode, for a Rill that has no
	// Deploy button to take over, such as `rill start --preview`: no script
	// injection and no /__ft/* routes, only the cross-origin check and the
	// proxy. The zero value is the full shim.
	deployOff bool
}

func loadConfig() (config, error) {
	cfg := config{
		listenAddr:    env("LISTEN_ADDR", ":9009"),
		rillUpstream:  env("RILL_UPSTREAM", "http://rill:9009"),
		snapshotURL:   env("SNAPSHOT_URL", "http://rill-snapshot:8484"),
		snapshotToken: os.Getenv("SNAPSHOT_TOKEN"),
	}
	switch v := env("DEPLOY", "on"); v {
	case "on":
	case "off":
		cfg.deployOff = true
	default:
		return config{}, fmt.Errorf("DEPLOY must be on or off, not %q", v)
	}
	return cfg, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// shutdownTimeout bounds the graceful drain. It must stay comfortably below
// the pod's terminationGracePeriodSeconds (30s) so we always finish on our own
// terms rather than being SIGKILLed mid-drain.
const shutdownTimeout = 10 * time.Second

func main() {
	// Catch SIGTERM ourselves. Without this the shim is PID 1 in a distroless
	// container with no handler installed, so the kernel ignores the default
	// disposition, Go's runtime.dieFromSignal falls through to its `exit(2)`
	// fallback, and every ordinary kubelet-initiated stop is recorded as
	// "Error (exit 2)" with no log line — indistinguishable from a crash.
	// That misreading cost a real investigation: 204 restarts were read as a
	// crashloop when they were routine restarts during node memory pressure.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}
	if err := run(ctx, cfg); err != nil {
		log.Fatal(err)
	}
}

// run serves until ctx is cancelled, then drains and returns nil. Any error
// returned is a genuine failure worth a non-zero exit.
func run(ctx context.Context, cfg config) error {
	handler, err := newHandler(cfg)
	if err != nil {
		return err
	}
	if !cfg.deployOff && cfg.snapshotToken == "" {
		// Not fatal: the proxy still serves Rill; only /__ft/deploy fails
		// (with a clear error) so the editor stays reachable if the token
		// is missing at boot.
		log.Print("warning: SNAPSHOT_TOKEN is empty — POST /__ft/deploy will return 503")
	}

	srv := &http.Server{
		Addr:              cfg.listenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	serveErr := make(chan error, 1)
	go func() {
		if cfg.deployOff {
			log.Printf("rill-deploy-shim listening on %s -> %s (DEPLOY=off: guard only)", cfg.listenAddr, cfg.rillUpstream)
		} else {
			log.Printf("rill-deploy-shim listening on %s -> %s (snapshot %s)", cfg.listenAddr, cfg.rillUpstream, cfg.snapshotURL)
		}
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
			return
		}
		serveErr <- nil
	}()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}

	log.Print("signal received, draining")
	sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		// Expected whenever a Rill SSE stream is open: a hijacked/streaming
		// connection never goes idle, so Shutdown waits out the full timeout.
		// Force it closed rather than hang until the SIGKILL.
		log.Printf("graceful shutdown incomplete (%v), closing", err)
		_ = srv.Close()
	}
	log.Print("shutdown complete")
	return nil
}

// newHandler builds the full request mux: the two /__ft/* routes plus a
// transparent reverse proxy to Rill for everything else, all behind the
// cross-origin check. With deployOff, /__ft/* answers 404 and HTML passes
// through unchanged.
func newHandler(cfg config) (http.Handler, error) {
	target, err := url.Parse(cfg.rillUpstream)
	if err != nil {
		return nil, err
	}

	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			// Force an identity response so ModifyResponse can inject into
			// the HTML without having to decompress it. Guard-only mode
			// injects nothing and leaves the encoding to the browser.
			if !cfg.deployOff {
				pr.Out.Header.Set("Accept-Encoding", "identity")
			}
		},
		ModifyResponse: injectScript,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			// %q: the path is decoded, so a %0a in it would forge a log line.
			log.Printf("proxy error for %s %q: %v", r.Method, r.URL.Path, err)
			http.Error(w, "upstream unavailable", http.StatusBadGateway)
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})
	if cfg.deployOff {
		proxy.ModifyResponse = nil
		mux.HandleFunc("/__ft/", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		})
	} else {
		mux.HandleFunc("/__ft/deploy-shim.js", serveShimJS)
		mux.Handle("/__ft/deploy", &deployHandler{snapshotURL: cfg.snapshotURL, token: cfg.snapshotToken})
	}
	mux.Handle("/", proxy)

	return crossSiteGuard(mux), nil
}

// crossSiteGuard refuses a request to this origin that a page on another
// origin made the browser send. The auth proxy in front gates everything
// here with a session cookie, and every workspace hostname shares one
// registrable domain, so to a browser another workspace's pages (and the
// management console) are the same site: SameSite does not keep the cookie
// off their requests. Without this, any such page could publish the user's
// dashboards (POST /__ft/deploy), edit the Rill project through Rill's own
// API, or start Rill's AI agent with a GET.
//
// It is a Fetch Metadata resource isolation policy:
//
//   - Sec-Fetch-Site same-origin: allowed. This is every request Rill's own
//     UI and the injected script make: fetch, Connect calls, EventSource,
//     uploads, downloads.
//   - Sec-Fetch-Site none (typed, bookmarked, or a link opened from mail or
//     chat): allowed, except a navigation to an API route (below).
//   - Any method but GET, HEAD and OPTIONS from anywhere else is refused:
//     Go's http.CrossOriginProtection, which without Sec-Fetch-Site falls
//     back to comparing Origin with Host (the auth proxy passes the
//     browser's Host through; oauth2-proxy does by default).
//   - A GET, HEAD or OPTIONS from another origin (same-site or cross-site)
//     is allowed only as a top-level page navigation (Sec-Fetch-Mode
//     navigate, Sec-Fetch-Dest document) to a path that is not an API
//     route. That keeps links from the workspace console and the redirect
//     back from sign-in working, and refuses images, scripts, frames,
//     fetches, EventSource and WebSocket handshakes from other pages, and a
//     navigation to a GET that changes something.
//
// A request with neither Sec-Fetch-Site nor Origin is not a browser's (the
// kubelet probe, a curl) and is let through: it carries no cookie the user
// did not give it. A browser too old to send Sec-Fetch-Site (Safari before
// 16.4) is still covered for unsafe methods by the Origin fallback, but not
// for GETs.
func crossSiteGuard(h http.Handler) http.Handler {
	cop := http.NewCrossOriginProtection()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := cop.Check(r); err != nil || !crossSiteReadAllowed(r) {
			// The path only: a query can carry a prompt or a token.
			log.Printf("refused a cross-origin request: %s %q (Sec-Fetch-Site %q, Sec-Fetch-Mode %q, Sec-Fetch-Dest %q, Origin %q, Host %q)",
				r.Method, r.URL.Path, r.Header.Get("Sec-Fetch-Site"), r.Header.Get("Sec-Fetch-Mode"),
				r.Header.Get("Sec-Fetch-Dest"), r.Header.Get("Origin"), r.Host)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin request refused"})
			return
		}
		h.ServeHTTP(w, r)
	})
}

// crossSiteReadAllowed reports whether a request that passed
// CrossOriginProtection (so: a safe method, or same-origin) may go on. Only
// the safe-method, other-origin case is decided here.
func crossSiteReadAllowed(r *http.Request) bool {
	switch site := r.Header.Get("Sec-Fetch-Site"); site {
	case "", "same-origin":
		return true
	case "none":
		// A navigation the user started: typed, bookmarked, or a link
		// opened from another application (mail, chat), which has no
		// initiator either. That last one is an attacker's link, so it
		// gets the same path rule as a navigation from another origin.
		return !isAPIPath(r.URL.Path)
	}
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		r.Header.Get("Sec-Fetch-Mode") == "navigate" &&
		r.Header.Get("Sec-Fetch-Dest") == "document" &&
		!isAPIPath(r.URL.Path)
}

// apiPrefixes are the routes Rill Developer (`rill start`, v0.92) and this
// shim serve other than the UI's pages: cli/pkg/local/server.go
// RegisterHandlers and runtime/server/server.go HTTPHandler upstream. Every
// other path serves the UI's index.html. Re-read those two on a Rill
// upgrade: a new route outside these prefixes would be reachable by a
// navigation from another origin. Among them are GETs that change state:
// /v1/instances/{id}/ai/complete/stream?prompt= runs the AI agent, which
// can edit the project; /auth and /auth/logout start and end a Rill Cloud
// login.
var apiPrefixes = []string{
	"/v1/",    // runtime REST, SSE, uploads, downloads, custom APIs, AI
	"/rill.",  // Connect services: rill.runtime.v1.*, rill.local.v1.LocalService
	"/mcp",    // MCP, /mcp/sse, /mcp/message
	"/local/", // telemetry proxy, traces, deprecated config
	"/auth",   // Rill Cloud login: /auth, /auth/callback, /auth/logout
	"/traces",
	"/metrics",
	"/__ft/", // this shim's own routes
	// Not an API route but a UI page that acts on load: /deploy/project/create
	// and /deploy/project/update call Rill Cloud's DeployProject and
	// RedeployProject with the org from the query string (upstream
	// web-local/src/routes/(misc)/deploy). A self-hosted editor never uses
	// Rill Cloud's deploy pages.
	"/deploy",
}

func isAPIPath(p string) bool {
	// Rill's mux cleans the path (//v1/x and /./v1/x reach /v1/x), so match
	// on the cleaned form. path.Clean drops a trailing slash; keep one, so
	// "/v1/" still matches the "/v1/" prefix.
	c := path.Clean("/" + p)
	if strings.HasSuffix(p, "/") && c != "/" {
		c += "/"
	}
	lc := strings.ToLower(c)
	for _, pre := range apiPrefixes {
		if strings.HasPrefix(lc, pre) || lc+"/" == pre {
			return true
		}
	}
	return false
}

func serveShimJS(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(deployShimJS)
}

// injectScript rewrites text/html responses to load the shim script and, if
// Rill sets a Content-Security-Policy, relaxes it enough for a same-origin
// script + fetch. All other responses (JS/CSS assets, the SSE stream, API
// JSON) pass through untouched.
func injectScript(resp *http.Response) error {
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	if !strings.Contains(resp.Header.Get("Content-Type"), "text/html") {
		return nil
	}
	// Defensive: never inject into a still-encoded body.
	if enc := resp.Header.Get("Content-Encoding"); enc != "" && enc != "identity" {
		return nil
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()

	tag := []byte(`<script src="/__ft/deploy-shim.js" defer></script>`)
	if idx := bytes.LastIndex(body, []byte("</body>")); idx >= 0 {
		body = append(body[:idx], append(tag, body[idx:]...)...)
	} else {
		body = append(body, tag...)
	}

	relaxCSP(resp.Header)

	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return nil
}

// relaxCSP ensures 'self' is allowed for scripts and fetches so the injected
// same-origin script and its POST to /__ft/deploy are not blocked. It only
// ever ADDS 'self' to an existing directive — it never removes anything and
// does nothing when there is no CSP header.
func relaxCSP(h http.Header) {
	csp := h.Get("Content-Security-Policy")
	if csp == "" {
		return
	}
	parts := strings.Split(csp, ";")
	for i, p := range parts {
		fields := strings.Fields(p)
		if len(fields) == 0 {
			continue
		}
		name := strings.ToLower(fields[0])
		if name != "script-src" && name != "connect-src" {
			continue
		}
		if !slices.Contains(fields[1:], "'self'") {
			parts[i] = " " + strings.Join(append(fields, "'self'"), " ")
		}
	}
	h.Set("Content-Security-Policy", strings.Join(parts, ";"))
}

// deployHandler proxies POST /__ft/deploy to the configured snapshot/publish
// service's TriggerSnapshot RPC and returns a compact JSON result to the
// browser.
type deployHandler struct {
	snapshotURL string
	token       string
	client      http.Client
}

func (d *deployHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if d.token == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "publishing is not set up for this workspace"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(d.snapshotURL, "/")+snapshotRPCPath, strings.NewReader("{}"))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+d.token)

	resp, err := d.client.Do(req)
	if err != nil {
		log.Printf("deploy: sidecar call failed: %v", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "could not reach the publish service"})
		return
	}
	defer func() { _ = resp.Body.Close() }()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))

	if resp.StatusCode != http.StatusOK {
		// Connect errors are JSON: {"code":"...","message":"..."}.
		msg := "publish failed"
		var cerr struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &cerr) == nil && cerr.Message != "" {
			msg = cerr.Message
		}
		log.Printf("deploy: sidecar returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": msg})
		return
	}

	// TriggerSnapshotResponse in Connect's JSON form. status is one of
	// created, unchanged, busy, conflict or remote_changed; conflictBranch
	// (with conflict, from snapshot-sidecar with that field) names the
	// branch that kept this side's version. The browser script turns each
	// into its own message, so an unknown status must not read as success.
	var out struct {
		Status         string `json:"status"`
		Key            string `json:"key"`
		Hash           string `json:"hash"`
		ConflictBranch string `json:"conflictBranch"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		log.Printf("deploy: unreadable reply from the publish service: %v", err)
	}
	if out.Status == "" && (out.Key != "" || out.Hash != "") {
		// Older services answered {"key":…,"hash":…} for a created
		// snapshot. Anything else without a status is unknown, and the
		// script must not show it as a success.
		out.Status = "created"
	}
	if out.Status == "" {
		out.Status = "unknown"
	}
	body := map[string]string{"status": out.Status}
	if (out.Status == "conflict" || out.Status == "remote_changed") && validConflictBranch(out.ConflictBranch) {
		body["conflictBranch"] = out.ConflictBranch
	}
	writeJSON(w, http.StatusOK, body)
}

// validConflictBranch accepts only the shape snapshot-sidecar produces,
// conflict/<branch>/<12 hex>, so the browser never shows anything else.
func validConflictBranch(b string) bool {
	rest, ok := strings.CutPrefix(b, "conflict/")
	if !ok || len(b) > 200 {
		return false
	}
	i := strings.LastIndexByte(rest, '/')
	if i <= 0 {
		return false
	}
	name, sha := rest[:i], rest[i+1:]
	if len(sha) != 12 || strings.Trim(sha, "0123456789abcdef") != "" {
		return false
	}
	for seg := range strings.SplitSeq(name, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
		for _, r := range seg {
			if !branchRune(r) {
				return false
			}
		}
	}
	return true
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

func branchRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.'
}
