package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koshou9/treelane/internal/registry"
)

func newTestStore(t *testing.T) *registry.Store {
	t.Helper()
	return registry.Open(filepath.Join(t.TempDir(), "registry.json"))
}

func startBackendOnPort(t *testing.T, port int, h http.Handler) {
	t.Helper()
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatalf("listen backend on port %d: %v", port, err)
	}
	srv := &http.Server{Handler: h}
	go func() {
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
	})
}

func startProxyServer(t *testing.T, opts Options) (*Server, string, context.CancelFunc, <-chan error) {
	t.Helper()
	if opts.Addr == "" {
		opts.Addr = "127.0.0.1:0"
	}
	srv := New(opts)
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- srv.ListenAndServe(ctx, func(addr string) {
			ready <- addr
		})
	}()

	var addr string
	select {
	case addr = <-ready:
	case err := <-done:
		cancel()
		t.Fatalf("ListenAndServe exited before ready: %v", err)
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatalf("timed out waiting for proxy server ready")
	}

	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("ListenAndServe shutdown error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Errorf("timed out waiting for proxy server shutdown")
		}
	})
	return srv, addr, cancel, done
}

func doProxyRequest(t *testing.T, proxyAddr, host, path string, headers map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://"+proxyAddr+path, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if host != "" {
		req.Host = host
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	tr := &http.Transport{DisableKeepAlives: true}
	t.Cleanup(tr.CloseIdleConnections)
	client := &http.Client{Timeout: 3 * time.Second, Transport: tr}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("proxy request %s%s (Host=%q): %v", proxyAddr, path, host, err)
	}
	return resp
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return string(b)
}

func TestNormalizeHost(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"feat.app.localhost", "feat.app.localhost"},
		{"FEAT.APP.LOCALHOST:4080", "feat.app.localhost"},
		{"feat.app.localhost.", "feat.app.localhost"},
		{"Feat.App.Localhost.:4080", "feat.app.localhost"},
		{"  feat.app.localhost:80  ", "feat.app.localhost"},
		{"127.0.0.1:4080", "127.0.0.1"},
		{"127.0.0.1", "127.0.0.1"},
		{"[::1]:4080", "::1"},
		{"[::1]", "::1"},
		{"::1", "::1"},
		{"LOCALHOST.:4080", "localhost"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := normalizeHost(tc.in); got != tc.want {
			t.Errorf("normalizeHost(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestMultiLaneRoutingNormalizationAndNoPathHijack(t *testing.T) {
	store := newTestStore(t)
	laneA, err := store.Allocate(registry.AllocateRequest{
		RepoRoot:     t.TempDir(),
		RepoName:     "shop",
		WorktreePath: t.TempDir(),
		Branch:       "feat/cart",
		Stack:        "node",
	})
	if err != nil {
		t.Fatalf("allocate laneA: %v", err)
	}
	laneB, err := store.Allocate(registry.AllocateRequest{
		RepoRoot:     t.TempDir(),
		RepoName:     "shop",
		WorktreePath: t.TempDir(),
		Branch:       "fix/checkout",
		Stack:        "go",
	})
	if err != nil {
		t.Fatalf("allocate laneB: %v", err)
	}

	startBackendOnPort(t, laneA.PortStart, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "lane=A path=%s query=%s host=%s", r.URL.Path, r.URL.RawQuery, r.Host)
	}))
	startBackendOnPort(t, laneB.PortStart, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "lane=B path=%s host=%s", r.URL.Path, r.Host)
	}))

	srv, proxyAddr, _, _ := startProxyServer(t, Options{Store: store})

	routes, err := srv.Routes()
	if err != nil {
		t.Fatalf("Routes(): %v", err)
	}
	if len(routes) != 2 {
		t.Fatalf("len(Routes()) = %d, want 2", len(routes))
	}
	if routes[0].Host != "feat-cart.shop.localhost" || routes[1].Host != "fix-checkout.shop.localhost" {
		t.Fatalf("Routes() not sorted by Host: %+v", routes)
	}

	// Route A with uppercase, trailing dot, port, query, and /_treelane/routes (must NOT hijack).
	resp := doProxyRequest(t, proxyAddr, "FEAT-CART.SHOP.LOCALHOST.:4080", "/_treelane/routes?x=1", nil)
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("laneA status = %d, want 200 (body=%q)", resp.StatusCode, body)
	}
	wantA := "lane=A path=/_treelane/routes query=x=1 host=FEAT-CART.SHOP.LOCALHOST.:4080"
	if body != wantA {
		t.Fatalf("laneA body = %q, want %q", body, wantA)
	}

	// Route B on / (must forward verbatim, not serve index).
	resp = doProxyRequest(t, proxyAddr, "fix-checkout.shop.localhost.", "/", nil)
	body = readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("laneB status = %d, want 200", resp.StatusCode)
	}
	wantB := "lane=B path=/ host=fix-checkout.shop.localhost."
	if body != wantB {
		t.Fatalf("laneB body = %q, want %q", body, wantB)
	}
}

