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
	"os"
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

const (
	testIssuer  = "https://id.example.test"
	testSubject = "acd0ebed-e512-46a1-81a7-5cfeb7624d59"
	testSession = "session-one"
)

var testHuman = human{subject: testSubject, session: testSession}

func testConfig() Config {
	fingerprint := sha256.Sum256(testClientCertificateDER)
	return Config{PublicOrigin: "https://terminal.example.test", TrustedProxyIPs: []string{"192.0.2.2"}, Issuer: testIssuer, AllowedGroups: []string{"admins"}, AllowedClientCertificateSHA256: []string{hex.EncodeToString(fingerprint[:])}, SessionSocket: "/nonexistent"}
}

// identityHeaders are what Traefik forwards for a signed-in human after the gateway and
// the passTLSClientCert middleware replace any client-sent copies.
func identityHeaders() http.Header {
	return http.Header{
		"X-Auth-Kind":                 {"human"},
		"X-Auth-Issuer":               {testIssuer},
		"X-Auth-Subject":              {testSubject},
		"X-Auth-Session":              {testSession},
		"X-Auth-Groups":               {"admins,allpowerful"},
		"X-Auth-Name":                 {"Carlos%20Sarmiento%20%E6%97%A5%E6%9C%AC"},
		"X-Auth-Email":                {"carlos@example.test"},
		"X-Forwarded-User":            {"human:" + testSubject},
		"X-Forwarded-Tls-Client-Cert": {testClientCertificateHeader},
	}
}

func proxiedRequest(method, target string) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	r.RemoteAddr = "192.0.2.2:1234"
	r.Host = "terminal.example.test"
	for k, v := range identityHeaders() {
		r.Header[k] = append([]string(nil), v...)
	}
	return r
}

