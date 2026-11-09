package server

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"
)

type Config struct {
	Listen          string   `yaml:"listen"`
	PublicOrigin    string   `yaml:"public_origin"`
	DevOrigins      []string `yaml:"dev_origins"`
	TrustedProxyIPs []string `yaml:"trusted_proxy_ips"`
	// Exact X-Auth-Issuer that the gateway asserts for verified humans.
	Issuer string `yaml:"issuer"`
	// Exact, case-sensitive identity provider group names. A human in any listed group
	// is admitted; an empty or missing list admits nobody.
	AllowedGroups []string `yaml:"allowed_groups"`
	// Exact SHA-256 fingerprints of client-certificate DER passed by the
	// trusted TLS proxy in X-Forwarded-Tls-Client-Cert.
	AllowedClientCertificateSHA256 []string `yaml:"allowed_client_certificate_sha256"`
	// Optional defense in depth: Traefik overwrites X-Term-Relay-Proxy-Token.
	ProxyTokenFile string `yaml:"proxy_token_file"`
	DevNoAuth      bool   `yaml:"dev_no_auth"`
	SessionSocket  string `yaml:"session_socket"`
}

// LoadConfig reads one strict YAML document. Unknown keys are errors so that a
// misspelled or retired setting (such as allowed_users) cannot be ignored.
func LoadConfig(path string) (Config, error) {
	var cfg Config
	if strings.EqualFold(filepath.Ext(path), ".toml") {
		return cfg, fmt.Errorf("%s: TOML configuration is no longer supported; convert it to YAML with the same keys (see deployment/term-relay.example.yaml)", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return cfg, fmt.Errorf("%s: configuration is empty", path)
		}
		return cfg, fmt.Errorf("%s: invalid YAML configuration: %w", path, err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return cfg, fmt.Errorf("%s: configuration must be a single YAML document", path)
	}
	return cfg, nil
}