func TestForwardedHeadersAndHostPreservation(t *testing.T) {
	store := newTestStore(t)
	lane, err := store.Allocate(registry.AllocateRequest{
		RepoRoot:     t.TempDir(),
		RepoName:     "web",
		WorktreePath: t.TempDir(),
		Branch:       "feat/headers",
	})
	if err != nil {
		t.Fatalf("allocate lane: %v", err)
	}

	type captured struct {
		Host   string `json:"host"`
		XFF    string `json:"xff"`
		XFH    string `json:"xfh"`
		XFP    string `json:"xfp"`
		Custom string `json:"custom"`
	}
	startBackendOnPort(t, lane.PortStart, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(captured{
			Host:   r.Host,
			XFF:    r.Header.Get("X-Forwarded-For"),
			XFH:    r.Header.Get("X-Forwarded-Host"),
			XFP:    r.Header.Get("X-Forwarded-Proto"),
			Custom: r.Header.Get("X-Test-Token"),
		})
	}))

	_, proxyAddr, _, _ := startProxyServer(t, Options{Store: store})

	// Inbound X-Forwarded-For preserved + client IP appended.
	reqHost := "feat-headers.web.localhost:4080"
	resp := doProxyRequest(t, proxyAddr, reqHost, "/api", map[string]string{
		"X-Forwarded-For": "203.0.113.9",
		"X-Test-Token":    "abc123",
	})
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var got captured
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Host != reqHost {
		t.Errorf("upstream Host = %q, want %q", got.Host, reqHost)
	}
	if !strings.HasPrefix(got.XFF, "203.0.113.9, ") || !strings.Contains(got.XFF, "127.0.0.1") {
		t.Errorf("X-Forwarded-For = %q, want prior 203.0.113.9 + 127.0.0.1", got.XFF)
	}
	if got.XFH != reqHost {
		t.Errorf("X-Forwarded-Host = %q, want %q", got.XFH, reqHost)
	}
	if got.XFP != "http" {
		t.Errorf("X-Forwarded-Proto = %q, want %q", got.XFP, "http")
	}
	if got.Custom != "abc123" {
		t.Errorf("X-Test-Token = %q, want %q", got.Custom, "abc123")
	}

	// Without inbound X-Forwarded-For, client IP is still set.
	resp = doProxyRequest(t, proxyAddr, "feat-headers.web.localhost", "/api", nil)
	body = readBody(t, resp)
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("unmarshal second: %v", err)
	}
	if got.XFF != "127.0.0.1" {
		t.Errorf("X-Forwarded-For without prior = %q, want %q", got.XFF, "127.0.0.1")
	}
}

