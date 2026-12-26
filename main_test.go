package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// newHandler against a fake Rill upstream + fake snapshot sidecar.
func newTestHandler(t *testing.T, rillURL, snapshotURL, token string) http.Handler {
	t.Helper()
	h, err := newHandler(config{
		rillUpstream:  rillURL,
		snapshotURL:   snapshotURL,
		snapshotToken: token,
	})
	if err != nil {
		t.Fatalf("newHandler: %v", err)
	}
	return h
}

func TestInjectsScriptIntoHTML(t *testing.T) {
	rill := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html><body><h1>Rill</h1></body></html>")
	}))
	defer rill.Close()

	h := newTestHandler(t, rill.URL, "http://unused", "tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	body := rec.Body.String()
	if !strings.Contains(body, `<script src="/__ft/deploy-shim.js" defer></script></body>`) {
		t.Fatalf("script not injected before </body>: %q", body)
	}
	if got := rec.Header().Get("Content-Length"); got != "" && got != "0" {
		if want := len(body); got != strconv.Itoa(want) {
			t.Fatalf("Content-Length %s != body len %d", got, want)
		}
	}
}

func TestDoesNotInjectIntoNonHTML(t *testing.T) {
	rill := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		_, _ = io.WriteString(w, "console.log('app');")
	}))
	defer rill.Close()

	h := newTestHandler(t, rill.URL, "http://unused", "tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app.js", nil))

	if strings.Contains(rec.Body.String(), "deploy-shim.js") {
		t.Fatalf("must not inject into non-HTML: %q", rec.Body.String())
	}
}

func TestServesShimJS(t *testing.T) {
	h := newTestHandler(t, "http://unused", "http://unused", "tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/__ft/deploy-shim.js", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "/__ft/deploy") {
		t.Fatal("shim JS missing the deploy endpoint reference")
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Fatalf("unexpected content-type %q", ct)
	}
}

func TestRelaxCSP(t *testing.T) {
	h := http.Header{}
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'nonce-x'; connect-src 'self'")
	relaxCSP(h)
	got := h.Get("Content-Security-Policy")
	if !strings.Contains(got, "script-src") || !strings.Contains(got, "'self'") {
		t.Fatalf("script-src not relaxed: %q", got)
	}
	// Existing connect-src 'self' must be preserved, not duplicated wrongly.
	if strings.Count(got, "connect-src") != 1 {
		t.Fatalf("connect-src mangled: %q", got)
	}
	// No CSP header => no-op, no panic.
	empty := http.Header{}
	relaxCSP(empty)
	if empty.Get("Content-Security-Policy") != "" {
		t.Fatal("relaxCSP invented a CSP header")
	}
}

func TestDeployTriggersSnapshot(t *testing.T) {
	var gotAuth, gotPath, gotBody string
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"created","key":"k","hash":"h"}`)
	}))
	defer sidecar.Close()

	h := newTestHandler(t, "http://unused", sidecar.URL, "secret-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/__ft/deploy", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var out map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("bad json: %v", err)
	}
	if out["status"] != "created" {
		t.Fatalf("status = %q", out["status"])
	}
	if gotAuth != "Bearer secret-token" {
		t.Fatalf("bearer not forwarded: %q", gotAuth)
	}
	if gotPath != snapshotRPCPath {
		t.Fatalf("wrong RPC path: %q", gotPath)
	}
	if gotBody != "{}" {
		t.Fatalf("wrong body: %q", gotBody)
	}
}

func TestDeployUnchangedPassthrough(t *testing.T) {
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"unchanged"}`)
	}))
	defer sidecar.Close()

	h := newTestHandler(t, "http://unused", sidecar.URL, "tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/__ft/deploy", nil))

	var out map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["status"] != "unchanged" {
		t.Fatalf("status = %q", out["status"])
	}
}

