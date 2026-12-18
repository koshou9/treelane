// Package proxy implements a zero-dependency local .localhost HTTP reverse
// proxy backed by the treelane registry with on-demand stat-based live reload.
package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/koshou9/treelane/internal/registry"
)

// DefaultAddr is the default TCP listen address for the treelane reverse proxy.
const DefaultAddr = "127.0.0.1:4080"

// Route describes an active .localhost host-to-port routing entry.
type Route struct {
	Host         string `json:"host"`
	URL          string `json:"url"`
	Target       string `json:"target"`
	Port         int    `json:"port"`
	Branch       string `json:"branch"`
	RepoName     string `json:"repo_name"`
	WorktreePath string `json:"worktree_path"`
	Stack        string `json:"stack"`
}

// Options configures a treelane reverse proxy Server.
type Options struct {
	Store     *registry.Store
	Addr      string
	LogWriter io.Writer
}

type routeEntry struct {
	route Route
	proxy *httputil.ReverseProxy
}

type routeSnapshot struct {
	byHost map[string]routeEntry
	routes []Route
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (sw *syncWriter) Write(p []byte) (int, error) {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	return sw.w.Write(p)
}

type fileState struct {
	info os.FileInfo
	hash [sha256.Size]byte
}

// Server routes incoming .localhost HTTP requests to registered treelane lanes.
type Server struct {
	store      *registry.Store
	addr       string
	logWriter  io.Writer
	errorLog   *log.Logger
	transport  *http.Transport
	listenPort atomic.Int32

	reloadMu    sync.Mutex
	mu          sync.RWMutex
	cachedState fileState
	snap        routeSnapshot
}

// New constructs a Server with defaults applied for omitted Options fields.
func New(opts Options) *Server {
	store := opts.Store
	if store == nil {
		store = registry.Open("")
	}
	addr := strings.TrimSpace(opts.Addr)
	if addr == "" {
		addr = DefaultAddr
	}

	var lw io.Writer
	errorLog := log.New(io.Discard, "", 0)
	if opts.LogWriter != nil {
		sw := &syncWriter{w: opts.LogWriter}
		lw = sw
		errorLog = log.New(sw, "treelane proxy: ", 0)
	}

	var transport *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = dt.Clone()
	} else {
		transport = &http.Transport{}
	}
	// Always dial loopback directly; never route loopback upstreams through HTTP_PROXY.
	transport.Proxy = nil
	transport.MaxIdleConns = 128
	transport.MaxIdleConnsPerHost = 32
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil || host != "127.0.0.1" {
			return dialer.DialContext(ctx, network, addr)
		}
		conn, err := dialer.DialContext(ctx, network, addr)
		if err == nil {
			return conn, nil
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, err
		}
		v6Conn, v6Err := dialer.DialContext(ctx, "tcp", net.JoinHostPort("::1", port))
		if v6Err == nil {
			return v6Conn, nil
		}
		return nil, err
	}

	s := &Server{
		store:     store,
		addr:      addr,
		logWriter: lw,
		errorLog:  errorLog,
		transport: transport,
	}
	if _, portStr, err := net.SplitHostPort(addr); err == nil {
		if p, err := strconv.Atoi(portStr); err == nil && p > 0 {
			s.listenPort.Store(int32(p))
		}
	}
	return s
}

// Handler returns the HTTP handler for the reverse proxy.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(s.serveHTTP)
}

// Routes returns the active lane routes sorted deterministically by Host.
// When no lanes are registered, it returns a non-nil empty slice.
func (s *Server) Routes() ([]Route, error) {
	snap, err := s.snapshot()
	if err != nil {
		return nil, err
	}
	out := make([]Route, len(snap.routes))
	copy(out, snap.routes)
	return out, nil
}

