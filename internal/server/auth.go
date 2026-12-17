package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Grammar and limit of the gateway's X-Auth-Groups contract.
var groupName = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)

const maxGroups = 32

// Lifetime of a WebSocket CSRF token. The UI fetches a fresh one before every
// connection attempt, so this only bounds replay of a leaked token.
const csrfTTL = time.Hour

// human is the verified identity of one request. session is empty in
// headers mode.
type human struct {
	subject, session, name string
}

func (h human) principal() string { return "human:" + h.subject }

// singleHeader returns the value of a header sent exactly once and nonempty.
func singleHeader(h http.Header, name string) (string, bool) {
	values := h.Values(name)
	if len(values) != 1 || values[0] == "" {
		return "", false
	}
	return values[0], true
}

// Authentication modes: which identity header contract the proxy speaks.
const (
	authGateway = "gateway"
	authHeaders = "headers"
)

// Limits for headers mode, where the proxy's values have no fixed grammar.
const (
	maxHeaderValue   = 256
	maxHeaderGroups  = 256
	maxGroupsHeader  = 8192
	defaultSeparator = ","
)

// headerName is the RFC 9110 token grammar for a configured header name.
var headerName = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]{1,64}$")

// plainValue reports a value that is valid UTF-8, has no control characters
// and fits maxHeaderValue bytes.
func plainValue(v string) bool {
	return v != "" && len(v) <= maxHeaderValue && utf8.ValidString(v) && !strings.ContainsFunc(v, unicode.IsControl)
}

// verifiedHuman checks the identity headers of the configured mode. The caller
// must already have checked the socket peer; from any other peer they mean
// nothing.
func (s *Server) verifiedHuman(h http.Header) (human, bool) {
	if s.cfg.AuthMode == authHeaders {
		subject, ok := singleHeader(h, s.cfg.UserHeader)
		if !ok || !plainValue(subject) {
			return human{}, false
		}
		name := ""
		if s.cfg.NameHeader != "" {
			if v, ok := singleHeader(h, s.cfg.NameHeader); ok && plainValue(v) {
				name = v
			}
		}
		// These proxies assert no login session, so CSRF tokens are bound to
		// the user alone and stay valid for csrfTTL across their re-logins.
		return human{subject: subject, name: name}, true
	}
	kind, ok := singleHeader(h, "X-Auth-Kind")
	if !ok || kind != "human" {
		return human{}, false
	}
	issuer, ok := singleHeader(h, "X-Auth-Issuer")
	if !ok || issuer != s.cfg.Issuer {
		return human{}, false
	}
	subject, ok := singleHeader(h, "X-Auth-Subject")
	if !ok {
		return human{}, false
	}
	session, ok := singleHeader(h, "X-Auth-Session")
	if !ok {
		return human{}, false
	}
	return human{subject: subject, session: session, name: displayName(h)}, true
}

// groupsOf returns the request's groups in the configured mode; ok=false
// means the header breaks the contract, which is an authentication failure.
func (s *Server) groupsOf(h http.Header) ([]string, bool) {
	if s.cfg.AuthMode == authHeaders {
		return parseHeaderGroups(h.Values(s.cfg.GroupsHeader), s.cfg.GroupsSeparator)
	}
	return parseGroups(h)
}

// parseHeaderGroups splits a headers-mode groups header. A missing or empty
// header is an empty list (such proxies omit it for users without groups);
// entries are trimmed and empty entries skipped, since proxies differ in
// spacing. A repeated header or an unbounded list breaks the contract.
func parseHeaderGroups(values []string, sep string) ([]string, bool) {
	if len(values) == 0 {
		return nil, true
	}
	if len(values) != 1 || len(values[0]) > maxGroupsHeader || !utf8.ValidString(values[0]) {
		return nil, false
	}
	var groups []string
	for _, g := range strings.Split(values[0], sep) {
		g = strings.TrimSpace(g)
		if g == "" {
			continue
		}
		if !plainValue(g) || len(groups) == maxHeaderGroups {
			return nil, false
		}
		groups = append(groups, g)
	}
	return groups, true
}