func TestLiveReloadOnAllocateReleaseAndDelete(t *testing.T) {
	store := newTestStore(t)
	srv, proxyAddr, _, _ := startProxyServer(t, Options{Store: store})

	// Registry does not exist yet: empty non-nil routes, 404 on lane host.
	routes, err := srv.Routes()
	if err != nil {
		t.Fatalf("initial Routes(): %v", err)
	}
	if routes == nil || len(routes) != 0 {
		t.Fatalf("initial Routes() = %#v, want non-nil empty slice", routes)
	}

	wt := t.TempDir()
	lane, err := store.Allocate(registry.AllocateRequest{
		RepoRoot:     wt,
		RepoName:     "live",
		WorktreePath: wt,
		Branch:       "feat/hot",
	})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	startBackendOnPort(t, lane.PortStart, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hot-ok")
	}))

	// Immediately visible without restart or polling delay.
	resp := doProxyRequest(t, proxyAddr, "feat-hot.live.localhost", "/", nil)
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK || body != "hot-ok" {
		t.Fatalf("after Allocate: status=%d body=%q, want 200 hot-ok", resp.StatusCode, body)
	}

	// Release lane -> immediately 404.
	removed, err := store.Release(wt)
	if err != nil || !removed {
		t.Fatalf("Release: removed=%v err=%v", removed, err)
	}
	resp = doProxyRequest(t, proxyAddr, "feat-hot.live.localhost", "/", nil)
	_ = readBody(t, resp)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("after Release: status=%d, want 404", resp.StatusCode)
	}

	// Re-allocate then remove registry file completely -> routes clear immediately.
	if _, err := store.Allocate(registry.AllocateRequest{
		RepoRoot:     wt,
		RepoName:     "live",
		WorktreePath: wt,
		Branch:       "feat/hot",
	}); err != nil {
		t.Fatalf("re-Allocate: %v", err)
	}
	routes, err = srv.Routes()
	if err != nil || len(routes) != 1 {
		t.Fatalf("after re-Allocate Routes(): len=%d err=%v", len(routes), err)
	}
	if err := os.Remove(store.Path()); err != nil {
		t.Fatalf("remove registry: %v", err)
	}
	routes, err = srv.Routes()
	if err != nil || len(routes) != 0 {
		t.Fatalf("after file removal Routes(): len=%d err=%v, want 0", len(routes), err)
	}
}

func TestUnknownHost404(t *testing.T) {
	store := newTestStore(t)
	srv := New(Options{Store: store})

	// Empty registry -> hints treelane sync.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://missing.app.localhost/", nil)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("empty unknown host status = %d, want 404", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "missing.app.localhost") || !strings.Contains(rec.Body.String(), "treelane sync") {
		t.Fatalf("unexpected empty 404 body: %q", rec.Body.String())
	}

	// With active lane -> lists active lane host.
	wt := t.TempDir()
	if _, err := store.Allocate(registry.AllocateRequest{
		RepoRoot:     wt,
		RepoName:     "demo",
		WorktreePath: wt,
		Branch:       "feat/alpha",
	}); err != nil {
		t.Fatalf("Allocate: %v", err)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "http://nope.demo.localhost:4080/", nil)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown host status = %d, want 404", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "nope.demo.localhost") || !strings.Contains(body, "feat-alpha.demo.localhost") {
		t.Fatalf("404 body missing requested or active host: %q", body)
	}
}

func TestBadGateway502DeadUpstream(t *testing.T) {
	store := newTestStore(t)
	wt := t.TempDir()
	lane, err := store.Allocate(registry.AllocateRequest{
		RepoRoot:     wt,
		RepoName:     "api",
		WorktreePath: wt,
		Branch:       "feat/down",
	})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}

	var logBuf bytes.Buffer
	_, proxyAddr, _, _ := startProxyServer(t, Options{
		Store:     store,
		LogWriter: &logBuf,
	})

	resp := doProxyRequest(t, proxyAddr, "feat-down.api.localhost", "/health", nil)
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("dead upstream status = %d, want 502 (body=%q)", resp.StatusCode, body)
	}
	wantAddr := fmt.Sprintf("127.0.0.1:%d", lane.PortStart)
	for _, want := range []string{"feat-down.api.localhost", "feat/down", wantAddr} {
		if !strings.Contains(body, want) {
			t.Errorf("502 body %q missing %q", body, want)
		}
	}
	if !strings.Contains(logBuf.String(), "feat-down.api.localhost") || !strings.Contains(logBuf.String(), wantAddr) {
		t.Errorf("LogWriter output %q missing host/target details", logBuf.String())
	}
}