func TestDeployConnectErrorMapped(t *testing.T) {
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"code":"internal","message":"remote rejected push"}`)
	}))
	defer sidecar.Close()

	h := newTestHandler(t, "http://unused", sidecar.URL, "tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/__ft/deploy", nil))

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("want 502, got %d", rec.Code)
	}
	var out map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["error"] != "remote rejected push" {
		t.Fatalf("error not surfaced: %q", out["error"])
	}
}

func TestDeployMissingTokenIs503(t *testing.T) {
	h := newTestHandler(t, "http://unused", "http://unused", "")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/__ft/deploy", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("want 503, got %d", rec.Code)
	}
}

// A cancelled context must produce a clean return, not a crash. In production
// this is the difference between a legible "exit 0" and the silent "exit 2"
// that Go's PID-1 signal fallback produces when nothing handles SIGTERM.
func TestRunShutsDownCleanlyOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	addr := freeAddr(t)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, config{listenAddr: addr, rillUpstream: "http://unused", snapshotURL: "http://unused", snapshotToken: "tok"})
	}()

	waitListening(t, addr)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run returned %v, want nil (a clean drain)", err)
		}
	case <-time.After(shutdownTimeout + 5*time.Second):
		t.Fatal("run did not return after context cancellation")
	}
}

// A serve failure (here: an address already in use) must surface as an error
// so main can exit non-zero, rather than being swallowed by the drain path.
func TestRunReturnsListenError(t *testing.T) {
	addr := freeAddr(t)
	blocker, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = blocker.Close() }()

	if err := run(context.Background(), config{listenAddr: addr, rillUpstream: "http://unused", snapshotToken: "tok"}); err == nil {
		t.Fatal("run returned nil for an unusable listen address")
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func waitListening(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			_ = c.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("server never came up on %s", addr)
}

func TestDeployRejectsGET(t *testing.T) {
	h := newTestHandler(t, "http://unused", "http://unused", "tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/__ft/deploy", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("want 405, got %d", rec.Code)
	}
}

func deployWith(t *testing.T, sidecarBody string) map[string]string {
	t.Helper()
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, sidecarBody)
	}))
	defer sidecar.Close()
	h := newTestHandler(t, "http://unused", sidecar.URL, "tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/__ft/deploy", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var out map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("bad json: %v", err)
	}
	return out
}

// A conflict is passed on as a conflict, with the branch that kept the
// user's version, never as a plain success.
func TestDeployConflictPassesBranch(t *testing.T) {
	out := deployWith(t, `{"status":"conflict","key":"main@abc","hash":"h","conflictBranch":"conflict/main/0123456789ab"}`)
	if out["status"] != "conflict" || out["conflictBranch"] != "conflict/main/0123456789ab" {
		t.Fatalf("got %v", out)
	}
}

// An older service sends no branch; anything that is not a conflict
// branch name is dropped rather than shown.
func TestDeployConflictBranchValidated(t *testing.T) {
	for _, body := range []string{
		`{"status":"conflict"}`,
		`{"status":"conflict","conflictBranch":"main"}`,
		`{"status":"conflict","conflictBranch":"conflict/main/<b>x</b>"}`,
		`{"status":"conflict","conflictBranch":"conflict/../0123456789ab"}`,
		`{"status":"conflict","conflictBranch":"conflict/main/0123"}`,
		`{"status":"conflict","conflictBranch":"conflict/0123456789ab"}`,
	} {
		out := deployWith(t, body)
		if out["status"] != "conflict" {
			t.Fatalf("%s: status = %q", body, out["status"])
		}
		if b, ok := out["conflictBranch"]; ok {
			t.Fatalf("%s: conflictBranch = %q, want none", body, b)
		}
	}
}

func TestDeployRemoteChangedPassthrough(t *testing.T) {
	out := deployWith(t, `{"status":"remote_changed","key":"main@abc","hash":"h"}`)
	if out["status"] != "remote_changed" {
		t.Fatalf("status = %q", out["status"])
	}
	if _, ok := out["conflictBranch"]; ok {
		t.Fatal("conflictBranch on a non-conflict")
	}
}

func TestDeployRemoteChangedAfterConflictPassesBranch(t *testing.T) {
	out := deployWith(t, `{"status":"remote_changed","conflictBranch":"conflict/feature/x/0123456789ab"}`)
	if out["status"] != "remote_changed" || out["conflictBranch"] != "conflict/feature/x/0123456789ab" {
		t.Fatalf("got %v", out)
	}
}

// Only conflict and remote_changed carry a branch.
func TestDeployBranchOnlyWithConflictStatuses(t *testing.T) {
	for _, st := range []string{"created", "unchanged", "busy"} {
		out := deployWith(t, `{"status":"`+st+`","conflictBranch":"conflict/main/0123456789ab"}`)
		if _, ok := out["conflictBranch"]; ok || out["status"] != st {
			t.Fatalf("%s: got %v", st, out)
		}
	}
}

// A reply without a status is a success only in the old {"key","hash"}
// form; anything else must not read as Published.
func TestDeployMissingStatus(t *testing.T) {
	for body, want := range map[string]string{
		`{"key":"k","hash":"h"}`: "created",
		`{}`:                     "unknown",
		`not json`:               "unknown",
		`{"status":"weird"}`:     "weird",
	} {
		if out := deployWith(t, body); out["status"] != want {
			t.Errorf("%s: status = %q, want %q", body, out["status"], want)
		}
	}
}

// POST /__ft/deploy is gated by the auth proxy's session cookie, which a
// cross-site page can make the browser send: such a request must be refused
// before the publish service is called, and the same-origin call the
// injected script makes must still go through.
func TestDeployCSRF(t *testing.T) {
	cases := []struct {
		name    string
		host    string
		headers map[string]string
		want    int
	}{
		{"script fetch", "rill.example.test", map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "https://rill.example.test"}, http.StatusOK},
		{"origin only, same host", "rill.example.test", map[string]string{"Origin": "https://rill.example.test"}, http.StatusOK},
		{"no browser headers", "rill.example.test", nil, http.StatusOK},
		// Sec-Fetch-Site decides when present; Origin is compared only without it.
		{"same-origin, other Origin", "rill.example.test", map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "https://other.example"}, http.StatusOK},
		// none is also what a link opened from another application sends; the
		// Deploy button's fetch is same-origin, so nothing needs none here.
		{"no initiator", "rill.example.test", map[string]string{"Sec-Fetch-Site": "none"}, http.StatusForbidden},
		{"cross-site", "rill.example.test", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}, http.StatusForbidden},
		{"same-site sibling", "rill.example.test", map[string]string{"Sec-Fetch-Site": "same-site", "Origin": "https://console.example.test"}, http.StatusForbidden},
		{"origin only, other host", "rill.example.test", map[string]string{"Origin": "https://evil.example"}, http.StatusForbidden},
		{"origin null", "rill.example.test", map[string]string{"Origin": "null"}, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called = true
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"status":"created"}`)
			}))
			defer sidecar.Close()
			h := newTestHandler(t, "http://unused", sidecar.URL, "tok")
			req := httptest.NewRequest(http.MethodPost, "/__ft/deploy", strings.NewReader("{}"))
			req.Host = tc.host
			req.Header.Set("Content-Type", "application/json")
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("want %d, got %d body=%s", tc.want, rec.Code, rec.Body.String())
			}
			if tc.want == http.StatusForbidden {
				if called {
					t.Fatal("publish service was called for a refused request")
				}
				var out map[string]string
				if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out["error"] == "" {
					t.Fatalf("refusal is not the JSON error the script shows: %q", rec.Body.String())
				}
			}
		})
	}
}

