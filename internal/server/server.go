// Package server serves Term Relay behind an authenticating reverse proxy.
package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"term-relay/internal/sessiond"

	"github.com/coder/websocket"
)

type Server struct {
	cfg        Config
	origin     *url.URL
	peers      map[netip.Addr]bool
	groups     map[string]bool
	proxyToken []byte
	// Per-process CSRF signing key. It is never logged or persisted, so a
	// restart invalidates outstanding tokens and the UI fetches new ones.
	csrfKey []byte
	now     func() time.Time
	files   http.Handler
	dial    func(context.Context) (net.Conn, error)
}

func New(cfg Config, assets fs.FS, proxyToken []byte) (*Server, error) {
	u, err := url.Parse(cfg.PublicOrigin)
	if err != nil || u == nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || u.ForceQuery {
		return nil, errors.New("public_origin must be an exact origin without credentials, path, query or fragment")
	}
	if cfg.DevNoAuth {
		for _, origin := range cfg.DevOrigins {
			v, err := url.Parse(origin)
			if err != nil || v == nil || v.Host == "" || v.User != nil || v.Path != "" || v.RawQuery != "" || v.Fragment != "" || v.Opaque != "" || v.ForceQuery || (v.Scheme != "http" && v.Scheme != "https") || strings.ContainsAny(origin, "*?[]\\ \t\r\n") {
				return nil, errors.New("invalid exact dev_origin entry: must be an origin without credentials, path, query or fragment")
			}
		}
	}
	// HTTP is accepted only for isolated local development with the same auth checks.
	ip, _ := netip.ParseAddr(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && (ip.IsLoopback() || cfg.DevNoAuth)) {
		return nil, errors.New("public_origin must use HTTPS")
	}
	if cfg.AuthMode == "" {
		cfg.AuthMode = authGateway
	}
	switch cfg.AuthMode {
	case authGateway:
		if cfg.UserHeader != "" || cfg.GroupsHeader != "" || cfg.GroupsSeparator != "" || cfg.NameHeader != "" {
			return nil, errors.New("user_header, groups_header, groups_separator and name_header apply only to auth_mode: headers")
		}
		if !cfg.DevNoAuth && (len(cfg.TrustedProxyIPs) == 0 || cfg.Issuer == "") || cfg.SessionSocket == "" {
			return nil, errors.New("trusted_proxy_ips, issuer and session_socket are required")
		}
	case authHeaders:
		if cfg.Issuer != "" {
			return nil, errors.New("issuer applies only to auth_mode: gateway")
		}
		if cfg.GroupsSeparator == "" {
			cfg.GroupsSeparator = defaultSeparator
		}
		if len(cfg.GroupsSeparator) != 1 || strings.TrimSpace(cfg.GroupsSeparator) == "" || !plainValue(cfg.GroupsSeparator) {
			return nil, errors.New("groups_separator must be one printable character")
		}
		for name, v := range map[string]string{"user_header": cfg.UserHeader, "groups_header": cfg.GroupsHeader, "name_header": cfg.NameHeader} {
			if (v != "" || name != "name_header") && !headerName.MatchString(v) {
				return nil, fmt.Errorf("%s must be an HTTP header name", name)
			}
		}
		if strings.EqualFold(cfg.UserHeader, cfg.GroupsHeader) {
			return nil, errors.New("user_header and groups_header must differ")
		}
		if !cfg.DevNoAuth && len(cfg.TrustedProxyIPs) == 0 || cfg.SessionSocket == "" {
			return nil, errors.New("trusted_proxy_ips and session_socket are required")
		}
	default:
		return nil, errors.New("auth_mode must be gateway or headers")
	}
	if cfg.Issuer != "" {
		v, err := url.Parse(cfg.Issuer)
		if err != nil || v.Scheme != "https" || v.Host == "" || v.User != nil || v.RawQuery != "" || v.Fragment != "" || strings.ContainsAny(cfg.Issuer, " \t\r\n,") {
			return nil, errors.New("issuer must be the exact HTTPS issuer URL")
		}
	}
	if cfg.ProxyTokenFile != "" && len(proxyToken) < 32 {
		return nil, errors.New("proxy token must contain at least 32 bytes")
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("generate CSRF key: %w", err)
	}
	s := &Server{cfg: cfg, origin: u, peers: map[netip.Addr]bool{}, groups: map[string]bool{}, proxyToken: proxyToken, csrfKey: key, now: time.Now, files: http.FileServer(http.FS(assets))}
	for i, v := range cfg.TrustedProxyIPs {
		addr, err := netip.ParseAddr(v)
		// A zone is a peer-host interface name. It can never match a socket peer
		// seen through a proxy, so refuse it at startup instead of configuring a
		// peer that is silently unreachable. Errors name only the index: a
		// malformed value is attacker-influenced text and must never be echoed.
		if err != nil || addr.Zone() != "" || addr.IsUnspecified() {
			return nil, fmt.Errorf("trusted_proxy_ips[%d] is not an exact zoneless IP address", i)
		}
		s.peers[addr.Unmap()] = true
	}
	for i, v := range cfg.AllowedGroups {
		if cfg.AuthMode == authHeaders {
			if !plainValue(v) || strings.TrimSpace(v) != v || strings.Contains(v, cfg.GroupsSeparator) {
				return nil, fmt.Errorf("invalid allowed_groups[%d]: must be a trimmed group name without the groups_separator", i)
			}
		} else if !groupName.MatchString(v) {
			return nil, fmt.Errorf("invalid allowed_groups[%d]: group names match %s", i, groupName)
		}
		s.groups[v] = true
	}
	if !cfg.DevNoAuth && len(s.groups) == 0 {
		log.Printf("web: allowed_groups is empty; every human will be denied")
	}
	s.dial = func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", cfg.SessionSocket)
	}
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), clipboard-read=(self), clipboard-write=(self)")
	// xterm positions cells with inline styles. The bundled image decoder needs
	// WebAssembly compilation, but JavaScript eval and remote scripts stay blocked.
	wsOrigin := *s.origin
	wsOrigin.Scheme = "wss"
	if s.origin.Scheme == "http" {
		wsOrigin.Scheme = "ws"
	}
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self' 'wasm-unsafe-eval'; style-src 'self' 'unsafe-inline'; font-src 'self'; img-src 'self'; connect-src 'self' "+wsOrigin.String()+"; worker-src 'self'; manifest-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'; object-src 'none'")
	id, ok := s.authorize(w, r)
	if !ok {
		return
	}
	// Only GET/HEAD HTTP routes exist; every mutation uses the checked WebSocket.
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", 405)
		return
	}
	switch r.URL.Path {
	case "/ws":
		if r.Method != http.MethodGet || len(r.Header.Values("Origin")) != 1 || !s.allowedOrigin(r.Header.Get("Origin")) || crossSiteFetch(r.Header) {
			writeError(w, http.StatusForbidden, "invalid_origin")
			return
		}
		// The token travels as a subprotocol, never in the URL, because proxy
		// access logs record request paths with query strings. Verify it before
		// upgrading, so no daemon connection exists and no input is read
		// without it.
		token, ok := csrfFromProtocols(r.Header)
		if r.URL.RawQuery != "" || !ok || !s.validCSRF(id, token) {
			log.Printf("web: refused websocket for %s: invalid CSRF token", s.principal(id))
			writeError(w, http.StatusForbidden, "invalid_csrf_token")
			return
		}
		s.handleWS(w, r, id)
	case "/api/session":
		if crossSiteFetch(r.Header) {
			writeError(w, http.StatusForbidden, "cross_site_request")
			return
		}
		s.serveSession(w, id)
	case "/api/health":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	default:
		if r.URL.Path != "/" && !strings.HasPrefix(r.URL.Path, "/assets/") && r.URL.Path != "/favicon.svg" && r.URL.Path != "/manifest.webmanifest" && r.URL.Path != "/sw.js" && r.URL.Path != "/icon-192.png" && r.URL.Path != "/icon-512.png" {
			http.NotFound(w, r)
			return
		}
		s.files.ServeHTTP(w, r)
	}
}