func TestSelfLoopGuard508(t *testing.T) {
	store := newTestStore(t)
	wt := t.TempDir()
	lane, err := store.Allocate(registry.AllocateRequest{
		RepoRoot:     wt,
		RepoName:     "loop",
		WorktreePath: wt,
		Branch:       "feat/self",
	})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}

	// Bind the proxy directly to the lane's own PortStart to trigger 508 Loop Detected.
	_, proxyAddr, _, _ := startProxyServer(t, Options{
		Store: store,
		Addr:  fmt.Sprintf("127.0.0.1:%d", lane.PortStart),
	})

	resp := doProxyRequest(t, proxyAddr, "feat-self.loop.localhost", "/", nil)
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusLoopDetected {
		t.Fatalf("self-loop status = %d, want 508 (body=%q)", resp.StatusCode, body)
	}
	if !strings.Contains(body, fmt.Sprintf("127.0.0.1:%d", lane.PortStart)) {
		t.Errorf("508 body %q should mention bound port", body)
	}
}

func TestBareLocalhostIndexAndRoutesAPI(t *testing.T) {
	store := newTestStore(t)
	_, proxyAddr, _, _ := startProxyServer(t, Options{Store: store})
	_, proxyPort, err := net.SplitHostPort(proxyAddr)
	if err != nil {
		t.Fatalf("split proxyAddr: %v", err)
	}

	// Empty state: /_treelane/routes returns [] (not null), / hints treelane sync.
	for _, host := range []string{"localhost:" + proxyPort, "127.0.0.1:" + proxyPort, "[::1]:" + proxyPort} {
		resp := doProxyRequest(t, proxyAddr, host, "/_treelane/routes", nil)
		body := strings.TrimSpace(readBody(t, resp))
		if resp.StatusCode != http.StatusOK || body != "[]" {
			t.Fatalf("empty /_treelane/routes on %q: status=%d body=%q, want 200 []", host, resp.StatusCode, body)
		}
	}

	resp := doProxyRequest(t, proxyAddr, "localhost:"+proxyPort, "/", nil)
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "treelane sync") {
		t.Fatalf("empty HTML / status=%d body=%q, want treelane sync hint", resp.StatusCode, body)
	}

	resp = doProxyRequest(t, proxyAddr, "localhost:"+proxyPort, "/", map[string]string{"Accept": "text/plain"})
	body = readBody(t, resp)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") || !strings.Contains(body, "treelane sync") {
		t.Fatalf("empty text / status=%d ct=%q body=%q", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}

	// Allocate a lane with HTML-sensitive characters in branch name to verify escaping.
	wt := t.TempDir()
	lane, err := store.Allocate(registry.AllocateRequest{
		RepoRoot:     wt,
		RepoName:     "portal",
		WorktreePath: wt,
		Branch:       "feat/<ui>",
		Stack:        "node",
	})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}

	// /_treelane/routes JSON response.
	resp = doProxyRequest(t, proxyAddr, "localhost:"+proxyPort, "/_treelane/routes", nil)
	body = readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/_treelane/routes status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	var gotRoutes []Route
	if err := json.Unmarshal([]byte(body), &gotRoutes); err != nil {
		t.Fatalf("unmarshal routes: %v (body=%q)", err, body)
	}
	if len(gotRoutes) != 1 {
		t.Fatalf("len(routes) = %d, want 1", len(gotRoutes))
	}
	rt := gotRoutes[0]
	if rt.Host != "feat-ui.portal.localhost" || rt.URL != "http://feat-ui.portal.localhost:4080" || rt.Port != lane.PortStart || rt.Target != fmt.Sprintf("http://127.0.0.1:%d", lane.PortStart) || rt.Branch != "feat/<ui>" || rt.RepoName != "portal" || rt.Stack != "node" {
		t.Fatalf("unexpected route JSON: %+v", rt)
	}

	// / with Accept: application/json returns JSON array.
	resp = doProxyRequest(t, proxyAddr, "127.0.0.1:"+proxyPort, "/", map[string]string{
		"Accept": "application/json",
	})
	body = readBody(t, resp)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("Accept JSON / status=%d ct=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	var jsonRootRoutes []Route
	if err := json.Unmarshal([]byte(body), &jsonRootRoutes); err != nil || len(jsonRootRoutes) != 1 {
		t.Fatalf("Accept JSON / unmarshal failed: err=%v len=%d", err, len(jsonRootRoutes))
	}

	// / HTML includes clickable URL with proxy port, target 127.0.0.1:<port>, and escapes HTML.
	resp = doProxyRequest(t, proxyAddr, "localhost:"+proxyPort, "/", map[string]string{
		"Accept": "text/html,application/xhtml+xml;q=0.9,*/*;q=0.8",
	})
	body = readBody(t, resp)
	wantURL := fmt.Sprintf("http://feat-ui.portal.localhost:%s", proxyPort)
	wantTarget := fmt.Sprintf("127.0.0.1:%d", lane.PortStart)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("HTML / status=%d ct=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if !strings.Contains(body, `href="`+wantURL+`"`) || !strings.Contains(body, wantTarget) {
		t.Errorf("HTML / missing clickable URL %q or target %q:\n%s", wantURL, wantTarget, body)
	}
	if strings.Contains(body, "feat/<ui>") || !strings.Contains(body, "feat/&lt;ui&gt;") {
		t.Errorf("HTML / failed to escape branch name:\n%s", body)
	}

	// / with port 80 omits :80 in clickable URL.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://localhost:80/", nil)
	New(Options{Store: store, Addr: "127.0.0.1:80"}).Handler().ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `href="http://feat-ui.portal.localhost"`) {
		t.Errorf("port 80 HTML should omit :80:\n%s", rec.Body.String())
	}

	// / with Accept: text/plain returns plain text directory.
	resp = doProxyRequest(t, proxyAddr, "[::1]:"+proxyPort, "/", map[string]string{
		"Accept": "text/plain;q=0.9, text/html;q=0.5",
	})
	body = readBody(t, resp)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("text/plain / status=%d ct=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if !strings.Contains(body, wantURL) || !strings.Contains(body, wantTarget) {
		t.Errorf("text/plain / missing URL or target: %q", body)
	}

	// Unknown bare localhost path returns 404.
	resp = doProxyRequest(t, proxyAddr, "localhost:"+proxyPort, "/does-not-exist", nil)
	_ = readBody(t, resp)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("bare localhost unknown path status = %d, want 404", resp.StatusCode)
	}
}

