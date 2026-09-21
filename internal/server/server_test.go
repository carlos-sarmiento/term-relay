package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"
	"term-relay/internal/sessiond"
)

var testClientCertificateDER = []byte("term-relay test client certificate")
var testClientCertificateHeader = base64.StdEncoding.EncodeToString(testClientCertificateDER)

func testConfig() Config {
	fingerprint := sha256.Sum256(testClientCertificateDER)
	return Config{PublicOrigin: "https://terminal.example.test", TrustedProxyIPs: []string{"192.0.2.2"}, AllowedUsers: []string{"owner@example.test"}, AllowedClientCertificateSHA256: []string{hex.EncodeToString(fingerprint[:])}, SessionSocket: "/nonexistent"}
}

func TestDebugOriginsExactAndDevelopmentOnly(t *testing.T) {
	for _, dev := range []bool{false, true} {
		cfg := testConfig()
		cfg.DevNoAuth = dev
		cfg.DevOrigins = []string{"http://localhost:18321", "http://term-relay-debug.localhost"}
		s := testServer(t, cfg)
		for _, origin := range []string{cfg.PublicOrigin, cfg.DevOrigins[0], cfg.DevOrigins[1], "http://evil.test", "https://localhost:18321", "http://localhost:18322", "http://localhost:18321/", "null", ""} {
			r := httptest.NewRequest("GET", "/ws", nil)
			r.Host = "terminal.example.test"
			r.RemoteAddr = "192.0.2.2:1234"
			r.Header.Set("X-Forwarded-User", "owner@example.test")
			r.Header.Set("X-Forwarded-Tls-Client-Cert", testClientCertificateHeader)
			r.Header.Set("Origin", origin)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			want := http.StatusForbidden
			if origin == cfg.PublicOrigin || dev && (origin == cfg.DevOrigins[0] || origin == cfg.DevOrigins[1]) {
				want = http.StatusServiceUnavailable // Passed origin check; no daemon.
			}
			if w.Code != want {
				t.Fatalf("dev=%v origin=%q: got %d want %d", dev, origin, w.Code, want)
			}
		}
	}
	for _, origin := range []string{"*", "http://*.localhost", "http://localhost/path", "http://user@localhost", "http://localhost?", "http://localhost#fragment", "ftp://localhost"} {
		cfg := testConfig()
		cfg.DevNoAuth = true
		cfg.DevOrigins = []string{origin}
		if _, err := New(cfg, fstest.MapFS{}, nil); err == nil {
			t.Fatalf("accepted invalid debug origin %q", origin)
		}
	}
}
func testServer(t *testing.T, cfg Config) *Server {
	t.Helper()
	s, err := New(cfg, fstest.MapFS{"index.html": {Data: []byte("terminal")}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestProxyBoundary(t *testing.T) {
	s := testServer(t, testConfig())
	for _, tc := range []struct {
		name, peer, host, user, method, path, origin string
		status                                       int
	}{
		{"authenticated", "192.0.2.2:1234", "terminal.example.test", "owner@example.test", "GET", "/", "", 200},
		{"loopback has no exemption", "127.0.0.1:1234", "terminal.example.test", "owner@example.test", "GET", "/", "", 403},
		{"unrelated container", "192.0.2.3:1234", "terminal.example.test", "owner@example.test", "GET", "/", "", 403},
		{"missing identity", "192.0.2.2:1234", "terminal.example.test", "", "GET", "/", "", 403},
		{"different user", "192.0.2.2:1234", "terminal.example.test", "other@example.test", "GET", "/", "", 403},
		{"wrong host", "192.0.2.2:1234", "attacker.example.test", "owner@example.test", "GET", "/", "", 403},
		{"no HTTP mutations", "192.0.2.2:1234", "terminal.example.test", "owner@example.test", "POST", "/api/update/apply", "", 405},
		{"no AI API", "192.0.2.2:1234", "terminal.example.test", "owner@example.test", "GET", "/api/ai/status", "", 404},
		{"cross origin websocket", "192.0.2.2:1234", "terminal.example.test", "owner@example.test", "GET", "/ws", "https://evil.example.test", 403},
		{"missing origin websocket", "192.0.2.2:1234", "terminal.example.test", "owner@example.test", "GET", "/ws", "", 403},
		{"null origin websocket", "192.0.2.2:1234", "terminal.example.test", "owner@example.test", "GET", "/ws", "null", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, nil)
			r.RemoteAddr = tc.peer
			r.Host = tc.host
			r.Header.Set("X-Forwarded-User", tc.user)
			r.Header.Set("X-Forwarded-Tls-Client-Cert", testClientCertificateHeader)
			r.Header.Set("X-Forwarded-For", "192.0.2.2")
			r.Header.Set("Origin", tc.origin)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("status=%d body=%s", w.Code, w.Body)
			}
			if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Security-Policy") == "" {
				t.Fatal("missing browser hardening")
			}
			if policy := w.Header().Get("Content-Security-Policy"); !strings.Contains(policy, "script-src 'self' 'wasm-unsafe-eval';") || strings.Contains(policy, "'unsafe-eval'") {
				t.Fatalf("image decoder needs WebAssembly without JavaScript eval: %s", policy)
			}
			if got := w.Header().Get("Permissions-Policy"); !strings.Contains(got, "clipboard-read=(self)") || !strings.Contains(got, "clipboard-write=(self)") {
				t.Fatalf("clipboard permissions policy = %q", got)
			}
		})
	}
}

