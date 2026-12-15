// Package pgconf builds the Postgres pool settings shared by the web app and
// the catalog service.
//
// The connection itself comes from the standard PG* variables. On top of
// that, DB_MAX_CONN_LIFETIME (a Go duration such as 1m; empty or 0 keeps
// pgx's default of 1h) caps how long a pooled connection is kept before the
// pool closes it and logs in again. A short lifetime means the services log
// in to Postgres often, so a password change in their Secret that they have
// not picked up (scenarios/bad-db-secret.sh) breaks them within about that
// long, instead of whenever pgx's hour runs out.
package pgconf

import (
	"fmt"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// defaultHealthCheckPeriod is pgx's own default.
const defaultHealthCheckPeriod = time.Minute

// Config returns a pool config read from the PG* variables and
// DB_MAX_CONN_LIFETIME.
func Config() (*pgxpool.Config, error) {
	cfg, err := pgxpool.ParseConfig("") // "" = configure from the PG* env vars
	if err != nil {
		return nil, err
	}
	if err := applyLifetime(cfg, os.Getenv("DB_MAX_CONN_LIFETIME")); err != nil {
		return nil, err
	}
	return cfg, nil
}

// applyLifetime sets MaxConnLifetime from raw. pgx closes an expired
// connection when it is returned to the pool, or, if it sits idle, at the
// next health check; the health check runs at least four times per lifetime
// so an idle connection doesn't outlive the limit by much.
func applyLifetime(cfg *pgxpool.Config, raw string) error {
	if raw == "" {
		return nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return fmt.Errorf("DB_MAX_CONN_LIFETIME %q: must be a duration like 1m (0 keeps the default)", raw)
	}
	if d == 0 {
		return nil
	}
	cfg.MaxConnLifetime = d
	cfg.HealthCheckPeriod = min(defaultHealthCheckPeriod, d/4)
	return nil
}