func TestStreamingSSEImmediateFlush(t *testing.T) {
	store := newTestStore(t)
	wt := t.TempDir()
	lane, err := store.Allocate(registry.AllocateRequest{
		RepoRoot:     wt,
		RepoName:     "stream",
		WorktreePath: wt,
		Branch:       "feat/sse",
	})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}

	allowSecond := make(chan struct{})
	startBackendOnPort(t, lane.PortStart, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no flusher", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)

		_, _ = io.WriteString(w, "data: event-1\n\n")
		flusher.Flush()

		select {
		case <-allowSecond:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "data: event-2\n\n")
		flusher.Flush()
	}))

	_, proxyAddr, _, _ := startProxyServer(t, Options{Store: store})

	req, err := http.NewRequest(http.MethodGet, "http://"+proxyAddr+"/events", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Host = "feat-sse.stream.localhost"
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("SSE request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d, want 200", resp.StatusCode)
	}

	br := bufio.NewReader(resp.Body)
	line1, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read first SSE event before backend closes: %v", err)
	}
	if line1 != "data: event-1\n" {
		t.Fatalf("first SSE line = %q, want %q", line1, "data: event-1\n")
	}
	if _, err := br.ReadString('\n'); err != nil {
		t.Fatalf("read blank separator: %v", err)
	}

	// Only release event-2 after client already received event-1 (proves FlushInterval: -1).
	close(allowSecond)

	line2, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read second SSE event: %v", err)
	}
	if line2 != "data: event-2\n" {
		t.Fatalf("second SSE line = %q, want %q", line2, "data: event-2\n")
	}
}