// ListenAndServe binds the configured TCP address, notifies onReady with the
// resolved address, serves HTTP requests, and gracefully shuts down on ctx cancel.
func (s *Server) ListenAndServe(ctx context.Context, onReady func(addr string)) error {
	if ctx == nil {
		ctx = context.Background()
	}

	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return err
	}
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
		s.listenPort.Store(int32(tcpAddr.Port))
	}

	httpSrv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          s.errorLog,
		// No WriteTimeout so SSE streams and WebSocket connections stay open.
	}

	serveErr := make(chan error, 1)
	go func() {
		err := httpSrv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErr <- err
	}()

	if onReady != nil {
		onReady(ln.Addr().String())
	}

	select {
	case err := <-serveErr:
		s.transport.CloseIdleConnections()
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdownErr := httpSrv.Shutdown(shutdownCtx)
		if shutdownErr != nil {
			_ = httpSrv.Close()
		}
		err := <-serveErr
		s.transport.CloseIdleConnections()
		if shutdownErr != nil {
			return shutdownErr
		}
		return err
	}
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	snap, err := s.snapshot()
	if err != nil {
		s.logf("registry load error: %v\n", err)
		http.Error(w, fmt.Sprintf("500 Internal Server Error: failed to read treelane registry: %v", err), http.StatusInternalServerError)
		return
	}

	reqHost := r.Host
	if reqHost == "" && r.URL != nil {
		reqHost = r.URL.Host
	}
	host := normalizeHost(reqHost)

	// Match lane hosts first so no path on a registered lane is ever hijacked.
	if entry, ok := snap.byHost[host]; ok {
		if lp := int(s.listenPort.Load()); lp > 0 && entry.route.Port == lp {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusLoopDetected)
			_, _ = fmt.Fprintf(w,
				"508 Loop Detected: lane %s (branch %q) targets 127.0.0.1:%d, which is this treelane proxy listener.\n",
				entry.route.Host, entry.route.Branch, entry.route.Port,
			)
			return
		}
		entry.proxy.ServeHTTP(w, r)
		return
	}

	if isBareLocalhost(host) {
		s.serveLocalhost(w, r, reqHost, snap.routes)
		return
	}

	s.serveUnknownHost(w, host, reqHost, snap.routes)
}

func (s *Server) serveLocalhost(w http.ResponseWriter, r *http.Request, reqHost string, routes []Route) {
	switch r.URL.Path {
	case "/_treelane/routes":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "405 Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSONRoutes(w, routes)
	case "/":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "405 Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		switch preferredIndexFormat(r.Header.Get("Accept")) {
		case "json":
			writeJSONRoutes(w, routes)
		case "text":
			s.writeTextIndex(w, reqHost, routes)
		default:
			s.writeHTMLIndex(w, reqHost, routes)
		}
	default:
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprintf(w, "404 Not Found: %s\nUse / for the lane directory or /_treelane/routes for JSON.\n", r.URL.Path)
	}
}

