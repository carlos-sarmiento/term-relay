// Local browser-test fixture. The proxy requires a fresh per-run credential;
// its backend additionally requires a secret the browser never receives.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"term-relay/internal/server"
	"term-relay/internal/sessiond"
	"term-relay/web"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run() error {
	secret := os.Getenv("TERM_RELAY_TEST_SECRET")
	if len(secret) < 32 {
		return fmt.Errorf("test credential required")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	dir, err := os.MkdirTemp("", "term-relay-browser-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "run", "sessiond.sock")
	daemon, err := sessiond.NewServer(socket)
	if err != nil {
		return err
	}
	daemonDone := make(chan error, 1)
	go func() { daemonDone <- daemon.ListenAndServe(ctx) }()
	defer func() { stop(); <-daemonDone; daemon.ClosePanes() }()
	for deadline := time.Now().Add(5 * time.Second); ; {
		c, err := net.Dial("unix", socket)
		if err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	origin := "http://" + ln.Addr().String()
	assets, err := fs.Sub(web.Dist, "dist")
	if err != nil {
		return err
	}
	sessionBytes := make([]byte, 16)
	if _, err := rand.Read(sessionBytes); err != nil {
		return err
	}
	session := hex.EncodeToString(sessionBytes)
	certificate := []byte("term-relay browser test certificate")
	fingerprint := sha256.Sum256(certificate)
	handler, err := server.New(server.Config{PublicOrigin: origin, TrustedProxyIPs: []string{"127.0.0.1"}, Issuer: "https://id.example.test", AllowedGroups: []string{"admins"}, AllowedClientCertificateSHA256: []string{hex.EncodeToString(fingerprint[:])}, SessionSocket: socket, ProxyTokenFile: "test-only"}, assets, []byte(secret))
	if err != nil {
		return err
	}
	backend := httptest.NewServer(handler)
	defer backend.Close()
	backendURL, _ := url.Parse(backend.URL)
	proxy := httputil.NewSingleHostReverseProxy(backendURL)
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) { http.Error(w, "backend disconnected", 502) }
	front := server.HTTPServer("", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "test" || subtle.ConstantTimeCompare([]byte(pass), []byte(secret)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="Term Relay browser tests"`)
			http.Error(w, "authentication required", 401)
			return
		}
		r.Header.Del("Authorization")
		// Replace any client copies, as Traefik does with the gateway's
		// managed identity headers.
		r.Header.Set("X-Auth-Kind", "human")
		r.Header.Set("X-Auth-Issuer", "https://id.example.test")
		r.Header.Set("X-Auth-Subject", "browser-test")
		r.Header.Set("X-Auth-Session", session)
		r.Header.Set("X-Auth-Groups", "admins,browser-testers")
		r.Header.Set("X-Auth-Name", "Browser%20Test")
		r.Header.Set("X-Forwarded-Tls-Client-Cert", base64.StdEncoding.EncodeToString(certificate))
		r.Header.Set("X-Term-Relay-Proxy-Token", secret)
		proxy.ServeHTTP(w, r)
	}))
	go func() { <-ctx.Done(); _ = front.Close() }()
	json.NewEncoder(os.Stdout).Encode(map[string]string{"url": origin})
	err = front.Serve(ln)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}
