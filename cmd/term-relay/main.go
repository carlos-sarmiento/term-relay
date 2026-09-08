package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"
	"term-relay/internal/server"
	"term-relay/internal/sessiond"
	"term-relay/web"
)

var version = "dev"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run(args []string) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "help" {
		fmt.Println("Term Relay — shared browser terminals\n\nterm-relay sessiond [--socket PATH]\nterm-relay serve --config PATH\nterm-relay version")
		return nil
	}
	if args[0] == "version" {
		fmt.Println("term-relay " + version)
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	switch args[0] {
	case "sessiond":
		path := flags.String("socket", defaultSocket(), "private session socket")
		state := flags.String("state", "", "optional workspace recovery file (fresh shells after daemon restart)")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 {
			return errors.New("unexpected positional arguments")
		}
		s, err := sessiond.NewServer(*path)
		if err != nil {
			return err
		}
		if *state != "" {
			if err := s.Restore(*state); err != nil {
				return err
			}
		}
		// A daemon restart ends processes. A web server restart does not.
		writerCtx, writerCancel := context.WithCancel(ctx)
		writerDone := make(chan struct{})
		defer func() {
			writerCancel()
			<-writerDone
			if *state != "" {
				if err := s.Save(*state); err != nil {
					fmt.Fprintln(os.Stderr, "snapshot:", err)
				}
			}
			s.ClosePanes()
		}()
		if *state != "" {
			go func() {
				defer close(writerDone)
				t := time.NewTicker(30 * time.Second)
				defer t.Stop()
				for {
					select {
					case <-writerCtx.Done():
						return
					case <-t.C:
						if err := s.Save(*state); err != nil {
							fmt.Fprintln(os.Stderr, "snapshot:", err)
						}
					}
				}
			}()
		} else {
			close(writerDone)
		}
		return s.ListenAndServe(ctx)
	case "serve":
		path := flags.String("config", "", "Term Relay TOML configuration (required)")
		devNoAuth := flags.Bool("dev-no-auth", false, "development only: disable proxy authentication")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if *path == "" || flags.NArg() != 0 {
			return errors.New("usage: term-relay serve --config PATH")
		}
		var cfg server.Config
		meta, err := toml.DecodeFile(*path, &cfg)
		if err != nil {
			return err
		}
		if len(meta.Undecoded()) > 0 {
			return fmt.Errorf("unknown configuration keys: %v", meta.Undecoded())
		}
		if cfg.Listen == "" {
			cfg.Listen = "127.0.0.1:8321"
		}
		if cfg.SessionSocket == "" {
			cfg.SessionSocket = defaultSocket()
		}
		if *devNoAuth {
			cfg.DevNoAuth = true
		}
		var token []byte
		if cfg.ProxyTokenFile != "" {
			token, err = os.ReadFile(cfg.ProxyTokenFile)
			if err != nil {
				return err
			}
			token = []byte(strings.TrimSpace(string(token)))
		}
		assets, err := fs.Sub(web.Dist, "dist")
		if err != nil {
			return err
		}
		handler, err := server.New(cfg, assets, token)
		if err != nil {
			return err
		}
		srv := server.HTTPServer(cfg.Listen, handler)
		go func() {
			<-ctx.Done()
			shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutdown)
		}()
		fmt.Fprintf(os.Stderr, "Term Relay listening on %s for %s\n", cfg.Listen, cfg.PublicOrigin)
		if err = srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func defaultSocket() string {
	base := os.Getenv("XDG_RUNTIME_DIR")
	if base != "" {
		return filepath.Join(base, "term-relay", "sessiond.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("term-relay-%d", os.Getuid()), "sessiond.sock")
}