func TestClientCertificateBoundary(t *testing.T) {
	s := testServer(t, testConfig())
	for _, tc := range []struct {
		name   string
		values []string
		status int
	}{
		{"exact leaf", []string{testClientCertificateHeader}, 200},
		{"exact leaf with chain", []string{testClientCertificateHeader + "," + base64.StdEncoding.EncodeToString([]byte("issuer"))}, 200},
		{"missing", nil, 403},
		{"different leaf", []string{base64.StdEncoding.EncodeToString([]byte("different certificate"))}, 403},
		{"malformed", []string{"not base64"}, 403},
		{"duplicate headers", []string{testClientCertificateHeader, testClientCertificateHeader}, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/", nil)
			r.RemoteAddr = "192.0.2.2:1234"
			r.Host = "terminal.example.test"
			r.Header.Set("X-Forwarded-User", "owner@example.test")
			r.Header["X-Forwarded-Tls-Client-Cert"] = tc.values
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("status=%d body=%s", w.Code, w.Body)
			}
		})
	}
}

func TestInvalidConfigurationFailsClosed(t *testing.T) {
	for _, mutate := range []func(*Config){func(c *Config) { c.TrustedProxyIPs = nil }, func(c *Config) { c.AllowedUsers = nil }, func(c *Config) { c.AllowedClientCertificateSHA256 = nil }, func(c *Config) { c.AllowedClientCertificateSHA256 = []string{"invalid"} }, func(c *Config) { c.PublicOrigin = "http://terminal.example.test" }, func(c *Config) { c.PublicOrigin = "https://terminal.example.test/path" }, func(c *Config) { c.TrustedProxyIPs = []string{"192.0.2.0/24"} }, func(c *Config) { c.ProxyTokenFile = "secret" }} {
		c := testConfig()
		mutate(&c)
		if _, err := New(c, fstest.MapFS{}, nil); err == nil {
			t.Fatal("accepted unsafe/incomplete configuration")
		}
	}
}

func TestRejectSpoofedIdentityAndMissingProxyToken(t *testing.T) {
	cfg := testConfig()
	s := testServer(t, cfg)
	r := httptest.NewRequest("GET", "/", nil)
	r.Host = "terminal.example.test"
	r.RemoteAddr = "192.0.2.2:123"
	r.Header.Add("X-Forwarded-User", "owner@example.test")
	r.Header.Add("X-Forwarded-User", "attacker@example.test")
	r.Header.Set("X-Forwarded-Tls-Client-Cert", testClientCertificateHeader)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal("accepted duplicate identity")
	}
	cfg.ProxyTokenFile = "configured"
	s, err := New(cfg, fstest.MapFS{}, []byte(strings.Repeat("a", 32)))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("X-Forwarded-User", "owner@example.test")
	w = httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal("accepted missing proxy token")
	}
}

func TestBrowserVocabulary(t *testing.T) {
	for _, name := range []string{"cos-message", "read-file", "spawn-lane", "session-state-subscribe", "tunnel-create", "close-pane"} {
		if browserMessage(&sessiond.Message{Type: name}) {
			t.Fatalf("accepted %s", name)
		}
	}
	if browserMessage(&sessiond.Message{Type: "resize", Cols: 100000, Rows: 24}) {
		t.Fatal("unbounded dimensions")
	}
}

func integrationDaemon(t *testing.T) (context.Context, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	sock := filepath.Join(t.TempDir(), "run", "sessiond.sock")
	daemon, err := sessiond.NewServer(sock)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.ListenAndServe(ctx) }()
	t.Cleanup(func() { cancel(); <-done; daemon.ClosePanes() })
	for deadline := time.Now().Add(3 * time.Second); ; {
		c, err := net.Dial("unix", sock)
		if err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	return ctx, sock
}

func TestDebugOriginWebSocketUpgrades(t *testing.T) {
	ctx, sock := integrationDaemon(t)
	cfg := testConfig()
	cfg.DevNoAuth = true
	cfg.SessionSocket = sock
	cfg.PublicOrigin = "http://localhost:18321"
	cfg.DevOrigins = []string{"http://127.0.0.1:18321", "http://term-relay-debug.localhost:18321", "http://term-relay-debug.localhost"}
	s := testServer(t, cfg)
	httpSrv := httptest.NewServer(s)
	defer httpSrv.Close()
	for _, tc := range []struct {
		origin string
		status int
	}{
		{cfg.PublicOrigin, 101},
		{cfg.DevOrigins[0], 101},
		{cfg.DevOrigins[1], 101},
		{cfg.DevOrigins[2], 101},
		{"https://localhost:18321", 403},
		{"http://localhost:18322", 403},
		{"http://evil.test", 403},
	} {
		ws, res, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(httpSrv.URL, "http")+"/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": []string{tc.origin}}})
		if ws != nil {
			ws.CloseNow()
		}
		if res == nil || res.StatusCode != tc.status || (tc.status == 101 && err != nil) {
			t.Fatalf("origin=%q response=%v err=%v; want %d", tc.origin, res, err, tc.status)
		}
	}
}