func (s *Server) serveUnknownHost(w http.ResponseWriter, normalizedHost, rawHost string, routes []Route) {
	shown := normalizedHost
	if shown == "" {
		shown = rawHost
	}
	if shown == "" {
		shown = "<empty>"
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	_, _ = fmt.Fprintf(w, "404 Not Found: unknown treelane host %q.\n", shown)
	if len(routes) == 0 {
		_, _ = io.WriteString(w, "No active lanes registered. Run \"treelane sync\" inside a git worktree to register one.\n")
		return
	}
	_, _ = io.WriteString(w, "\nActive lane hosts:\n")
	for _, rt := range routes {
		_, _ = fmt.Fprintf(w, "  - %s -> 127.0.0.1:%d (%s)\n", rt.Host, rt.Port, rt.Branch)
	}
}

func (s *Server) snapshot() (routeSnapshot, error) {
	path := s.store.Path()
	state, err := statRegistry(path)
	if err != nil {
		return routeSnapshot{}, err
	}

	s.mu.RLock()
	if sameFileState(s.cachedState, state) {
		snap := s.snap
		s.mu.RUnlock()
		return snap, nil
	}
	s.mu.RUnlock()

	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()

	cur, err := statRegistry(path)
	if err != nil {
		return routeSnapshot{}, err
	}

	s.mu.RLock()
	if sameFileState(s.cachedState, cur) {
		snap := s.snap
		s.mu.RUnlock()
		return snap, nil
	}
	s.mu.RUnlock()

	if cur.info == nil {
		s.mu.Lock()
		s.cachedState = fileState{}
		s.snap = routeSnapshot{}
		s.mu.Unlock()
		return routeSnapshot{}, nil
	}

	snap, err := s.loadSnapshot()
	if err != nil {
		return routeSnapshot{}, err
	}
	s.mu.Lock()
	s.cachedState = cur
	s.snap = snap
	s.mu.Unlock()
	return snap, nil
}

func (s *Server) loadSnapshot() (routeSnapshot, error) {
	lanes, err := s.store.ReadSnapshot()
	if err != nil {
		return routeSnapshot{}, fmt.Errorf("proxy: read lanes: %w", err)
	}

	byHost := make(map[string]routeEntry, len(lanes))
	routes := make([]Route, 0, len(lanes))

	for _, lane := range lanes {
		if lane.PortStart <= 0 {
			continue
		}
		u, err := url.Parse(lane.URL)
		if err != nil {
			continue
		}
		host := normalizeHost(u.Hostname())
		if host == "" {
			continue
		}
		if isBareLocalhost(host) {
			s.logf("warning: skipping lane with bare localhost host %s (branch %q, port %d, worktree %s)\n", host, lane.Branch, lane.PortStart, lane.WorktreePath)
			continue
		}
		if _, dup := byHost[host]; dup {
			s.logf("warning: skipping lane with duplicate host %s (branch %q, port %d, worktree %s)\n", host, lane.Branch, lane.PortStart, lane.WorktreePath)
			continue
		}

		targetStr := fmt.Sprintf("http://127.0.0.1:%d", lane.PortStart)
		targetURL, err := url.Parse(targetStr)
		if err != nil {
			continue
		}

		rt := Route{
			Host:         host,
			URL:          lane.URL,
			Target:       targetStr,
			Port:         lane.PortStart,
			Branch:       lane.Branch,
			RepoName:     lane.RepoName,
			WorktreePath: lane.WorktreePath,
			Stack:        lane.Stack,
		}
		byHost[host] = routeEntry{
			route: rt,
			proxy: s.newReverseProxy(rt, targetURL),
		}
		routes = append(routes, rt)
	}

	sort.Slice(routes, func(i, j int) bool {
		if routes[i].Host != routes[j].Host {
			return routes[i].Host < routes[j].Host
		}
		return routes[i].Port < routes[j].Port
	})

	return routeSnapshot{
		byHost: byHost,
		routes: routes,
	}, nil
}

func (s *Server) newReverseProxy(route Route, targetURL *url.URL) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(targetURL)
			pr.Out.Header["X-Forwarded-For"] = pr.In.Header["X-Forwarded-For"]
			pr.SetXForwarded()
			pr.Out.Host = pr.In.Host
		},
		Transport:     s.transport,
		FlushInterval: -1,
		ErrorLog:      s.errorLog,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			targetAddr := fmt.Sprintf("127.0.0.1:%d", route.Port)
			s.logf("proxy error: host=%s branch=%s target=%s err=%v\n", route.Host, route.Branch, targetAddr, err)
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = fmt.Fprintf(w,
				"502 Bad Gateway: upstream for %s (branch %q) at %s is unreachable (%v).\nIs your dev server running on port %d?\n",
				route.Host, route.Branch, targetAddr, err, route.Port,
			)
		},
	}
}

func (s *Server) logf(format string, args ...any) {
	if s.logWriter == nil {
		return
	}
	_, _ = fmt.Fprintf(s.logWriter, format, args...)
}

func (s *Server) displayURL(routeHost, reqHost string) string {
	port := extractPort(reqHost)
	if port == "" {
		if lp := s.listenPort.Load(); lp > 0 {
			port = strconv.Itoa(int(lp))
		}
	}
	host := strings.TrimSuffix(strings.TrimPrefix(routeHost, "["), "]")
	if port == "" || port == "80" {
		if strings.Contains(host, ":") {
			return "http://[" + host + "]"
		}
		return "http://" + host
	}
	return "http://" + net.JoinHostPort(host, port)
}

func (s *Server) writeTextIndex(w http.ResponseWriter, reqHost string, routes []Route) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if len(routes) == 0 {
		_, _ = io.WriteString(w, "No active treelane lanes. Run \"treelane sync\" inside a git worktree to register a lane.\n")
		return
	}
	for _, rt := range routes {
		_, _ = fmt.Fprintf(w, "%s -> 127.0.0.1:%d (%s / %s)\n", s.displayURL(rt.Host, reqHost), rt.Port, rt.RepoName, rt.Branch)
	}
}

type indexRow struct {
	Route
	DisplayURL string
	TargetAddr string
}

type indexPageData struct {
	Routes []indexRow
}

