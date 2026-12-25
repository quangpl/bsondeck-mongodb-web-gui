// Command bsondeck serves the BsonDeck web GUI for MongoDB.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/auth"
	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/config"
	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/explorer"
	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/web"
)

var version = "dev"

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	store, err := auth.Open(filepath.Join(cfg.DataDir, "bsondeck.db"))
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer store.Close()
	password := cfg.AdminPassword
	if password == "" {
		password = rand.Text()[:16] // 80 bits of base32
	}
	created, err := store.Bootstrap(cfg.AdminUser, password)
	if err != nil {
		return fmt.Errorf("bootstrap admin: %w", err)
	}
	if created {
		if cfg.AdminPassword == "" {
			slog.Warn("created initial admin account with a generated password; sign in and change it now (it will not be shown again)",
				"username", cfg.AdminUser, "password", password)
		} else {
			slog.Info("created initial admin account", "username", cfg.AdminUser)
		}
	}
	if cfg.SeedURI != "" && len(store.ListConnections()) == 0 {
		c, err := store.CreateConnection("Default", cfg.SeedURI)
		if err != nil {
			return fmt.Errorf("seed connection from MONGO_URI: %w", err)
		}
		slog.Info("seeded connection from MONGO_URI", "name", c.Name, "uri", c.RedactedURI())
	}

	pool := explorer.NewPool()
	srv, err := web.New(web.Config{
		SessionTTL:    cfg.SessionTTL,
		SecureCookies: cfg.SecureCookies,
		TrustedProxy:  cfg.TrustedProxy,
		Version:       version,
	}, store, pool)
	if err != nil {
		return err
	}

	// No WriteTimeout: exports stream for as long as they need.
	hs := &http.Server{
		Addr:              cfg.Addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	errc := make(chan error, 1)
	go func() {
		slog.Info("bsondeck listening", "addr", cfg.Addr, "version", version, "data", cfg.DataDir)
		errc <- hs.ListenAndServe()
	}()

	select {
	case err := <-errc:
		pool.Close(context.Background())
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
	}
	slog.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err = hs.Shutdown(sctx)
	pool.Close(sctx)
	return err
}