func TestWebSocketUpgradeBidirectionalPassthrough(t *testing.T) {
	store := newTestStore(t)
	wt := t.TempDir()
	lane, err := store.Allocate(registry.AllocateRequest{
		RepoRoot:     wt,
		RepoName:     "wsapp",
		WorktreePath: wt,
		Branch:       "feat/hmr",
	})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}

	backendDone := make(chan error, 1)
	startBackendOnPort(t, lane.PortStart, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			backendDone <- fmt.Errorf("missing Upgrade header: %q", r.Header.Get("Upgrade"))
			http.Error(w, "upgrade required", http.StatusUpgradeRequired)
			return
		}
		if r.Host != "feat-hmr.wsapp.localhost" {
			backendDone <- fmt.Errorf("unexpected Host on upgrade: %q", r.Host)
			http.Error(w, "bad host", http.StatusBadRequest)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			backendDone <- fmt.Errorf("backend ResponseWriter does not support Hijacker")
			return
		}
		conn, brw, err := hj.Hijack()
		if err != nil {
			backendDone <- err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

		_, _ = io.WriteString(brw, "HTTP/1.1 101 Switching Protocols\r\n"+
			"Upgrade: websocket\r\n"+
			"Connection: Upgrade\r\n"+
			"Sec-WebSocket-Accept: test-accept\r\n\r\n")
		if err := brw.Flush(); err != nil {
			backendDone <- err
			return
		}

		for {
			line, err := brw.ReadString('\n')
			if err != nil {
				backendDone <- nil
				return
			}
			msg := strings.TrimSpace(line)
			if msg == "bye" {
				_, _ = io.WriteString(brw, "ack:bye\n")
				_ = brw.Flush()
				backendDone <- nil
				return
			}
			_, _ = io.WriteString(brw, "echo:"+msg+"\n")
			if err := brw.Flush(); err != nil {
				backendDone <- err
				return
			}
		}
	}))

	_, proxyAddr, _, _ := startProxyServer(t, Options{Store: store})

	conn, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

	rawReq := "GET /ws/hmr HTTP/1.1\r\n" +
		"Host: feat-hmr.wsapp.localhost\r\n" +
		"Connection: Upgrade\r\n" +
		"Upgrade: websocket\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := io.WriteString(conn, rawReq); err != nil {
		t.Fatalf("write upgrade request: %v", err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read upgrade response: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade status = %d, want 101", resp.StatusCode)
	}
	if !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") {
		t.Fatalf("response Upgrade = %q, want websocket", resp.Header.Get("Upgrade"))
	}
	if resp.Header.Get("Sec-WebSocket-Accept") != "test-accept" {
		t.Fatalf("Sec-WebSocket-Accept = %q, want test-accept", resp.Header.Get("Sec-WebSocket-Accept"))
	}

	for _, msg := range []string{"hello", "hmr-update"} {
		if _, err := io.WriteString(conn, msg+"\n"); err != nil {
			t.Fatalf("write ws payload %q: %v", msg, err)
		}
		reply, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read ws reply for %q: %v", msg, err)
		}
		if reply != "echo:"+msg+"\n" {
			t.Fatalf("ws reply = %q, want %q", reply, "echo:"+msg+"\n")
		}
	}

	if _, err := io.WriteString(conn, "bye\n"); err != nil {
		t.Fatalf("write bye: %v", err)
	}
	reply, err := br.ReadString('\n')
	if err != nil || reply != "ack:bye\n" {
		t.Fatalf("bye reply = %q (err=%v), want ack:bye", reply, err)
	}

	select {
	case err := <-backendDone:
		if err != nil {
			t.Fatalf("backend error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for backend upgrade handler")
	}
}

func TestListenAndServeGracefulShutdownAndBindError(t *testing.T) {
	store := newTestStore(t)
	wt := t.TempDir()
	lane, err := store.Allocate(registry.AllocateRequest{
		RepoRoot:     wt,
		RepoName:     "grace",
		WorktreePath: wt,
		Branch:       "feat/drain",
	})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}

	inHandler := make(chan struct{})
	releaseHandler := make(chan struct{})
	startBackendOnPort(t, lane.PortStart, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(inHandler)
		<-releaseHandler
		_, _ = io.WriteString(w, "drained-ok")
	}))

	srv := New(Options{Store: store, Addr: "127.0.0.1:0"})
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- srv.ListenAndServe(ctx, func(addr string) {
			ready <- addr
		})
	}()

	proxyAddr := <-ready
	respCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodGet, "http://"+proxyAddr+"/slow", nil)
		req.Host = "feat-drain.grace.localhost"
		resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
		if err != nil {
			errCh <- err
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			errCh <- err
			return
		}
		respCh <- string(b)
	}()

	<-inHandler
	cancel()
	// Release the in-flight backend handler slightly after cancel to confirm graceful drain.
	time.Sleep(40 * time.Millisecond)
	close(releaseHandler)

	select {
	case err := <-errCh:
		t.Fatalf("in-flight request failed during graceful shutdown: %v", err)
	case body := <-respCh:
		if body != "drained-ok" {
			t.Fatalf("in-flight body = %q, want drained-ok", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for in-flight request")
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ListenAndServe returned error on clean cancel: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for ListenAndServe exit")
	}

	// Binding an already-occupied port returns an error and never invokes onReady.
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen occupied: %v", err)
	}
	defer occupied.Close()

	called := false
	err = New(Options{Store: store, Addr: occupied.Addr().String()}).ListenAndServe(context.Background(), func(string) {
		called = true
	})
	if err == nil {
		t.Fatalf("expected bind error on occupied port")
	}
	if called {
		t.Fatalf("onReady must not be called when bind fails")
	}
}