// authorize applies the proxy and identity boundary in order: trusted socket
// peer, optional proxy token, the verified human identity, then allowed group.
// The exact socket peer is the whole network trust boundary. A service reached
// only through a reverse proxy must never reject a request by Host: the proxy
// owns routing and Host is attacker-controllable browser data, not a secret,
// so an exact Host compare only breaks internal names, ports and casing.
// Identity and group-header failures are 401; a well-formed non-member is 403.
// Client certificates are the proxy's concern alone.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request) (human, bool) {
	if s.cfg.DevNoAuth {
		if r.Host == "" {
			writeError(w, http.StatusUnauthorized, "authentication_required")
			return human{}, false
		}
		return human{}, true
	}
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "authentication_required")
		return human{}, false
	}
	// A zone identifies a network interface on the peer's own kernel, so it is
	// meaningless across a proxy hop. Configured peers are zoneless (New rejects
	// zones at startup), so a zoned socket peer can never match one. Refuse it
	// before Unmap rather than relying on a map miss.
	if peer.Addr().Zone() != "" {
		writeError(w, http.StatusUnauthorized, "authentication_required")
		return human{}, false
	}
	if !s.peers[peer.Addr().Unmap()] {
		writeError(w, http.StatusUnauthorized, "authentication_required")
		return human{}, false
	}
	if len(s.proxyToken) > 0 {
		got := sha256.Sum256([]byte(r.Header.Get("X-Term-Relay-Proxy-Token")))
		want := sha256.Sum256(s.proxyToken)
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			writeError(w, http.StatusUnauthorized, "authentication_required")
			return human{}, false
		}
	}
	id, ok := s.verifiedHuman(r.Header)
	if !ok {
		writeError(w, http.StatusUnauthorized, "authentication_required")
		return human{}, false
	}
	groups, ok := s.groupsOf(r.Header)
	if !ok { // A proxy contract violation, not a missing group.
		log.Printf("web: refused %s: malformed groups header", id.principal())
		writeError(w, http.StatusUnauthorized, "authentication_required")
		return human{}, false
	}
	member := false
	for _, g := range groups {
		if s.groups[g] {
			member = true
			break
		}
	}
	if !member { // An empty allowed_groups admits nobody.
		log.Printf("web: refused %s: group_not_allowed", id.principal())
		writeError(w, http.StatusForbidden, "group_not_allowed")
		return human{}, false
	}
	return id, true
}

