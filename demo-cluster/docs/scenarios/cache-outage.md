# Cache outage

Run the commands from `demo-cluster/`. This is one of the
[failure scenarios](../../README.md#failure-scenarios);
`./scripts/soft-reset.sh` reverts it along with any others.

```bash
./scenarios/cache-outage.sh
```

It makes every Postgres catalog read wait 300 ms (`demo_settings.catalog_read_delay_ms`,
`--delay-ms N` changes it) and scales Valkey to 0 replicas. The catalog
service keeps working without its cache, but every home page now pays the
full Postgres read. The script measures home page times at each step: a few
milliseconds at first, still a few with the delay on while the cache hides
it, and several hundred once Valkey is gone. No request fails.

- **Dashboard:** in *Catalog & cache*, the hit ratio drops to 0%, cache reads
  show as `error`, Postgres catalog reads jump, and app latency follows.
  *Cache (Valkey) ready* goes to 0.
- **K8sGPT and the alerts:** silent. A Deployment scaled to 0 has no pod to
  analyze, and nothing fails.

```bash
./scenarios/cache-outage.sh --revert
```