// parseGroups returns ok=false when X-Auth-Groups breaks the gateway contract.
// An empty header value is an empty list.
func parseGroups(h http.Header) ([]string, bool) {
	values := h.Values("X-Auth-Groups")
	if len(values) != 1 {
		return nil, false
	}
	if values[0] == "" {
		return nil, true
	}
	groups := strings.Split(values[0], ",")
	if len(groups) > maxGroups {
		return nil, false
	}
	seen := make(map[string]bool, len(groups))
	for _, g := range groups {
		if !groupName.MatchString(g) || seen[g] {
			return nil, false
		}
		seen[g] = true
	}
	return groups, true
}

// displayName decodes X-Auth-Name for audit logs only, never authorization.
func displayName(h http.Header) string {
	values := h.Values("X-Auth-Name")
	if len(values) != 1 || len(values[0]) > 256 {
		return ""
	}
	name, err := url.PathUnescape(values[0])
	if err != nil || !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) {
		return ""
	}
	return name
}

// crossSiteFetch reports Fetch Metadata that marks a request as not
// same-origin. Clients that send no Fetch Metadata rely on the other checks.
func crossSiteFetch(h http.Header) bool {
	values := h.Values("Sec-Fetch-Site")
	if len(values) == 0 {
		return false
	}
	return len(values) != 1 || values[0] != "same-origin"
}

// WebSocket subprotocols. The browser offers wsProtocol and csrfProtocolPrefix
// followed by its token; the server selects and echoes only wsProtocol.
const (
	wsProtocol         = "term-relay.v1"
	csrfProtocolPrefix = "csrf."
)

// csrfFromProtocols returns the token from Sec-WebSocket-Protocol. The offer
// must contain exactly wsProtocol and one csrf entry, and nothing else.
func csrfFromProtocols(h http.Header) (string, bool) {
	token, tokens, versions := "", 0, 0
	for _, line := range h.Values("Sec-WebSocket-Protocol") {
		for _, offered := range strings.Split(line, ",") {
			offered = strings.TrimSpace(offered)
			switch {
			case offered == wsProtocol:
				versions++
			case strings.HasPrefix(offered, csrfProtocolPrefix):
				tokens++
				token = strings.TrimPrefix(offered, csrfProtocolPrefix)
			default:
				return "", false
			}
		}
	}
	return token, tokens == 1 && versions == 1
}

// csrfMAC binds a token to the auth mode, this origin, the gateway issuer,
// the human and the gateway login session (both empty in headers mode). Fields are length-prefixed so none can bleed into
// another, and the label separates this from any future token use.
func (s *Server) csrfMAC(id human, expiry uint64) []byte {
	mac := hmac.New(sha256.New, s.csrfKey)
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], expiry)
	for _, field := range []string{"term-relay websocket csrf v1", s.cfg.AuthMode, s.cfg.PublicOrigin, s.cfg.Issuer, id.subject, id.session, string(buf[:])} {
		var n [4]byte
		binary.BigEndian.PutUint32(n[:], uint32(len(field)))
		mac.Write(n[:])
		mac.Write([]byte(field))
	}
	return mac.Sum(nil)
}

// issueCSRF returns base64url(expiry as big-endian Unix seconds || HMAC).
func (s *Server) issueCSRF(id human) (string, time.Time) {
	expires := s.now().Add(csrfTTL).Truncate(time.Second)
	expiry := uint64(expires.Unix())
	raw := make([]byte, 8, 8+sha256.Size)
	binary.BigEndian.PutUint64(raw, expiry)
	raw = append(raw, s.csrfMAC(id, expiry)...)
	return base64.RawURLEncoding.EncodeToString(raw), expires
}

// validCSRF verifies a token in constant time for the current identity.
func (s *Server) validCSRF(id human, token string) bool {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(raw) != 8+sha256.Size {
		return false
	}
	expiry := binary.BigEndian.Uint64(raw[:8])
	now := s.now().Unix()
	// Reject expired tokens and any expiry this process could not have issued.
	if now < 0 || expiry <= uint64(now) || expiry > uint64(now)+uint64(csrfTTL/time.Second) {
		return false
	}
	return hmac.Equal(raw[8:], s.csrfMAC(id, expiry))
}

func (s *Server) serveSession(w http.ResponseWriter, id human) {
	token, expires := s.issueCSRF(id)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expiresAt"`
	}{token, expires.Unix()})
}

func writeError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"error":"` + code + `"}` + "\n"))
}