// This crosses the real auth middleware, WebSocket relay, Unix protocol and PTY.
func TestTwoBrowsersShareShellAndReconnect(t *testing.T) {
	ctx, sock := integrationDaemon(t)
	cfg := testConfig()
	cfg.TrustedProxyIPs = []string{"127.0.0.1"}
	cfg.SessionSocket = sock
	s := testServer(t, cfg)
	httpSrv := httptest.NewServer(s)
	defer httpSrv.Close()
	dial := func() *websocket.Conn {
		t.Helper()
		headers := http.Header{"Origin": []string{cfg.PublicOrigin}, "X-Forwarded-User": []string{"owner@example.test"}, "X-Forwarded-Tls-Client-Cert": []string{testClientCertificateHeader}}
		ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(httpSrv.URL, "http")+"/ws", &websocket.DialOptions{HTTPHeader: headers, Host: s.origin.Host})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ws.CloseNow() })
		return ws
	}
	a, b := dial(), dial()
	send := func(ws *websocket.Conn, m sessiond.Message) {
		t.Helper()
		buf, _ := json.Marshal(m)
		if err := ws.Write(ctx, websocket.MessageText, buf); err != nil {
			t.Fatal(err)
		}
	}
	ctrl := func(ws *websocket.Conn, typ string) sessiond.Message {
		t.Helper()
		for {
			mt, buf, err := ws.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if mt == websocket.MessageText {
				var m sessiond.Message
				json.Unmarshal(buf, &m)
				if m.Type == typ {
					return m
				}
			}
		}
	}
	send(a, sessiond.Message{Type: "list-workspaces"})
	list := ctrl(a, "workspace-list")
	id := list.Workspaces[0].WorkspaceID
	for _, ws := range []*websocket.Conn{a, b} {
		send(ws, sessiond.Message{Type: "attach", WorkspaceID: id})
		ctrl(ws, "composition")
	}
	send(a, sessiond.Message{Type: "create-pane"})
	created := ctrl(a, "pane-added")
	ctrl(b, "pane-added")
	write := func(ws *websocket.Conn, text string) {
		t.Helper()
		data := make([]byte, 4+len(text))
		binary.LittleEndian.PutUint32(data, uint32(created.PaneID))
		copy(data[4:], text)
		if err := ws.Write(ctx, websocket.MessageBinary, data); err != nil {
			t.Fatal(err)
		}
	}
	contains := func(ws *websocket.Conn, want string) {
		t.Helper()
		var out strings.Builder
		for {
			mt, data, err := ws.Read(ctx)
			if err != nil {
				t.Fatalf("waiting for %q: %v", want, err)
			}
			if mt == websocket.MessageBinary && len(data) >= 4 {
				out.Write(data[4:])
				if strings.Contains(out.String(), want) {
					return
				}
			}
		}
	}
	write(a, "printf 'relay_%s\\n' alpha\r")
	contains(a, "relay_alpha")
	contains(b, "relay_alpha")
	a.CloseNow()
	a = dial()
	send(a, sessiond.Message{Type: "attach", WorkspaceID: id})
	ctrl(a, "composition")
	contains(a, "relay_alpha")
	write(b, "printf 'relay_%s\\n' beta\r")
	contains(a, "relay_beta")
	contains(b, "relay_beta")
	send(b, sessiond.Message{Type: "pane-focus", PaneID: created.PaneID, Cols: 100, Rows: 35})
	resized := ctrl(a, "pane-resized")
	if resized.Cols != 100 || resized.Rows != 35 {
		t.Fatal("size did not propagate")
	}
}

func TestBrowserUploadVocabulary(t *testing.T) {
	for _, kind := range []string{sessiond.TypeUploadBegin, sessiond.TypeUploadChunk, sessiond.TypeUploadFinish, sessiond.TypeUploadCancel} {
		if !browserMessage(&sessiond.Message{Type: kind}) {
			t.Fatalf("rejected upload message %s", kind)
		}
	}
	for _, m := range []sessiond.Message{
		{Type: sessiond.TypeUploadChunk, UploadData: make([]byte, (24<<10)+1)},
		{Type: sessiond.TypeUploadFinish, UploadPath: "/tmp/arbitrary"},
		{Type: sessiond.TypeUploadCancel, UploadID: strings.Repeat("a", 101)},
	} {
		if browserMessage(&m) {
			t.Fatalf("accepted invalid upload message %s", m.Type)
		}
	}
}
