package officeext

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
)

// Config is how a service runs. ConfigFromEnv reads it from the environment.
type Config struct {
	// Manifest is extension.json.
	Manifest []byte
	// Offices are the addresses this service works for: exact ones, such as
	// https://acme.office.example, or every organization of one, such as
	// https://*.office.example.
	Offices []string
	Store   Store
	// SetupCode is what an administrator copied from Office, for a service on
	// a server of their own.
	SetupCode string
	// Address is where to listen, :8080 when empty.
	Address string
	// Listener is used in place of Address.
	Listener net.Listener
	Logger   *slog.Logger
	// Providers are where people sign in for a field of type oauth.
	Providers []Provider
	// PublicURL is this service's address as browsers reach it, such as
	// https://mail.acme.example. Providers need it: they send people back to
	// <PublicURL>/oauth/callback.
	PublicURL string
	// Development allows a MemoryStore, and an Office at http://localhost.
	// The service then listens on this machine only.
	Development bool
	// tablesOnly has Serve return at once: the tables are up to date.
	tablesOnly bool
}

// ConfigFromEnv reads OFFICE_URL, DATABASE_URL, ENCRYPTION_KEY, PUBLIC_URL,
// OFFICE_SETUP_CODE, PORT and OFFICE_EXT_DEV, and opens the store.
// migrations are those of the service's own tables. With
// OFFICE_EXT_TABLES_ONLY=1 it brings the tables up to date and Serve then ends:
// a deploy does it with a role that may, and the service runs with one that may not.
func ConfigFromEnv(ctx context.Context, manifest []byte, migrations ...string) (Config, error) {
	cfg := Config{Manifest: manifest, SetupCode: os.Getenv("OFFICE_SETUP_CODE"), PublicURL: os.Getenv("PUBLIC_URL")}
	switch v := os.Getenv("OFFICE_EXT_DEV"); v {
	case "", "0":
	case "1":
		cfg.Development = true
	default:
		return cfg, fmt.Errorf("OFFICE_EXT_DEV is %q; it is 1, or left out", v)
	}
	for v := range strings.SplitSeq(os.Getenv("OFFICE_URL"), ",") {
		if v = strings.TrimSpace(v); v != "" {
			cfg.Offices = append(cfg.Offices, v)
		}
	}
	if port := os.Getenv("PORT"); port != "" {
		cfg.Address = ":" + port
		if cfg.Development {
			cfg.Address = "127.0.0.1:" + port
		}
	}
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		if !cfg.Development {
			return cfg, errors.New("DATABASE_URL is missing. To try the service in memory, on this machine, set OFFICE_EXT_DEV=1")
		}
		cfg.Store = NewMemoryStore()
		return cfg, nil
	}
	store, err := OpenPostgres(ctx, PostgresConfig{URL: url, Key: os.Getenv("ENCRYPTION_KEY"), Manifest: manifest, Migrations: migrations})
	if err != nil {
		return cfg, err
	}
	cfg.Store, cfg.tablesOnly = store, os.Getenv("OFFICE_EXT_TABLES_ONLY") == "1"
	return cfg, nil
}

func (c Config) listen() (net.Listener, error) {
	ln := c.Listener
	if ln == nil {
		at := c.Address
		if at == "" {
			at = ":8080"
			if c.Development {
				at = "127.0.0.1:8080"
			}
		}
		var err error
		if ln, err = net.Listen("tcp", at); err != nil {
			return nil, err
		}
	}
	if a, ok := ln.Addr().(*net.TCPAddr); c.Development && (!ok || !a.IP.IsLoopback()) {
		_ = ln.Close()
		return nil, errors.New("in development the service listens on this machine only, such as 127.0.0.1:8080")
	}
	return ln, nil
}