func TestConcurrentReloadAndRequestsRaceFree(t *testing.T) {
	store := newTestStore(t)
	var logBuf bytes.Buffer
	srv, proxyAddr, _, _ := startProxyServer(t, Options{
		Store:     store,
		LogWriter: &logBuf,
	})

	// Pick an ephemeral port outside the default 4100-5999 pool and close it immediately
	// so parallel test packages (e.g. cmd/treelane's TestProxyEndToEnd on port 4100)
	// cannot accidentally serve 200 OK on this intentionally dead upstream.
	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral dead port: %v", err)
	}
	deadPort := deadLn.Addr().(*net.TCPAddr).Port
	_ = deadLn.Close()

	wt := t.TempDir()
	reg := registry.Registry{
		Version: registry.SchemaVersion,
		Lanes: map[string]registry.Lane{
			wt: {
				RepoRoot:     wt,
				RepoName:     "race",
				WorktreePath: wt,
				Branch:       "feat/concurrent",
				Slug:         "feat-concurrent",
				PortStart:    deadPort,
				PortEnd:      deadPort,
				URL:          "http://feat-concurrent.race.localhost:4080",
			},
		},
	}
	raw, err := json.Marshal(reg)
	if err != nil {
		t.Fatalf("marshal registry: %v", err)
	}
	if err := os.WriteFile(store.Path(), raw, 0o600); err != nil {
		t.Fatalf("write registry: %v", err)
	}

	var wg sync.WaitGroup
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Timeout: 3 * time.Second, Transport: tr}
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if _, err := srv.Routes(); err != nil {
					t.Errorf("worker %d Routes: %v", id, err)
					return
				}
				req, err := http.NewRequest(http.MethodGet, "http://"+proxyAddr+"/ping", nil)
				if err != nil {
					t.Errorf("worker %d new request: %v", id, err)
					return
				}
				req.Host = "feat-concurrent.race.localhost"
				resp, err := client.Do(req)
				if err != nil {
					t.Errorf("worker %d request: %v", id, err)
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusBadGateway && resp.StatusCode != http.StatusNotFound {
					t.Errorf("worker %d unexpected status %d", id, resp.StatusCode)
					return
				}
			}
		}(i)
	}

	// Mutate registry concurrently while readers hit the proxy.
	wg.Add(1)
	go func() {
		defer wg.Done()
		extraWT := t.TempDir()
		for j := 0; j < 5; j++ {
			if _, err := store.Allocate(registry.AllocateRequest{
				RepoRoot:     extraWT,
				RepoName:     "race",
				WorktreePath: extraWT,
				Branch:       fmt.Sprintf("feat/churn-%d", j),
			}); err != nil {
				t.Errorf("churn Allocate: %v", err)
				return
			}
			if _, err := store.Release(extraWT); err != nil {
				t.Errorf("churn Release: %v", err)
				return
			}
		}
	}()

	wg.Wait()
}

func TestRouteURLDefaultsAndOptions(t *testing.T) {
	srv := New(Options{})
	if srv.addr != DefaultAddr {
		t.Fatalf("default addr = %q, want %q", srv.addr, DefaultAddr)
	}
	if srv.store == nil {
		t.Fatalf("default store must not be nil")
	}
	if srv.store.Path() == "" {
		t.Fatalf("store.Path() must not be empty")
	}
	if _, err := url.Parse("http://" + DefaultAddr); err != nil {
		t.Fatalf("DefaultAddr invalid: %v", err)
	}
}
