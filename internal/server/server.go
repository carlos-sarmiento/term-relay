// Package server serves Term Relay behind an authenticating Traefik proxy.
package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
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

	"github.com/coder/websocket"
	"term-relay/internal/sessiond"
)

type Config struct {
	Listen          string   `toml:"listen"`
	PublicOrigin    string   `toml:"public_origin"`
	DevOrigins      []string `toml:"dev_origins"`
	TrustedProxyIPs []string `toml:"trusted_proxy_ips"`
	AllowedUsers    []string `toml:"allowed_users"`
	// Exact SHA-256 fingerprints of client-certificate DER passed by the
	// trusted TLS proxy in X-Forwarded-Tls-Client-Cert.
	AllowedClientCertificateSHA256 []string `toml:"allowed_client_certificate_sha256"`
	// Optional defense in depth: Traefik overwrites X-Term-Relay-Proxy-Token.
	ProxyTokenFile string `toml:"proxy_token_file"`
	DevNoAuth      bool   `toml:"dev_no_auth"`
	SessionSocket  string `toml:"session_socket"`
}

type Server struct {
	cfg         Config
	origin      *url.URL
	peers       map[netip.Addr]bool
	users       map[string]bool
	clientCerts map[[sha256.Size]byte]bool
	proxyToken  []byte
	files       http.Handler
	dial        func(context.Context) (net.Conn, error)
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
				return nil, fmt.Errorf("invalid exact dev_origin %q", origin)
			}
		}
	}
	// HTTP is accepted only for isolated local development with the same auth checks.
	ip, _ := netip.ParseAddr(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && (ip.IsLoopback() || cfg.DevNoAuth)) {
		return nil, errors.New("public_origin must use HTTPS")
	}
	if !cfg.DevNoAuth && (len(cfg.TrustedProxyIPs) == 0 || len(cfg.AllowedUsers) == 0 || len(cfg.AllowedClientCertificateSHA256) == 0) || cfg.SessionSocket == "" {
		return nil, errors.New("trusted_proxy_ips, allowed_users, allowed_client_certificate_sha256 and session_socket are required")
	}
	if cfg.ProxyTokenFile != "" && len(proxyToken) < 32 {
		return nil, errors.New("proxy token must contain at least 32 bytes")
	}
	s := &Server{cfg: cfg, origin: u, peers: map[netip.Addr]bool{}, users: map[string]bool{}, clientCerts: map[[sha256.Size]byte]bool{}, proxyToken: proxyToken, files: http.FileServer(http.FS(assets))}
	for _, v := range cfg.TrustedProxyIPs {
		addr, err := netip.ParseAddr(v)
		if err != nil || addr.IsUnspecified() {
			return nil, fmt.Errorf("invalid exact trusted proxy IP %q", v)
		}
		s.peers[addr.Unmap()] = true
	}
	for _, v := range cfg.AllowedUsers {
		if v == "" || strings.TrimSpace(v) != v || strings.ContainsAny(v, "\r\n,") {
			return nil, errors.New("allowed_users must contain exact nonempty identities")
		}
		s.users[v] = true
	}
	for _, v := range cfg.AllowedClientCertificateSHA256 {
		decoded, err := hex.DecodeString(strings.ReplaceAll(v, ":", ""))
		if err != nil || len(decoded) != sha256.Size {
			return nil, fmt.Errorf("invalid client certificate SHA-256 fingerprint %q", v)
		}
		var fingerprint [sha256.Size]byte
		copy(fingerprint[:], decoded)
		s.clientCerts[fingerprint] = true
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
	if !s.cfg.DevNoAuth {
		peer, err := netip.ParseAddrPort(r.RemoteAddr)
		if err != nil || !s.peers[peer.Addr().Unmap()] {
			http.Error(w, "untrusted proxy", http.StatusForbidden)
			return
		}
		certificates := r.Header.Values("X-Forwarded-Tls-Client-Cert")
		if len(certificates) != 1 || !s.allowedClientCertificate(certificates[0]) {
			http.Error(w, "unauthorized client certificate", http.StatusForbidden)
			return
		}
	}
	if r.Host != s.origin.Host && !(s.cfg.DevNoAuth && r.Host != "") {
		http.Error(w, "invalid host", http.StatusForbidden)
		return
	}
	if !s.cfg.DevNoAuth {
		users := r.Header.Values("X-Forwarded-User")
		if len(users) != 1 || !s.users[users[0]] {
			http.Error(w, "unauthorized user", http.StatusForbidden)
			return
		}
	}
	if !s.cfg.DevNoAuth && len(s.proxyToken) > 0 {
		got := sha256.Sum256([]byte(r.Header.Get("X-Term-Relay-Proxy-Token")))
		want := sha256.Sum256(s.proxyToken)
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			http.Error(w, "invalid proxy credential", http.StatusForbidden)
			return
		}
	}
	// Only GET/HEAD HTTP routes exist; every mutation uses the checked WebSocket.
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", 405)
		return
	}
	switch r.URL.Path {
	case "/ws":
		if r.Method != http.MethodGet || len(r.Header.Values("Origin")) != 1 || !s.allowedOrigin(r.Header.Get("Origin")) {
			http.Error(w, "invalid websocket origin", http.StatusForbidden)
			return
		}
		s.handleWS(w, r)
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

func (s *Server) allowedClientCertificate(value string) bool {
	leaf, _, _ := strings.Cut(value, ",")
	der, err := base64.StdEncoding.Strict().DecodeString(leaf)
	if err != nil || len(der) == 0 {
		return false
	}
	return s.clientCerts[sha256.Sum256(der)]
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
func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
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
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	defer ws.CloseNow()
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
			log.Printf("web: rejected browser message")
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