func (s *Server) principal(id human) string {
	if s.cfg.DevNoAuth {
		return "dev-no-auth"
	}
	return id.principal()
}

func (s *Server) allowedOrigin(origin string) bool {
	if origin == s.cfg.PublicOrigin {
		return true
	}
	if s.cfg.DevNoAuth {
		for _, allowed := range s.cfg.DevOrigins {
			if origin == allowed {
				return true
			}
		}
	}
	return false
}

// Every browser has one daemon connection. Disconnecting a browser closes only
// that subscription; the independent session daemon continues owning the PTYs.
func (s *Server) handleWS(w http.ResponseWriter, r *http.Request, id human) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	daemon, err := s.dial(ctx)
	if err != nil {
		http.Error(w, "session daemon unavailable", 503)
		return
	}
	defer daemon.Close()
	// ServeHTTP already checks the entire Origin exactly, including its scheme
	// and port. Do not reinterpret configured origins as wildcard patterns.
	// Echo only the version protocol; the CSRF token is never selected.
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{wsProtocol}, InsecureSkipVerify: true, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	defer ws.CloseNow()
	if ws.Subprotocol() != wsProtocol {
		_ = ws.Close(websocket.StatusPolicyViolation, "unsupported protocol")
		return
	}
	principal := s.principal(id)
	log.Printf("web: websocket opened for %s (name %q)", principal, id.name)
	defer log.Printf("web: websocket closed for %s", principal)
	ws.SetReadLimit(64 << 10)
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				pingCtx, pingCancel := context.WithTimeout(ctx, 10*time.Second)
				err := ws.Ping(pingCtx)
				pingCancel()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()
	// Cancellation must interrupt both a silent daemon read and a blocked write.
	stop := context.AfterFunc(ctx, func() { _ = daemon.Close(); _ = ws.CloseNow() })
	defer stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer cancel()
		for {
			kind, payload, err := sessiond.ReadFrame(daemon)
			if err != nil {
				return
			}
			mt := websocket.MessageText
			if kind == sessiond.FramePaneData {
				mt = websocket.MessageBinary
			} else if kind != sessiond.FrameControl {
				return
			}
			writeCtx, writeCancel := context.WithTimeout(ctx, 10*time.Second)
			err = ws.Write(writeCtx, mt, payload)
			writeCancel()
			if err != nil {
				return
			}
		}
	}()
	defer func() { cancel(); _ = daemon.Close(); <-done }()
	for {
		mt, data, err := ws.Read(ctx)
		if err != nil {
			return
		}
		_ = daemon.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if mt == websocket.MessageBinary {
			if len(data) < 5 {
				return
			}
			id, input := sessiond.DecodePaneData(data)
			if id == 0 {
				return
			}
			if sessiond.WritePaneData(daemon, id, input) != nil {
				return
			}
			continue
		}
		var msg sessiond.Message
		if json.Unmarshal(data, &msg) != nil || !browserMessage(&msg) {
			log.Printf("web: rejected browser message from %s", principal)
			_ = ws.Close(websocket.StatusPolicyViolation, "invalid terminal message")
			return
		}
		if err := sessiond.WriteControl(daemon, &msg); err != nil {
			log.Printf("web: sessiond write failed for %s: %v", msg.Type, err)
			return
		}
	}
}

func browserMessage(m *sessiond.Message) bool {
	switch m.Type {
	case sessiond.TypeUploadBegin, sessiond.TypeUploadChunk, sessiond.TypeUploadFinish, sessiond.TypeUploadCancel, sessiond.TypeListWorkspaces, sessiond.TypeCreateWorkspace, sessiond.TypeRenameWorkspace,
		sessiond.TypeCloseWorkspace, sessiond.TypeAttach, sessiond.TypeCreatePane, sessiond.TypeRenamePane, sessiond.TypeResize,
		sessiond.TypePaneFocus, sessiond.TypeSaveLayout, sessiond.TypeSetWorkspaceTheme,
		sessiond.TypeCloseIntent, sessiond.TypeCloseConfirm:
	default:
		return false
	}
	if len(m.UploadData) > 24<<10 || len(m.UploadID) > 100 || m.UploadPath != "" {
		return false
	}
	if len(m.Name) > 200 || len(m.Title) > 200 || len(m.Layout) > 16<<10 || len(m.WorkspaceID) > 64 || len(m.Theme) > 32 || len(m.Ticket) > 256 {
		return false
	}
	if m.Type == sessiond.TypeResize || m.Type == sessiond.TypePaneFocus {
		if m.Cols < 2 || m.Cols > 500 || m.Rows < 1 || m.Rows > 200 {
			return false
		}
	}
	// Browser-created panes always start the user's normal shell.
	m.Cmd = nil
	m.ClientKind = sessiond.ClientKindInteractive
	m.Breakpoint = "wide"
	return true
}

func HTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
}
