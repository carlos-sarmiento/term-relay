package server

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"go.yaml.in/yaml/v3"
	"time"

	"term-relay/internal/sessiond"

	"github.com/coder/websocket"
)

const (
	testIssuer  = "https://id.example.test"
	testSubject = "acd0ebed-e512-46a1-81a7-5cfeb7624d59"
	testSession = "session-one"
)

var testHuman = human{subject: testSubject, session: testSession}

func testConfig() Config {
	return Config{PublicOrigin: "https://terminal.example.test", TrustedProxyIPs: []string{"192.0.2.2"}, Issuer: testIssuer, AllowedGroups: []string{"admins"}, SessionSocket: "/nonexistent"}
}

// identityHeaders are what Traefik forwards for a signed-in human after the gateway
// replaces any client-sent copies.
func identityHeaders() http.Header {
	return http.Header{
		"X-Auth-Kind":      {"human"},
		"X-Auth-Issuer":    {testIssuer},
		"X-Auth-Subject":   {testSubject},
		"X-Auth-Session":   {testSession},
		"X-Auth-Groups":    {"admins,allpowerful"},
		"X-Auth-Name":      {"Carlos%20Sarmiento%20%E6%97%A5%E6%9C%AC"},
		"X-Auth-Email":     {"carlos@example.test"},
		"X-Forwarded-User": {"human:" + testSubject},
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
		// Traefik already routed on Host; the peer is the boundary.
		{"alias host from the proxy", "192.0.2.2:1234", "term-relay.internal", "admins", "GET", "/", "", 200},
		{"host with a port from the proxy", "192.0.2.2:1234", "terminal.example.test:8443", "admins", "GET", "/", "", 200},
		{"host case from the proxy", "192.0.2.2:1234", "TERMINAL.example.test", "admins", "GET", "/", "", 200},
		{"container address host from the proxy", "192.0.2.2:1234", "192.0.2.7:8080", "admins", "GET", "/api/session", "", 200},
		{"mapped proxy peer", "[::ffff:192.0.2.2]:1234", "terminal.example.test", "admins", "GET", "/", "", 200},
		{"zoned mapped peer", "[::ffff:192.0.2.2%eth0]:1234", "terminal.example.test", "admins", "GET", "/", "", 401},
		{"public host from another peer", "203.0.113.7:1234", "terminal.example.test", "admins", "GET", "/", "", 401},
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
		{"client certificate header is ignored", func(h http.Header) {
			h.Set("X-Forwarded-Tls-Client-Cert", base64.StdEncoding.EncodeToString([]byte("any certificate")))
		}, 200},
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

func headersConfig() Config {
	cfg := testConfig()
	cfg.AuthMode, cfg.Issuer = "headers", ""
	cfg.UserHeader, cfg.GroupsHeader, cfg.NameHeader = "X-Forwarded-User", "X-Forwarded-Groups", "X-Forwarded-Preferred-Username"
	cfg.AllowedGroups = []string{"admins", "Terminal Users"}
	return cfg
}

func headersRequest() *http.Request {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "192.0.2.2:1234"
	r.Host = "terminal.example.test"
	r.Header.Set("X-Forwarded-User", "alice@example.test")
	r.Header.Set("X-Forwarded-Groups", "staff,admins")
	r.Header.Set("X-Forwarded-Preferred-Username", "alice")
	return r
}

func TestHeadersModeIdentity(t *testing.T) {
	s := testServer(t, headersConfig())
	for _, tc := range []struct {
		name   string
		mutate func(*http.Request)
		status int
	}{
		{"member", func(r *http.Request) {}, 200},
		{"untrusted peer", func(r *http.Request) { r.RemoteAddr = "192.0.2.9:1234" }, 401},
		{"missing user", func(r *http.Request) { r.Header.Del("X-Forwarded-User") }, 401},
		{"empty user", func(r *http.Request) { r.Header.Set("X-Forwarded-User", "") }, 401},
		{"duplicate user", func(r *http.Request) { r.Header.Add("X-Forwarded-User", "mallory") }, 401},
		{"control character in user", func(r *http.Request) { r.Header.Set("X-Forwarded-User", "ab") }, 401},
		{"overlong user", func(r *http.Request) { r.Header.Set("X-Forwarded-User", strings.Repeat("u", 257)) }, 401},
		{"gateway headers do not count", func(r *http.Request) {
			r.Header.Del("X-Forwarded-User")
			for k, v := range identityHeaders() {
				if k != "X-Forwarded-User" {
					r.Header[k] = v
				}
			}
		}, 401},
		{"missing groups admits nobody", func(r *http.Request) { r.Header.Del("X-Forwarded-Groups") }, 403},
		{"empty groups", func(r *http.Request) { r.Header.Set("X-Forwarded-Groups", "") }, 403},
		{"duplicate groups header", func(r *http.Request) { r.Header.Add("X-Forwarded-Groups", "admins") }, 401},
		{"spaces and empty entries are trimmed", func(r *http.Request) { r.Header.Set("X-Forwarded-Groups", " staff , ,admins ") }, 200},
		{"group with a space", func(r *http.Request) { r.Header.Set("X-Forwarded-Groups", "Terminal Users") }, 200},
		{"group match is case-sensitive", func(r *http.Request) { r.Header.Set("X-Forwarded-Groups", "Admins") }, 403},
		{"too many groups", func(r *http.Request) {
			groups := make([]string, 257)
			for i := range groups {
				groups[i] = fmt.Sprint("g", i)
			}
			r.Header.Set("X-Forwarded-Groups", strings.Join(groups, ","))
		}, 401},
		{"oversized groups header", func(r *http.Request) { r.Header.Set("X-Forwarded-Groups", "admins,"+strings.Repeat("g", 8192)) }, 401},
		{"missing display name is fine", func(r *http.Request) { r.Header.Del("X-Forwarded-Preferred-Username") }, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := headersRequest()
			tc.mutate(r)
			if w := serve(s, r); w.Code != tc.status {
				t.Fatalf("status=%d body=%s", w.Code, w.Body)
			}
		})
	}
}

func TestHeadersModeSeparatorAndCSRF(t *testing.T) {
	cfg := headersConfig()
	cfg.GroupsSeparator = "|"
	s := testServer(t, cfg)
	r := headersRequest()
	r.Header.Set("X-Forwarded-Groups", "staff|admins")
	if w := serve(s, r); w.Code != 200 {
		t.Fatalf("separator not honoured: %d", w.Code)
	}
	alice := human{subject: "alice@example.test"}
	token, _ := s.issueCSRF(alice)
	if !s.validCSRF(alice, token) {
		t.Fatal("headers-mode token rejected for its own user")
	}
	if s.validCSRF(human{subject: "bob@example.test"}, token) {
		t.Fatal("headers-mode token accepted for another user")
	}
	// A token is bound to the mode: a gateway server with the same key and
	// origin must not accept it.
	g := testServer(t, testConfig())
	g.csrfKey = s.csrfKey
	if g.validCSRF(alice, token) {
		t.Fatal("token crossed auth modes")
	}
}

func TestHeadersModeConfiguration(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		"unknown mode":           func(c *Config) { c.AuthMode = "oidc" },
		"issuer in headers mode": func(c *Config) { c.Issuer = testIssuer },
		"no user header":         func(c *Config) { c.UserHeader = "" },
		"no groups header":       func(c *Config) { c.GroupsHeader = "" },
		"bad header name":        func(c *Config) { c.UserHeader = "X User" },
		"same header twice":      func(c *Config) { c.GroupsHeader = "x-forwarded-user" },
		"long separator":         func(c *Config) { c.GroupsSeparator = ";;" },
		"space separator":        func(c *Config) { c.GroupsSeparator = " " },
		"untrimmed group":        func(c *Config) { c.AllowedGroups = []string{" admins"} },
		"group with separator":   func(c *Config) { c.AllowedGroups = []string{"a,b"} },
		"no trusted proxy":       func(c *Config) { c.TrustedProxyIPs = nil },
	} {
		c := headersConfig()
		mutate(&c)
		if _, err := New(c, fstest.MapFS{}, nil); err == nil {
			t.Fatalf("%s: accepted invalid configuration", name)
		}
	}
	gw := testConfig()
	gw.UserHeader = "X-Forwarded-User"
	if _, err := New(gw, fstest.MapFS{}, nil); err == nil {
		t.Fatal("gateway mode accepted a headers-mode setting")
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

func TestInvalidConfigurationFailsClosed(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		"no trusted proxy":  func(c *Config) { c.TrustedProxyIPs = nil },
		"no issuer":         func(c *Config) { c.Issuer = "" },
		"HTTP issuer":       func(c *Config) { c.Issuer = "http://id.example.test" },
		"relative issuer":   func(c *Config) { c.Issuer = "id.example.test" },
		"invalid group":     func(c *Config) { c.AllowedGroups = []string{"admins", "bad group"} },
		"empty group":       func(c *Config) { c.AllowedGroups = []string{""} },
		"long group":        func(c *Config) { c.AllowedGroups = []string{strings.Repeat("a", 65)} },
		"HTTP origin":       func(c *Config) { c.PublicOrigin = "http://terminal.example.test" },
		"origin path":       func(c *Config) { c.PublicOrigin = "https://terminal.example.test/path" },
		"proxy CIDR":        func(c *Config) { c.TrustedProxyIPs = []string{"192.0.2.0/24"} },
		"zoned proxy":       func(c *Config) { c.TrustedProxyIPs = []string{"fe80::1%eth0"} },
		"short proxy token": func(c *Config) { c.ProxyTokenFile = "secret" },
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
`))
	if err != nil || cfg.Listen != "192.0.2.1:8321" || cfg.Issuer != "https://id.example.test" || len(cfg.AllowedGroups) != 1 || cfg.AllowedGroups[0] != "admins" {
		t.Fatalf("cfg=%+v err=%v", cfg, err)
	}
	for name, tc := range map[string]struct{ file, content, want string }{
		"TOML path":         {"config.toml", "listen: x\n", "TOML configuration is no longer supported"},
		"TOML upper path":   {"config.TOML", "listen: x\n", "TOML configuration is no longer supported"},
		"TOML content":      {"toml.yaml", "listen = \"192.0.2.1:8321\"\n", "invalid YAML"},
		"retired key":       {"retired.yaml", "allowed_users: [human:x]\n", "allowed_users"},
		"retired pin":       {"pin.yaml", "allowed_client_certificate_sha256: [\"DB:BC\"]\n", "allowed_client_certificate_sha256"},
		"unknown key":       {"unknown.yaml", "issuers: https://id.example.test\n", "issuers"},
		"empty":             {"empty.yaml", "", "empty"},
		"several documents": {"multi.yaml", "listen: a\n---\nlisten: b\n", "single YAML document"},
	} {
		if _, err := LoadConfig(write(tc.file, tc.content)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err=%v, want %q", name, err, tc.want)
		}
	}
}

// The strict decoder alone decides what loads: every file it accepts loads
// to exactly what it decodes, whatever YAML features the file uses, and the
// diagnostics run only on a refusal.
func TestLoadConfigAcceptsWhatTheStrictDecoderAccepts(t *testing.T) {
	const head = "public_origin: https://term-relay.example.test\nissuer: https://id.example.test\n"
	for name, doc := range map[string]string{
		"merge key":     "<<: {listen: 127.0.0.1:8080}\n" + head,
		"null list":     head + "trusted_proxy_ips: ~\n",
		"null value":    head + "listen:\n",
		"number value":  head + "listen: 8080\n",
		"block scalar":  head + "session_socket: |-\n  /run/term-relay.sock\n",
		"tagged string": head + "listen: !!str 127.0.0.1:8080\n",
		"quoted entry":  head + "trusted_proxy_ips: [\"192.0.2.2\", '192.0.2.3']\n",
		"block list":    head + "allowed_groups:\n  - admins\n  - &o ops\ndev_origins: [*o]\n",
		"flow document": "{public_origin: https://term-relay.example.test, issuer: https://id.example.test}\n",
	} {
		var want Config
		strict := yaml.NewDecoder(strings.NewReader(doc))
		strict.KnownFields(true)
		wantErr := strict.Decode(&want)
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := LoadConfig(path)
		if (err == nil) != (wantErr == nil) {
			t.Errorf("%s: LoadConfig err=%v, strict decoder err=%v", name, err, wantErr)
			continue
		}
		if err == nil && !reflect.DeepEqual(got, want) {
			t.Errorf("%s: LoadConfig %+v != strict decoder %+v", name, got, want)
		}
	}
}

// YAML anchors and aliases keep working: a deployed file that anchors its
// proxy list and refers to it loads exactly like the expanded file.
func TestLoadConfigAliasesMatchTheirExpansion(t *testing.T) {
	dir := t.TempDir()
	load := func(name, content string) Config {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return cfg
	}
	const head = "public_origin: https://term-relay.example.test\nissuer: https://id.example.test\n"
	expanded := load("expanded.yaml", head+"trusted_proxy_ips: [192.0.2.2, 192.0.2.3]\nallowed_groups: [admins]\ndev_origins: [admins]\n")
	anchored := load("anchored.yaml", head+"trusted_proxy_ips: &proxies [192.0.2.2, 192.0.2.3]\nallowed_groups: &groups [admins]\ndev_origins: *groups\n")
	if !reflect.DeepEqual(expanded, anchored) {
		t.Fatalf("anchored %+v != expanded %+v", anchored, expanded)
	}
	entries := load("entries.yaml", head+"allowed_groups: [&g admins]\ntrusted_proxy_ips: [&p 192.0.2.2, 192.0.2.3]\ndev_origins: [*g]\nlisten: *p\n")
	if !reflect.DeepEqual(entries.TrustedProxyIPs, expanded.TrustedProxyIPs) || !reflect.DeepEqual(entries.DevOrigins, []string{"admins"}) || entries.Listen != "192.0.2.2" {
		t.Fatalf("aliased entries = %+v", entries)
	}
}

// A merge that names one mapping through many aliases is refused with an
// error in bounded work: the diagnosis stops at its budget with a generic
// message instead of expanding every alias.
func TestLoadConfigMergeDiagnosisIsBounded(t *testing.T) {
	var doc strings.Builder
	doc.WriteString("defaults: &d {")
	for i := 0; i < 200; i++ {
		if i > 0 {
			doc.WriteString(", ")
		}
		fmt.Fprintf(&doc, "k%d: v", i)
	}
	doc.WriteString("}\n<<: [")
	for i := 0; i < 5000; i++ {
		if i > 0 {
			doc.WriteString(", ")
		}
		doc.WriteString("*d")
	}
	doc.WriteString("]\ndev_no_auth: zz-marker-zz\n")
	path := filepath.Join(t.TempDir(), "merges.yaml")
	if err := os.WriteFile(path, []byte(doc.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := LoadConfig(path)
	if err == nil {
		t.Fatal("config with many merges loaded")
	}
	if strings.Contains(err.Error(), "zz-marker-zz") {
		t.Fatalf("error repeats the value: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("diagnosis took %s", elapsed)
	}
	var root yaml.Node
	if err := yaml.Unmarshal([]byte("defaults: &d {listen: 127.0.0.1:8080}\n"), &root); err != nil {
		t.Fatal(err)
	}
	// Direct: one mapping merged through more aliases than the budget allows.
	merged := &yaml.Node{Kind: yaml.SequenceNode}
	source := root.Content[0].Content[1]
	for i := 0; i < diagnoseBudget; i++ {
		merged.Content = append(merged.Content, &yaml.Node{Kind: yaml.AliasNode, Alias: source})
	}
	mapping := &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Tag: "!!merge", Value: "<<"}, merged,
	}}
	if err := checkShape(&yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{mapping}}); !errors.Is(err, errDiagnoseLimit) {
		t.Fatalf("checkShape over budget = %v; want errDiagnoseLimit", err)
	}
}

// A setting of the wrong shape is refused at startup by name and line, and
// the error never repeats the supplied text (it may be a secret pasted into
// the wrong key, or attacker-influenced).
func TestLoadConfigNeverRepeatsSuppliedText(t *testing.T) {
	const marker = "MARKER-9q"
	for name, tc := range map[string]struct{ content, want string }{
		"scalar instead of list":                     {"trusted_proxy_ips: " + marker + "\n", "line 1: trusted_proxy_ips must be a list"},
		"scalar groups":                              {"allowed_groups: " + marker + "\n", "line 1: allowed_groups must be a list"},
		"scalar dev origins":                         {"dev_origins: " + marker + "\n", "line 1: dev_origins must be a list"},
		"mapping instead of list":                    {"allowed_groups: {" + marker + ": 1}\n", "allowed_groups must be a list"},
		"list instead of scalar":                     {"issuer: [" + marker + "]\n", "issuer must be a single value"},
		"nested list entry":                          {"trusted_proxy_ips: [[" + marker + "]]\n", "each trusted_proxy_ips entry must be a single value"},
		"non-boolean":                                {"dev_no_auth: " + marker + "\n", "line 1: dev_no_auth has a value of the wrong type"},
		"explicit list overrides merged default":     {"<<: {allowed_groups: [admins]}\nallowed_groups: {a: b}\n", "line 2: allowed_groups must be a list"},
		"explicit list overrides bad merged default": {"<<: {allowed_groups: " + marker + "}\nallowed_groups: [admins]\ndev_no_auth: " + marker + "\n", "line 3: dev_no_auth has a value of the wrong type"},
		"merge, bad boolean":                         {"<<: {listen: 127.0.0.1:8080}\ndev_no_auth: " + marker + "\n", "line 2: dev_no_auth has a value of the wrong type"},
		"aliased merge, bad bool":                    {"base: &b {listen: 127.0.0.1:8080}\n", "unknown setting base"},
		"merged bad boolean":                         {"<<: {dev_no_auth: " + marker + "}\n", "line 1: dev_no_auth has a value of the wrong type"},
		"null list, bad boolean":                     {"trusted_proxy_ips: ~\ndev_origins:\ndev_no_auth: " + marker + "\n", "line 3: dev_no_auth has a value of the wrong type"},
		"unknown odd key":                            {marker + ": 1\n", "line 1: unknown setting"},
		"unterminated quote":                         {"listen: '" + marker + "\n", "not well-formed YAML"},
		"unterminated flow":                          {"listen: [" + marker + "\n", "not well-formed YAML"},
		"list document":                              {"- " + marker + "\n", "must be a mapping of settings"},
		"alias of the wrong kind":                    {"issuer: &a " + marker + "\ntrusted_proxy_ips: *a\n", "line 2: trusted_proxy_ips must be a list"},
		"repeated key":                               {"listen: a\nlisten: " + marker + "\n", "line 2: listen is set twice"},
	} {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadConfig(path)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err=%v, want %q", name, err, tc.want)
		}
		if strings.Contains(err.Error(), marker) {
			t.Fatalf("%s: startup error repeats the supplied text: %v", name, err)
		}
	}
}

// The shipped examples must stay loadable and accepted by New.
func TestShippedConfigurations(t *testing.T) {
	for _, path := range []string{"../../deployment/term-relay.example.yaml", "../../deployment/term-relay.headers.example.yaml", "../../docker/debug.yaml"} {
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