var indexHTMLTmpl = template.Must(template.New("index").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>treelane proxy</title>
<style>
body{font-family:system-ui,-apple-system,sans-serif;max-width:56rem;margin:2rem auto;padding:0 1rem;color:#111;line-height:1.5}
h1{font-size:1.25rem;margin:0 0 1rem}
table{width:100%;border-collapse:collapse;font-size:.925rem}
th,td{text-align:left;padding:.5rem .75rem;border-bottom:1px solid #e5e7eb}
th{color:#555;font-weight:600}
code{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:.875em}
a{color:#0b57d0;text-decoration:none}
a:hover{text-decoration:underline}
p.meta{color:#555;font-size:.875rem;margin-top:1rem}
</style>
</head>
<body>
<h1>treelane proxy</h1>
{{- if .Routes}}
<table>
<thead><tr><th>URL</th><th>Target</th><th>Repo</th><th>Branch</th><th>Stack</th></tr></thead>
<tbody>
{{- range .Routes}}
<tr>
<td><a href="{{.DisplayURL}}">{{.DisplayURL}}</a></td>
<td><code>{{.TargetAddr}}</code></td>
<td>{{.RepoName}}</td>
<td><code>{{.Branch}}</code></td>
<td>{{.Stack}}</td>
</tr>
{{- end}}
</tbody>
</table>
{{- else}}
<p>No active lanes registered. Run <code>treelane sync</code> inside a git worktree to register a lane.</p>
{{- end}}
<p class="meta">JSON API: <a href="/_treelane/routes">/_treelane/routes</a></p>
</body>
</html>
`))

func (s *Server) writeHTMLIndex(w http.ResponseWriter, reqHost string, routes []Route) {
	rows := make([]indexRow, len(routes))
	for i, rt := range routes {
		rows[i] = indexRow{
			Route:      rt,
			DisplayURL: s.displayURL(rt.Host, reqHost),
			TargetAddr: fmt.Sprintf("127.0.0.1:%d", rt.Port),
		}
	}
	var buf bytes.Buffer
	if err := indexHTMLTmpl.Execute(&buf, indexPageData{Routes: rows}); err != nil {
		http.Error(w, "failed to render lane directory", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func writeJSONRoutes(w http.ResponseWriter, routes []Route) {
	if routes == nil {
		routes = []Route{}
	}
	payload, err := json.MarshalIndent(routes, "", "  ")
	if err != nil {
		http.Error(w, "failed to encode routes", http.StatusInternalServerError)
		return
	}
	payload = append(payload, '\n')
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}

func statRegistry(path string) (fileState, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fileState{}, nil
		}
		return fileState{}, fmt.Errorf("proxy: stat registry %s: %w", path, err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return fileState{}, fmt.Errorf("proxy: stat registry %s: %w", path, err)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fileState{}, fmt.Errorf("proxy: hash registry %s: %w", path, err)
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return fileState{info: info, hash: sum}, nil
}

func sameFileState(prev, cur fileState) bool {
	if prev.info == nil && cur.info == nil {
		return true
	}
	if prev.info == nil || cur.info == nil {
		return false
	}
	return os.SameFile(prev.info, cur.info) &&
		prev.info.Size() == cur.info.Size() &&
		prev.info.ModTime().Equal(cur.info.ModTime()) &&
		prev.hash == cur.hash
}

func normalizeHost(raw string) string {
	h := strings.TrimSpace(raw)
	if h == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	} else if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	h = strings.ToLower(h)
	h = strings.TrimSuffix(h, ".")
	return h
}

func extractPort(raw string) string {
	h := strings.TrimSpace(raw)
	_, port, err := net.SplitHostPort(h)
	if err != nil || port == "" {
		return ""
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return ""
		}
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
		return ""
	}
	return port
}

func isBareLocalhost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func preferredIndexFormat(accept string) string {
	var htmlQ, jsonQ, textQ float64
	for _, part := range strings.Split(accept, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		fields := strings.Split(part, ";")
		mediaType := strings.ToLower(strings.TrimSpace(fields[0]))
		q := 1.0
		valid := true
		for _, param := range fields[1:] {
			k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
			if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
				parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
				if err != nil || parsed < 0 || parsed > 1 {
					valid = false
					break
				}
				q = parsed
			}
		}
		if !valid || q == 0 {
			continue
		}
		switch mediaType {
		case "text/html":
			if q > htmlQ {
				htmlQ = q
			}
		case "application/json":
			if q > jsonQ {
				jsonQ = q
			}
		case "text/plain":
			if q > textQ {
				textQ = q
			}
		}
	}
	if jsonQ > htmlQ && jsonQ >= textQ {
		return "json"
	}
	if textQ > htmlQ && textQ > jsonQ {
		return "text"
	}
	return "html"
}
