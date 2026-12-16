// Command catalog serves the product catalog as JSON, with Valkey as a
// cache-aside layer in front of Postgres.
//
//	GET /products   all products, ordered by category then name
//
// A read checks Valkey first. On a miss it reads Postgres (at most one read
// per pod at a time, see singleflight) and stores the result for CACHE_TTL.
// That shared read gives up after dbReadTimeout, and each request waiting on
// it can give up sooner on its own deadline.
// If Valkey is unreachable the service keeps working and reads Postgres on
// every request: slower, but no errors.
//
// For demos, demo_settings.catalog_read_delay_ms makes every Postgres read
// run pg_sleep first, so it holds a real database connection for that long,
// and demo_settings.catalog_leak_enabled makes the service leak memory until
// it is OOMKilled (internal/leak, scenarios/slow-leak.sh).
//
// Environment:
//
//	PG*                   Postgres connection (same as the web app)
//	VALKEY_ADDR           host:port of Valkey; empty disables the cache
//	CACHE_TTL             how long a cached catalog is served (default 5s)
//	DB_MAX_CONNS          cap on this service's Postgres connections (default 3),
//	                      so slow catalog reads can't take the pooler's
//	                      connections away from checkout
//	DB_MAX_CONN_LIFETIME  how long a pooled Postgres connection is kept before
//	                      logging in again (default 1h; see internal/pgconf)
//	LISTEN_ADDR           default :8080
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/example/sports-store/internal/leak"
	"github.com/example/sports-store/internal/pgconf"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"
)

const cacheKey = "catalog:products:v1"

// dbReadTimeout bounds the Postgres read that concurrent misses share. The
// read is detached from the requests waiting on it, so without a bound one
// stuck read (a lock, a hung connection) would hold every /products call in
// the pod while /healthz, which only pings, still passed. It is well above
// any delay the scenarios set (cache-outage.sh defaults to 300 ms).
const dbReadTimeout = 10 * time.Second