func serve(s *Server, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func testServer(t *testing.T, cfg Config) *Server {
	t.Helper()
	s, err := New(cfg, fstest.MapFS{"index.html": {Data: []byte("terminal")}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestDebugOriginsExactAndDevelopmentOnly(t *testing.T) {
	for _, dev := range []bool{false, true} {
		cfg := testConfig()
		cfg.DevNoAuth = dev
		cfg.DevOrigins = []string{"http://localhost:18321", "http://term-relay-debug.localhost"}
		s := testServer(t, cfg)
		id := testHuman
		if dev {
			id = human{}
		}
		token, _ := s.issueCSRF(id)
		for _, origin := range []string{cfg.PublicOrigin, cfg.DevOrigins[0], cfg.DevOrigins[1], "http://evil.test", "https://localhost:18321", "http://localhost:18322", "http://localhost:18321/", "null", ""} {
			r := proxiedRequest("GET", "/ws")
			r.Header.Set("Origin", origin)
			r.Header.Set("Sec-WebSocket-Protocol", "term-relay.v1, csrf."+token)
			w := serve(s, r)
			want := http.StatusForbidden
			if origin == cfg.PublicOrigin || dev && (origin == cfg.DevOrigins[0] || origin == cfg.DevOrigins[1]) {
				want = http.StatusServiceUnavailable // Passed origin and token checks; no daemon.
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

func TestProxyBoundary(t *testing.T) {
	s := testServer(t, testConfig())
	for _, tc := range []struct {
		name, peer, host, groups, method, path, origin string
		status                                         int
	}{
		{"authenticated", "192.0.2.2:1234", "terminal.example.test", "admins", "GET", "/", "", 200},
		{"loopback has no exemption", "127.0.0.1:1234", "terminal.example.test", "admins", "GET", "/", "", 401},
		{"unrelated container", "192.0.2.3:1234", "terminal.example.test", "admins", "GET", "/", "", 401},
		{"non-member", "192.0.2.2:1234", "terminal.example.test", "family", "GET", "/", "", 403},
		{"wrong host", "192.0.2.2:1234", "attacker.example.test", "admins", "GET", "/", "", 401},
		{"no HTTP mutations", "192.0.2.2:1234", "terminal.example.test", "admins", "POST", "/api/update/apply", "", 405},
		{"no AI API", "192.0.2.2:1234", "terminal.example.test", "admins", "GET", "/api/ai/status", "", 404},
		{"cross origin websocket", "192.0.2.2:1234", "terminal.example.test", "admins", "GET", "/ws", "https://evil.example.test", 403},
		{"missing origin websocket", "192.0.2.2:1234", "terminal.example.test", "admins", "GET", "/ws", "", 403},
		{"null origin websocket", "192.0.2.2:1234", "terminal.example.test", "admins", "GET", "/ws", "null", 403},
		{"websocket without token", "192.0.2.2:1234", "terminal.example.test", "admins", "GET", "/ws", "https://terminal.example.test", 403},
		{"session token", "192.0.2.2:1234", "terminal.example.test", "admins", "GET", "/api/session", "", 200},
		{"health", "192.0.2.2:1234", "terminal.example.test", "admins", "GET", "/api/health", "", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := proxiedRequest(tc.method, tc.path)
			r.RemoteAddr = tc.peer
			r.Host = tc.host
			r.Header.Set("X-Auth-Groups", tc.groups)
			r.Header.Set("X-Forwarded-For", "192.0.2.2")
			r.Header.Set("Origin", tc.origin)
			w := serve(s, r)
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

func TestGatewayIdentity(t *testing.T) {
	s := testServer(t, testConfig())
	for _, tc := range []struct {
		name   string
		mutate func(http.Header)
		status int
	}{
		{"verified admin", func(h http.Header) {}, 200},
		{"forwarded user alone is not identity", func(h http.Header) {
			for _, k := range []string{"X-Auth-Kind", "X-Auth-Issuer", "X-Auth-Subject", "X-Auth-Session", "X-Auth-Groups"} {
				h.Del(k)
			}
		}, 401},
		{"missing kind", func(h http.Header) { h.Del("X-Auth-Kind") }, 401},
		{"agent kind", func(h http.Header) { h.Set("X-Auth-Kind", "agent") }, 401},
		{"service kind", func(h http.Header) { h.Set("X-Auth-Kind", "service") }, 401},
		{"duplicate kind", func(h http.Header) { h.Add("X-Auth-Kind", "human") }, 401},
		{"missing issuer", func(h http.Header) { h.Del("X-Auth-Issuer") }, 401},
		{"other issuer", func(h http.Header) { h.Set("X-Auth-Issuer", "https://id.evil.test") }, 401},
		{"issuer with trailing slash", func(h http.Header) { h.Set("X-Auth-Issuer", testIssuer+"/") }, 401},
		{"duplicate issuer", func(h http.Header) { h.Add("X-Auth-Issuer", testIssuer) }, 401},
		{"missing subject", func(h http.Header) { h.Del("X-Auth-Subject") }, 401},
		{"empty subject", func(h http.Header) { h.Set("X-Auth-Subject", "") }, 401},
		{"duplicate subject", func(h http.Header) { h.Add("X-Auth-Subject", "attacker") }, 401},
		{"missing session", func(h http.Header) { h.Del("X-Auth-Session") }, 401},
		{"empty session", func(h http.Header) { h.Set("X-Auth-Session", "") }, 401},
		{"duplicate session", func(h http.Header) { h.Add("X-Auth-Session", "other") }, 401},
		{"missing groups", func(h http.Header) { h.Del("X-Auth-Groups") }, 401},
		{"duplicate groups", func(h http.Header) { h.Add("X-Auth-Groups", "admins") }, 401},
		{"empty group entry", func(h http.Header) { h.Set("X-Auth-Groups", "admins,") }, 401},
		{"space in groups", func(h http.Header) { h.Set("X-Auth-Groups", "admins, allpowerful") }, 401},
		{"repeated group", func(h http.Header) { h.Set("X-Auth-Groups", "admins,admins") }, 401},
		{"invalid group character", func(h http.Header) { h.Set("X-Auth-Groups", "admins,a/b") }, 401},
		{"group too long", func(h http.Header) { h.Set("X-Auth-Groups", "admins,"+strings.Repeat("g", 65)) }, 401},
		{"too many groups", func(h http.Header) {
			groups := []string{"admins"}
			for i := 0; i < 32; i++ {
				groups = append(groups, "g"+strings.Repeat("x", i))
			}
			h.Set("X-Auth-Groups", strings.Join(groups, ","))
		}, 401},
		{"thirty-two groups", func(h http.Header) {
			groups := []string{"admins"}
			for i := 0; i < 31; i++ {
				groups = append(groups, "g"+strings.Repeat("x", i))
			}
			h.Set("X-Auth-Groups", strings.Join(groups, ","))
		}, 200},
		{"empty group list", func(h http.Header) { h.Set("X-Auth-Groups", "") }, 403},
		{"other groups", func(h http.Header) { h.Set("X-Auth-Groups", "allpowerful,family") }, 403},
		{"group match is case-sensitive", func(h http.Header) { h.Set("X-Auth-Groups", "Admins") }, 403},
		{"member in any position", func(h http.Header) { h.Set("X-Auth-Groups", "zeta,admins") }, 200},
		{"bad display name is ignored", func(h http.Header) { h.Set("X-Auth-Name", "%zz") }, 200},
		{"missing client certificate", func(h http.Header) { h.Del("X-Forwarded-Tls-Client-Cert") }, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := proxiedRequest("GET", "/")
			tc.mutate(r.Header)
			w := serve(s, r)
			if w.Code != tc.status {
				t.Fatalf("status=%d body=%s", w.Code, w.Body)
			}
		})
	}
}

func TestEmptyAllowedGroupsAdmitsNobody(t *testing.T) {
	for _, groups := range [][]string{nil, {}} {
		cfg := testConfig()
		cfg.AllowedGroups = groups
		s := testServer(t, cfg)
		if w := serve(s, proxiedRequest("GET", "/")); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "group_not_allowed") {
			t.Fatalf("groups=%v status=%d body=%s", groups, w.Code, w.Body)
		}
	}
}

func TestDisplayName(t *testing.T) {
	for _, tc := range []struct {
		values []string
		want   string
	}{
		{[]string{"Carlos%20Sarmiento%20%E6%97%A5%E6%9C%AC"}, "Carlos Sarmiento 日本"},
		{[]string{"Carlos+Sarmiento"}, "Carlos+Sarmiento"},
		{nil, ""},
		{[]string{"a", "b"}, ""},
		{[]string{"%zz"}, ""},
		{[]string{"%FF"}, ""},
		{[]string{"line%0Abreak"}, ""},
		{[]string{strings.Repeat("a", 257)}, ""},
	} {
		if got := displayName(http.Header{"X-Auth-Name": tc.values}); got != tc.want {
			t.Fatalf("displayName(%q) = %q, want %q", tc.values, got, tc.want)
		}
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
			r := proxiedRequest("GET", "/")
			r.Header["X-Forwarded-Tls-Client-Cert"] = tc.values
			if w := serve(s, r); w.Code != tc.status {
				t.Fatalf("status=%d body=%s", w.Code, w.Body)
			}
		})
	}
}

func TestInvalidConfigurationFailsClosed(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		"no trusted proxy":      func(c *Config) { c.TrustedProxyIPs = nil },
		"no issuer":             func(c *Config) { c.Issuer = "" },
		"HTTP issuer":           func(c *Config) { c.Issuer = "http://id.example.test" },
		"relative issuer":       func(c *Config) { c.Issuer = "id.example.test" },
		"invalid group":         func(c *Config) { c.AllowedGroups = []string{"admins", "bad group"} },
		"empty group":           func(c *Config) { c.AllowedGroups = []string{""} },
		"long group":            func(c *Config) { c.AllowedGroups = []string{strings.Repeat("a", 65)} },
		"no client certificate": func(c *Config) { c.AllowedClientCertificateSHA256 = nil },
		"invalid fingerprint":   func(c *Config) { c.AllowedClientCertificateSHA256 = []string{"invalid"} },
		"HTTP origin":           func(c *Config) { c.PublicOrigin = "http://terminal.example.test" },
		"origin path":           func(c *Config) { c.PublicOrigin = "https://terminal.example.test/path" },
		"proxy CIDR":            func(c *Config) { c.TrustedProxyIPs = []string{"192.0.2.0/24"} },
		"short proxy token":     func(c *Config) { c.ProxyTokenFile = "secret" },
	} {
		c := testConfig()
		mutate(&c)
		if _, err := New(c, fstest.MapFS{}, nil); err == nil {
			t.Fatalf("%s: accepted unsafe/incomplete configuration", name)
		}
	}
}

func TestRejectSpoofedIdentityAndMissingProxyToken(t *testing.T) {
	cfg := testConfig()
	s := testServer(t, cfg)
	r := proxiedRequest("GET", "/")
	r.Header.Add("X-Auth-Subject", "attacker")
	if w := serve(s, r); w.Code != 401 {
		t.Fatal("accepted duplicate identity")
	}
	cfg.ProxyTokenFile = "configured"
	s, err := New(cfg, fstest.MapFS{"index.html": {Data: []byte("terminal")}}, []byte(strings.Repeat("a", 32)))
	if err != nil {
		t.Fatal(err)
	}
	if w := serve(s, proxiedRequest("GET", "/")); w.Code != 401 {
		t.Fatal("accepted missing proxy token")
	}
	r = proxiedRequest("GET", "/")
	r.Header.Set("X-Term-Relay-Proxy-Token", strings.Repeat("a", 32))
	if w := serve(s, r); w.Code != 200 {
		t.Fatalf("rejected correct proxy token: %d", w.Code)
	}
}

func sessionToken(t *testing.T, s *Server, mutate func(*http.Request)) string {
	t.Helper()
	r := proxiedRequest("GET", "/api/session")
	if mutate != nil {
		mutate(r)
	}
	w := serve(s, r)
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("session status=%d headers=%v body=%s", w.Code, w.Header(), w.Body)
	}
	var body struct {
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expiresAt"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Token == "" {
		t.Fatalf("session body %s: %v", w.Body, err)
	}
	if lifetime := time.Until(time.Unix(body.ExpiresAt, 0)); lifetime < 59*time.Minute || lifetime > time.Hour {
		t.Fatalf("token lifetime %v", lifetime)
	}
	return body.Token
}

func TestSessionEndpointRequiresAuthorization(t *testing.T) {
	s := testServer(t, testConfig())
	for name, mutate := range map[string]func(*http.Request){
		"untrusted peer":     func(r *http.Request) { r.RemoteAddr = "192.0.2.3:1" },
		"no identity":        func(r *http.Request) { r.Header.Del("X-Auth-Subject") },
		"non-member":         func(r *http.Request) { r.Header.Set("X-Auth-Groups", "family") },
		"no certificate":     func(r *http.Request) { r.Header.Del("X-Forwarded-Tls-Client-Cert") },
		"cross-site fetch":   func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") },
		"same-site fetch":    func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") },
		"duplicate metadata": func(r *http.Request) { r.Header["Sec-Fetch-Site"] = []string{"same-origin", "cross-site"} },
	} {
		r := proxiedRequest("GET", "/api/session")
		mutate(r)
		w := serve(s, r)
		if w.Code != 401 && w.Code != 403 || strings.Contains(w.Body.String(), "token") {
			t.Fatalf("%s: status=%d body=%s", name, w.Code, w.Body)
		}
	}
	sessionToken(t, s, func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-origin") })
}

func TestWebSocketCSRFToken(t *testing.T) {
	cfg := testConfig()
	s := testServer(t, cfg)
	now := time.Now()
	s.now = func() time.Time { return now }
	token := sessionToken(t, s, nil)
	other := testServer(t, cfg)
	other.now = s.now
	otherKey, _ := other.issueCSRF(testHuman)
	sameHumanOtherSession, _ := s.issueCSRF(human{subject: testSubject, session: "session-two"})
	otherHuman, _ := s.issueCSRF(human{subject: "someone-else", session: testSession})
	raw, _ := base64.RawURLEncoding.DecodeString(token)
	tampered := append([]byte(nil), raw...)
	tampered[len(tampered)-1] ^= 1
	extended := append([]byte(nil), raw...)
	binary.BigEndian.PutUint64(extended, binary.BigEndian.Uint64(raw)+1)
	offer := func(token string) []string { return []string{"term-relay.v1, csrf." + token} }
	attempt := func(path string, protocols []string, mutate func(*http.Request)) int {
		r := proxiedRequest("GET", path)
		r.Header.Set("Origin", cfg.PublicOrigin)
		r.Header["Sec-Websocket-Protocol"] = protocols
		if mutate != nil {
			mutate(r)
		}
		return serve(s, r).Code
	}
	for _, tc := range []struct {
		name      string
		path      string
		protocols []string
		mutate    func(*http.Request)
		status    int
	}{
		{"valid token", "/ws", offer(token), nil, 503}, // Passed every check; no daemon.
		{"token first", "/ws", []string{"csrf." + token + ",term-relay.v1"}, nil, 503},
		{"separate header lines", "/ws", []string{"term-relay.v1", "csrf." + token}, nil, 503},
		{"same-origin fetch metadata", "/ws", offer(token), func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-origin") }, 503},
		{"no protocols", "/ws", nil, nil, 403},
		{"version only", "/ws", []string{"term-relay.v1"}, nil, 403},
		{"token without version", "/ws", []string{"csrf." + token}, nil, 403},
		{"duplicate version", "/ws", []string{"term-relay.v1, term-relay.v1, csrf." + token}, nil, 403},
		{"version case differs", "/ws", []string{"Term-Relay.V1, csrf." + token}, nil, 403},
		{"unknown extra protocol", "/ws", []string{"term-relay.v1, chat, csrf." + token}, nil, 403},
		{"empty token", "/ws", offer(""), nil, 403},
		{"duplicate token", "/ws", []string{"term-relay.v1, csrf." + token + ", csrf." + token}, nil, 403},
		{"two different tokens", "/ws", []string{"term-relay.v1, csrf." + token + ", csrf." + otherKey}, nil, 403},
		{"query-string-only token", "/ws?csrf=" + token, nil, nil, 403},
		{"query-string token with version", "/ws?csrf=" + token, []string{"term-relay.v1"}, nil, 403},
		{"any query is refused", "/ws?csrf=" + token, offer(token), nil, 403},
		{"garbage token", "/ws", offer("not-a-token"), nil, 403},
		{"padded token", "/ws", offer(base64.URLEncoding.EncodeToString(raw)), nil, 403},
		{"tampered MAC", "/ws", offer(base64.RawURLEncoding.EncodeToString(tampered)), nil, 403},
		{"extended expiry", "/ws", offer(base64.RawURLEncoding.EncodeToString(extended)), nil, 403},
		{"other process key", "/ws", offer(otherKey), nil, 403},
		{"other login session", "/ws", offer(sameHumanOtherSession), nil, 403},
		{"other human", "/ws", offer(otherHuman), nil, 403},
		{"token used from other session", "/ws", offer(token), func(r *http.Request) { r.Header.Set("X-Auth-Session", "session-two") }, 403},
		{"cross-site fetch metadata", "/ws", offer(token), func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }, 403},
		{"cross origin with valid token", "/ws", offer(token), func(r *http.Request) { r.Header.Set("Origin", "https://evil.example.test") }, 403},
	} {
		if got := attempt(tc.path, tc.protocols, tc.mutate); got != tc.status {
			t.Fatalf("%s: got %d want %d", tc.name, got, tc.status)
		}
	}
	now = now.Add(csrfTTL - time.Second)
	if got := attempt("/ws", offer(token), nil); got != 503 {
		t.Fatalf("token rejected before expiry: %d", got)
	}
	now = now.Add(time.Second)
	if got := attempt("/ws", offer(token), nil); got != 403 {
		t.Fatalf("accepted expired token: %d", got)
	}
}

func TestLoadConfig(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cfg, err := LoadConfig(write("config.yaml", `listen: 192.0.2.1:8321
public_origin: https://term-relay.example.test
trusted_proxy_ips: [192.0.2.2]
issuer: https://id.example.test
allowed_groups: [admins]
allowed_client_certificate_sha256:
  - "DB:BC:00"
`))
	if err != nil || cfg.Listen != "192.0.2.1:8321" || cfg.Issuer != "https://id.example.test" || len(cfg.AllowedGroups) != 1 || cfg.AllowedGroups[0] != "admins" || cfg.AllowedClientCertificateSHA256[0] != "DB:BC:00" {
		t.Fatalf("cfg=%+v err=%v", cfg, err)
	}
	for name, tc := range map[string]struct{ file, content, want string }{
		"TOML path":         {"config.toml", "listen: x\n", "TOML configuration is no longer supported"},
		"TOML upper path":   {"config.TOML", "listen: x\n", "TOML configuration is no longer supported"},
		"TOML content":      {"toml.yaml", "listen = \"192.0.2.1:8321\"\n", "invalid YAML"},
		"retired key":       {"retired.yaml", "allowed_users: [human:x]\n", "allowed_users"},
		"unknown key":       {"unknown.yaml", "issuers: https://id.example.test\n", "issuers"},
		"empty":             {"empty.yaml", "", "empty"},
		"several documents": {"multi.yaml", "listen: a\n---\nlisten: b\n", "single YAML document"},
	} {
		if _, err := LoadConfig(write(tc.file, tc.content)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err=%v, want %q", name, err, tc.want)
		}
	}
}

// The shipped examples must stay loadable and accepted by New.
func TestShippedConfigurations(t *testing.T) {
	for _, path := range []string{"../../deployment/term-relay.example.yaml", "../../docker/debug.yaml"} {
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.SessionSocket == "" {
			cfg.SessionSocket = "/nonexistent"
		}
		if strings.Contains(path, "debug") {
			cfg.DevNoAuth = true // The debug image passes --dev-no-auth.
		}
		if _, err := New(cfg, fstest.MapFS{}, nil); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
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
	res, err := http.Get(httpSrv.URL + "/api/session")
	if err != nil {
		t.Fatal(err)
	}
	var session struct{ Token string }
	err = json.NewDecoder(res.Body).Decode(&session)
	res.Body.Close()
	if err != nil || session.Token == "" {
		t.Fatalf("session token: %v", err)
	}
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
		ws, res, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(httpSrv.URL, "http")+"/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": []string{tc.origin}}, Subprotocols: []string{"term-relay.v1", "csrf." + session.Token}})
		if ws != nil && ws.Subprotocol() != "term-relay.v1" {
			t.Fatalf("origin=%q selected subprotocol %q", tc.origin, ws.Subprotocol())
		}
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
		headers := identityHeaders()
		headers.Set("Origin", cfg.PublicOrigin)
		token, _ := s.issueCSRF(testHuman)
		ws, res, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(httpSrv.URL, "http")+"/ws", &websocket.DialOptions{HTTPHeader: headers, Host: s.origin.Host, Subprotocols: []string{"term-relay.v1", "csrf." + token}})
		if err != nil {
			t.Fatal(err)
		}
		// The response selects only the version protocol and never echoes the token.
		if got := res.Header.Values("Sec-WebSocket-Protocol"); len(got) != 1 || got[0] != "term-relay.v1" || ws.Subprotocol() != "term-relay.v1" {
			t.Fatalf("selected subprotocol %q", got)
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