// Every request proxied to Rill rides on the same session cookie as
// /__ft/deploy, and another workspace's pages are the same site, so the
// guard must refuse what another origin's page can make the browser send:
// any unsafe method, and any GET that is not a top-level navigation to a UI
// page. What Rill's own UI sends (same-origin) and what is not a browser
// (no Fetch Metadata, no Origin) must reach Rill.
func TestCrossSiteGuard(t *testing.T) {
	const host = "rill.example.test"
	sameOrigin := map[string]string{"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "cors", "Sec-Fetch-Dest": "empty", "Origin": "https://" + host}
	nav := func(site string) map[string]string {
		return map[string]string{"Sec-Fetch-Site": site, "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}
	}
	cases := []struct {
		name    string
		method  string
		path    string
		headers map[string]string
		want    int
	}{
		// Rill's own UI.
		{"UI Connect call", http.MethodPost, "/rill.runtime.v1.RuntimeService/PutFile", sameOrigin, http.StatusOK},
		{"UI REST PUT", http.MethodPut, "/v1/instances/default/files/-/a.yaml", sameOrigin, http.StatusOK},
		{"UI REST DELETE", http.MethodDelete, "/v1/instances/default/files/-/a.yaml", sameOrigin, http.StatusOK},
		{"UI SSE", http.MethodGet, "/v1/instances/default/sse", sameOrigin, http.StatusOK},
		{"UI AI stream", http.MethodGet, "/v1/instances/default/ai/complete/stream", sameOrigin, http.StatusOK},
		{"UI asset", http.MethodGet, "/_app/immutable/x.js", map[string]string{"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "no-cors", "Sec-Fetch-Dest": "script"}, http.StatusOK},
		{"UI page reload", http.MethodGet, "/files/dashboards/a.yaml", nav("same-origin"), http.StatusOK},
		{"typed URL", http.MethodGet, "/explore/sales", nav("none"), http.StatusOK},
		// A link opened from mail or chat also arrives as none.
		{"link from another app to the AI agent", http.MethodGet, "/v1/instances/default/ai/complete/stream", nav("none"), http.StatusForbidden},
		{"link from another app to Rill Cloud logout", http.MethodGet, "/auth/logout", nav("none"), http.StatusForbidden},
		{"navigation to Rill Cloud deploy", http.MethodGet, "/deploy/project/create", nav("same-site"), http.StatusForbidden},
		// Navigations from other origins to pages: links, the sign-in redirect.
		{"link from a sibling host", http.MethodGet, "/", nav("same-site"), http.StatusOK},
		{"back from sign-in", http.MethodGet, "/explore/sales", nav("same-site"), http.StatusOK},
		{"link from another site", http.MethodGet, "/", nav("cross-site"), http.StatusOK},
		// Not a browser.
		{"probe / curl", http.MethodPost, "/v1/instances/default/reconcile", nil, http.StatusOK},
		{"healthz", http.MethodGet, "/healthz", nil, http.StatusOK},
		// Unsafe methods from other origins.
		{"same-site POST", http.MethodPost, "/rill.runtime.v1.RuntimeService/PutFile", map[string]string{"Sec-Fetch-Site": "same-site", "Origin": "https://console.example.test"}, http.StatusForbidden},
		{"cross-site form POST", http.MethodPost, "/v1/instances/default/files/upload/-/x", map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document", "Origin": "https://evil.example"}, http.StatusForbidden},
		{"same-site DELETE", http.MethodDelete, "/v1/instances/default/ai/memories/1", map[string]string{"Sec-Fetch-Site": "same-site"}, http.StatusForbidden},
		{"MCP POST", http.MethodPost, "/mcp", map[string]string{"Sec-Fetch-Site": "same-site"}, http.StatusForbidden},
		{"old browser, foreign Origin", http.MethodPost, "/v1/x", map[string]string{"Origin": "https://console.example.test"}, http.StatusForbidden},
		{"old browser, null Origin", http.MethodPut, "/v1/x", map[string]string{"Origin": "null"}, http.StatusForbidden},
		// Safe methods from other origins that are not page navigations.
		{"img to the AI agent", http.MethodGet, "/v1/instances/default/ai/complete/stream", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "no-cors", "Sec-Fetch-Dest": "image"}, http.StatusForbidden},
		{"cross-site EventSource", http.MethodGet, "/v1/instances/default/sse", map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "cors", "Sec-Fetch-Dest": "empty"}, http.StatusForbidden},
		{"WebSocket handshake", http.MethodGet, "/v1/instances/default/sse", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "websocket", "Sec-Fetch-Dest": "websocket", "Upgrade": "websocket", "Connection": "Upgrade"}, http.StatusForbidden},
		{"framed by a sibling", http.MethodGet, "/", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"}, http.StatusForbidden},
		{"preflight", http.MethodOptions, "/v1/x", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "cors"}, http.StatusForbidden},
		{"script include", http.MethodGet, "/__ft/deploy-shim.js", map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "no-cors", "Sec-Fetch-Dest": "script"}, http.StatusForbidden},
		{"unknown Sec-Fetch-Site", http.MethodGet, "/", map[string]string{"Sec-Fetch-Site": "bogus", "Sec-Fetch-Mode": "cors"}, http.StatusForbidden},
		// Navigations from other origins to routes that are not pages.
		{"navigation to the AI agent", http.MethodGet, "/v1/instances/default/ai/complete/stream", nav("same-site"), http.StatusForbidden},
		{"navigation to Rill Cloud logout", http.MethodGet, "/auth/logout", nav("cross-site"), http.StatusForbidden},
		{"navigation to Rill Cloud login", http.MethodGet, "/auth", nav("same-site"), http.StatusForbidden},
		{"navigation to a Connect route", http.MethodGet, "/rill.local.v1.LocalService/GetMetadata", nav("same-site"), http.StatusForbidden},
		{"navigation to MCP", http.MethodGet, "/mcp/sse", nav("same-site"), http.StatusForbidden},
		{"navigation, dot segments", http.MethodGet, "/x/../v1/instances/default/ai/complete/stream", nav("same-site"), http.StatusForbidden},
		{"navigation, double slash", http.MethodGet, "//v1/instances/default/ai/complete/stream", nav("same-site"), http.StatusForbidden},
		{"navigation, bare prefix", http.MethodGet, "/v1", nav("same-site"), http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reached := false
			rill := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				reached = true
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{}`)
			}))
			defer rill.Close()
			h := newTestHandler(t, rill.URL, "http://unused", "tok")
			req := httptest.NewRequest(tc.method, "http://"+host+tc.path, nil)
			req.Host = host
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("want %d, got %d body=%s", tc.want, rec.Code, rec.Body.String())
			}
			if tc.want == http.StatusForbidden && reached {
				t.Fatal("a refused request reached Rill")
			}
		})
	}
}

func TestIsAPIPath(t *testing.T) {
	for p, want := range map[string]bool{
		"/":                                    false,
		"/files/a.yaml":                        false,
		"/explore/sales":                       false,
		"/v1":                                  true,
		"/v1/":                                 true,
		"/v1/instances/default":                true,
		"/V1/instances":                        true,
		"/rill.runtime.v1.RuntimeService/Ping": true,
		"/mcp":                                 true,
		"/auth/callback":                       true,
		"/local/track":                         true,
		"/__ft/deploy":                         true,
		"/a/../v1/x":                           true,
		"//v1/x":                               true,
		"/./mcp":                               true,
	} {
		if got := isAPIPath(p); got != want {
			t.Errorf("isAPIPath(%q) = %v, want %v", p, got, want)
		}
	}
}

// DEPLOY=off is the guard-only mode for a Rill with no Deploy button (the
// --preview viewer): HTML passes through untouched, /__ft/* is not served
// and never reaches Rill or a publish service, and the cross-origin check
// still applies.
func TestDeployOff(t *testing.T) {
	const page = "<html><body>dashboards</body></html>"
	rillHits := 0
	rill := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rillHits++
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, page)
	}))
	defer rill.Close()
	sidecarHit := false
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sidecarHit = true
	}))
	defer sidecar.Close()
	h, err := newHandler(config{rillUpstream: rill.URL, snapshotURL: sidecar.URL, snapshotToken: "tok", deployOff: true})
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://dashboards.example.test"+path, nil)
		req.Host = "dashboards.example.test"
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	if rec := do(http.MethodGet, "/", map[string]string{"Sec-Fetch-Site": "same-origin"}); rec.Code != http.StatusOK || rec.Body.String() != page {
		t.Fatalf("page: want it unchanged, got %d %q", rec.Code, rec.Body.String())
	}
	for _, p := range []string{"/__ft/deploy", "/__ft/deploy-shim.js"} {
		before := rillHits
		if rec := do(http.MethodPost, p, map[string]string{"Sec-Fetch-Site": "same-origin"}); rec.Code != http.StatusNotFound {
			t.Fatalf("%s: want 404, got %d", p, rec.Code)
		}
		if rillHits != before {
			t.Fatalf("%s reached Rill", p)
		}
	}
	if sidecarHit {
		t.Fatal("the publish service was called with DEPLOY=off")
	}
	before := rillHits
	if rec := do(http.MethodGet, "/v1/instances/default/ai/complete/stream", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "no-cors", "Sec-Fetch-Dest": "image"}); rec.Code != http.StatusForbidden {
		t.Fatalf("guard: want 403, got %d", rec.Code)
	}
	if rillHits != before {
		t.Fatal("a refused request reached Rill")
	}
	if rec := do(http.MethodGet, "/healthz", nil); rec.Code != http.StatusOK {
		t.Fatalf("healthz: %d", rec.Code)
	}
}

func TestLoadConfigDeploy(t *testing.T) {
	for v, want := range map[string]bool{"": false, "on": false, "off": true} {
		t.Setenv("DEPLOY", v)
		cfg, err := loadConfig()
		if err != nil || cfg.deployOff != want {
			t.Errorf("DEPLOY=%q: deployOff=%v err=%v, want %v", v, cfg.deployOff, err, want)
		}
	}
	for _, v := range []string{"false", "OFF", "0", "yes"} {
		t.Setenv("DEPLOY", v)
		if _, err := loadConfig(); err == nil {
			t.Errorf("DEPLOY=%q: want an error", v)
		}
	}
}