type Product struct {
	ID          int    `json:"id"`
	SKU         string `json:"sku"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Category    string `json:"category"`
	Emoji       string `json:"emoji"`
	PriceCents  int    `json:"price_cents"`
	Stock       int    `json:"stock"`
}

type catalog struct {
	db    *pgxpool.Pool
	cache *redis.Client // nil when VALKEY_ADDR is empty
	ttl   time.Duration
	group singleflight.Group
}

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	if os.Getenv("PGHOST") == "" {
		return errors.New("set the PG* environment variables (PGHOST, PGUSER, PGPASSWORD, PGDATABASE)")
	}
	ttl, err := time.ParseDuration(envOr("CACHE_TTL", "5s"))
	if err != nil {
		return fmt.Errorf("CACHE_TTL: %w", err)
	}
	maxConns, err := strconv.Atoi(envOr("DB_MAX_CONNS", "3"))
	if err != nil || maxConns < 1 {
		return fmt.Errorf("DB_MAX_CONNS must be a positive integer")
	}
	addr := envOr("LISTEN_ADDR", ":8080")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := pgconf.Config()
	if err != nil {
		return err
	}
	cfg.MaxConns = int32(maxConns)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()

	c := &catalog{db: pool, ttl: ttl}
	if va := os.Getenv("VALKEY_ADDR"); va != "" {
		// Short timeouts and no retries: when Valkey is down, fall through to
		// Postgres quickly instead of stalling every request.
		c.cache = redis.NewClient(&redis.Options{
			Addr:         va,
			DialTimeout:  250 * time.Millisecond,
			ReadTimeout:  250 * time.Millisecond,
			WriteTimeout: 250 * time.Millisecond,
			MaxRetries:   -1,
		})
		defer c.cache.Close()
		slog.Info("cache enabled", "valkey", va, "ttl", ttl)
	} else {
		slog.Info("cache disabled (VALKEY_ADDR is empty)")
	}
	registerMetrics(pool)
	// Memory leak failure scenario, driven by demo_settings (see internal/leak).
	go leak.Run(ctx, pool, leak.Config{
		Enabled:       "catalog_leak_enabled", // every catalog pod
		SecondsColumn: "catalog_leak_oom_seconds",
	})

	r := chi.NewRouter()
	r.Use(middleware.RequestID, middleware.RealIP, instrument, middleware.Recoverer)
	r.Handle("/metrics", promhttp.Handler())
	r.Get("/livez", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	// Readiness only needs Postgres. A Valkey outage must not take the
	// catalog out of service: it degrades to uncached reads instead.
	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := pool.Ping(r.Context()); err != nil {
			http.Error(w, "db unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ok"))
	})
	r.Get("/products", c.handleProducts)

	srv := &http.Server{Addr: addr, Handler: r, ReadHeaderTimeout: 10 * time.Second}
	errCh := make(chan error, 1)
	go func() {
		slog.Info("listening", "addr", addr)
		errCh <- srv.ListenAndServe()
	}()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		slog.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

func (c *catalog) handleProducts(w http.ResponseWriter, r *http.Request) {
	body, result, err := c.products(r.Context())
	if err != nil {
		// A client that went away isn't a catalog failure; don't log it as one.
		if !errors.Is(err, context.Canceled) {
			slog.Error("catalog read failed", "err", err)
		}
		http.Error(w, "catalog unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Cache", result)
	w.Write(body)
}

// products returns the catalog as JSON and how it was served: "hit", "miss"
// (cache checked, read Postgres), "error" (Valkey unreachable, read Postgres)
// or "disabled" (no cache configured).
func (c *catalog) products(ctx context.Context) ([]byte, string, error) {
	result := "disabled"
	if c.cache != nil {
		body, err := c.cache.Get(ctx, cacheKey).Bytes()
		switch {
		case err == nil:
			cacheLookups.WithLabelValues("hit").Inc()
			return body, "hit", nil
		case errors.Is(err, redis.Nil):
			result = "miss"
		default:
			result = "error"
			slog.Warn("valkey get failed, reading Postgres", "err", err)
		}
	}
	cacheLookups.WithLabelValues(result).Inc()

	// Concurrent misses in this pod share one Postgres read. The read is
	// detached from any single request so one client giving up doesn't fail
	// the others waiting on it, but bounded by dbReadTimeout so it can't hang
	// forever. Each caller waits only as long as its own request allows.
	ch := c.group.DoChan("products", func() (any, error) {
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dbReadTimeout)
		defer cancel()
		body, err := c.loadFromDB(readCtx)
		if err != nil {
			return nil, err
		}
		if c.cache != nil && result != "error" {
			if err := c.cache.Set(readCtx, cacheKey, body, c.ttl).Err(); err != nil {
				slog.Warn("valkey set failed", "err", err)
			}
		}
		return body, nil
	})
	select {
	case res := <-ch:
		if res.Err != nil {
			return nil, result, res.Err
		}
		return res.Val.([]byte), result, nil
	case <-ctx.Done():
		return nil, result, ctx.Err()
	}
}

func (c *catalog) loadFromDB(ctx context.Context) ([]byte, error) {
	start := time.Now()
	defer func() { dbReadDuration.Observe(time.Since(start).Seconds()) }()

	tx, err := c.db.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var delayMS int
	err = tx.QueryRow(ctx, `SELECT catalog_read_delay_ms FROM demo_settings`).Scan(&delayMS)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("read demo_settings: %w", err)
	}
	readDelay.Set(float64(delayMS) / 1000)
	if delayMS > 0 {
		if _, err := tx.Exec(ctx, `SELECT pg_sleep($1)`, float64(delayMS)/1000); err != nil {
			return nil, fmt.Errorf("pg_sleep: %w", err)
		}
	}

	rows, err := tx.Query(ctx, `SELECT id, sku, name, description, category, emoji, price_cents, stock
		FROM products ORDER BY category, name`)
	if err != nil {
		return nil, err
	}
	products, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Product, error) {
		var p Product
		err := row.Scan(&p.ID, &p.SKU, &p.Name, &p.Description, &p.Category, &p.Emoji, &p.PriceCents, &p.Stock)
		return p, err
	})
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	dbReads.Inc()
	return json.Marshal(products)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
