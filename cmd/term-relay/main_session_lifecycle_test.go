package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSessionLifecyclePropagatesRecoveryStartupError(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state.json")
	socket := filepath.Join(t.TempDir(), "run", "sessiond.sock")
	if err := os.WriteFile(state, []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"sessiond", "--socket", socket, "--state", state}); err == nil {
		t.Fatal("startup failure was swallowed")
	}
	b, err := os.ReadFile(state)
	if err != nil || string(b) != "invalid" {
		t.Fatalf("failed startup changed recovery: %q, %v", b, err)
	}
	if _, err := os.Stat(socket); !os.IsNotExist(err) {
		t.Fatalf("failed startup left a socket: %v", err)
	}
}

func TestServeRejectsTOMLConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("listen = \"127.0.0.1:0\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	err := run([]string{"serve", "--config", path})
	if err == nil || !strings.Contains(err.Error(), "TOML configuration is no longer supported") {
		t.Fatalf("serve with TOML configuration: %v", err)
	}
}
