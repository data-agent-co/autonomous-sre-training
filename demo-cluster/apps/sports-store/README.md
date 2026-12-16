# sports-store

The demo store the workshop breaks: "Summit Sports", a small Go online shop.
A product grid, an anonymous Postgres-backed cart and a checkout that writes
orders. No sign-in, no payments. `scripts/up.sh` builds it and installs it
into `demo-apps` with the Helm chart in [`chart/`](chart).

## What it is made of

| Part | Source | What it does |
|---|---|---|
| Web app (`sports-store`, 2 pods) | `*.go`, `templates/`, `static/` | Serves the shop. Checkout runs in one transaction: locks the product rows, checks stock, writes the order, clears the cart. Applies [`db/schema.sql`](db/schema.sql) and [`db/migrations/`](db/migrations) on startup. |
| Catalog service (`sports-store-catalog`, 2 pods) | [`cmd/catalog`](cmd/catalog) | Serves the home page's product list as JSON. Cache-aside over Valkey with a 5-second TTL; reads Postgres on a miss, and on every request when Valkey is down. |
| Valkey (`sports-store-valkey`) | the official `valkey` chart | The catalog cache. No persistence. |
| Postgres (`sports-store-db-1..3`) | the CloudNativePG `cluster` chart | One primary and two replicas, synchronous replication (quorum of one), behind a PgBouncer pooler (`sports-store-db-pooler-rw`) that follows the primary. |
| Load generator (`sports-store-loadgen`) | [`chart/templates/loadgen.yaml`](chart/templates/loadgen.yaml) | curl shoppers that browse, fill carts and check out: about 25 requests and 1 order a second. |

One image holds both programs: `/sports-store` (the default entrypoint) and
`/catalog`. Build it from this folder with Docker or Podman:

```bash
docker build -t localhost/sports-store:demo .
```

## Metrics and alerts

- Web app `/metrics`: `sports_store_http_requests_total{method,route,status}`,
  `sports_store_http_request_duration_seconds`, the connection pool
  (`sports_store_db_pool_*`), orders and checkout failures.
- Catalog `/metrics`: `sports_store_catalog_cache_lookups_total{result}`
  (`hit`, `miss`, `error` = Valkey unreachable), Postgres reads and their
  duration, the read delay, the catalog's connection pool.
- Valkey (redis_exporter), Postgres and PgBouncer (CloudNativePG) export
  their own metrics. The chart creates the ServiceMonitors and PodMonitors.
- [`chart/templates/alerts.yaml`](chart/templates/alerts.yaml): for the web
  app's and the catalog's containers, `SportsStoreMemoryGrowing` (memory
  above 40% of the limit and, at the last 3 minutes' rate, reaching it within
  10 minutes), `SportsStoreMemoryNearLimit` (over 80%),
  `SportsStoreContainerOOMKilled` and `SportsStorePodCrashLooping`.

## How the failure scenarios break it

The app has no fault code paths a request can reach. The scenarios in
[`../../scenarios`](../../scenarios) change its runtime settings instead:

- **`demo_settings` table** in Postgres (one row, read by every pod at
  startup and every 30 seconds, see [`internal/leak`](internal/leak)):
  - `reconcile_working_set_mb`: the memory the inventory reconcile job
    holds while it runs (16 MiB by default). The job runs every 30 seconds
    in one web app pod, the one holding its lease in the `job_leases` table
    (see [`reconcile.go`](reconcile.go) and [`lease.go`](lease.go)).
    `oomkill.sh` raises it past the container limit, so that pod is
    OOMKilled and, because it keeps the lease across restarts, ends up in
    CrashLoopBackOff. Deleting the pod moves the lease (and the failure) to
    another pod; a higher memory limit fixes it.
  - `catalog_leak_enabled`, `catalog_leak_oom_seconds`: every catalog pod
    does the same, slowly by default (`slow-leak.sh`).
  - `catalog_read_delay_ms`: every Postgres catalog read runs `pg_sleep`
    first (`cache-outage.sh`).

  The leak sizes itself from the container's cgroup memory limit and refuses
  to run without one, so it can't use up the node.
- **`sports-store-config` ConfigMap**: `CATALOG_URL` and `CATALOG_TIMEOUT`,
  mounted as files the web app re-reads every 10 seconds
  ([`config.go`](config.go)). A change applies without a restart
  (`bad-config.sh`). The ConfigMap is labelled
  `k8sgpt-detection-pack.io/critical=true` for the watcher.
- **`sports-store-db-app` Secret**: the database password CloudNativePG
  manages; the app reads it into its environment once, at startup
  (`bad-db-secret.sh`). The app and the catalog log in again on every
  pooled connection after `app.dbMaxConnLifetime` (default 1m), so a changed
  password breaks them within about that long.

## Routes

| Method | Path | Purpose |
|---|---|---|
| GET | `/` | Product grid and cart |
| POST | `/cart/add`, `/cart/update` | Change the cart |
| GET, POST | `/checkout` | Checkout form, place the order |
| GET | `/livez` | Liveness: the process is up |
| GET | `/healthz` | Readiness: the process can reach Postgres |
| GET | `/metrics` | Prometheus metrics |

The catalog service serves `GET /products`, `/livez`, `/healthz` (Postgres
only: a Valkey outage doesn't take it out of service) and `/metrics`.
