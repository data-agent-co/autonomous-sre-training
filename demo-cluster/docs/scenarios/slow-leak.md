# Slow memory leak (catalog service)

Run the commands from `demo-cluster/`. This is one of the
[failure scenarios](../../README.md#failure-scenarios);
`./scripts/soft-reset.sh` reverts it along with any others.

```bash
./scenarios/slow-leak.sh
```

It sets `demo_settings.catalog_leak_enabled`: both catalog pods start
leaking about 20 MiB a minute against their 128Mi limit, so they are
OOMKilled about 6 minutes later (`--oom-seconds N` changes that). Until then
nothing fails: the catalog answers, every pod is Ready. The script prints the
catalog pods' memory as a share of their limit every 10 seconds, with the
memory alerts as they fire, and stops when `SportsStoreMemoryNearLimit`
fires, saying how long until the OOMKill.

| Time after the script starts | Memory (share of the limit) | What fires |
|---|---|---|
| +1 min | ~20% | nothing |
| ~+3.5 min | ~55% | `SportsStoreMemoryGrowing` (on track to hit the limit within 10 minutes); with Slack, one post per catalog pod |
| ~+5 min | ~80% | `SportsStoreMemoryNearLimit` (Prometheus only) |
| ~+6 min | OOMKilled | `SportsStoreContainerOOMKilled`; with Slack, posted right away |
| ~+12 min | OOMKilled again, CrashLoopBackOff | K8sGPT reports the catalog pod |

- **Dashboard:** *Memory per pod* shows both catalog pods climbing in a
  straight line toward the 100% line, minutes before anything fails.
- **K8sGPT:** silent while the memory climbs, because nothing has failed yet.
  This is the point of the scenario: a leak shows on the dashboard and in a
  trend alert long before any analyzer has a failure to report. The
  restarted catalog leaks again over the same 6 minutes, so K8sGPT, which
  needs the pod in CrashLoopBackOff, reports it only after the second
  OOMKill, about 12 minutes in. Each cycle fires `SportsStoreMemoryGrowing`
  (and posts it) again.
- **The store:** each restart takes the catalog down for a few seconds; when
  both pods are down at once the home page fails (500). Checkout doesn't use
  the catalog and keeps working.

The setting stays on, so after each OOMKill the catalog leaks again. Undo it
(this also restarts the catalog, so its memory is back at baseline):

```bash
./scenarios/slow-leak.sh --revert
```
